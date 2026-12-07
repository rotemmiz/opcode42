const id = "opcode42-desktop-gui-rpc-fixture";
const input = { type: "object", additionalProperties: false };
const record = {
  type: "object",
  properties: {
    marker: { type: "string" },
    count: { type: "integer", minimum: 1 },
  },
  required: ["marker", "count"],
  additionalProperties: false,
};

export default {
  id,
  async setup(ctx) {
    const readLast = async () => (await ctx.storage.get("last")) ?? null;
    await ctx.rpc.register({
      id,
      methods: {
        record: { input, output: record },
        status: {
          input,
          output: {
            type: "object",
            properties: { last: { anyOf: [record, { type: "null" }] } },
            required: ["last"],
            additionalProperties: false,
          },
        },
      },
      events: {},
    }, {
      async record() {
        const previous = await readLast();
        const last = { marker: "DESKTOP42", count: (previous?.count ?? 0) + 1 };
        await ctx.storage.set("last", last);
        return last;
      },
      async status() {
        return { last: await readLast() };
      },
    });
  },
};
