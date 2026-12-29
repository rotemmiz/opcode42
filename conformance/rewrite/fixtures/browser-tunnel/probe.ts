import assert from "node:assert/strict"
import { once } from "node:events"
import { connect, createServer } from "node:net"
import { setTimeout as delay } from "node:timers/promises"
import { StreamMux } from "@opencode/plugin-browser/experimental/stream"
import { Definition } from "@opencode/plugin-browser/rpc"

const { base, authorization, directory, otherDirectory } = await Bun.stdin.json()
const query = (directory: string) => new URLSearchParams({ "location[directory]": directory }).toString()
const scope = query(directory)
const path = "/api/experimental/browser/tunnel"
const url = base + path + "?" + scope
const attachment = { sessionID: "ses_browser_tunnel_fixture", connectionID: "browser-tunnel-loopback", version: 4 }
const replacement = { ...attachment, connectionID: "browser-tunnel-replacement" }
const control = new AbortController()
const firstAttach = new AbortController()
const replacementAttach = new AbortController()
const echoSockets = new Set<import("node:net").Socket>()
const echo = createServer({ allowHalfOpen: true }, (socket) => {
  echoSockets.add(socket)
  socket.once("close", () => echoSockets.delete(socket))
  socket.on("data", (data) => socket.write(data))
  socket.on("end", () => socket.end())
})
const upgraded = new Set<WebSocket>()
const checks: Record<string, unknown> = {}
let reader: ReadableStreamDefaultReader<Uint8Array> | undefined

function expect(name: string, actual: unknown, expected: unknown) {
  assert.deepEqual(actual, expected, name)
  checks[name] = actual
}

function call(path: string, init: RequestInit = {}) {
  return fetch(base + path, { keepalive: false, ...init, headers: { authorization, "content-type": "application/json" } })
}

async function rpc(name: string, input: unknown, signal?: AbortSignal) {
  const target = "/api/rpc/" + Definition.id + "/" + name + "?" + scope
  const response = await call(target, { method: "POST", body: JSON.stringify({ input }), signal })
  return { status: response.status, body: await response.json() }
}

function headers(connectionID: string, ticket: string) {
  return {
    "x-opencode-browser-session": attachment.sessionID,
    "x-opencode-browser-connection": connectionID,
    "x-opencode-browser-protocol": "1",
    "x-opencode-browser-ticket": ticket,
  }
}

function status(url: string, fields: Record<string, string>) {
  return new Promise<number>((resolve, reject) => {
    const target = new URL(url)
    const socket = connect(Number(target.port), target.hostname)
    const headers = { ...fields, Host: target.host, Connection: "Upgrade", Upgrade: "websocket",
      "Sec-WebSocket-Version": "13", "Sec-WebSocket-Key": "dGhlIHNhbXBsZSBub25jZQ==" }
    socket.once("connect", () => socket.write([
      "GET " + target.pathname + target.search + " HTTP/1.1",
      ...Object.entries(headers).map(([key, value]) => key + ": " + value), "", "",
    ].join("\r\n")))
    let response = ""
    socket.on("data", (data) => {
      response += data.toString()
      if (!response.includes("\r\n")) return
      const code = /^HTTP\/1\.1 (\d{3})\b/.exec(response)?.[1]
      if (code) resolve(Number(code))
      else reject(new Error("Invalid Browser upgrade response"))
      socket.destroy()
    })
    socket.once("error", reject)
    socket.setTimeout(4000, () => socket.destroy(new Error("Browser upgrade timed out")))
  })
}

async function upgrade(fields: Record<string, string>) {
  const socket = new WebSocket(url.replace("http:", "ws:"), { headers: fields })
  socket.binaryType = "arraybuffer"
  upgraded.add(socket)
  socket.addEventListener("close", () => upgraded.delete(socket), { once: true })
  await Promise.race([once(socket, "open"), timeout("Browser WebSocket did not upgrade")])
  return socket
}

function timeout(message: string) {
  return delay(5000, undefined, { ref: false }).then(() => { throw new Error(message) })
}

function binaryWire(socket: WebSocket) {
  function listen(type: string, handle: EventListener) {
    socket.addEventListener(type, handle)
    return () => socket.removeEventListener(type, handle)
  }
  return {
    get readyState() { return socket.readyState },
    get bufferedAmount() { return socket.bufferedAmount },
    send(data: Uint8Array, done?: () => void) { socket.send(data); done?.() },
    close(code?: number, reason?: string) { socket.close(code, reason) },
    terminate() { socket.close() },
    onMessage: (receive: (data: Uint8Array | string) => void) => listen("message", (event: MessageEvent) => {
      receive(typeof event.data === "string" ? event.data : new Uint8Array(event.data))
    }),
    onClose: (closed: (code: number, reason: string) => void) => listen("close", (event: CloseEvent) => closed(event.code, event.reason)),
    onError: (fail: (error: Error) => void) => listen("error", () => fail(new Error("Fixture WebSocket failed"))),
  }
}

async function ticket(input: typeof attachment, wait = false) {
  const limit = Date.now() + (wait ? 5000 : 0)
  while (true) {
    const result = await rpc("tunnel.ticket", { ...input, protocol: 1 })
    if (result.status === 200) return result.body.output
    if (Date.now() >= limit) throw new Error("Browser ticket unavailable: " + JSON.stringify(result))
    await delay(25)
  }
}

function attach(input: typeof attachment, abort: AbortController) {
  return rpc("attach", input, abort.signal).catch((error) => ({ abort: error.name }))
}

try {
  const session = await call("/api/session", { method: "POST", body: JSON.stringify({
    id: attachment.sessionID, title: "Browser tunnel fixture", location: { directory },
  }) })
  assert.equal(session.status, 200)
  await session.text()
  for (const [key, response, expected] of [["unauthenticatedHTTP", await fetch(base + path, { keepalive: false }), 401],
    ["authenticatedHTTP", await call(path), 400]] as const) {
    expect(key, response.status, expected)
    await response.text()
  }
  expect("inventedTicket", await status(url, headers(attachment.connectionID, "invented-ticket")), 403)
  await (await call("/api/command?" + scope)).text()
  const activationDeadline = Date.now() + 8000
  while (true) {
    const { data } = await (await call("/api/plugin?" + scope)).json()
    if (data.some((plugin) => plugin.id === "opencode.browser" && plugin.state.status === "active")) break
    if (Date.now() > activationDeadline) throw new Error("The pinned Browser plugin did not activate")
    await delay(25)
  }
  const before = await rpc("tunnel.ticket", { ...attachment, protocol: 1 })
  expect("beforeAttach", [before.status, before.body.type], [400, "unavailable"])

  const stream = await call("/api/event?types=rpc.experimental.browser.control&" + scope, { signal: control.signal })
  assert.equal(stream.status, 200)
  reader = stream.body!.getReader()
  const attached = attach(attachment, firstAttach)
  const decoder = new TextDecoder()
  let buffer = ""
  let observed
  while (!observed) {
    const chunk = await Promise.race([reader.read(), timeout("Browser attachment event timed out"),
      attached.then((result) => { throw new Error("Browser attach ended early: " + JSON.stringify(result)) })])
    assert(!chunk.done)
    const frames = (buffer + decoder.decode(chunk.value, { stream: true })).split("\n\n")
    buffer = frames.pop()!
    observed = frames.filter((frame) => frame.startsWith("data: "))
      .map((frame) => JSON.parse(frame.slice(6))).find(({ type }) => type === "rpc.experimental.browser.control")?.data
  }
  assert.equal(observed.type, "attached")
  assert(observed.capabilities.includes("tunnel.ws.v1"))
  checks.attachment = observed

  echo.listen(0, "127.0.0.1")
  await once(echo, "listening")
  const target = { host: "127.0.0.1", port: (echo.address() as import("node:net").AddressInfo).port }
  assert.equal((await rpc("tunnel.grant", { ...attachment, target })).status, 200)
  const blocked = await rpc("tunnel.open", { ...attachment,
    target: { host: target.host, port: Number(new URL(base).port) } })
  expect("daemonPortBlocked", [blocked.status, blocked.body.type, /blocked/i.test(blocked.body.message)], [400, "unavailable", true])
  const minted = await ticket(attachment)
  assert.equal(minted.path, path)
  checks.ticket = { protocol: minted.protocol, path: minted.path, expiresIn: minted.expiresIn }
  const fields = headers(attachment.connectionID, minted.ticket)
  expect("wrongConnection", await status(url, { ...fields, "x-opencode-browser-connection": "different-connection" }), 403)
  expect("wrongSession", await status(url, { ...fields, "x-opencode-browser-session": "ses_different" }), 403)
  expect("wrongLocation", await status(base + path + "?" + query(otherDirectory), fields), 403)
  expect("queryTicket", await status(url + "&ticket=" + minted.ticket, fields), 403)
  const unrelated = await fetch(base + "/api/info", { headers: fields, keepalive: false })
  expect("ticketCannotAuthorizeAPI", unrelated.status, 401)
  await unrelated.text()
  const socket = await upgrade(fields)
  expect("replay", await status(url, fields), 403)
  firstAttach.abort()
  checks.attachHTTPReleased = (await attached).abort === "AbortError"

  const mux = StreamMux.createClientMux(binaryWire(socket))
  const roundTrip = async (value: string) => {
    const connection = await mux.openStream(target, AbortSignal.timeout(4000))
    connection.end(value)
    const chunks = []
    for await (const chunk of connection) chunks.push(chunk)
    const result = Buffer.concat(chunks).toString()
    assert.equal(result, value)
    return result
  }
  checks.echo = await Promise.all([roundTrip("first local stream"), roundTrip("second local stream")])
  const drain = Date.now() + 2000
  while (echoSockets.size && Date.now() < drain) await delay(10)
  checks.echoSocketsClosedNaturally = echoSockets.size === 0
  assert(checks.echoSocketsClosedNaturally, "Browser retained a completed local TCP stream")

  const spare = await ticket(attachment)
  const closing = once(socket, "close")
  const attachedReplacement = attach(replacement, replacementAttach)
  const [replaced] = await Promise.race([closing, timeout("Browser replacement did not close the first socket")])
  expect("replacementCloseCode", replaced.code, 4002)
  expect("replacementRevokesTicket", await status(url, headers(attachment.connectionID, spare.ticket)), 403)
  const next = await ticket(replacement, true)
  const replacementSocket = await upgrade(headers(replacement.connectionID, next.ticket))
  const unused = await ticket(replacement)
  replacementAttach.abort()
  checks.replacementHTTPReleased = (await attachedReplacement).abort === "AbortError"
  const evicted = once(replacementSocket, "close")
  expect("locationEvicted", (await call("/api/debug/location?" + scope, { method: "DELETE" })).status, 204)
  const [closed] = await Promise.race([evicted, timeout("Browser location eviction did not close the socket")])
  expect("locationEvictionCloseCode", closed.code, 1012)
  expect("locationEvictionRevokesTicket", await status(url, headers(replacement.connectionID, unused.ticket)), 403)
  expect("echoSocketsAtEviction", echoSockets.size, 0)
  console.log(JSON.stringify(checks))
} finally {
  firstAttach.abort()
  replacementAttach.abort()
  control.abort()
  void reader?.cancel().catch(() => {})
  for (const socket of upgraded) socket.close()
  for (const socket of echoSockets) socket.destroy()
  if (echo.listening) await new Promise<void>((resolve) => echo.close(() => resolve()))
}
