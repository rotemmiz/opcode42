import { Plugin } from "@opencode/plugin"
import { registerOAuth, registerRefresh } from "./oauth.js"

export default Plugin.define({
  id: "opcode42-integration-fixture",
  async setup(ctx) {
    await ctx.integration.transform(registerOAuth)
    await ctx.integration.transform(registerRefresh)
    await ctx.integration.transform((editor) => {
      const integrationID = "fixture-command"
      editor.update(integrationID, (entry) => { entry.name = "Fixture command" })
      const register = (id, script) => editor.method.update({
        integrationID,
        method: { type: "command", id, label: id, command: ["/bin/sh", "-c", script] },
      })
      register("success", "exit 99")
      register("success", `
        printf 'Waiting for local sign-in\\n' >&2
        while [ ! -f "$FIXTURE_SIGNIN_GATE" ]; do sleep .05; done
        if [ "$PWD" = "$FIXTURE_SIGNIN_CWD" ]; then
          printf '  fixture-command-key\\n'
        else
          printf '  unexpected-command-directory\\n'
        fi
      `)
      register("failure", "printf 'Fixture command failed\\n' >&2; exit 7")
      register("silent-failure", "exit 9")
      register("empty", "printf '  \\n'")
      register("cancel", `
        sleep 10 &
        child=$!
        printf '%s %s\\n' "$$" "$child" > "$FIXTURE_SIGNIN_PIDS"
        wait "$child"
        printf 'cancelled-command-key\\n'
      `)
      register("removed", "exit 99")
      const removed = editor.method.list(integrationID).find((method) => method.id === "removed")
      editor.method.remove(integrationID, removed)
      editor.update("fixture-removed", () => {})
      editor.remove("fixture-removed")
    })
  },
})
