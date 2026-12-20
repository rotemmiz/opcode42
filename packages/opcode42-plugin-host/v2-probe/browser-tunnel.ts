import { EventEmitter } from "node:events"
import { EgressPolicy, StreamWire } from "@opencode/plugin-browser/experimental/stream"
import type { BrowserTunnelHost } from "@opencode/plugin-browser/experimental/tunnel-host"
import { Effect } from "effect"

type Callback = <Output>(method: string, input: unknown) => Promise<Output>
type Register = <Input>(method: string, invoke: (input: Input, signal?: AbortSignal) => unknown) => void
type RunScoped = <Output>(run: (signal: AbortSignal) => Promise<Output>, signal?: AbortSignal) => Promise<Output>

type SocketID = { id: string }
type SocketEnd = SocketID & { code: number; reason: string }
type TicketBinding = BrowserTunnelHost.TicketBinding
type Attachment = Pick<TicketBinding, "sessionID" | "connectionID" | "generation">

const pinStore = EgressPolicy.createPinStore()
const OPEN = 1
const CLOSING = 2
const CLOSED = 3
const MAX_ENCODED_FRAME = Math.ceil(StreamWire.MAX_WS_FRAME_BYTES / 3) * 4

class WorkerSocket implements BrowserTunnelHost.BinarySocket {
  readonly #events = new EventEmitter()
  readonly #lifetime = Promise.withResolvers<void>()
  #state = OPEN
  #buffered = 0
  #writeTail = Promise.resolve()
  #ready = false
  #terminated = false

  constructor(readonly id: string, readonly callback: Callback) {}

  get readyState() { return this.#state }
  get bufferedAmount() { return this.#buffered }
  get closed() { return this.#lifetime.promise }

  onMessage(listener: (data: Uint8Array | string) => void) {
    const remove = this.#listen("message", listener)
    if (!this.#ready) {
      this.#ready = true
      // Wait until the pinned mux has also installed its close and error handlers.
      queueMicrotask(() => {
        if (this.#state === OPEN)
          void this.callback("browser.socket.ready", { id: this.id }).catch((error) => {
            this.#events.emit("socketError", error)
            this.terminate()
          })
      })
    }
    return remove
  }

  onClose(listener: (code: number, reason: string) => void) { return this.#listen("close", listener) }
  onError(listener: (error: Error) => void) { return this.#listen("socketError", listener) }

  #listen<Args extends unknown[]>(event: string, listener: (...args: Args) => void) {
    this.#events.on(event, listener)
    return () => { this.#events.off(event, listener) }
  }

  message(encoded: string) {
    if (this.#state !== OPEN) return
    if (encoded.length > MAX_ENCODED_FRAME) throw new Error("Browser tunnel frame exceeds the transport limit")
    const data = Buffer.from(encoded, "base64")
    if (data.length > StreamWire.MAX_WS_FRAME_BYTES) throw new Error("Browser tunnel frame exceeds the transport limit")
    this.#events.emit("message", data)
  }

  send(data: Uint8Array, onWritten?: (error?: Error) => void) {
    if (this.#state !== OPEN) throw new Error("Browser tunnel socket is closed")
    if (data.byteLength > StreamWire.MAX_WS_FRAME_BYTES) throw new Error("Browser tunnel frame exceeds the transport limit")
    const encoded = Buffer.from(data).toString("base64")
    this.#buffered += data.byteLength
    const write = this.#writeTail.then(() => {
      if (this.#state === CLOSED) throw new Error("Browser tunnel socket is closed")
      return this.callback("browser.socket.write", { id: this.id, data: encoded })
    })
    this.#writeTail = write.then(() => undefined, () => undefined)
    void write.then(() => {
      this.#buffered -= data.byteLength
      onWritten?.()
    }, (error: Error) => {
      this.#buffered -= data.byteLength
      if (onWritten) onWritten(error)
      else this.#events.emit("socketError", error)
    })
  }

  close(code = 1000, reason = "") {
    if (this.#state !== OPEN) return
    this.#state = CLOSING
    void this.#writeTail.then(() => this.#close(code, reason))
  }

  terminate() {
    if (this.#state === CLOSED || this.#terminated) return
    this.#terminated = true
    this.#state = CLOSING
    void this.#close(1006, "")
  }

  async #close(code: number, reason: string) {
    if (this.#state === CLOSED || this.#terminated && code !== 1006) return
    try {
      await this.callback("browser.socket.close", { id: this.id, code, reason })
    } catch {
      code = 1006
      reason = "Browser tunnel transport closed"
    }
    this.end(code, reason)
  }

  end(code: number, reason: string) {
    if (this.#state === CLOSED) return
    this.#state = CLOSED
    this.#lifetime.resolve()
    this.#events.emit("close", code, reason)
    this.#events.removeAllListeners()
  }
}

export function createBrowserTunnelHost(input: {
  callback: Callback
  register: Register
  runScoped: RunScoped
  enabled: Effect.Effect<boolean>
  reservedLocalPorts: () => ReadonlySet<number>
}): BrowserTunnelHost.Interface {
  const { callback, register, runScoped, enabled, reservedLocalPorts } = input
  // The daemon owns ticket admission. The worker keeps only the corresponding
  // live Effect function, which cannot cross the private transport.
  const tickets = new Map<string, { binding: TicketBinding; expiresAt: number }>()
  const issuing = new Set<{ binding: Attachment; revoked: boolean }>()
  const sockets = new Map<string, WorkerSocket>()
  const matches = (entry: Attachment, attachment: Attachment) => entry.sessionID === attachment.sessionID &&
    entry.connectionID === attachment.connectionID && entry.generation === attachment.generation

  register("browser.socket.accept", ({ id, ticket }: SocketID & { ticket: string }, signal) => runScoped(async (active) => {
    const entry = tickets.get(ticket)
    tickets.delete(ticket)
    if (!entry || entry.expiresAt <= performance.now() || sockets.has(id)) throw new Error("Browser tunnel ticket is unavailable")
    const socket = new WorkerSocket(id, callback)
    sockets.set(id, socket)
    try {
      await Effect.runPromise(entry.binding.onUpgrade(socket), { signal: active })
    } finally {
      if (active.aborted) socket.terminate()
      else socket.close(1000, "")
      await socket.closed
      sockets.delete(id)
    }
  }, signal))
  register("browser.socket.message", ({ id, data }: SocketID & { data: string }) => { sockets.get(id)?.message(data) })
  register("browser.socket.end", ({ id, code, reason }: SocketEnd) => { sockets.get(id)?.end(code, reason) })

  return {
    enabled,
    reservedLocalPorts,
    pinStore,
    issueTicket: (binding) => Effect.promise(async () => {
      const now = performance.now()
      for (const [ticket, entry] of tickets) if (entry.expiresAt <= now) tickets.delete(ticket)
      const { location, sessionID, connectionID, generation, protocol } = binding
      const request = { location, sessionID, connectionID, generation, protocol }
      const issue = { binding: request, revoked: false }
      issuing.add(issue)
      try {
        const issued = await callback<BrowserTunnelHost.IssuedTicket>("browser.ticket.issue", request)
        if (issue.revoked) {
          await callback("browser.ticket.revoke", { sessionID, connectionID, generation })
          throw new Error("Browser attachment was closed during ticket issuance")
        }
        tickets.set(issued.ticket, { binding, expiresAt: performance.now() + issued.expiresIn * 1_000 })
        return issued
      } finally {
        issuing.delete(issue)
      }
    }),
    revokeAttachment: (sessionID, connectionID, generation) => Effect.promise(async () => {
      const attachment = { sessionID, connectionID, generation }
      for (const issue of issuing) if (matches(issue.binding, attachment)) issue.revoked = true
      for (const [ticket, entry] of tickets) if (matches(entry.binding, attachment)) tickets.delete(ticket)
      await callback("browser.ticket.revoke", attachment)
    }),
  }
}
