// Opcode42 test-only fixture. The upstream worktree fixture is in ../worktree.
import { Plugin } from "@opencode/plugin"

export default Plugin.define({
  id: "opcode42.probe",
  async setup(ctx) {
    await ctx.storage.set("prefix", ctx.options.prefix)
    await ctx.tool.transform((editor) => editor.add({
      name: "echo",
      description: "Echo a string with its plugin prefix",
      input: {
        type: "object",
        properties: { text: { type: "string" } },
        required: ["text"],
        additionalProperties: false,
      },
      options: { codemode: false },
      async execute(input) {
        const prefix = await ctx.storage.get("prefix")
        return { content: `${prefix}${(input as { text: string }).text}` }
      },
    }))
    await ctx.session.hook("prompt", async (event) => {
      const prefix = await ctx.storage.get("prefix")
      event.prompt.text = `${prefix}${event.prompt.text}`
    })
    return async () => {
      await ctx.storage.remove("prefix")
    }
  },
})
