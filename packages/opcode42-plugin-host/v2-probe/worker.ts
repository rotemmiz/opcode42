import { AsyncLocalStorage } from "node:async_hooks"
import { Console } from "node:console"
import { fileURLToPath } from "node:url"
import { readFileSync, readdirSync, statSync } from "node:fs"
import type { Credential, Plugin } from "@opencode/plugin"
import type { Npm } from "@opencode/util/npm"
import type { Rpc } from "@opencode/schema/rpc"
import type { Effect } from "effect"

const framed = process.argv.includes("--framed")
const packageMode = process.argv[2] === "--package"
const codeMode = process.argv.includes("--codemode")
const socketPath = process.argv[2] === "--socket" ? process.argv[3] : undefined
const browserWorker = socketPath !== undefined && process.argv.includes("--browser-worker")
if (framed || packageMode || socketPath) globalThis.console = new Console({ stdout: process.stderr, stderr: process.stderr })

const maxFrameBytes = 64 << 20

type PluginConnection = {
  handlers: Map<string, (...args: any[]) => unknown>
  callback: (method: string, params: unknown, signal?: AbortSignal) => Promise<any>
  commandOwner: AsyncLocalStorage<unknown>
  active: boolean
  permissionHookRevision: number
}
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
function createSkillEditor(peer: PluginConnection) {
  const transforms = new Set<{ apply: (editor: SkillEditor) => void }>()
  const reload = async () => {
    if (peer.active) await peer.callback("skill.changed", null)
  }
  peer.handlers.set("skill.apply", (input: SkillInfo[]) => {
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
    for (const { apply } of transforms) apply(editor)
    return editor.list()
  })
  return {
    hasTransforms: () => transforms.size > 0,
    api: {
      list: () => peer.callback("skill.list", null),
      async transform(apply: (editor: SkillEditor) => void) {
        const registration = { apply }
        transforms.add(registration)
        await reload()
        return {
          async dispose() {
            if (transforms.delete(registration)) await reload()
          },
        }
      },
      reload,
    },
  }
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
type ArtifactTransform = Parameters<Plugin.Context["experimental"]["artifact"]["transform"]>[0]
type ArtifactProvider = Parameters<Parameters<ArtifactTransform>[0]["add"]>[0]
type WebSearchTransform = Parameters<Plugin.Context["websearch"]["transform"]>[0]
type WebSearchProvider = Parameters<Parameters<WebSearchTransform>[0]["add"]>[0]
type ArtifactDescriptor = Pick<ArtifactProvider, "id" | "name" | "capabilities">
type ArtifactInput = Omit<Parameters<ArtifactProvider["create"]>[0], "files"> & { files: Record<string, string> }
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

async function withNpm<A, E>(use: (service: Npm.Interface) => Effect.Effect<A, E>): Promise<A> {
  const [{ Npm }, { LayerNode }, { Effect }] = await Promise.all([
    import("@opencode/util/npm"),
    import("@opencode/util/effect/layer-node"),
    import("effect"),
  ])
  return Effect.runPromise(Npm.Service.use(use).pipe(Effect.provide(LayerNode.compile(Npm.node))))
}

async function packageOperation(operation: string, target: string, version?: string): Promise<unknown> {
  switch (operation) {
    case "check": return withNpm((npm) => npm.check(target))
    case "update": return withNpm((npm) => npm.update(target))
    case "reject": return withNpm((npm) => npm.reject(target, version!))
    default: throw new Error(`Unknown package operation: ${operation}`)
  }
}

type PluginDefinition = {
  id: string
  setup?: (context: unknown) => Promise<(() => unknown) | undefined>
  effect?: EffectPlugin["effect"]
}

type LocalSource = { path: string; digest: string; directory: boolean }
type PreparedPlugin = {
  report: { pluginID: string; server?: string; guiPath?: string; tui: boolean; rpc: boolean;
    version?: string; unresolved?: boolean }
  setup?: (options: unknown, peer: PluginConnection) => ReturnType<typeof setupPlugin>
}
type LocalModule = { prepared: PreparedPlugin; sources: Map<string, LocalSource> }

// Module references live only as long as their peers in this workspace.
const localModules = socketPath && !browserWorker ? new Map<number, LocalModule>() : undefined
let nextModuleID = 0

function localSource(path: string): LocalSource {
  try {
    const stat = statSync(path)
    const hash = new Bun.CryptoHasher("sha256")
    if (stat.isDirectory()) {
      for (const name of readdirSync(path, { encoding: "buffer" }).sort(Buffer.compare)) {
        hash.update(name).update("\0")
      }
      return { path, digest: "d:" + hash.digest("hex"), directory: true }
    }
    if (stat.isFile()) {
      return { path, digest: "f:" + hash.update(readFileSync(path)).digest("hex"), directory: false }
    }
  } catch {}
  return { path, digest: "", directory: false }
}

async function preparePlugin(
  params: { directory: string; name?: string; package?: string },
  sources?: Map<string, LocalSource>,
  previous?: LocalModule,
): Promise<PreparedPlugin> {
  // Register the pinned runtime before the host resolves its SDK imports.
  const { ensurePluginRuntime } = await import("@opencode/plugin/runtime")
  ensurePluginRuntime()
  const { Host } = await import("@opencode/plugin/host")
  const requested = browserWorker ? undefined : params.package
  const installed = requested ? await withNpm((npm) => npm.add(requested)) : undefined
  const target = installed ?? params
  const watch = async (path: string) => {
    if (sources && !sources.has(path)) sources.set(path, localSource(path))
  }
  // A dedicated peer always loads the packaged plugin, never a config-supplied path.
  const { server, gui, tui, rpc } = browserWorker
    ? { server: import.meta.resolve("@opencode/plugin-browser"), gui: undefined, tui: undefined, rpc: true }
    : Host.resolve(target)
  const entries = { server, guiPath: gui && fileURLToPath(gui), tui: !!tui, rpc: !!(server && rpc),
                    version: installed?.version }
  if (!server) {
    if (gui) return { report: { pluginID: Host.packageID(target), ...entries } }
    if (sources) return { report: { pluginID: "", unresolved: true, ...entries } }
    throw new Error("server entrypoint missing")
  }
  if (sources && previous && previous.prepared.report.server === server &&
      [...previous.sources.values()].every((source) => localSource(source.path).digest === source.digest)) {
    for (const [path, source] of previous.sources) sources.set(path, source)
    return { report: { pluginID: previous.prepared.report.pluginID, ...entries }, setup: previous.prepared.setup }
  }
  let loaded: unknown
  if (sources || socketPath && !browserWorker && !requested) {
    const loader = (await import("@opencode/plugin/source")).createPluginSources(watch)
    try {
      loaded = (await loader.read(server)).module
    } finally {
      loader.dispose()
    }
  } else {
    loaded = await Host.load(server)
  }
  const { default: plugin } = loaded as { default: PluginDefinition }
  if (typeof plugin?.id !== "string" || (typeof plugin.setup !== "function" && typeof plugin.effect !== "function")) {
    throw new Error("expected a Plugin.define default export")
  }
  return { report: { pluginID: plugin.id, ...entries },
    setup: (options, peer) => setupPlugin(plugin, { options }, peer) }
}

async function setupPlugin(plugin: PluginDefinition, params: { options: unknown }, peer: PluginConnection) {
  const { handlers, callback, commandOwner } = peer
  const methods: Record<string, unknown> = {}
  const worktrees: string[] = []
  const register = (name: string, execute: (...args: any[]) => unknown, info: unknown = true) => {
    if (handlers.has(name)) throw new Error(`duplicate registration ${name}`)
    methods[name] = info
    handlers.set(name, execute)
  }
  const skills = createSkillEditor(peer)
  if (typeof plugin.setup !== "function" && typeof plugin.effect === "function") {
    try {
      const { cleanup, agents } = await activateEffectPlugin({ id: plugin.id, effect: plugin.effect }, params, peer, register, skills)
      return { cleanup, report: { methods, worktrees,
        skillTransforms: skills.hasTransforms(), agentTransforms: agents.size > 0, metrics: metrics() } }
    } catch (error) {
      handlers.clear()
      throw error
    }
  }
  if (typeof plugin.setup !== "function") throw new Error("expected a Plugin.define default export")
  const operation = (name: string) => (...args: unknown[]) => callback(name, { pluginID: plugin.id, args })
  type SessionHook = { execute: (event: object) => unknown; providerID?: string }
  const sessionHooks = new Map<string, SessionHook[]>()
  const integrationTransforms = new Set<{ apply: IntegrationTransform }>()
  const artifactTransforms = new Set<{ apply: ArtifactTransform }>()
  const webSearchTransforms = new Set<{ apply: WebSearchTransform }>()
  let webSearchProviders = new Map<string, WebSearchProvider>()
  let artifactProviders = new Map<string, ArtifactProvider>()
  let oauthMethods = new Map<string, OAuthRegistration>()
  const oauthAttempts = new Map<string, WorkerOAuthAttempt>()

  const vcsTransforms = new Set<{ apply: (editor: VcsEditor) => void }>()
  const referenceTransforms = new Set<{ apply: (editor: ReferenceEditor) => void }>()
  const referenceChanged = async () => {
    if (peer.active) await callback("reference.changed", null)
  }
  const artifactChanged = async () => {
    if (peer.active) await callback("artifact.changed", artifactTransforms.size > 0)
  }
  const webSearchChanged = async () => {
    if (peer.active) await callback("websearch.changed", webSearchTransforms.size > 0)
  }
  handlers.set("websearch.apply", (input: string | false | null) => {
    const providers = new Map<string, WebSearchProvider>()
    let selection = input ?? undefined
    for (const { apply } of webSearchTransforms) apply({
      add: (provider) => { providers.set(provider.id, provider) },
      default: { get: () => selection, set: (value) => { selection = value } },
    })
    webSearchProviders = providers
    return { selection, providers: [...providers.values()].map(({ id, name }) => ({ id, name })) }
  })
  handlers.set("websearch.execute", ({ providerID, query }: { providerID: string; query: string }, signal: AbortSignal) => {
    const provider = webSearchProviders.get(providerID)
    if (!provider) throw new Error(`Web search provider not found: ${providerID}`)
    return provider.execute({ query }, { signal })
  })
  handlers.set("artifact.apply", (input: { providers: ArtifactDescriptor[]; selection?: string }) => {
    const descriptors = new Map(input.providers.map((provider) => [provider.id, provider]))
    const implementations = new Map<string, ArtifactProvider>()
    let selection = input.selection
    for (const { apply } of artifactTransforms) apply({
      add(provider) {
        implementations.set(provider.id, provider)
        descriptors.set(provider.id, { id: provider.id, name: provider.name, capabilities: provider.capabilities })
      },
      remove(id) {
        if (id === "local") return
        implementations.delete(id)
        descriptors.delete(id)
        if (selection === id) selection = undefined
      },
      default: { get: () => selection, set: (id) => { selection = id } },
    })
    artifactProviders = implementations
    return { providers: [...descriptors.values()], owned: [...implementations.keys()], selection }
  })
  handlers.set("artifact.call", async ({ providerID, operation, id, input }: {
    providerID: string
    operation: "create" | "update" | "read" | "delete"
    id: Parameters<ArtifactProvider["read"]>[0]
    input: ArtifactInput
  }, signal: AbortSignal) => {
    const provider = artifactProviders.get(providerID)
    if (!provider) throw new Error(`Artifact provider not found: ${providerID}`)
    if (operation === "delete") return provider.delete(id, { signal })
    if (operation === "read") {
      const files = await provider.read(id, { signal })
      const decoder = new TextDecoder()
      return Object.fromEntries(Object.entries(files).map(([path, bytes]) => [path, decoder.decode(bytes)]))
    }
    const encoder = new TextEncoder()
    const files = Object.fromEntries(Object.entries(input.files).map(([path, text]) => [path, encoder.encode(text)]))
    if (operation === "create") return provider.create({ ...input, files }, { signal })
    return provider.update(id, { title: input.title, entry: input.entry, sessionID: input.sessionID, files }, { signal })
  })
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
          if (peer.active) await callback("integration.changed", true)
          return {
            async dispose() {
              if (integrationTransforms.delete(registration) && peer.active)
                await callback("integration.changed", integrationTransforms.size > 0)
            },
          }
        },
        async reload() {
          if (peer.active) await callback("integration.changed", integrationTransforms.size > 0)
        },
      },
      websearch: {
        async transform(apply: WebSearchTransform) {
          const registration = { apply }
          webSearchTransforms.add(registration)
          await webSearchChanged()
          return { async dispose() { if (webSearchTransforms.delete(registration)) await webSearchChanged() } }
        },
        reload: webSearchChanged,
      },
      experimental: {
        artifact: {
          async transform(apply: ArtifactTransform) {
            const registration = { apply }
            artifactTransforms.add(registration)
            await artifactChanged()
            return { async dispose() { if (artifactTransforms.delete(registration)) await artifactChanged() } }
          },
          reload: artifactChanged,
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
      skill: skills.api,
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
    const cleanup = async () => {
      for (const attempt of oauthAttempts.values()) attempt.cancelled.resolve(null)
      oauthAttempts.clear()
      await dispose?.()
    }
    return {
      cleanup,
      report: { methods, worktrees, vcsInit: true, referenceEditor: true,
                skillTransforms: skills.hasTransforms(), integrationTransforms: integrationTransforms.size > 0,
                artifactTransforms: artifactTransforms.size > 0, webSearchTransforms: webSearchTransforms.size > 0,
                metrics: metrics() },
    }
  } catch (error) {
    handlers.clear()
    throw error
  }
}

type EffectPlugin = { id: string; effect: (context: unknown) => Effect.Effect<void, unknown, any> }

async function activateEffectPlugin(
  plugin: EffectPlugin,
  params: { options: unknown },
  peer: PluginConnection,
  register: (name: string, execute: (...args: any[]) => unknown, info: unknown) => void,
  skills: ReturnType<typeof createSkillEditor>,
) {
  const { Effect, Exit, Result, Schema, Scope, Stream } = await import("effect")
  const { effectToolEditor } = await import("./effect-tool.ts")
  const { Location } = await import("@opencode/schema/location")
  const { Session } = await import("@opencode/schema/session")
  const { Skill } = await import("@opencode/schema/skill")
  const { Agent } = await import("@opencode/schema/agent")
  const { Tool } = await import("@opencode/schema/tool")
  const decodeSkill = Schema.decodeUnknownSync(Skill.Info)
  const decodeAgent = Schema.decodeUnknownSync(Agent.Info)
  const encodeAgent = Schema.encodeUnknownSync(Agent.Info)
  type AgentInfo = ReturnType<typeof decodeAgent>
  type AgentEditor = {
    list: () => AgentInfo[]
    get: (id: string) => AgentInfo | undefined
    default: (id: string | undefined) => void
    update: (id: string, change: (agent: AgentInfo) => void) => void
    remove: (id: string) => void
  }
  const agents = new Set<{ apply: (editor: AgentEditor) => void }>()
  const reloadAgents = () => Effect.tryPromise(async () => {
    if (peer.active) await peer.callback("agent.changed", agents.size > 0)
  })
  peer.handlers.set("agent.apply", (input: { rows: unknown[]; default?: string }) => {
    const rows = new Map(input.rows.map((value) => {
      const agent = decodeAgent(value)
      return [String(agent.id), agent]
    }))
    let selected = input.default
    const editor: AgentEditor = {
      list: () => [...rows.values()],
      get: (id) => rows.get(id),
      default: (id) => { selected = id },
      update: (id, change) => {
        const agent = rows.get(id)
        if (agent) change(agent)
      },
      remove: (id) => { rows.delete(id) },
    }
    for (const { apply } of agents) apply(editor)
    return { rows: [...rows].map(([id, agent]) => encodeAgent({ ...agent, id })), default: selected }
  })
  const scope = Scope.makeUnsafe()
  const lifetime = new AbortController()
  const calls = new Set<Promise<unknown>>()
  const runScoped = <T>(run: (signal: AbortSignal) => Promise<T>, signal?: AbortSignal): Promise<T> => {
    const active = run(signal ? AbortSignal.any([signal, lifetime.signal]) : lifetime.signal)
    calls.add(active)
    return active.finally(() => calls.delete(active))
  }
  const close = async () => {
    lifetime.abort()
    await Promise.allSettled(calls)
    await Effect.runPromise(Scope.close(scope, Exit.void))
  }
  class DeclaredError extends Error {
    constructor(public type: string, message: string, public data: unknown) {
      super(message)
    }
  }
  const failure = (type: string, message: string, data?: unknown) => ({ error: { type, message, data } })
  const callContext = { error: (type: string, message: string, data?: unknown) => new DeclaredError(type, message, data) }
  const rpc = {
    register(definition: Rpc.Definition, implementation: Record<string, (input: unknown, context: unknown) => Effect.Effect<unknown, unknown, any>>) {
      return Effect.gen(function* () {
        const run = Effect.runPromiseWith(yield* Effect.context())
        const methods: string[] = []
        const dispose = Effect.sync(() => {
          for (const name of methods.splice(0)) peer.handlers.delete(name)
        })
        yield* Effect.addFinalizer(() => dispose)
        for (const [name, method] of Object.entries(definition.methods)) {
          const execute = implementation[name]
          if (typeof execute !== "function" || !Schema.isSchema(method.input) || !Schema.isSchema(method.output))
            throw new Error(`expected Effect RPC schemas for ${name}`)
          const key = `rpc.${Buffer.byteLength(definition.id)}.${definition.id}.${name}`
          const decode = Schema.decodeUnknownEffect(method.input)
          const encode = Schema.encodeUnknownEffect(method.output)
          const invoke = Effect.fn("Plugin.effectRPC")(function* (input: unknown) {
            const decoded = yield* Effect.result(decode(input))
            if (Result.isFailure(decoded)) return failure("rpc.invalid_input", decoded.failure.message)
            const handled = yield* Effect.result(execute(decoded.success, callContext))
            if (Result.isFailure(handled)) {
              const error = handled.failure
              if (!(error instanceof DeclaredError) || !Object.hasOwn(method.errors ?? {}, error.type)) throw error
              const schema = method.errors?.[error.type]
              if (!Schema.isSchema(schema)) throw new Error("expected Effect RPC error schema")
              return failure(error.type, error.message, yield* Schema.encodeUnknownEffect(schema)(error.data))
            }
            const encoded = yield* Effect.result(encode(handled.success))
            if (Result.isFailure(encoded)) return failure("rpc.invalid_output", encoded.failure.message)
            return { output: encoded.success }
          })
          register(key, ({ input }: { input: unknown }, signal?: AbortSignal) =>
            runScoped((active) => run(invoke(input), { signal: active }).catch((error) => {
              if (lifetime.signal.aborted) return failure("rpc.unavailable", `RPC is unavailable: ${definition.id}`)
              throw error
            }), signal), { effect: true })
          methods.push(key)
        }
        return {
          dispose,
          events: {
            emit: (name: string, value: unknown) => Effect.gen(function* () {
              const schema = Object.hasOwn(definition.events, name) && definition.events[name]?.schema
              if (!Schema.isSchema(schema)) throw new Error(`expected Effect RPC event schema for ${name}`)
              const data = yield* Schema.encodeUnknownEffect(schema)(value)
              yield* Effect.tryPromise(() => peer.callback("rpc.emit", { rpcID: definition.id, name, data }))
            }),
          },
        }
      })
    },
  }
  try {
    const call = (method: string, value: unknown) => Effect.tryPromise(() => peer.callback(method, value))
    const storage = (operation: string) => (...args: unknown[]) =>
      call(`storage.${operation}`, { pluginID: plugin.id, args })
    type ScopedHook = (event: unknown, signal: AbortSignal) => Promise<void>
    const setupHooks = (method: string, changed: (active: boolean) => Effect.Effect<void> = () => Effect.void) => {
      const hooks = new Set<ScopedHook>()
      return (execute: (event: unknown) => Effect.Effect<void, never, any>) => Effect.gen(function* () {
        const run = Effect.runPromiseWith(yield* Effect.context())
        if (!peer.handlers.has(method)) {
          register(method, (event: unknown, signal?: AbortSignal) => runScoped(async (active) => {
            for (const hook of [...hooks]) await hook(event, active)
            return event
          }, signal), true)
        }
        const hook = (event: unknown, active: AbortSignal) => run(execute(event), { signal: active })
        const dispose = Effect.suspend(() => hooks.delete(hook) ? changed(hooks.size > 0) : Effect.void)
        yield* Effect.acquireRelease(Effect.sync(() => hooks.add(hook)), () => Effect.ignore(dispose))
        yield* changed(true)
        return { dispose }
      })
    }
    const promptHook = setupHooks("session.hook.prompt")
    const hookPrompt = (name: string, execute: (event: unknown) => Effect.Effect<void, never, any>,
                        options?: { providerID?: string }) => {
      if (name !== "prompt") throw new Error(`unsupported Effect session hook: ${name}`)
      // Prompt events have no model, so a provider-scoped callback never matches them.
      return options?.providerID === undefined ? promptHook(execute) : Effect.succeed({ dispose: Effect.void })
    }
      const permissionHook = setupHooks("permission.hook.evaluate", (active) => Effect.asVoid(Effect.orDie(
      call("permission.evaluate.changed", ++peer.permissionHookRevision * 2 + Number(active)),
    )))
    const context = {
      location: Schema.decodeUnknownSync(Location.Info)(await peer.callback("location.info", null)),
      options: params.options,
      rpc,
      agent: {
        reload: reloadAgents,
        transform: (apply: (editor: AgentEditor) => void) => Effect.gen(function* () {
          const registration = { apply }
          const dispose = Effect.suspend(() => agents.delete(registration) ? reloadAgents() : Effect.void)
          yield* Effect.acquireRelease(
            Effect.sync(() => agents.add(registration)),
            () => Effect.ignore(dispose),
          )
          yield* reloadAgents()
          return { dispose }
        }),
      },
      event: {
        subscribe: (input?: { types: readonly string[] }) => Stream.unwrap(
          Effect.acquireRelease(
            call("event.subscribe", input ?? {}),
            (id) => Effect.ignore(call("event.unsubscribe", id)),
          ).pipe(Effect.map((id) =>
            Stream.fromEffectRepeat(call("event.next", id)).pipe(Stream.takeWhile((value) => value !== null)),
          )),
        ),
      },
      session: {
        get: (input: unknown) => call("session.get", input).pipe(Effect.flatMap(Schema.decodeUnknownEffect(Session.Info))),
        update: (input: unknown) => Effect.asVoid(call("session.update", input)),
        hook: hookPrompt,
      },
      permission: {
        hook: (name: string, execute: (event: unknown) => Effect.Effect<void, never, any>) => {
          if (name !== "evaluate") throw new Error(`unsupported Effect permission hook: ${name}`)
          return permissionHook(execute)
        },
        assert: (input: unknown) => Effect.gen(function* () {
          const denial: { message: string; declined?: boolean } | null = yield* Effect.tryPromise({
            try: (signal) => peer.callback("permission.assert", input, signal),
            catch: (error) => new Tool.Error({ message: error instanceof Error ? error.message : String(error) }),
          })
          if (!denial) return
          if (denial.declined) return yield* Effect.die(new Error(denial.message))
          return yield* new Tool.Error({ message: denial.message })
        }),
      },
      skill: {
        list: () => Effect.tryPromise(skills.api.list),
        reload: () => Effect.tryPromise(skills.api.reload),
        transform: (apply: (editor: SkillEditor) => void) => Effect.acquireRelease(
          Effect.tryPromise(() => skills.api.transform((editor) =>
            apply({ ...editor, add: (value) => editor.add(decodeSkill(value)) }),
          )),
          (registration) => Effect.ignore(Effect.tryPromise(registration.dispose)),
        ).pipe(Effect.map((registration) => ({ dispose: Effect.tryPromise(registration.dispose) }))),
      },
      tool: effectToolEditor(register, runScoped),
      storage: {
        set: storage("set"),
        remove: storage("remove"),
        scan: storage("scan"),
      },
    }
    let effect = plugin.effect(context)
    if (browserWorker) {
      const { BrowserTunnelHost } = await import("@opencode/plugin-browser/experimental/tunnel-host")
      const { createBrowserTunnelHost } = await import("./browser-tunnel.ts")
      const info = (): Promise<{ enabled: boolean; reservedPorts: number[] }> => peer.callback("browser.info", null)
      const { reservedPorts } = await info()
      if (!Array.isArray(reservedPorts) || reservedPorts.length === 0 ||
          reservedPorts.some((port) => !Number.isInteger(port) || port < 1 || port > 65_535))
        throw new Error("Browser host did not reserve the daemon listener")
      const reserved = new Set(reservedPorts)
      const browser = createBrowserTunnelHost({
        callback: peer.callback,
        register: (method, invoke) => peer.handlers.set(method, invoke),
        runScoped,
        enabled: Effect.tryPromise(info).pipe(
          Effect.map((value) => value.enabled === true),
          Effect.orElseSucceed(() => false),
        ),
        reservedLocalPorts: () => reserved,
      })
      effect = Effect.provideService(effect, BrowserTunnelHost.Reference, browser)
    }
    await Effect.runPromise(Scope.provide(scope)(effect))
    return { cleanup: close, agents }
  } catch (error) {
    await close()
    throw error
  }
}

function metrics() {
  return { rssBytes: process.memoryUsage().rss, cpuMicros: process.cpuUsage() }
}

function pluginPeer(write: (message: object) => void, binary: boolean) {
  const handlers = new Map<string, (...args: any[]) => unknown>()
  const pending = new Map<number, { resolve: (value: any) => void; reject: (error: Error) => void }>()
  const cancellableCalls = new Map<number, AbortController>()
  let checkoutCalls: Map<AbortController, Promise<unknown>> | undefined
  const peer: PluginConnection = {
    handlers, commandOwner: new AsyncLocalStorage(), callback, active: false, permissionHookRevision: 0,
  }
  let prepared: PreparedPlugin | undefined
  let options: unknown
  let sources: Map<string, LocalSource> | undefined
  let moduleID = 0
  let nextID = 0
  let cleanup: (() => unknown) | undefined
  let activation: Promise<unknown> | undefined
  let shutdown: Promise<void> | undefined
  let inputOpen = true

  function send(message: object) {
    if (inputOpen) write(message)
  }

  function callback(method: string, params: unknown, signal?: AbortSignal) {
    if (signal?.aborted) return Promise.reject(signal.reason)
    const id = ++nextID
    const cancel = () => {
      try {
        send({ method: "$/cancelRequest", params: { id } })
      } catch {
        void closeInput().catch(() => {})
      }
    }
    const result = new Promise<any>((resolve, reject) => {
      if (!inputOpen) throw new Error("plugin input closed")
      pending.set(id, { resolve, reject })
      try {
        send({ id, method, params })
        signal?.addEventListener("abort", cancel, { once: true })
      } catch (error) {
        pending.delete(id)
        reject(error)
      }
    })
    return signal ? result.finally(() => signal.removeEventListener("abort", cancel)) : result
  }

  function deactivate() {
    return shutdown ??= (async () => {
      try {
        await activation?.catch(() => {})
        if (checkoutCalls?.size) {
          // Checkout operations must finish before another setup can use this workspace.
          for (const controller of checkoutCalls.keys()) controller.abort()
          await Promise.allSettled(checkoutCalls.values())
        }
        await cleanup?.()
      } catch (error) {
        console.error("V2 plugin cleanup failed", error)
      } finally {
        handlers.clear()
        peer.active = false
        cleanup = undefined
      }
    })().finally(() => { shutdown = undefined })
  }

  async function invoke(method: string, params: any, signal?: AbortSignal) {
    if (codeMode) {
      const { invokeCodeMode } = await import("./codemode.ts")
      return invokeCodeMode(method, params, callback, signal)
    }
    if (method === "prepare" || method === "activate") {
      if (activation || peer.active || shutdown) throw new Error("already activated")
      const started = (async () => {
        if (params != null) {
          const previous = localModules?.get(params.previousModule)
          localModules?.delete(moduleID)
          moduleID = 0
          prepared = undefined
          options = params.options
          sources = params.watchSources ? new Map() : undefined
          prepared = await preparePlugin(params, sources, previous)
          if (inputOpen && localModules && sources?.size && prepared.setup) {
            moduleID = ++nextModuleID
            localModules.set(moduleID, { prepared, sources })
          }
        }
        if (!prepared) throw new Error("no prepared plugin")
        const result = method === "activate" ? await prepared.setup?.(options, peer) : undefined
        return { cleanup: result?.cleanup, report: {
          ...prepared.report, ...result?.report, sources: sources && [...sources.values()], moduleID: moduleID || undefined,
        } }
      })()
      activation = started
      try {
        const result = await started
        cleanup = result.cleanup
        peer.active = cleanup !== undefined
        return result.report
      } finally {
        activation = undefined
      }
    }
    if (method === "metrics") return metrics()
    if (method === "shutdown" || method === "host.shutdown") return deactivate()
    if (method === "rpc.effect") {
      const handler = handlers.get(params.method)
      if (!handler) return { error: { type: "rpc.unavailable", message: "RPC registration is unavailable" } }
      return handler(params.payload, signal)
    }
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
    const mutatesCheckout = message.method.startsWith("worktree.") || message.method === "vcs.init"
    const controller = (mutatesCheckout || message.method === "artifact.call" || message.method === "websearch.execute" || message.method === "rpc.effect" ||
      message.method === "session.hook.prompt" || message.method === "permission.hook.evaluate" ||
      message.method === "tool.effect.execute" || message.method === "browser.socket.accept")
      ? new AbortController() : undefined
    if (controller) cancellableCalls.set(message.id, controller)
    // Dispatch without awaiting inside the reader so a callback result can arrive
    // while its initiating request is still running.
    const operation = mutatesCheckout && shutdown
      ? Promise.reject(new Error("plugin is shutting down"))
      : invoke(message.method, message.params, controller?.signal)
    if (mutatesCheckout && controller && !shutdown) {
      checkoutCalls ??= new Map()
      checkoutCalls.set(controller, operation)
    }
    void operation.then(
      (result) => { if (message.id !== undefined) send({ id: message.id, result: result ?? null }) },
      (error) => {
        const text = error instanceof Error ? error.message : String(error)
        let data
        if (message.method.startsWith("worktree.") && error?._tag === "Worktree.OperationError") {
          data = { forceRequired: error.forceRequired ?? null }
        } else if (sources && (message.method === "prepare" || message.method === "activate")) {
          data = { sources: [...sources.values()] }
        }
        if (message.id !== undefined) send({ id: message.id, error: binary ? { code: -32000, message: text, data } : text })
        else console.error(text)
      },
    ).finally(() => {
      if (controller) {
        cancellableCalls.delete(message.id)
        if (mutatesCheckout) checkoutCalls?.delete(controller)
      }
    })
  }

  async function closeInput() {
    if (!inputOpen) return
    inputOpen = false
    localModules?.delete(moduleID)
    for (const controller of cancellableCalls.values()) controller.abort()
    for (const request of pending.values()) request.reject(new Error("plugin input closed"))
    pending.clear()
    await deactivate()
  }
  return { receive, closeInput }
}

function writeFrame(write: (data: Buffer) => void, message: object) {
  const body = Buffer.from(JSON.stringify({ jsonrpc: "2.0", ...message }))
  if (body.length > maxFrameBytes) throw new Error("plugin frame exceeds limit")
  const header = Buffer.allocUnsafe(4)
  header.writeUInt32BE(body.length)
  write(header)
  write(body)
}

function frameReader(receive: (line: string) => void) {
  const header = Buffer.allocUnsafe(4)
  let frame = header
  let offset = 0
  return (data: Buffer) => {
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
  }
}

if (packageMode) {
  const [operation, target, version] = process.argv.slice(3)
  try {
    const result = await packageOperation(operation, target, version)
    process.stdout.write(JSON.stringify({ result }) + "\n")
  } catch (error) {
    process.stdout.write(JSON.stringify({ error: error instanceof Error ? error.message : String(error) }) + "\n")
  }
} else if (socketPath) {
  const { createServer } = await import("node:net")
  createServer((socket) => {
    const peer = pluginPeer((message) => writeFrame((frame) => socket.write(frame), message), true)
    const read = frameReader(peer.receive)
    socket.on("data", (frame: Buffer) => {
      try {
        read(frame)
      } catch {
        socket.destroy()
      }
    })
    socket.on("error", () => socket.destroy())
    socket.on("close", () => void peer.closeInput().catch(console.error))
  }).listen(socketPath)
  process.stdin.on("end", () => process.exit())
  process.stdin.resume()
} else {
  const peer = pluginPeer((message) => {
    if (framed) writeFrame((frame) => process.stdout.write(frame), message)
    else process.stdout.write(JSON.stringify(message) + "\n")
  }, framed)
  const close = () => void peer.closeInput().then(
    () => { if (framed) process.exit() },
    (error) => { console.error(error); process.exitCode = 1; if (framed) process.exit() },
  )
  if (framed) {
    process.stdin.on("end", close)
    process.stdin.on("close", close)
    process.stdin.on("data", frameReader(peer.receive))
  } else {
    const { createInterface } = await import("node:readline")
    const lines = createInterface({ input: process.stdin })
    lines.on("line", peer.receive)
    lines.on("close", close)
  }
}
