export default {
  id: "opcode42-compaction-fixture",
  async setup(ctx) {
    await ctx.session.hook("compaction", (event) => {
      const { sessionID, messages, model, system, options, tools } = event;
      if (sessionID.endsWith("_shape")) {
        const seed = messages.find(({ id }) => id === "msg_plugin_compaction_seed_shape");
        if (seed?.metadata?.fixture !== "shape" || model.id !== "alternate" || !event.agent) {
          throw new Error("Missing compaction request context");
        }
        seed.content[0].text = "Plugin-edited history.";
        system.push({ type: "text", text: "Plugin compaction system text." });
        options.maxTokens = 275;
        for (const name of Object.keys(tools)) delete tools[name];
        return;
      }
      event.result = {
        summary: "## Objective\n- Supplied by the plugin.",
        metadata: { origin: "plugin" },
        tokens: { input: 10, output: 5, reasoning: 0, cache: { read: 1, write: 0 } },
      };
      if (sessionID.endsWith("_window")) {
        event.result.native = { messages: [
          { role: "user", content: [{ type: "text", text: "Plugin replacement window." }] },
        ] };
      }
      if (sessionID.endsWith("_native")) event.result.native = { responseId: "fixture-state" };
    });
  },
};
