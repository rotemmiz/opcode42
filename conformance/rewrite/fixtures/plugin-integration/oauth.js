import { existsSync, writeFileSync } from "node:fs"

export function registerOAuth(editor) {
  const integrationID = "fixture"
  const url = "https://example.invalid/authorize"
  const token = (methodID) => ({
    type: "oauth",
    methodID,
    access: "fixture-access-" + methodID,
    refresh: "fixture-refresh-" + methodID,
    expires: 4102444800000,
  })
  const register = (id, authorize, { form, label } = {}) => editor.method.update({
    integrationID,
    method: { type: "oauth", id, label: id, form },
    authorize,
    label,
  })
  register("code", async (answer) => {
    if (answer.tenant === "rejected") throw new Error("Fixture account rejected")
    return {
      mode: "code", url, instructions: "Enter the synthetic code",
      callback: async (code) => {
        if (code !== "accepted") throw new Error("Fixture code rejected")
        return { ...token("code"), metadata: { tenant: answer.tenant } }
      },
    }
  }, {
    form: [{ type: "string", key: "tenant", title: "Fixture account", required: true }],
    label: (value) => "Fixture " + value.metadata.tenant,
  })
  register("expiry", async () => ({
    mode: "code", url, instructions: "Wait for expiry", expiresAt: Date.now() + 300,
    callback: async () => token("expiry"),
  }))
  register("paste", async () => {
    const pending = Promise.withResolvers()
    return {
      mode: "auto", url, instructions: "Paste the synthetic redirect", callback: pending.promise,
      submit: async (value) => {
        if (value !== "https://example.invalid/redirect?code=fixture") throw new Error("Fixture redirect rejected")
        pending.resolve(token("paste"))
      },
    }
  })
  register("browser", async () => ({
    mode: "auto", url, instructions: "Wait for the synthetic browser",
    callback: Promise.resolve().then(async () => {
      for (let i = 0; i < 300 && !existsSync(process.env.FIXTURE_OAUTH_BROWSER_GATE); i++) await Bun.sleep(20)
      if (!existsSync(process.env.FIXTURE_OAUTH_BROWSER_GATE)) throw new Error("Fixture browser did not return")
      return token("browser")
    }),
  }))
  register("once", async () => ({
    mode: "code", url, instructions: "Enter the synthetic code",
    callback: async () => {
      writeFileSync(process.env.FIXTURE_OAUTH_MANUAL_STARTED, "started")
      for (let i = 0; i < 300 && !existsSync(process.env.FIXTURE_OAUTH_MANUAL_GATE); i++) await Bun.sleep(20)
      if (!existsSync(process.env.FIXTURE_OAUTH_MANUAL_GATE)) throw new Error("Fixture callback was not released")
      return token("once")
    },
  }))
}
