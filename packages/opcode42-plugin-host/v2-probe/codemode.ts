import { CodeMode, Extension, Host, Namespace, Tool } from "@opencode/codemode"
import { Effect, Result, Schema } from "effect"
import { Glob } from "@opencode/util/glob"
import path from "node:path"
import { constants } from "node:os"
import { fileURLToPath } from "node:url"

type Callback = (method: string, params: unknown) => Promise<unknown>

interface Program {
  code: string
  bindings?: Record<string, CodeMode.DataValue>
  maxOutputBytes?: number
  workingDirectory?: string
  fileAccess?: boolean
  machinePaths?: boolean
  trace?: boolean
  fetch?: boolean
  toolNamespaces?: Record<string, string>
  toolOutputs?: Record<string, Record<string, unknown>>
  tools?: ReadonlyArray<{ name: string; description: string; inputSchema: Record<string, unknown> }>
}

export async function invokeCodeMode(method: string, params: Program, callback: Callback, signal?: AbortSignal) {
  if (method !== "codemode.scan" && method !== "codemode.run") throw new Error(`no handler for ${method}`)
  const prepared = prepare(params.code)
  if (method === "codemode.scan") {
    if (!prepared.ok) return { error: prepared.error }
    const scanned = CodeMode.scanProgram(prepared.value.ast, ["fetch", "Bun"], ["slice"])
    if (Result.isFailure(scanned)) return { error: scanned.failure }
    return {
      tools: scanned.success.tools,
      globals: [...scanned.success.globals.keys()],
      modules: [...scanned.success.modules],
      filePermissions: filePermissions(scanned.success),
    }
  }
  if (!prepared.ok) return { ...prepared, toolCalls: [] }
  const tools: Record<string, Tool.Tool | Namespace.Namespace> = Object.create(null)
  for (const { name, description, inputSchema } of params.tools ?? []) {
    tools[name] = Tool.make({
      description,
      input: inputSchema,
      output: params.toolOutputs?.[name] ?? Schema.Json,
      execute: (input, { key }) => Effect.tryPromise({
        try: () => callback("codemode.tool", { name, input, key }),
        catch: (error) => error,
      }),
    })
  }
  for (const [name, description] of Object.entries(params.toolNamespaces ?? {})) {
    if (!Object.hasOwn(tools, name)) tools[name] = Namespace.make({ description, tools: {} })
  }
  const extensions: Extension.Extension[] = []
  if (params.workingDirectory) extensions.push(pathExtension(params.workingDirectory))
  const files = params.fileAccess ? fileExtension(callback, params.machinePaths === true) : undefined
  if (files) extensions.push(files.extension)
  if (params.fetch) extensions.push(fetchExtension(callback, files?.body, signal))
  const trace = params.trace ? codeModeTrace(callback, files?.name) : undefined
  const runtime = CodeMode.make({ tools, extensions, hooks: trace?.hooks,
    limits: { maxOutputBytes: params.maxOutputBytes ?? (1 << 20) } })
  try {
    const result = await Effect.runPromise(runtime.execute(
      prepared.value, prepared.inputs ? { ...params.bindings, inputs: prepared.inputs } : params.bindings,
    ))
    return trace ? { ...result, trace: trace.rows } : result
  } finally {
    await trace?.close()
  }
}

type TraceRow = { tool: string; input?: unknown; status: "running" | "completed" | "error" }

function codeModeTrace(callback: Callback, fileName?: (value: unknown) => string | undefined) {
  const rows: TraceRow[] = []
  const keys = new Map<string, TraceRow>()
  let lastSent = -Infinity
  let scheduled: ReturnType<typeof setTimeout> | undefined
  let sending = Promise.resolve()
  const publish = () => {
    scheduled = undefined
    lastSent = performance.now()
    const snapshot = rows.map((row) => ({ ...row }))
    sending = sending.then(async () => { await callback("codemode.trace", snapshot).catch(() => {}) })
    return sending
  }
  // Coalesce updates during a burst and let the result carry the final rows.
  const progress = Effect.promise(async () => {
    if (scheduled !== undefined) return
    const wait = lastSent + 100 - performance.now()
    if (wait > 0) scheduled = setTimeout(publish, wait)
    else await publish()
  })
  let shownChars = 0
  const preview = (value: unknown): unknown => {
    if (typeof value === "string") {
      const limit = shownChars < 1_000_000 ? 16_000 : 200
      shownChars += Math.min(value.length, limit)
      return value.length > limit ? `${value.slice(0, limit)}… [${value.length - limit} more chars]` : value
    }
    if (Array.isArray(value)) return value.map(preview)
    return value && typeof value === "object"
      ? Object.fromEntries(Object.entries(value).map(([key, item]) => [key, preview(item)]))
      : value
  }
  const begin = (key: string, tool: string, input?: unknown) => {
    const row: TraceRow = { tool, status: "running", ...(input === undefined ? {} : { input: preview(input) }) }
    keys.set(key, row)
    rows.push(row)
    return progress
  }
  const settle = (call: { key: string }, result: CodeMode.CallResult) => Effect.suspend(() => {
    const row = keys.get(call.key)
    if (!row) return Effect.void
    row.status = result.status === "success" ? "completed" : "error"
    return progress
  })
  const hooks: CodeMode.Hooks = {
    "tool.before": ({ key, name, input }) => Effect.suspend(() => {
      const value = input == null ? undefined : typeof input !== "object" || Array.isArray(input)
        ? { input } : Object.keys(input).length ? input : undefined
      return begin(key, name, value)
    }),
    "tool.after": settle,
    "extension.before": ({ key, extension, name, args }) => Effect.suspend(() => {
      if (name === "fetch") {
        const [url, init] = args as [unknown, FetchInit?]
        return begin(key, "fetch", { method: String(init?.method ?? "GET").toUpperCase(), url: String(url) })
      } else if (extension === "bun") {
        const path = fileName?.(args[0]) ?? String(args[0])
        const from = fileName?.(args[1])
        switch (name) {
          case "Bun.file": return begin(key, "read", { path })
          case "Bun.write": return begin(key, "write", from === undefined ? { path } : { path, from })
          case "Bun.Glob": return begin(key, "glob", { pattern: path })
          default: return begin(key, "Bun", { method: name.slice(name.lastIndexOf(".") + 1), path })
        }
      }
      return Effect.void
    }),
    "extension.after": settle,
  }
  return { rows, hooks, close: () => { clearTimeout(scheduled); return sending } }
}

type FetchInit = Pick<RequestInit, "method" | "headers" | "body">
const redirectStatuses = new Set([301, 302, 303, 307, 308])
const maxRedirects = 20

function fetchExtension(callback: Callback, fileBody?: (body: unknown) => Promise<unknown>, runSignal?: AbortSignal) {
  const fetch = async (args: ReadonlyArray<unknown>, signal: AbortSignal) => {
    const [input, given = {}] = args as [string | URL, FetchInit?]
    const body = fileBody ? await fileBody(given.body) : given.body
    if (typeof body === "object" && body !== null &&
      !(body instanceof Uint8Array) && !(body instanceof URLSearchParams) && !(body instanceof Blob)) {
      throw new TypeError("A fetch body must be a string, a Uint8Array, URLSearchParams, or a file from Bun.file().")
    }

    const url = String(input).split("#")[0]
    let target = URL.parse(url)
    if (target === null) throw new TypeError("Invalid fetch URL.")
    if (target.protocol === "file:") throw new Error("fetch cannot be used for filesystem access.")
    if (target.username || target.password) throw new TypeError("fetch cannot be used with credentials in the URL.")
    let request: FetchInit = { method: given.method, headers: given.headers, body: body as BodyInit | undefined }
    for (let redirects = 0; ; redirects++) {
      const method = request.method?.toUpperCase() ?? "GET"
      const permission = { url: redirects ? target.href : url, target: target.href, method,
        redirectedFrom: redirects ? url : undefined }
      if (target.protocol === "opencode:") return fetchOpenCode(callback, permission, request)
      await callback("codemode.fetch", { name: "authorize", input: permission })
      const response = await globalThis.fetch(target, { ...request, redirect: "manual", signal })
      const location = response.headers.get("location")
      if (!redirectStatuses.has(response.status) || location === null)
        return new Extension.StreamingResponse(response, redirects > 0)
      await response.body?.cancel()
      if (redirects >= maxRedirects) throw new Error(`Too many redirects (more than ${maxRedirects})`)
      const next = new URL(location, target)
      if (next.protocol !== "http:" && next.protocol !== "https:")
        throw new Error(`fetch cannot follow a redirect to ${next.protocol} URLs.`)
      if (next.username || next.password) throw new Error("fetch cannot follow a redirect with credentials in the URL.")
      next.hash = ""
      request = redirectRequest(request, response.status, target, next)
      target = next
    }
  }
  return Extension.make({
    name: "fetch",
    globals: {
      fetch: Host.fn((args) => Effect.tryPromise({
        try: (effectSignal) => fetch(args, AbortSignal.any([
          ...(runSignal ? [runSignal] : []), effectSignal, AbortSignal.timeout(30_000),
        ])),
        catch: (error) => error,
      }), { type: "async", takesFunctions: true }),
    },
  })
}

async function fetchOpenCode(callback: Callback, permission: { url: string; target: string; method: string }, request: FetchInit) {
  const bodyAllowed = permission.method !== "GET" && permission.method !== "HEAD"
  const init = new Request("http://opencode.local", {
    method: permission.method, headers: request.headers, body: bodyAllowed ? request.body : undefined,
  })
  const headers: Record<string, string[]> = Object.create(null)
  for (const [key, value] of init.headers) (headers[key] ??= []).push(value)
  const reply = await callback("codemode.fetch", { name: "authorize", input: {
    ...permission, headers, body: init.body ? Buffer.from(await init.arrayBuffer()).toString("base64") : undefined,
  } }) as { id: number; status: number; headers: Record<string, string[]> }
  const responseHeaders = new Headers()
  for (const [name, values] of Object.entries(reply.headers)) for (const value of values) responseHeaders.append(name, value)
  const close = () => callback("codemode.fetch", { name: "close", input: { id: reply.id } })
  let body: ReadableStream<Uint8Array> | null
  if (permission.method === "HEAD" || [204, 205, 304].includes(reply.status)) {
    await close()
    body = null
  } else {
    body = new ReadableStream({
      async pull(controller) {
        const packet = await callback("codemode.fetch", { name: "read", input: { id: reply.id } }) as { data?: string; done: boolean }
        if (packet.data) controller.enqueue(Uint8Array.from(Buffer.from(packet.data, "base64")))
        if (packet.done) controller.close()
      },
      async cancel() { await close() },
    })
  }
  return new Extension.StreamingResponse(new Response(body, { status: reply.status, headers: responseHeaders }), false)
}

function redirectRequest(request: FetchInit, status: number, from: URL, to: URL): FetchInit {
  const method = request.method?.toUpperCase() ?? "GET"
  const toGet = status === 303 ? method !== "HEAD" : (status === 301 || status === 302) && method === "POST"
  const headers = new Headers(request.headers)
  if (toGet) {
    for (const name of ["content-type", "content-length", "content-encoding", "content-language", "content-location"])
      headers.delete(name)
  }
  if (from.origin !== to.origin) {
    for (const name of ["authorization", "cookie", "proxy-authorization"]) headers.delete(name)
  }
  return { method: toGet ? "GET" : request.method, headers, body: toGet ? undefined : request.body }
}

function pathExtension(directory: string) {
  const flavor = (rules: path.PlatformPath, cwd: string) => {
    const { posix: _posix, win32: _win32, ...functions } = rules
    return {
      ...functions,
      resolve: (...parts: string[]) => rules.resolve(cwd, ...parts),
      relative: (from: string, to: string) => rules.relative(rules.resolve(cwd, from), rules.resolve(cwd, to)),
    }
  }
  return Extension.make({
    name: "path",
    globals: { path: { ...flavor(path, directory), posix: flavor(path.posix, "/"), win32: flavor(path.win32, "\\") } },
  })
}

type ProgramScan = Result.Result.Success<ReturnType<typeof CodeMode.scanProgram>>

const fileReadMembers = new Set([
  "name", "type", "size", "lastModified", "text", "json", "bytes", "arrayBuffer", "exists", "stat",
])

function filePermissions(scan: ProgramScan) {
  const permissions = new Set<string>()
  const bun = scan.globals.get("Bun") ?? []
  if (scan.modules.has("bun") || bun.some((use) => use.member === undefined)) {
    for (const permission of ["read", "edit", "external_directory"]) permissions.add(permission)
  }
  for (const use of bun) {
    if (use.member === "file" || use.member === "Glob") permissions.add("read")
    if (use.member === "write" ||
      (use.member === "file" && Iterator.from(use.resultMembers).some((member) => !fileReadMembers.has(member ?? "")))) {
      permissions.add("edit")
    }
    if (use.member === "file" || use.member === "Glob" || use.member === "write") permissions.add("external_directory")
  }
  return [...permissions]
}

type FileCode = "ENOENT" | "EISDIR" | "ENOTDIR"
interface FileReply {
  kind?: "file" | "directory"
  size?: number
  lastModified?: number
  data?: string
  code?: FileCode
}
interface FileHandle {
  name: string
  type: string
  size: number
  lastModified: number
  offset: number
  length?: number
}

const fileErrors = {
  ENOENT: "no such file or directory",
  EISDIR: "illegal operation on a directory",
  ENOTDIR: "not a directory",
}

function fileValue(reply: FileReply, syscall: string, name: string) {
  if (reply.code) {
    throw Object.assign(new Error(`${reply.code}: ${fileErrors[reply.code]}, ${syscall} '${name}'`), {
      code: reply.code, errno: -constants.errno[reply.code], syscall, path: name,
    })
  }
  return reply
}

function checkFileOptions(api: string, options: object | undefined, ...supported: string[]) {
  const unknown = Object.keys(options ?? {}).find((key) => !supported.includes(key))
  if (unknown)
    throw new TypeError(`${api} does not support the "${unknown}" option in Code Mode. Supported options: ${supported.join(", ")}.`)
}

const asEffect = <T>(run: () => Promise<T>) => Effect.tryPromise({ try: run, catch: (error) => error })

function bytesOf(value: unknown) {
  if (typeof value === "string" || typeof value === "number" || typeof value === "boolean")
    return Buffer.from(String(value))
  if (value instanceof Uint8Array) return value
  if (value instanceof ArrayBuffer) return new Uint8Array(value)
}

function hostMethod(value: unknown, name: string) {
  if (value === null || typeof value !== "object" || ArrayBuffer.isView(value) || value instanceof ArrayBuffer)
    return undefined
  const fn = Object.entries(value).find(([key]) => key === name)?.[1]
  return typeof fn === "function" ? fn : undefined
}

type GlobOptions = { cwd?: string; dot?: boolean; onlyFiles?: boolean; absolute?: boolean }
type GlobReply = FileReply & {
  origin: string
  root: string
  entries: ReadonlyArray<{ path: string; file: boolean }> | null
}

function fileGlob(callback: Callback, pattern: string, machinePaths: boolean) {
  const matches = Glob.matcher(pattern)
  const scan = (input?: string | GlobOptions) => {
    const options = typeof input === "string" ? { cwd: input } : input
    checkFileOptions("A Bun.Glob scan", options, "cwd", "dot", "absolute", "onlyFiles")
    return asEffect(async () => {
      const cwd = options?.cwd ?? "."
      const local = machinePaths && pattern.startsWith("local:")
      const named = /^([A-Za-z][A-Za-z0-9._-]{1,62}):(?=\/(?!\/)|~|[A-Za-z]:[\\/]|\\)/.exec(pattern)
      if (machinePaths && named && !local) throw new Error(`No machine named "${named[1]}".`)
      let source = local ? pattern.slice("local:".length) : pattern
      let origin = cwd
      if (local) {
        if (source === "~" || source.startsWith("~/") || (path.sep === "\\" && source.startsWith("~\\"))) {
          origin = "local:~"
          source = source === "~" ? "." : source.slice(2)
        } else if (path.isAbsolute(source)) {
          origin = path.parse(source).root
        } else {
          throw new Error("Machine paths are absolute or start with ~/: write local:/… or local:~/…")
        }
      }
      const normalized = (path.sep === "\\" ? source.replaceAll("\\", "/") : source).replace(/^(\.\/)+/, "")
      const segments = normalized.split("/")
      const wild = segments.findIndex((name) => /[*?[\]{}()!+@]/.test(name))
      const absolute = path.isAbsolute(normalized)
      let prefix = (wild < 0 ? segments : segments.slice(0, wild)).join("/")
      if (absolute && !path.isAbsolute(prefix)) prefix = path.parse(normalized).root
      const raw = await callback("codemode.file", { name: "glob", input: {
        cwd: origin, prefix: prefix || ".", exact: wild < 0, allowMissing: wild > 0,
        depth: normalized.includes("**") ? -1 : segments.length - wild,
        hidden: options?.dot === true || segments.slice(wild).some((name) => /(^|[{,(|])\./.test(name)),
      } }) as GlobReply
      fileValue(raw, "scandir", cwd)
      const accept = Glob.matcher(normalized, { dot: options?.dot === true })
      return (raw.entries ?? []).flatMap((entry) => {
        if (options?.onlyFiles !== false && !entry.file) return []
        const full = path.join(raw.root, entry.path)
        const relative = wild < 0 ? normalized : path.join(path.relative(raw.origin, raw.root), entry.path)
        const candidate = absolute ? full : relative
        if (wild >= 0 && !accept(path.sep === "\\" ? candidate.replaceAll("\\", "/") : candidate)) return []
        return [local ? `local:${full}` : options?.absolute ? full : (absolute ? full : relative)]
      })
    })
  }
  return { match: (name: string) => matches(name), scan, scanSync: scan }
}

function fileExtension(callback: Callback, machinePaths: boolean) {
  const handles = new WeakMap<Function, FileHandle>()
  const call = async (name: string, input: unknown) => await callback("codemode.file", { name, input }) as FileReply
  const inspect = (name: string) => call("stat", { path: name })
  const toPath = (name: string | URL) => typeof name === "string" && !name.startsWith("file:") ? name : fileURLToPath(name)
  const handleOf = (value: unknown) => {
    const bytes = hostMethod(value, "bytes")
    return bytes && handles.get(bytes)
  }
  const read = async (handle: FileHandle) => {
    const reply = fileValue(await call("read", { path: handle.name, offset: handle.offset, length: handle.length }), "open", handle.name)
    return Uint8Array.from(Buffer.from(reply.data ?? "", "base64"))
  }
  const put = async (name: string, bytes: Uint8Array, createParents: boolean, append = false) => {
    const reply = fileValue(await call(append ? "append" : "write", {
      path: name, data: Buffer.from(bytes).toString("base64"), createParents,
    }), "open", name)
    return reply.size ?? 0
  }
  const write = async (name: string, value: unknown, createParents = true) => {
    const source = handleOf(value)
    const body = hostMethod(value, "bytes") ?? hostMethod(value, "arrayBuffer") ?? hostMethod(value, "text")
    const bytes = source ? await read(source) : bytesOf(value) ?? (body ? bytesOf(await body()) : undefined)
    if (!bytes) throw new TypeError("Bun.write expects a string, a Uint8Array, a BunFile, or a Response as the data to write.")
    return put(name, bytes, createParents)
  }

  function writer(name: string, options?: { readonly highWaterMark?: number }) {
    checkFileOptions("A file writer", options, "highWaterMark")
    const chunks: Uint8Array[] = []
    let buffered = 0
    let started = false
    const flush = () => {
      if (!chunks.length) return 0
      return Effect.map(asEffect(() => put(name, Buffer.concat(chunks), false, started)), (size) => {
        started = true
        buffered = 0
        chunks.length = 0
        return size
      })
    }
    return {
      write(value: unknown) {
        const chunk = typeof value === "string" || value instanceof Uint8Array ? bytesOf(value) : undefined
        if (!chunk) throw new TypeError("A file writer takes a string or a Uint8Array.")
        if (buffered + chunk.byteLength > (32 << 20)) throw new Error("The Code Mode file writer exceeds its buffer limit")
        chunks.push(chunk)
        buffered += chunk.byteLength
        if (buffered < (options?.highWaterMark ?? Infinity)) return chunk.byteLength
        const result = flush()
        return typeof result === "number" ? chunk.byteLength : Effect.as(result, chunk.byteLength)
      },
      flush,
      end: flush,
    }
  }

  function file(handle: FileHandle): unknown {
    const { name, type, size, lastModified } = handle
    const bytes = async () => read(handle)
    const index = (value: number | string | undefined, fallback: number) => {
      if (typeof value !== "number") return fallback
      const integer = Math.trunc(value) || 0
      return integer < 0 ? Math.max(size + integer, 0) : Math.min(integer, size)
    }
    const unlink = async () => { fileValue(await call("remove", { path: name }), "unlink", name) }
    handles.set(bytes, handle)
    return {
      name, type, size, lastModified, bytes, arrayBuffer: bytes,
      text: async () => new TextDecoder().decode(await bytes()),
      json: async () => JSON.parse(new TextDecoder().decode(await bytes())),
      exists: async () => {
        const reply = await inspect(name)
        return reply.code === "ENOENT" ? false : fileValue(reply, "access", name).kind === "file"
      },
      stat: async () => {
        const info = fileValue(await inspect(name), "stat", name)
        return {
          size: info.size ?? 0, mtimeMs: info.lastModified ?? 0, mtime: new Date(info.lastModified ?? 0),
          isFile: () => info.kind === "file", isDirectory: () => info.kind === "directory", isSymbolicLink: () => false,
        }
      },
      slice: (...args: ReadonlyArray<number | string | undefined>) => {
        const start = index(args[0], 0)
        const length = Math.max(index(args[1], size) - start, 0)
        return file({ ...handle, type: args.find((item) => typeof item === "string") ?? type,
          offset: handle.offset + start, length, size: length })
      },
      write: Host.fn((args) => write(name, args[0]), { type: "async", takesFunctions: true }),
      delete: unlink,
      unlink,
      writer: (options?: { readonly highWaterMark?: number }) => writer(name, options),
    }
  }

  const extension = Extension.make({
    name: "bun",
    modules: { bun: "Bun" },
    globals: {
      Bun: {
        file: (input: string | URL, options?: { type?: string }) => {
          checkFileOptions("Bun.file", options, "type")
          const name = toPath(input)
          return Effect.map(Effect.tryPromise({ try: () => inspect(name), catch: (error) => error }), (info) => {
            if (info.code !== "ENOENT") fileValue(info, "stat", name)
            return file({ name, type: options?.type ?? fileType(name), size: info.size ?? 0,
              lastModified: info.code === "ENOENT" ? 2 ** 52 - 1 : (info.lastModified ?? 0), offset: 0 })
          })
        },
        Glob: Host.fn(([pattern]) => {
          if (typeof pattern !== "string") throw new TypeError("Bun.Glob expects a pattern string.")
          return fileGlob(callback, pattern, machinePaths)
        }, { constructible: true }),
        write: Host.fn((args) => {
          const [destination, value, options] = args as [unknown, unknown, { createPath?: boolean }?]
          checkFileOptions("Bun.write", options, "createPath")
          const name = typeof destination === "string" || destination instanceof URL ? toPath(destination) : handleOf(destination)?.name
          if (name === undefined) throw new TypeError("Bun.write expects a path or a BunFile to write to.")
          return write(name, value, options?.createPath !== false)
        }, { type: "async", takesFunctions: true }),
      },
    },
  })
  return {
    extension,
    name: (value: unknown) => handleOf(value)?.name,
    body: async (value: unknown) => {
      const from = handleOf(value)
      return from ? new Blob([await read(from)], { type: from.type }) : value
    },
  }
}

// Bun's MIME types for common extensions, with the charset Bun adds to some text types.
const types = Object.fromEntries(
  Object.entries({
    "text/plain;charset=utf-8": ["txt", "log", "ini"],
    "text/javascript;charset=utf-8": ["js", "mjs", "cjs", "jsx", "ts", "mts", "cts", "tsx"],
    "application/json;charset=utf-8": ["json", "map"],
    "text/html;charset=utf-8": ["html", "htm"],
    "text/css;charset=utf-8": ["css"],
    "text/markdown": ["md"],
    "text/csv": ["csv"],
    "text/yaml": ["yaml", "yml"],
    "application/toml": ["toml"],
    "application/xml": ["xml"],
    "application/pdf": ["pdf"],
    "application/zip": ["zip"],
    "application/gzip": ["gz"],
    "application/x-tar": ["tar"],
    "application/wasm": ["wasm"],
    "image/svg+xml": ["svg"],
    "image/png": ["png"],
    "image/jpeg": ["jpg", "jpeg"],
    "image/gif": ["gif"],
    "image/webp": ["webp"],
    "image/avif": ["avif"],
    "image/x-icon": ["ico"],
    "audio/mpeg": ["mp3"],
    "audio/x-wav": ["wav"],
    "video/mp4": ["mp4"],
    "video/webm": ["webm"],
    "font/woff": ["woff"],
    "font/woff2": ["woff2"],
    "font/ttf": ["ttf"],
    "font/otf": ["otf"],
  }).flatMap(([type, extensions]) => extensions.map((extension) => [extension, type])),
)

const fileType = (name: string) => types[path.extname(name).slice(1).toLowerCase()] ?? "application/octet-stream"

function prepare(source: string) {
  const parsed = parseInputBlocks(source)
  if (!parsed.ok) return parsed
  const compiled = CodeMode.compile(parsed.code)
  return compiled.ok
    ? { ...compiled, inputs: parsed.inputs }
    : { ok: false as const, error: explainInputError(parsed, compiled.error) }
}

/*
Input blocks, the MIME table, Fetch, and trace display rules are adapted from OpenCode 2.4.5, packages/core/src/codemode.

MIT License

Copyright (c) 2025 opencode

Permission is hereby granted, free of charge, to any person obtaining a copy
of this software and associated documentation files (the "Software"), to deal
in the Software without restriction, including without limitation the rights
to use, copy, modify, merge, publish, distribute, sublicense, and/or sell
copies of the Software, and to permit persons to whom the Software is
furnished to do so, subject to the following conditions:

The above copyright notice and this permission notice shall be included in all
copies or substantial portions of the Software.

THE SOFTWARE IS PROVIDED "AS IS", WITHOUT WARRANTY OF ANY KIND, EXPRESS OR
IMPLIED, INCLUDING BUT NOT LIMITED TO THE WARRANTIES OF MERCHANTABILITY,
FITNESS FOR A PARTICULAR PURPOSE AND NONINFRINGEMENT. IN NO EVENT SHALL THE
AUTHORS OR COPYRIGHT HOLDERS BE LIABLE FOR ANY CLAIM, DAMAGES OR OTHER
LIABILITY, WHETHER IN AN ACTION OF CONTRACT, TORT OR OTHERWISE, ARISING FROM,
OUT OF OR IN CONNECTION WITH THE SOFTWARE OR THE USE OR OTHER DEALINGS IN THE
SOFTWARE.
*/

// Lenient about spacing and the tag's quotes, as shell heredocs are: a near miss would otherwise run its text as code.
const OPENER = /^\s*\/\/\s*@input:\s*([A-Za-z_$][\w$]*)\s*<<\s*(['"]?)([A-Za-z_$][\w$]*)\2\s*$/

type Parsed =
  | {
      readonly ok: true
      readonly code: string
      /** Absent without blocks, so a program without any sees no `inputs`. */
      readonly inputs: Record<string, string> | undefined
      /** A program line equal to a block's tag: if the program fails to parse, that block may have ended there early. */
      readonly collision: { readonly line: number; readonly opener: number } | undefined
    }
  | { readonly ok: false; readonly error: CodeMode.Diagnostic }

/**
 * Removes `// @input: <name> <<'TAG'` ... `TAG` blocks from a program and returns their text by name. A block's text runs
 * up to the first line equal to its tag. Blocks may stand anywhere, though the description asks for them before the
 * program. Each block is replaced by empty lines, so line numbers in errors still match the source.
 */
function parseInputBlocks(source: string): Parsed {
  const lines = source.split("\n")
  const inputs = new Map<string, string>()
  const openers: Array<{ readonly tag: string; readonly index: number }> = []
  const program: Array<string> = []
  // Once program code has started, an opener without a closing line is a plain comment.
  let started = false
  for (let index = 0; index < lines.length; index++) {
    const match = OPENER.exec(stripCR(lines[index]))
    const close = match ? lines.findIndex((line, at) => at > index && stripCR(line) === match[3]) : -1
    if (!match || (close === -1 && started)) {
      if (lines[index].trim() !== "") started = true
      program.push(lines[index])
      continue
    }
    const name = match[1]
    const tag = match[3]
    if (inputs.has(name)) return { ok: false, error: diagnostic(index + 1, `duplicate input block name "${name}"`) }
    if (close === -1)
      return { ok: false, error: diagnostic(index + 1, `input block "${name}" has no closing ${tag} line`) }
    // The last body line's \r belongs to the line break before the closing tag.
    inputs.set(name, stripCR(lines.slice(index + 1, close).join("\n")))
    openers.push({ tag, index })
    program.push(...Array.from({ length: close - index + 1 }, () => ""))
    index = close
  }
  const collision = program
    .flatMap((line, index) => {
      const opener = openers.findLast((item) => item.tag === stripCR(line) && item.index < index)
      return opener ? [{ line: index + 1, opener: opener.index + 1 }] : []
    })
    .at(0)
  return {
    ok: true,
    code: program.join("\n"),
    inputs: inputs.size > 0 ? Object.fromEntries(inputs) : undefined,
    collision,
  }
}

/** A program's parse failure, with a hint when an input block may have ended early. */
function explainInputError(parsed: Extract<Parsed, { ok: true }>, error: CodeMode.Diagnostic): CodeMode.Diagnostic {
  if (error.kind !== "ParseError" || !parsed.collision) return error
  // The hint goes after the error's text and before its `    at <program>:line:col` line, when it has one.
  const at = error.message.indexOf("\n    at ")
  const text = at === -1 ? error.message : error.message.slice(0, at)
  return {
    ...error,
    message: `${text}${text.endsWith(".") ? "" : "."} Line ${parsed.collision.line} equals the tag of the input block opened at line ${parsed.collision.opener}; if the block ended early before line ${parsed.collision.line}, pick a tag the text doesn't contain.${at === -1 ? "" : error.message.slice(at)}`,
  }
}

function diagnostic(line: number, message: string): CodeMode.Diagnostic {
  const location = { line, column: 1 }
  return { kind: "ParseError", message: `SyntaxError: ${message}${CodeMode.formatLocation(location)}`, location }
}

function stripCR(line: string) {
  return line.endsWith("\r") ? line.slice(0, -1) : line
}
