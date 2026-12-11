/** @jsxImportSource @opentui/solid */
import { Plugin } from "@opencode/plugin/tui"
import { createSignal } from "solid-js"

export default Plugin.define({
  id: "opcode42-native-widget-fixture",
  setup(context) {
    const [label, setLabel] = createSignal("OPCODE42 NATIVE SOLID WIDGET")

    context.keymap.layer(() => ({
      mode: "global",
      commands: [
        {
          id: "opcode42.fixture.widget.change",
          bind: "f9",
          title: "Change the native widget text",
          run() {
            setLabel("OPCODE42 WIDGET KEYBOARD PASS")
          },
        },
      ],
    }))

    return context.ui.slot({
      append: "home.footer.status",
      render: () => <text fg="#55ff77">{label()}</text>,
    })
  },
})
