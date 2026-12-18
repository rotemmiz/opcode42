import { Plugin } from "@opencode/plugin/effect"
import { Cause, Effect, Stream } from "effect"
import { definition } from "./rpc.js"

const isBrowserGrant = (rule) => rule.action === "browser" && rule.resource === "*" && rule.effect === "allow"
const grantKey = (sessionID) => "grant:" + sessionID

export default Plugin.define({
  id: definition.id,
  effect: (ctx) => Effect.gen(function* () {
    const events = []
    yield* ctx.event.subscribe({ types: ["session.moved", "session.deleted"] }).pipe(
      Stream.runForEach((event) => Effect.sync(() => {
        const to = event.data.location?.directory
        events.push({ type: event.type, sessionID: event.data.sessionID, ...(to === undefined ? {} : { to }) })
      })),
      Effect.forkScoped({ startImmediately: true }),
    )
    let revision = 1
    let agentRevision = 1
    const agent = yield* ctx.agent.transform((editor) => {
      editor.remove("plan")
      editor.update("build", (value) => {
        value.description = `Effect agent revision ${agentRevision}`
        value.permissions.push({ action: "read", resource: "fixture-agent-blocked", effect: "deny" })
      })
    })
    const skill = yield* ctx.skill.transform((editor) => editor.add({
      id: "effect-fixture",
      name: "Effect fixture",
      description: `Effect skill revision ${revision}`,
      path: "skill://effect-fixture/SKILL.md",
      content: "An embedded Effect fixture.\n",
    }))
    const evaluations = []
    const permissionHook = yield* ctx.permission.hook("evaluate", (event) => Effect.gen(function* () {
      if (event.action !== "fixture.hooked") return
      const [resource] = event.resources
      evaluations.push([resource, event.effect])
      if (resource === "hook-deny") {
        const session = yield* ctx.session.get({ sessionID: event.sessionID })
        yield* ctx.session.update({ sessionID: session.id, title: "Evaluated by the permission hook" })
        event.effect = "deny"
        event.message = "Denied by the fixture hook"
      }
      if (resource === "confirm") event.effect = "allow"
      if (resource === "saved" && event.metadata?.keep) event.effect = "ask"
    }))
    const registration = yield* ctx.rpc.register(definition, {
      echo: (value) => Effect.succeed(value + 1),
      failure: (_, call) => Effect.fail(call.error("unavailable", "Fixture is unavailable", { label: "declared error" })),
      invalidOutput: () => Effect.succeed("invalid"),
      empty: () => Effect.void,
      locationInfo: () => Effect.succeed(ctx.location),
      reloadAgent: () => Effect.sync(() => { agentRevision += 1 }).pipe(Effect.andThen(ctx.agent.reload())),
      disposeAgent: () => agent.dispose,
      reloadSkill: () => Effect.sync(() => { revision += 1 }).pipe(Effect.andThen(ctx.skill.reload())),
      disposeSkill: () => skill.dispose,
      sessionEvents: () => Effect.succeed([...events]),
      permissionHookEvents: () => Effect.succeed([...evaluations]),
      disposePermissionHook: () => permissionHook.dispose,
      assertPermission: ({ sessionID, resource }) => ctx.permission.assert({
        sessionID, action: "fixture.permission", resources: [resource],
        source: { type: "tool", messageID: "msg_effect_permission", id: "call_effect_permission" },
      }).pipe(
        Effect.as("allowed"),
        Effect.catch((error) => Effect.succeed(error.message)),
        Effect.catchCause((cause) => Cause.hasDies(cause) ? Effect.succeed("declined") : Effect.failCause(cause)),
      ),
      grant: (input, call) => Effect.gen(function* () {
        const session = yield* ctx.session.get(input)
        if (session.location.directory !== ctx.location.directory)
          return yield* Effect.fail(call.error("unavailable", "Session belongs to another location", { label: "grant" }))
        yield* ctx.storage.set(grantKey(session.id), { directory: ctx.location.directory })
        yield* ctx.session.update({ ...input, permissions: [
          ...(session.permissions ?? []),
          { action: "browser", resource: "*", effect: "allow" },
        ] })
      }),
      grantStatus: (input) => Effect.gen(function* () {
        const session = yield* ctx.session.get(input)
        const grants = yield* ctx.storage.scan({ prefix: grantKey(session.id) })
        return {
          browserAllowed: (session.permissions ?? []).some(isBrowserGrant),
          grantTracked: grants.entries.some(({ key }) => key === grantKey(session.id)),
        }
      }),
      revoke: (input) => Effect.gen(function* () {
        const session = yield* ctx.session.get(input)
        yield* ctx.session.update({ ...input, permissions: (session.permissions ?? []).filter(rule => !isBrowserGrant(rule)) })
        yield* ctx.storage.remove(grantKey(session.id))
      }),
      attach: (input) => Effect.gen(function* () {
        yield* registration.events.emit("attached", input)
        yield* Effect.never
      }).pipe(Effect.ensuring(registration.events.emit("detached", input).pipe(Effect.orDie))),
    })
  }),
})
