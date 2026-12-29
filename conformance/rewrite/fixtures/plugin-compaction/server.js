export default {
  id: "opcode42-compaction-fixture",
  async setup(ctx) {
    let requests = 0;
    let primarySelections = 0;
    const modelRequest = (event) => /^ses_model_(request|resolve)_/.test(event.headers["x-session-affinity"]);
    await ctx.session.hook("experimental.model.resolve", (event) => {
      if (!event.sessionID.startsWith("ses_model_resolve_")) return;
      const { sessionID, kind, agent, model } = event;
      if (sessionID.endsWith("_cross")) {
        event.model = { providerID: "fixture-anthropic", id: "fixture-messages" };
      } else if (sessionID.endsWith("_unknown")) {
        event.model = { ...model, id: "missing-route" };
      } else if (sessionID.endsWith("_variant")) {
        event.model = { ...model, variant: "missing-variant" };
      } else if (sessionID.endsWith("_agent") && agent !== "compaction") {
        return;
      } else if (kind === "primary" && ++primarySelections > 1) {
        event.model = { providerID: model.providerID, id: "alternate", variant: "default" };
      } else {
        event.model = { ...model, id: "hidden-route", variant: "fast" };
      }
    }, { providerID: "fixture" });
    await ctx.session.hook("model.request", (event) => {
      if (!modelRequest(event)) return;
      const { headers, agent, model, kind } = event;
      headers["x-fixture-kind"] = kind;
      headers["x-fixture-agent"] = agent;
      headers["x-fixture-model"] = `${model.providerID}/${model.id}`;
      headers["x-fixture-request"] = String(++requests);
      headers["x-fixture-base"] = new URL(event.baseURL).pathname;
      delete headers["X-Session-Id"];
      event.baseURL = `${event.baseURL.replace(/\/$/, "")}/model-hook`;
    });
    await ctx.session.hook("model.request", (event) => {
      if (modelRequest(event)) event.headers["x-fixture-scoped"] = "chat";
    }, { providerID: "fixture" });
    await ctx.session.hook("compaction", (event) => {
      const { sessionID, messages, model, system, options, tools } = event;
      if (/^ses_model_(request|resolve)_/.test(sessionID)) return;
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
