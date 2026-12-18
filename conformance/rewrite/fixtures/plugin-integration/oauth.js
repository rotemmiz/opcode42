import { appendFileSync, existsSync, writeFileSync } from "node:fs"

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

export function registerRefresh(editor) {
  const { FIXTURE_REFRESH_LOG: log, FIXTURE_REFRESH_GATE: gate } = process.env
  if (!log) return
  const record = (line) => appendFileSync(log, line + "\n")
  const methodID = "refreshable"
  editor.method.update({
    integrationID: "fixture",
    method: { type: "oauth", id: methodID, label: "Synthetic refresh" },
    authorize: async () => {
      throw new Error("Create the synthetic OAuth credential through the fixture")
    },
    refresh: async (previous) => {
      const { scenario } = previous.metadata
      record("refresh:" + scenario)
      if (scenario === "refresh-failure") throw new Error("Synthetic refresh failure")
      if (scenario === "removed") {
        for (let i = 0; i < 300 && !existsSync(gate); i++) await Bun.sleep(20)
        if (!existsSync(gate)) throw new Error("Fixture refresh gate did not open")
      } else {
        await Bun.sleep(300)
      }
      return { ...previous, access: "fixture-rotated", refresh: "fixture-rotated-refresh", expires: 4102444800000 }
    },
    revoke: async (value) => {
      const { scenario } = value.metadata
      record("revoke:" + scenario + ":" + value.access)
      if (scenario === "remote-failure") throw new Error("Synthetic remote sign-out failure")
    },
  })
}
