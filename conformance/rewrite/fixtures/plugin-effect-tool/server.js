import { Plugin } from "@opencode/plugin/effect"
import { Effect, Schema } from "effect"
import { appendFileSync } from "node:fs"
import path from "node:path"

export default Plugin.define({ id: "opcode42-effect-tool-fixture", effect: (ctx) => Effect.gen(function* () {
  yield* ctx.agent.transform((editor) => editor.update("build", (agent) => {
    agent.permissions.push({ action: "fixture", resource: "*", effect: "deny" })
  }))
  const log = path.join(ctx.location.directory, "tool-calls.jsonl")
  const record = (value) => Effect.sync(() => appendFileSync(log, JSON.stringify(value) + "\n"))
  const input = Schema.Struct({ value: Schema.NumberFromString })
  const output = Schema.Struct({ value: Schema.NumberFromString, codemode: Schema.Boolean })
  const transient = yield* ctx.tool.transform((editor) => editor.add({
    name: "disposed", description: "This must disappear", input, options: { namespace: "fixture" },
    execute: () => Effect.die("disposed tool ran"),
  }))
  yield* transient.dispose
  yield* ctx.tool.transform((editor) => {
    editor.namespace({ name: "fixture", description: "Synthetic conjunctive catalog" })
    editor.add({
      name: "inspect", description: "Read a local fixture value", input, output,
      options: { namespace: "fixture.tabs", permission: "fixture", codemode: true },
      execute: ({ value }, context) => Effect.gen(function* () {
        const session = yield* ctx.session.get({ sessionID: context.sessionID })
        const codemode = context.codemode === true
        yield* record({ value, codemode, owned: session.id === context.sessionID,
          identified: !!(context.agent && context.messageID && context.id) })
        if (value === 99) yield* Effect.never.pipe(Effect.ensuring(record({ cancelled: true })))
        return { output: { value: value + 1, codemode }, content: `fixture reply ${value + 1}` }
      }),
    })
    editor.add({
      name: "direct", description: "Direct calls only", input, options: { namespace: "fixture", codemode: false },
      execute: () => Effect.succeed({ content: "fixture direct only" }),
    })
  })
}) })
