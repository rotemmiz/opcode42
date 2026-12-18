const id = "opcode42-skill-fixture";
const empty = { type: "object", additionalProperties: false };
const output = {
  type: "object",
  properties: { names: { type: "array", items: { type: "string" } } },
  required: ["names"],
  additionalProperties: false,
};

export default {
  id,
  async setup(ctx) {
    let revision = 1;
    const registration = await ctx.skill.transform((editor) => {
      if (editor.list().some(({ id }) => id === "opencode")) editor.remove("opencode");
      if (editor.get("report")) {
        editor.update("report", (skill) => { skill.autoinvoke = true; });
      }
      editor.add({
        id: "virtual",
        name: "Plugin skill",
        description: "Registered by the portable fixture",
        autoinvoke: false,
        path: "skill://virtual/SKILL.md",
        content: `Plugin revision ${revision}\n`,
      });
      editor.add({ id: "shared", name: "Plugin fallback",
        path: "skill://shared/SKILL.md", content: "Plugin fallback for shared\n" });
    });

    await ctx.rpc.register({
      id,
      methods: {
        refresh: { input: empty, output },
        dispose: { input: empty, output },
      },
      events: {},
    }, {
      async refresh() {
        revision += 1;
        await ctx.skill.reload();
        return { names: (await ctx.skill.list()).data.map(({ id }) => id) };
      },
      async dispose() {
        await registration.dispose();
        return { names: (await ctx.skill.list()).data.map(({ id }) => id) };
      },
    });
  },
};
