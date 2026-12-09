import process from "node:process"

const maxInput = 16 * 1024
const maxOutput = 64 * 1024
const maxFrames = 1024
const cols = 111
const rows = 37
class CheckError extends Error {}

async function readOptions() {
  const chunks = []
  let size = 0
  for await (const chunk of process.stdin) {
    size += chunk.length
    if (size > maxInput) throw new CheckError("socket configuration exceeds the input limit")
    chunks.push(chunk)
  }
  let options
  let url
  try {
    options = JSON.parse(Buffer.concat(chunks).toString("utf8"))
    url = new URL(options.url)
  } catch {
    throw new CheckError("invalid socket configuration")
  }
  if (
    url.protocol !== "ws:" || url.hostname !== "127.0.0.1" || !url.port || url.username || url.password ||
    !url.searchParams.get("ticket") || !["before", "after"].includes(options.phase) ||
    typeof options.terminalID !== "string" || !options.terminalID ||
    typeof options.sessionID !== "string" || !options.sessionID ||
    !Number.isSafeInteger(options.shellPID) || options.shellPID <= 0 ||
    !Number.isSafeInteger(options.cursor) || options.cursor < 0
  ) {
    throw new CheckError("invalid socket configuration")
  }
  return options
}

function send(socket, kind, input = "") {
  const text = Buffer.from(input)
  const frame = Buffer.alloc(5 + text.length)
  frame[0] = kind
  frame.writeUInt16BE(cols, 1)
  frame.writeUInt16BE(rows, 3)
  text.copy(frame, 5)
  socket.send(frame)
}

function drive({url, phase, terminalID, sessionID, shellPID, cursor}) {
  return new Promise((resolve, reject) => {
    const socket = new WebSocket(url)
    socket.binaryType = "arraybuffer"
    const chunks = []
    let size = 0
    let frames = 0
    let attachment
    let replayEnd
    let sentInput = false
    let checkpoint = false
    let afterStart = 0
    const beforeLine = `OP42-PERSISTENT:before:1:${shellPID}`
    const detachedLine = `OP42-PERSISTENT:detached:${shellPID}`
    const commandLine = phase === "before" ? beforeLine : `OP42-PERSISTENT:after:2:${shellPID}`
    let timer = setTimeout(() => fail("timed out before the PTY checkpoint"), 15_000)

    function detach() {
      if (!checkpoint) return fail("the fixture requested detach before the checkpoint")
      socket.close(1000)
    }
    if (phase === "before") process.once("SIGUSR2", detach)

    function fail(reason) {
      clearTimeout(timer)
      process.off("SIGUSR2", detach)
      reject(new CheckError(reason))
    }

    function write(kind, input) {
      try {
        send(socket, kind, input)
      } catch {
        fail("could not send a PTY frame")
      }
    }

    function lines(bytes) {
      return bytes.toString("utf8").split("\n").slice(0, -1).map(line => line.replace(/\r+$/, ""))
    }

    socket.addEventListener("message", ({data}) => {
      if (++frames > maxFrames) return fail("too many PTY frames")
      if (typeof data === "string") {
        if (Buffer.byteLength(data) > maxOutput) return fail("oversized PTY control frame")
        let frame
        try {
          frame = JSON.parse(data)
        } catch {
          return fail("invalid PTY control frame")
        }
        switch (frame?.type) {
          case "attached": {
            const {info, replay} = frame
            if (
              attachment || frame.inputProtocol !== 1 || frame.role !== "controller" ||
              typeof frame.attachmentID !== "string" || !frame.attachmentID ||
              !Number.isSafeInteger(frame.generation) || frame.generation < 0 ||
              info?.id !== terminalID || info.sessionID !== sessionID || info.pid !== shellPID ||
              info.status !== "running" || replay?.requestedOffset !== cursor ||
              !Number.isSafeInteger(replay.availableOffset) || replay.availableOffset < 0 ||
              replay.availableOffset > cursor || replay.truncated !== false ||
              !Number.isSafeInteger(replay.endOffset) || replay.endOffset < cursor ||
              (phase === "after" && (info.size?.rows !== rows || info.size?.cols !== cols))
            ) return fail("unexpected PTY attachment identity, replay range, or grid")
            attachment = frame
            return
          }
          case "replay_complete": {
            if (!attachment || replayEnd !== undefined || frame.endOffset !== attachment.replay.endOffset ||
              frame.endOffset !== cursor + size) return fail("unexpected PTY replay boundary")
            replayEnd = frame.endOffset
            afterStart = size
            if (phase === "before") {
              write(0)
            } else {
              const replay = lines(Buffer.concat(chunks))
              if (replay.filter(line => line === detachedLine).length !== 1 || replay.includes(beforeLine)) {
                return fail("PTY replay omitted, repeated, or included an already consumed shell marker")
              }
              sentInput = true
              write(1, "after\n")
            }
            return
          }
          case "resized":
            if (phase === "before" && !sentInput && replayEnd !== undefined &&
              frame.rows === rows && frame.cols === cols && frame.generation === attachment.generation) {
              afterStart = size
              sentInput = true
              write(1, "before\n")
            }
            return
          case "controller_changed":
            if (!attachment || frame.attachmentID !== attachment.attachmentID || frame.generation !== attachment.generation) {
              return fail("PTY controller lease changed during the socket check")
            }
            return
          case "exited":
            return fail("persistent shell exited during the socket check")
          case "foreground_process_changed":
          case "title_changed":
            return
          default:
            return fail("unknown PTY control frame")
        }
      }

      if (!attachment || !(data instanceof ArrayBuffer)) return fail("unexpected binary PTY frame")
      size += data.byteLength
      if (size > maxOutput) return fail("PTY binary output exceeds the limit")
      chunks.push(Buffer.from(data))
      if (!sentInput || checkpoint) return
      const bytes = Buffer.concat(chunks, size)
      const output = lines(bytes.subarray(afterStart))
      const index = output.indexOf(commandLine)
      if (index < 0 || output[index + 1] !== `${rows} ${cols}`) return

      checkpoint = true
      const {info, replay} = attachment
      process.stdout.write(JSON.stringify({
        type: "checkpoint",
        attachment: {
          inputProtocol: attachment.inputProtocol, role: attachment.role, generation: attachment.generation,
          info: {id: terminalID, sessionID, pid: shellPID, rows: info.size?.rows, cols: info.size?.cols},
          replay: {requestedOffset: cursor, availableOffset: replay.availableOffset, endOffset: replayEnd},
        },
        replay_end: replayEnd, bytes_base64: bytes.toString("base64"),
      }) + "\n")
      clearTimeout(timer)
      timer = setTimeout(() => fail("timed out waiting for the PTY socket to close"), 20_000)
      if (phase === "after") socket.close(1000)
    })

    socket.addEventListener("error", () => {
      if (!checkpoint || phase === "after") fail("PTY WebSocket failed")
      // A restarting server can reset the old transport before the close event.
    })
    socket.addEventListener("close", ({code}) => {
      clearTimeout(timer)
      process.off("SIGUSR2", detach)
      if (!checkpoint) return reject(new CheckError(`PTY socket closed before checkpoint (code ${code})`))
      process.stdout.write(JSON.stringify({type: "closed", code}) + "\n")
      resolve()
    })
  })
}

try {
  await drive(await readOptions())
} catch (error) {
  // Never print URL, ticket, request data, or a WebSocket exception that embeds them.
  const reason = error instanceof CheckError ? error.message : "unexpected driver failure"
  process.stderr.write(`Persistent PTY socket check failed: ${reason}\n`)
  process.exit(1)
}
