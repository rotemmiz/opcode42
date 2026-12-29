import { Plugin } from "@opencode/plugin/effect"
import { Effect } from "effect"
import { appendFileSync, existsSync } from "node:fs"
import path from "node:path"

const isGrant = (rule) => rule.effect === "allow" && (
  (rule.action === "browser" && rule.resource === "*") || (rule.action === "skill" && rule.resource === "browser")
)

export default Plugin.define({
  id: "opcode42-effect-prompt-fixture",
  effect: (ctx) => Effect.gen(function* () {
    const log = path.join(ctx.location.directory, "prompt-hooks.jsonl")
    const mark = (stage, event, details) => Effect.sync(() => {
      appendFileSync(log, JSON.stringify({ stage, id: event.messageID, ...details }) + "\n")
    })
    const dropped = yield* ctx.session.hook("prompt", (event) => mark("disposed", event))
    yield* dropped.dispose
    yield* ctx.session.hook("prompt", (event) => mark("provider-only", event), { providerID: "fixture" })
    yield* ctx.session.hook("prompt", (event) => Effect.gen(function* () {
      yield* mark("first", event)
      if (event.prompt.text === "defect") yield* Effect.die(new Error("fixture prompt hook defect"))
      if (event.prompt.text === "cancel") {
        yield* Effect.never.pipe(Effect.ensuring(mark("cancelled", event)))
      }
      const session = yield* ctx.session.get({ sessionID: event.sessionID })
      const scenario = event.prompt.text?.match(/Fixture child (admit|defect|cancel)\.$/)?.[1]
      if (session.parentID !== undefined && scenario) {
        yield* mark("waiting", event, { scenario, sessionID: session.id, permissions: session.permissions })
        if (scenario === "cancel") yield* Effect.never.pipe(Effect.ensuring(mark("cancelled", event)))
        const release = path.join(ctx.location.directory, `${scenario}.release`)
        while (!existsSync(release)) yield* Effect.sleep("20 millis")
        if (scenario === "defect") yield* Effect.die(new Error("fixture child prompt hook defect"))
      }
      if (session.parentID !== undefined) {
        yield* ctx.session.update({ sessionID: session.id, permissions: (session.permissions ?? []).filter((rule) => !isGrant(rule)) })
      }
      event.metadata = {
        ...event.metadata, deliveryBeforeHook: event.delivery, child: session.parentID !== undefined,
        observedSession: session.id, observedMessage: event.messageID,
        originalFields: Object.keys(event.prompt).filter((key) => event.prompt[key] !== undefined).sort(),
      }
      // Drop an intentionally unreadable attachment before materialization.
      delete event.prompt.files
      event.prompt.text += " [first]"
      event.delivery = "queue"
    }))
    yield* ctx.session.hook("prompt", (event) => Effect.gen(function* () {
      yield* mark("second", event)
      event.prompt.text += " [second]"
    }))
  }),
})
