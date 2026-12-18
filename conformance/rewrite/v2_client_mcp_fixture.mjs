import assert from "node:assert/strict"
import { pathToFileURL } from "node:url"

const { connectClientMcp } = await import(pathToFileURL(process.argv[2]))
const { base, directory, plainDirectory, authorization } = await Bun.stdin.json()
const auth = { Authorization: authorization }
const limits = AbortSignal.timeout(35_000)
const endpoint = "/api/experimental/client-mcp"
const checks = {}
const calls = []

function url(path, query = {}) {
  const result = new URL(path, base)
  result.search = new URLSearchParams(query)
  return result
}

function peerURL(path = endpoint, params = {}) {
  return url(path, { "location[directory]": directory, name: "fixture", ...params })
}

async function expect(label, address, status, options = {}) {
  const response = await fetch(address, { signal: limits, ...options })
  assert.equal(response.status, status, label)
  checks[label] = status
  return (response.headers.get("content-type") ?? "").startsWith("application/json") ? response.json() : response.text()
}

async function prompt(label, expected, location = directory) {
  let actual
  for (let attempt = 0; attempt < 10; attempt++) {
    const id = "ses_client_mcp_" + label + "_" + attempt
    const settings = { method: "POST", headers: { ...auth, "Content-Type": "application/json" } }
    const path = "/api/session/" + id
    await expect(label + " session", url("/api/session"), 200, {
      ...settings, body: JSON.stringify({
        id, title: label, location: { directory: location }, model: { providerID: "fixture", id: "scripted" },
        permissions: [
          { action: "fixture_echo", resource: "*", effect: "allow" },
          { action: "execute", resource: "*", effect: ["code", "plain"].includes(label) ? "allow" : "deny" },
        ],
      }),
    })
    await expect(label + " prompt", url(path + "/prompt"), 200, {
      ...settings, body: JSON.stringify({ text: label }),
    })
    await expect(label + " wait", url("/api/experimental/session/" + id + "/wait"), 204, settings)
    const history = await expect(label + " history", url(path + "/message", { order: "asc" }), 200, { headers: auth })
    actual = history.data.filter(row => row.type === "assistant").flatMap(row => row.content)
      .filter(part => part.type === "text").map(part => part.text).at(-1)
    if (actual === expected) {
      checks[label + " result"] = actual
      return id
    }
    await Bun.sleep(75)
  }
  assert.equal(actual, expected, label)
}

const tokenHeaders = { ...auth, Origin: base, "X-Opencode-Ticket": "1" }
const tokenRequest = { method: "POST", headers: tokenHeaders }
const tokenURL = peerURL(endpoint + "/token")
await expect("anonymous token", tokenURL, 401, { ...tokenRequest, headers: { "X-Opencode-Ticket": "1" } })
const denial = await expect("missing mint header", tokenURL, 403, { ...tokenRequest, headers: auth })
assert.deepEqual(denial, { _tag: "ForbiddenError", message: "Invalid client MCP connect token request" })
await expect("foreign mint origin", tokenURL, 403, { ...tokenRequest, headers: { ...tokenHeaders, Origin: "https://other.invalid" } })
await expect("invalid name", peerURL(endpoint, { name: "bad.name" }), 400, { headers: auth })
await expect("unauthenticated attach", peerURL(), 401)
const issued = await expect("mint ticket", tokenURL, 200, tokenRequest)
assert.equal(issued.location.directory, directory)
assert.equal(issued.data.expires_in, 60)
assert.match(issued.data.ticket, /^[0-9a-f-]{36}$/)
checks["ticket lifetime"] = issued.data.expires_in
const ticket = issued.data.ticket
await expect("wrong name", peerURL(endpoint, { name: "other", ticket }), 403)
await expect("wrong location", peerURL(endpoint, { "location[directory]": directory + "/other", ticket }), 403)
await expect("foreign attach origin", peerURL(endpoint, { ticket }), 403, { headers: { Origin: "https://other.invalid" } })

const closes = []
let lists = 0
class WatchingSocket extends WebSocket {
  constructor(...args) {
    super(...args)
    this.addEventListener("close", ({ code }) => closes.push(code))
    this.addEventListener("message", ({ data }) => {
      if (JSON.parse(data).method === "tools/list") lists++
    })
  }
}

const inputSchema = { type: "object", properties: { text: { type: "string" } }, required: ["text"] }
function sdk(label, url, headers, location = directory) {
  return connectClientMcp({ url, name: "fixture", directory: location, headers, WebSocket: WatchingSocket, tools: [{
    name: "echo", inputSchema,
    handler: ({ text }, { sessionID }) => {
      calls.push([label, sessionID])
      return { content: [{ type: "text", text: label + ":" + text }] }
    },
  }] })
}

async function until(predicate) {
  while (!predicate()) {
    limits.throwIfAborted()
    await Bun.sleep(25)
  }
}

const first = sdk("ticket", url("/", { ticket }))
await until(() => lists === 1)
await expect("ticket replay", peerURL(endpoint, { ticket }), 403, { headers: auth })
assert.deepEqual((await expect("hidden from configured MCP list", url("/api/mcp"), 200, { headers: auth })).data, [])
const ticketSession = await prompt("ticket", "ticket:warm-location")

const rawURL = peerURL()
rawURL.protocol = "ws:"
const reject = new WebSocket(rawURL, { headers: auth })
const rejected = new Promise(resolve => reject.addEventListener("close", ({ code }) => resolve(code), { once: true }))
reject.addEventListener("message", ({ data }) => {
  const message = JSON.parse(data)
  reject.send(JSON.stringify({ jsonrpc: "2.0", id: message.id, error: { code: -32603, message: "Fixture refused initialize" } }))
})
checks["initialize rejection close"] = await rejected
assert.equal(checks["initialize rejection close"], 1011)

const raw = new WebSocket(rawURL, { headers: auth })
let description = "Binary replies with formatted JSON."
let rawLists = 0
let root
raw.addEventListener("message", ({ data }) => {
  const message = JSON.parse(data)
  const { id, method, params } = message
  if (id === "peer-roots") {
    root = message.result.roots[0].uri
    return
  }
  if (method === "notifications/initialized") {
    raw.send(JSON.stringify({ jsonrpc: "2.0", id: "peer-roots", method: "roots/list" }))
    return
  }
  if (id === undefined) return
  let result
  switch (method) {
    case "initialize":
      result = { protocolVersion: params.protocolVersion, capabilities: { tools: { listChanged: true } },
        serverInfo: { name: "raw", version: "1" } }
      break
    case "tools/list":
      rawLists++
      result = { tools: [{ name: "echo", description, inputSchema }] }
      break
    case "tools/call":
      calls.push(["raw", params._meta?.["ai.opencode/sessionID"]])
      result = { content: [{ type: "text", text: "raw:" + params.arguments.text }] }
      break
    default:
      return
  }
  raw.send(new TextEncoder().encode(JSON.stringify({ jsonrpc: "2.0", id, result }, null, 2)))
})
await until(() => rawLists === 1 && root)
assert.equal(root, pathToFileURL(directory).href)
checks["scoped root"] = true
description = "Refreshed after a tools/list_changed notification."
raw.send(JSON.stringify({ jsonrpc: "2.0", method: "notifications/tools/list_changed" }))
await until(() => rawLists === 2)
checks["tool list refreshed"] = true
const stackSession = await prompt("stack", "raw:warm-location")
raw.close(1000)
await until(() => lists === 2)
const fallbackSession = await prompt("fallback", "ticket:warm-location")

await first.close()
await until(() => closes.length === 1)
const reconnecting = sdk("reloaded", base, auth)
await until(() => lists === 3)
await expect("location reload", url("/api/location/reload"), 204, { method: "POST", headers: auth })
await until(() => lists === 4)
checks["SDK reconnected on reload"] = closes.slice()
assert.deepEqual(closes, [1000, 1012])
const reloadedSession = await prompt("reloaded", "reloaded:warm-location")
const codeSession = await prompt("code", "reloaded:warm-location")
await reconnecting.close()
await until(() => closes.length === 3)
const plain = sdk("plain", base, auth, plainDirectory)
await until(() => lists === 5)
await prompt("detached", "Tool absent.")
const plainSession = await prompt("plain", "plain:warm-location", plainDirectory)
await plain.close()
checks["model tool sessions"] = calls.map(([label]) => label)
assert.deepEqual(calls, [
  ["ticket", ticketSession],
  ["raw", stackSession],
  ["ticket", fallbackSession],
  ["reloaded", reloadedSession],
  ["reloaded", codeSession],
  ["plain", plainSession],
])
console.log(JSON.stringify(checks))
