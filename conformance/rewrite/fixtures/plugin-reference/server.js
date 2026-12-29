const id = "opcode42-reference-fixture";
const empty = { type: "object", additionalProperties: false };
const method = { input: empty, output: empty };

export default {
  id,
  async setup(ctx) {
    const name = ctx.options.name ?? "plugin";
    let revision = "Initial";
    const hidden = await ctx.reference.transform((editor) => {
      editor.add("plugin-hidden", { type: "local", path: ctx.options.path });
    });
    const registration = await ctx.reference.transform((editor) => {
      if (editor.get("plugin-hidden") && editor.list().some(([name]) => name === "plugin-hidden")) {
        editor.remove("plugin-hidden");
      }
      editor.add(name, { type: "local", path: ctx.options.path, description: revision });
    });
    await ctx.rpc.register({ id: ctx.options.rpcID ?? id, methods: { refresh: method, dispose: method }, events: {} }, {
      async refresh() {
        revision = "Reloaded";
        await ctx.reference.reload();
        return {};
      },
      async dispose() {
        await hidden.dispose();
        await registration.dispose();
        return {};
      },
    });
  },
};
