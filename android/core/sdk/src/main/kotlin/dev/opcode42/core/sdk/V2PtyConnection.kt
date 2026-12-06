package dev.opcode42.core.sdk

import java.io.IOException
import java.util.concurrent.atomic.AtomicInteger
import kotlinx.coroutines.CompletableDeferred
import kotlinx.coroutines.channels.Channel
import kotlinx.coroutines.flow.Flow
import kotlinx.coroutines.flow.onEach
import kotlinx.coroutines.flow.receiveAsFlow
import kotlinx.coroutines.withTimeoutOrNull
import kotlinx.serialization.SerializationException
import kotlinx.serialization.json.Json
import kotlinx.serialization.json.JsonObject
import kotlinx.serialization.json.JsonPrimitive
import kotlinx.serialization.json.longOrNull
import okhttp3.Response
import okhttp3.WebSocket
import okhttp3.WebSocketListener
import okio.ByteString
import okio.ByteString.Companion.toByteString

sealed interface V2PtyFrame {
    data class Text(val text: String) : V2PtyFrame

    /** Absolute UTF-16 offset after the preceding replay text. */
    data class Cursor(val offset: Long) : V2PtyFrame
}

/** A standard V2 terminal stream. The replay cursor and text arrive in socket order. */
class V2PtyConnection private constructor(
    private val socket: WebSocket,
    private val receive: Channel<V2PtyFrame>,
    bufferedUnits: AtomicInteger,
) {
    val frames: Flow<V2PtyFrame> = receive.receiveAsFlow().onEach {
        bufferedUnits.addAndGet(-it.bufferUnits())
    }

    fun send(bytes: ByteArray): Boolean = socket.send(bytes.toByteString())

    fun close() {
        receive.cancel()
        socket.close(NORMAL_CLOSE, null)
    }

    internal companion object {
        private const val OPEN_TIMEOUT_MS = 15_000L
        private const val NORMAL_CLOSE = 1000
        private const val FRAME_CAPACITY = 128
        private const val TEXT_CAPACITY = 1_048_576

        suspend fun open(
            timeoutMillis: Long = OPEN_TIMEOUT_MS,
            newSocket: (WebSocketListener) -> WebSocket,
        ): V2PtyConnection {
            val opened = CompletableDeferred<Unit>()
            val frames = Channel<V2PtyFrame>(FRAME_CAPACITY)
            val bufferedUnits = AtomicInteger()
            val socket = newSocket(object : WebSocketListener() {
                override fun onOpen(webSocket: WebSocket, response: Response) {
                    opened.complete(Unit)
                }

                override fun onMessage(webSocket: WebSocket, text: String) {
                    if (text.isNotEmpty()) enqueue(webSocket, V2PtyFrame.Text(text))
                }

                override fun onMessage(webSocket: WebSocket, bytes: ByteString) {
                    decodeV2PtyCursor(bytes)?.let { enqueue(webSocket, V2PtyFrame.Cursor(it)) }
                }

                override fun onClosing(webSocket: WebSocket, code: Int, reason: String) {
                    webSocket.close(NORMAL_CLOSE, null)
                }

                override fun onClosed(webSocket: WebSocket, code: Int, reason: String) {
                    frames.close()
                }

                override fun onFailure(webSocket: WebSocket, t: Throwable, response: Response?) {
                    val failure = response?.takeUnless { it.code == 101 }?.let { HttpException(it.code, null) } ?: t
                    opened.completeExceptionally(failure)
                    frames.close(failure)
                }

                private fun enqueue(webSocket: WebSocket, frame: V2PtyFrame) {
                    val units = frame.bufferUnits()
                    if (units <= TEXT_CAPACITY && bufferedUnits.addAndGet(units) <= TEXT_CAPACITY) {
                        val sent = frames.trySend(frame)
                        if (sent.isSuccess) return
                        bufferedUnits.addAndGet(-units)
                        if (sent.isClosed) return
                    } else if (units <= TEXT_CAPACITY) {
                        bufferedUnits.addAndGet(-units)
                    }
                    // Drain frames already accepted in order, then let the caller replay from
                    // its last applied cursor instead of silently skipping terminal output.
                    frames.close(IOException("PTY output exceeded the receive buffer"))
                    webSocket.cancel()
                }
            })
            try {
                withTimeoutOrNull(timeoutMillis) { opened.await() }
                    ?: throw IOException("PTY WebSocket upgrade timed out")
                return V2PtyConnection(socket, frames, bufferedUnits)
            } catch (e: Exception) {
                socket.cancel()
                frames.cancel()
                throw e
            }
        }
    }
}

private fun V2PtyFrame.bufferUnits(): Int = (this as? V2PtyFrame.Text)?.text?.length ?: 0

internal fun decodeV2PtyCursor(bytes: ByteString): Long? {
    if (bytes.size <= 1 || bytes[0] != 0.toByte()) return null
    val control = try {
        Json.parseToJsonElement(bytes.substring(1).utf8()) as? JsonObject
    } catch (_: SerializationException) {
        null
    }
    val cursor = control?.get("cursor") as? JsonPrimitive ?: return null
    return cursor.takeUnless { it.isString }?.longOrNull?.takeIf { it >= 0 }
}
