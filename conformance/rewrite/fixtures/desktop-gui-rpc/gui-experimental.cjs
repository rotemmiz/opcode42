const { Command, Plugin } = require("@opencode/plugin/gui");
const { Rpc } = require("@opencode/schema/rpc");

const rpc = Rpc.define({
  id: "opcode42-desktop-gui-rpc-fixture",
  methods: {
    record: {
      input: { type: "object", additionalProperties: false },
      output: {
        type: "object",
        properties: { marker: { type: "string" }, count: { type: "integer", minimum: 1 } },
        required: ["marker", "count"],
        additionalProperties: false,
      },
    },
  },
  events: {},
});

exports.default = Plugin.define({
  setup(ctx) {
    ctx.toast.show({ title: "GUI probe ready", persistent: true });
    ctx.add(Command, {
      id: "verify",
      title: "Verify GUI RPC fixture",
      bind: "mod+alt+shift+y",
      async run() {
        const result = await ctx.client.rpc(rpc).record({});
        if (ctx.signal.aborted) return;
        ctx.toast.show({
          title: "GUI RPC confirmed",
          description: result.marker,
          variant: "success",
          persistent: true,
        });
      },
    });
  },
});
