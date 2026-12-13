import { AsyncLocalStorage } from "node:async_hooks"
import { Console } from "node:console"
import { createInterface } from "node:readline"
import type { Credential, Plugin } from "@opencode/plugin"
import { Host } from "@opencode/plugin/host"
import { ensurePluginRuntime } from "@opencode/plugin/runtime"

const framed = process.argv.includes("--framed")
if (framed) globalThis.console = new Console({ stdout: process.stderr, stderr: process.stderr })
ensurePluginRuntime()

const handlers = new Map<string, (...args: any[]) => unknown>()
const pending = new Map<number, { resolve: (value: any) => void; reject: (error: Error) => void }>()
const cancellableCalls = new Map<number, AbortController>()
const maxFrameBytes = 64 << 20
const commandOwner = new AsyncLocalStorage<unknown>()
type SkillInfo = {
  id: string
  name: string
  description?: string
  autoinvoke?: boolean
  path: string
  content: string
}
type SkillEditor = {
  list: () => readonly SkillInfo[]
  get: (id: string) => SkillInfo | undefined
  add: (skill: SkillInfo) => void
  update: (id: string, update: (skill: SkillInfo) => void) => void
  remove: (id: string) => void
}
type VcsScope = { directory: string; worktree: string; canonical: string }
type VcsProvider = {
  id: string
  init?: (scope: VcsScope, context: { signal: AbortSignal }) => Promise<void>
}
type VcsEditor = {
  add: (provider: VcsProvider) => void
  default: { get: () => string | undefined; set: (id: string) => void }
}
type ReferenceSource = {
  type: "local" | "git"
  path?: string
  repository?: string
  branch?: string
  description?: string
  hidden?: boolean
}
type NamedReference = { name: string; source: ReferenceSource }
type ReferenceEditor = {
  add: (name: string, source: ReferenceSource) => void
  remove: (name: string) => void
  list: () => readonly (readonly [string, ReferenceSource])[]
  get: (name: string) => ReferenceSource | undefined
}
type IntegrationTransform = Parameters<Plugin.Context["integration"]["transform"]>[0]
type IntegrationEditor = Parameters<IntegrationTransform>[0]
type IntegrationMethod = Parameters<IntegrationEditor["method"]["remove"]>[1]
type IntegrationEntry = NonNullable<ReturnType<IntegrationEditor["get"]>> & { methods: IntegrationMethod[] }
type OAuthRegistration = Extract<Parameters<IntegrationEditor["method"]["update"]>[0], { authorize: unknown }>
type OAuthAuthorization = Awaited<ReturnType<OAuthRegistration["authorize"]>>
type OAuthOutcome = { value: Credential.OAuth; label?: string } | { failure: string }
type WorkerOAuthAttempt = {
  cancelled: PromiseWithResolvers<null>
  authorization?: OAuthAuthorization
  outcome?: Promise<OAuthOutcome>
  label?: OAuthRegistration["label"]
}

function oauthMethodKey(integrationID: string, methodID: string) {
  return JSON.stringify([integrationID, methodID])
}

function oauthFailure(error: unknown) {
  return error instanceof Error && error.message.trim() ? error.message : "Authentication failed"
}

async function oauthOutcome(result: Promise<Credential.OAuth>, label?: OAuthRegistration["label"]): Promise<OAuthOutcome> {
  try {
    const value = await result
    return { value, label: label?.(value) }
  } catch (error) {
    return { failure: oauthFailure(error) }
  }
}

function sameIntegrationMethod(a: IntegrationMethod, b: IntegrationMethod) {
  return a.type === b.type && (!("id" in a) || !("id" in b) || a.id === b.id)
}

let nextID = 0
let cleanup: (() => unknown) | undefined
let pluginID: string | undefined
let activation: Promise<unknown> | undefined
let shutdown: Promise<void> | undefined
let inputOpen = true

function send(message: object) {
  if (!inputOpen) return
  if (!framed) {
    process.stdout.write(JSON.stringify(message) + "\n")
    return
  }
  const body = Buffer.from(JSON.stringify({ jsonrpc: "2.0", ...message }))
  if (body.length > maxFrameBytes) throw new Error("plugin frame exceeds limit")
  const header = Buffer.allocUnsafe(4)
  header.writeUInt32BE(body.length)
  process.stdout.write(header)
  process.stdout.write(body)
}

function callback(method: string, params: unknown) {
  return new Promise<any>((resolve, reject) => {
    if (!inputOpen) throw new Error("plugin input closed")
    const id = ++nextID
    pending.set(id, { resolve, reject })
    try {
      send({ id, method, params })
    } catch (error) {
      pending.delete(id)
      reject(error)
    }
  })
}

async function activate(params: { directory: string; name?: string; options: unknown }) {
  const { server } = Host.resolve(params)
  if (!server) throw new Error("server entrypoint missing")
  const { default: plugin } = await Host.load(server) as {
    default: { id: string; setup: (context: unknown) => Promise<(() => unknown) | undefined> }
  }
  if (typeof plugin?.id !== "string" || typeof plugin.setup !== "function")
    throw new Error("expected a Promise Plugin.define default export")

  const methods: Record<string, unknown> = {}
  const worktrees: string[] = []
  const register = (name: string, execute: (...args: any[]) => unknown, info: unknown = true) => {
    if (handlers.has(name)) throw new Error(`duplicate registration ${name}`)
    methods[name] = info
    handlers.set(name, execute)
  }
  const operation = (name: string) => (...args: unknown[]) => callback(name, { pluginID: plugin.id, args })
  type SessionHook = { execute: (event: object) => unknown; providerID?: string }
  const sessionHooks = new Map<string, SessionHook[]>()
  const integrationTransforms = new Set<{ apply: IntegrationTransform }>()
  let oauthMethods = new Map<string, OAuthRegistration>()
  const oauthAttempts = new Map<string, WorkerOAuthAttempt>()

  const skillTransforms = new Set<{ apply: (editor: SkillEditor) => void }>()
  const vcsTransforms = new Set<{ apply: (editor: VcsEditor) => void }>()
  const referenceTransforms = new Set<{ apply: (editor: ReferenceEditor) => void }>()
  const skillChanged = async () => {
    if (pluginID) await callback("skill.changed", null)
  }
  const referenceChanged = async () => {
    if (pluginID) await callback("reference.changed", null)
  }
  handlers.set("integration.apply", (input: IntegrationEntry[]) => {
    const entries = new Map(input.map((entry) => [entry.id, entry]))
    const registered = new Map<string, OAuthRegistration>()
    const ensure = (id: string): IntegrationEntry => {
      let entry = entries.get(id)
      if (!entry) {
        entry = { id, name: id, methods: [] }
        entries.set(id, entry)
      }
      return entry
    }
    const editor: IntegrationEditor = {
      list: () => [...entries.values()],
      get: (id) => entries.get(id),
      update: (id, apply) => {
        const entry = ensure(id)
        apply(entry)
        entry.id = id
      },
      remove: (id) => {
        const entry = entries.get(id)
        for (const method of entry?.methods ?? []) {
          if (method.type === "oauth") registered.delete(oauthMethodKey(id, method.id))
        }
        entries.delete(id)
      },
      method: {
        list: (id) => entries.get(id)?.methods ?? [],
        update: (registration) => {
          const { integrationID, method } = registration
          if ("authorize" in registration)
            registered.set(oauthMethodKey(integrationID, registration.method.id), registration)
          const methods = ensure(integrationID).methods
          const index = methods.findIndex((candidate) => sameIntegrationMethod(candidate, method))
          if (index === -1) methods.push(method)
          else methods[index] = method
        },
        remove: (id, method) => {
          const methods = entries.get(id)?.methods
          if (!methods) return
          const index = methods.findIndex((candidate) => sameIntegrationMethod(candidate, method))
          if (index !== -1) methods.splice(index, 1)
          if (method.type === "oauth") registered.delete(oauthMethodKey(id, method.id))
        },
      },
    }
    for (const { apply } of integrationTransforms) apply(editor)
    oauthMethods = registered
    return [...entries.values()]
  })
  handlers.set("integration.oauth.start", async ({ attemptID, integrationID, methodID, answer, explicitLabel }: {
    attemptID: string
    integrationID: string
    methodID: string
    answer: Parameters<OAuthRegistration["authorize"]>[0]
    explicitLabel: boolean
  }) => {
    const method = oauthMethods.get(oauthMethodKey(integrationID, methodID))
    if (!method) return null
    const attempt: WorkerOAuthAttempt = {
      cancelled: Promise.withResolvers(),
      label: explicitLabel ? undefined : method.label,
    }
    oauthAttempts.set(attemptID, attempt)
    try {
      const authorization = await method.authorize(answer)
      attempt.authorization = authorization
      if (authorization.mode === "auto")
        attempt.outcome = oauthOutcome(authorization.callback, attempt.label)
      if (oauthAttempts.get(attemptID) !== attempt) return null
      const { mode, url, instructions, expiresAt } = authorization
      return { mode, url, instructions, expiresAt, paste: mode === "auto" && authorization.submit ? true : undefined }
    } catch (error) {
      oauthAttempts.delete(attemptID)
      return { failure: oauthFailure(error) }
    }
  })
  handlers.set("integration.oauth.result", ({ attemptID, code }: { attemptID: string; code?: string }) => {
    const attempt = oauthAttempts.get(attemptID)
    const authorization = attempt?.authorization
    if (!attempt || !authorization) return null
    const outcome = authorization.mode === "auto"
      ? attempt.outcome
      : oauthOutcome(Promise.resolve().then(() => authorization.callback(code!)), attempt.label)
    return Promise.race([outcome, attempt.cancelled.promise])
  })
  handlers.set("integration.oauth.submit", async ({ attemptID, code }: { attemptID: string; code: string }) => {
    const attempt = oauthAttempts.get(attemptID)
    const authorization = attempt?.authorization
    if (!attempt || authorization?.mode !== "auto" || !authorization.submit) return null
    try {
      await Promise.race([authorization.submit(code), attempt.cancelled.promise])
      return null
    } catch (error) {
      return { failure: oauthFailure(error) }
    }
  })
  handlers.set("integration.oauth.close", ({ attemptID }: { attemptID: string }) => {
    oauthAttempts.get(attemptID)?.cancelled.resolve(null)
    oauthAttempts.delete(attemptID)
  })
  type OAuthCredentialInput = { integrationID: string; value: Credential.OAuth }
  handlers.set("integration.oauth.refresh", async ({ integrationID, value }: OAuthCredentialInput) => {
    const method = oauthMethods.get(oauthMethodKey(integrationID, value.methodID))
    if (!method) return null
    if (!method.refresh) return {}
    try {
      return { value: await method.refresh(value) ?? null }
    } catch {
      return { rejected: true }
    }
  })
  handlers.set("integration.oauth.revoke", async ({ integrationID, value }: OAuthCredentialInput) => {
    const method = oauthMethods.get(oauthMethodKey(integrationID, value.methodID))
    if (!method) return null
    await method.revoke?.(value)
    return {}
  })
  handlers.set("reference.apply", (input: NamedReference[] | null) => {
    const sources = new Map((input ?? []).map(({ name, source }) => [name, source]))
    const editor: ReferenceEditor = {
      add: (name, source) => { sources.set(name, source) },
      remove: (name) => { sources.delete(name) },
      list: () => [...sources],
      get: (name) => sources.get(name),
    }
    for (const { apply } of referenceTransforms) apply(editor)
    return [...sources].map(([name, source]) => ({ name, source }))
  })
  handlers.set("skill.apply", (input: SkillInfo[]) => {
    const skills = new Map(input.map((skill) => [skill.id, skill]))
    const editor: SkillEditor = {
      list: () => [...skills.values()],
      get: (id) => skills.get(id),
      add: (skill) => { skills.set(skill.id, { ...skill }) },
      update: (id, update) => {
        const skill = skills.get(id)
        if (!skill) return
        update(skill)
        skill.id = id
      },
      remove: (id) => { skills.delete(id) },
    }
    for (const { apply } of skillTransforms) apply(editor)
    return editor.list()
  })
  handlers.set("vcs.init", async ({ id, scope }: { id: string; scope: VcsScope }, signal: AbortSignal) => {
    const providers = new Map<string, VcsProvider>()
    let selected: string | undefined
    const editor: VcsEditor = {
      add: (provider) => { providers.set(provider.id, provider) },
      default: { get: () => selected, set: (id) => { selected = id } },
    }
    for (const { apply } of vcsTransforms) apply(editor)
    const provider = providers.get(id)
    await provider?.init?.(scope, { signal })
    return { registered: provider !== undefined, initialized: provider?.init !== undefined }
  })
  try {
    const dispose = await plugin.setup({
      options: params.options,
      integration: {
        async transform(apply: IntegrationTransform) {
          const registration = { apply }
          integrationTransforms.add(registration)
          if (pluginID) await callback("integration.changed", true)
          return {
            async dispose() {
              if (integrationTransforms.delete(registration) && pluginID)
                await callback("integration.changed", integrationTransforms.size > 0)
            },
          }
        },
        async reload() {
          if (pluginID) await callback("integration.changed", integrationTransforms.size > 0)
        },
      },
      reference: {
        list: () => callback("reference.list", null),
        async transform(apply: (editor: ReferenceEditor) => void) {
          const registration = { apply }
          referenceTransforms.add(registration)
          await referenceChanged()
          return { async dispose() { if (referenceTransforms.delete(registration)) await referenceChanged() } }
        },
        reload: referenceChanged,
      },
      vcs: {
        async transform(apply: (editor: VcsEditor) => void) {
          const registration = { apply }
          vcsTransforms.add(registration)
          return { async dispose() { vcsTransforms.delete(registration) } }
        },
        async reload() {},
      },
      worktree: {
        transform: async (transform: (editor: object) => void) => transform({
          add(strategy: { id: string; create: Function; list: Function; remove: Function }) {
            const previous = worktrees.indexOf(strategy.id)
            if (previous !== -1) worktrees.splice(previous, 1)
            worktrees.push(strategy.id)
            for (const method of ["create", "list", "remove"] as const) {
              const key = `worktree.${strategy.id}.${method}`
              handlers.delete(key)
              register(key, (input, signal) => strategy[method](input, { signal }))
            }
          },
        }),
      },
      tool: {
        transform: async (transform: (editor: object) => void) => transform({
          add(tool: { name: string; description: string; input: object; execute: Function }) {
            register(`tool.${tool.name}`, (input) => tool.execute(input, {
              signal: new AbortController().signal,
            }), { description: tool.description, input: tool.input })
          },
        }),
      },
      command: {
        transform: async (transform: (editor: object) => void) => transform({
          add({ execute, ...descriptor }: { name: string; description?: string; execute: (input: unknown) => unknown }) {
            register(`command.${descriptor.name}`, ({ invocation, owner }) =>
              commandOwner.run(owner, () => execute(invocation)), descriptor)
          },
        }),
      },
      skill: {
        list: () => callback("skill.list", null),
        async transform(apply: (editor: SkillEditor) => void) {
          const registration = { apply }
          skillTransforms.add(registration)
          await skillChanged()
          return {
            async dispose() {
              if (skillTransforms.delete(registration)) await skillChanged()
            },
          }
        },
        reload: skillChanged,
      },
      rpc: {
        async register(
          definition: { id: string; methods: Record<string, { input: unknown; output: unknown }> },
          implementation: Record<string, (input: unknown) => unknown>,
        ) {
          for (const [name, { input, output }] of Object.entries(definition.methods)) {
            const execute = implementation[name]
            if (typeof execute !== "function") throw new Error(`missing RPC implementation ${name}`)
            register(`rpc.${Buffer.byteLength(definition.id)}.${definition.id}.${name}`,
              (value) => execute.call(implementation, value), { input, output })
          }
        },
      },
      session: {
        prompt: (input: unknown) => callback("session.prompt", { pluginID: plugin.id, args: [input, commandOwner.getStore()] }),
        async hook(name: string, execute: SessionHook["execute"], options?: { providerID?: string }) {
          const method = `session.hook.${name}`
          if (!handlers.has(method)) {
            register(method, async (event) => {
              for (const hook of sessionHooks.get(name) ?? []) {
                if (hook.providerID === undefined || hook.providerID === event.model?.providerID) await hook.execute(event)
              }
              return event
            })
          }
          const entry = { execute, providerID: options?.providerID }
          sessionHooks.set(name, [...(sessionHooks.get(name) ?? []), entry])
          return {
            async dispose() {
              sessionHooks.set(name, sessionHooks.get(name)?.filter((hook) => hook !== entry) ?? [])
            },
          }
        },
      },
      storage: {
        set: operation("storage.set"),
        get: operation("storage.get"),
        remove: operation("storage.remove"),
        scan: operation("storage.scan"),
      },
    })
    cleanup = async () => {
      for (const attempt of oauthAttempts.values()) attempt.cancelled.resolve(null)
      oauthAttempts.clear()
      await dispose?.()
    }
    pluginID = plugin.id
    return { pluginID, server, methods, worktrees, vcsInit: true, referenceEditor: true,
             skillTransforms: skillTransforms.size > 0, integrationTransforms: integrationTransforms.size > 0,
             metrics: metrics() }
  } catch (error) {
    handlers.clear()
    throw error
  }
}

function metrics() {
  return { rssBytes: process.memoryUsage().rss, cpuMicros: process.cpuUsage() }
}

function deactivate() {
  return shutdown ??= (async () => {
    try {
      await activation?.catch(() => {})
      await cleanup?.()
    } finally {
      handlers.clear()
      pluginID = undefined
      cleanup = undefined
    }
  })().finally(() => { shutdown = undefined })
}

async function invoke(method: string, params: any, signal?: AbortSignal) {
  if (method === "activate") {
    if (activation || pluginID || shutdown) throw new Error("already activated")
    activation = activate(params)
    try {
      return await activation
    } finally {
      activation = undefined
    }
  }
  if (method === "metrics") return metrics()
  if (method === "shutdown" || method === "host.shutdown") return deactivate()
  const handler = handlers.get(method)
  if (!handler) throw new Error(`no handler for ${method}`)
  return handler(params, signal)
}

function receive(line: string) {
  const message = JSON.parse(line)
  if (message.method === undefined) {
    const request = pending.get(message.id)
    if (!request) throw new Error(`unknown callback ${message.id}`)
    pending.delete(message.id)
    if (message.error) request.reject(new Error(message.error.message ?? message.error))
    else request.resolve(message.result)
    return
  }
  if (message.method === "$/cancelRequest") {
    cancellableCalls.get(message.params?.id)?.abort()
    return
  }
  const controller = message.method.startsWith("worktree.") || message.method === "vcs.init" ? new AbortController() : undefined
  if (controller) cancellableCalls.set(message.id, controller)
  // Dispatch without awaiting inside the reader so a callback result can arrive
  // while its initiating request is still running.
  void invoke(message.method, message.params, controller?.signal).then(
    (result) => { if (message.id !== undefined) send({ id: message.id, result: result ?? null }) },
    (error) => {
      const text = error instanceof Error ? error.message : String(error)
      const data = message.method.startsWith("worktree.") && error?._tag === "Worktree.OperationError"
        ? { forceRequired: error.forceRequired ?? null }
        : undefined
      if (message.id !== undefined) send({ id: message.id, error: framed ? { code: -32000, message: text, data } : text })
      else console.error(text)
    },
  ).finally(() => { if (controller) cancellableCalls.delete(message.id) })
}

function closeInput() {
  if (!inputOpen) return
  inputOpen = false
  for (const controller of cancellableCalls.values()) controller.abort()
  for (const request of pending.values()) request.reject(new Error("plugin input closed"))
  pending.clear()
  void deactivate().then(
    () => { if (framed) process.exit() },
    (error) => { console.error(error); process.exitCode = 1; if (framed) process.exit() },
  )
}

if (framed) {
  const header = Buffer.allocUnsafe(4)
  let frame = header
  let offset = 0
  process.stdin.on("end", closeInput)
  process.stdin.on("close", closeInput)
  process.stdin.on("data", (data: Buffer) => {
    for (let start = 0; start < data.length;) {
      const count = data.copy(frame, offset, start)
      start += count
      offset += count
      if (offset < frame.length) continue
      if (frame === header) {
        const length = header.readUInt32BE()
        if (length === 0 || length > maxFrameBytes) throw new Error("invalid plugin frame length")
        frame = Buffer.allocUnsafe(length)
      } else {
        receive(frame.toString("utf8"))
        frame = header
      }
      offset = 0
    }
  })
} else {
  const lines = createInterface({ input: process.stdin })
  lines.on("line", receive)
  lines.on("close", closeInput)
}
