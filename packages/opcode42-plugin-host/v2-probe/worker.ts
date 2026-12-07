import { createInterface } from "node:readline"
import { Host } from "@opencode/plugin/host"
import { ensurePluginRuntime } from "@opencode/plugin/runtime"
ensurePluginRuntime()


const handlers = new Map<string, (...args: any[]) => unknown>()
const pending = new Map<number, { resolve: (value: any) => void; reject: (error: Error) => void }>()
let nextID = 0
let cleanup: (() => unknown) | undefined
let pluginID: string | undefined
const lines = createInterface({ input: process.stdin })
const send = (message: unknown) => process.stdout.write(JSON.stringify(message) + "\n")

function callback(method: string, params: unknown) {
  return new Promise<any>((resolve, reject) => {
    const id = ++nextID
    pending.set(id, { resolve, reject })
    send({ id, method, params })
  })
}

async function activate(params: { directory: string; name?: string; options: unknown }) {
  if (pluginID) throw new Error("already activated")
  const { server } = Host.resolve(params)
  if (!server) throw new Error("server entrypoint missing")
  const { default: plugin } = await Host.load(server) as {
    default: { id: string; setup: (context: unknown) => Promise<(() => unknown) | undefined> }
  }
  if (typeof plugin?.id !== "string" || typeof plugin.setup !== "function")
    throw new Error("expected a Promise Plugin.define default export")

  const methods: Record<string, unknown> = {}
  const register = (name: string, execute: (...args: any[]) => unknown, info: unknown = true) => {
    if (handlers.has(name)) throw new Error(`duplicate registration ${name}`)
    methods[name] = info
    handlers.set(name, execute)
  }
  const operation = (name: string) => (...args: unknown[]) => callback(name, { pluginID: plugin.id, args })
  try {
    cleanup = await plugin.setup({
      options: params.options,
      worktree: {
        transform: async (transform: (editor: object) => void) => transform({
          add(strategy: { id: string; create: Function; list: Function; remove: Function }) {
            for (const method of ["create", "list", "remove"] as const) {
              register(`worktree.${strategy.id}.${method}`, (input) =>
                strategy[method](input, { signal: new AbortController().signal }))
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
      session: {
        async hook(name: string, hook: (event: object) => unknown) {
          register(`session.hook.${name}`, async (event) => {
            await hook(event)
            return event
          })
        },
      },
      storage: {
        set: operation("storage.set"),
        get: operation("storage.get"),
        remove: operation("storage.remove"),
        scan: operation("storage.scan"),
      },
    })
    pluginID = plugin.id
    return { pluginID, server, methods, metrics: metrics() }
  } catch (error) {
    handlers.clear()
    throw error
  }
}

function metrics() {
  return { rssBytes: process.memoryUsage().rss, cpuMicros: process.cpuUsage() }
}

async function invoke(method: string, params: any) {
  if (method === "activate") return activate(params)
  if (method === "metrics") return metrics()
  if (method === "shutdown") {
    try {
      await cleanup?.()
    } finally {
      handlers.clear()
      pluginID = undefined
      cleanup = undefined
    }
    return null
  }
  const handler = handlers.get(method)
  if (!handler) throw new Error(`no handler for ${method}`)
  return handler(params)
}

lines.on("line", (line) => {
  const message = JSON.parse(line)
  if (message.method === undefined) {
    const request = pending.get(message.id)
    if (!request) throw new Error(`unknown callback ${message.id}`)
    pending.delete(message.id)
    if (message.error) request.reject(new Error(message.error))
    else request.resolve(message.result)
    return
  }
  // Dispatch without awaiting inside the reader so a callback result can arrive
  // while its initiating request is still running.
  void invoke(message.method, message.params).then(
    (result) => send({ id: message.id, result: result ?? null }),
    (error) => send({ id: message.id, error: error instanceof Error ? error.message : String(error) }),
  )
})
