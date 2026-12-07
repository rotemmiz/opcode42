// A portable V2 server contribution with no host dependencies or UI entrypoint.
const command = "fixture-extension";
const invocation = {
  type: "object",
  properties: {
    sessionID: { type: "string" },
    text: { type: "string" },
    count: { type: "number" },
  },
  required: ["sessionID", "text", "count"],
  additionalProperties: false,
};

export default {
  id: "opcode42-tui-extension-fixture",
  async setup(ctx) {
    await ctx.command.transform((editor) => editor.add({
      name: command,
      description: "Run the portable fixture extension",
      async execute({ sessionID, prompt, delivery }) {
        const previous = await ctx.storage.get("last");
        await ctx.storage.set("last", {
          sessionID,
          text: prompt.text,
          count: (previous?.count ?? 0) + 1,
        });
        await ctx.session.prompt({
          sessionID,
          text: "Portable extension transformed: " + prompt.text,
          delivery,
        });
      },
    }));
    await ctx.rpc.register({
      id: "opcode42-tui-extension-fixture",
      methods: {
        status: {
          input: { type: "object", additionalProperties: false },
          output: {
            type: "object",
            properties: {
              command: { type: "string" },
              last: { anyOf: [{ type: "null" }, invocation] },
            },
            required: ["command", "last"],
            additionalProperties: false,
          },
        },
      },
      events: {},
    }, {
      async status() {
        return { command, last: (await ctx.storage.get("last")) ?? null };
      },
    });
  },
};
