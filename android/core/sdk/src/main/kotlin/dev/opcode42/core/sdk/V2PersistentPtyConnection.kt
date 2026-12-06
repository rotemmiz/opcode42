package dev.opcode42.core.sdk

import java.io.IOException
import java.util.concurrent.atomic.AtomicBoolean
import java.util.concurrent.atomic.AtomicInteger
import kotlinx.coroutines.CompletableDeferred
import kotlinx.coroutines.channels.Channel
import kotlinx.coroutines.flow.Flow
import kotlinx.coroutines.flow.onEach
import kotlinx.coroutines.flow.receiveAsFlow
import kotlinx.coroutines.withTimeoutOrNull
import kotlinx.serialization.SerializationException
import kotlinx.serialization.json.*
import okhttp3.Response
import okhttp3.WebSocket
import okhttp3.WebSocketListener
import okio.ByteString
import okio.ByteString.Companion.toByteString

data class V2PersistentPtyReplay(
    val requestedOffset: Long,
    val availableOffset: Long,
    val endOffset: Long,
    val truncated: Boolean,
)

class V2PersistentPtyAttachException(val closeCode: Int) :
    IOException("Persistent PTY closed before attachment ($closeCode)")

sealed interface V2PersistentPtyFrame {
    /** Terminal bytes. Keep byte counts and decode UTF-8 across frame boundaries when rendering. */
    class Binary(val bytes: ByteArray) : V2PersistentPtyFrame

    data class Attached(
        val attachmentId: String,
        val inputProtocol: Int,
        val info: V2PersistentPtyInfo,
        val role: V2PersistentPtyRole,
        val generation: Long,
        val replay: V2PersistentPtyReplay,
    ) : V2PersistentPtyFrame

    data class ReplayComplete(val endOffset: Long) : V2PersistentPtyFrame
    data class ControllerChanged(val attachmentId: String?, val generation: Long) : V2PersistentPtyFrame
}

/** Persistent attachment with binary output and ordered text controls. Closing leaves the PTY running. */
class V2PersistentPtyConnection private constructor(
    private val socket: WebSocket,
    private val receive: Channel<V2PersistentPtyFrame>,
    private val controller: AtomicBoolean,
    private val demoted: AtomicBoolean,
    bufferedBytes: AtomicInteger,
    val attachment: V2PersistentPtyFrame.Attached,
) {
    val frames: Flow<V2PersistentPtyFrame> = receive.receiveAsFlow().onEach {
        if (it is V2PersistentPtyFrame.Binary) bufferedBytes.addAndGet(-it.bytes.size)
    }

    val controlsTerminal: Boolean get() = controller.get()
    val lostControl: Boolean get() = demoted.get()

    fun send(bytes: ByteArray): Boolean = controlsTerminal && socket.send(bytes.toByteString())

    fun detach() {
        controller.set(false)
        receive.cancel()
        socket.close(NORMAL_CLOSE, null)
    }

    internal companion object {
        private const val NORMAL_CLOSE = 1000
        private const val ATTACH_TIMEOUT_MS = 15_000L
        private const val FRAME_CAPACITY = 128
        private const val BYTE_CAPACITY = 1_048_576

        suspend fun open(newSocket: (WebSocketListener) -> WebSocket): V2PersistentPtyConnection {
            val attached = CompletableDeferred<V2PersistentPtyFrame.Attached>()
            val frames = Channel<V2PersistentPtyFrame>(FRAME_CAPACITY)
            val bufferedBytes = AtomicInteger()
            val controller = AtomicBoolean()
            val demoted = AtomicBoolean()
            val socket = newSocket(object : WebSocketListener() {
                private var ownId: String? = null
                private var generation = -1L

                override fun onMessage(webSocket: WebSocket, text: String) {
                    val frame = try {
                        decodePersistentPtyControl(text)
                    } catch (e: IllegalArgumentException) {
                        fail(webSocket, IOException("Invalid persistent PTY control frame", e))
                        return
                    } catch (e: NoSuchElementException) {
                        fail(webSocket, IOException("Incomplete persistent PTY control frame", e))
                        return
                    } ?: return
                    when (frame) {
                        is V2PersistentPtyFrame.Attached -> {
                            if (frame.inputProtocol != 0 || ownId != null) {
                                fail(webSocket, IOException("Unexpected persistent PTY attachment"))
                                return
                            }
                            ownId = frame.attachmentId
                            generation = frame.generation
                            controller.set(frame.role == V2PersistentPtyRole.Controller)
                        }
                        is V2PersistentPtyFrame.ControllerChanged -> {
                            if (frame.generation < generation) return
                            generation = frame.generation
                            val controls = ownId != null && ownId == frame.attachmentId
                            if (controller.getAndSet(controls) && !controls) {
                                demoted.set(true)
                                enqueue(webSocket, frame)
                                frames.close()
                                // Released V2 raw input can claim control. Abandon queued
                                // local writes as soon as the server demotes this attachment.
                                webSocket.cancel()
                                return
                            }
                        }
                        else -> Unit
                    }
                    if (enqueue(webSocket, frame) && frame is V2PersistentPtyFrame.Attached) {
                        attached.complete(frame)
                    }
                }

                override fun onMessage(webSocket: WebSocket, bytes: ByteString) {
                    if (bytes.size == 0) return
                    if (bytes.size > BYTE_CAPACITY || bufferedBytes.addAndGet(bytes.size) > BYTE_CAPACITY) {
                        fail(webSocket, IOException("Persistent PTY output exceeded the receive buffer"))
                        return
                    }
                    if (!enqueue(webSocket, V2PersistentPtyFrame.Binary(bytes.toByteArray()))) {
                        bufferedBytes.addAndGet(-bytes.size)
                    }
                }

                override fun onClosing(webSocket: WebSocket, code: Int, reason: String) {
                    controller.set(false)
                    attached.completeExceptionally(V2PersistentPtyAttachException(code))
                    webSocket.close(NORMAL_CLOSE, null)
                }

                override fun onClosed(webSocket: WebSocket, code: Int, reason: String) {
                    controller.set(false)
                    attached.completeExceptionally(IOException("Persistent PTY closed before attachment"))
                    frames.close()
                }

                override fun onFailure(webSocket: WebSocket, t: Throwable, response: Response?) {
                    val failure = response?.takeUnless { it.code == 101 }?.let { HttpException(it.code, null) } ?: t
                    controller.set(false)
                    attached.completeExceptionally(failure)
                    frames.close(failure)
                }

                private fun enqueue(webSocket: WebSocket, frame: V2PersistentPtyFrame): Boolean {
                    val result = frames.trySend(frame)
                    if (result.isFailure && !result.isClosed) {
                        fail(webSocket, IOException("Persistent PTY output exceeded the receive buffer"))
                    }
                    return result.isSuccess
                }

                private fun fail(webSocket: WebSocket, failure: IOException) {
                    controller.set(false)
                    attached.completeExceptionally(failure)
                    frames.close(failure)
                    webSocket.cancel()
                }
            })
            try {
                val frame = withTimeoutOrNull(ATTACH_TIMEOUT_MS) { attached.await() }
                    ?: throw IOException("Persistent PTY attachment timed out")
                return V2PersistentPtyConnection(socket, frames, controller, demoted, bufferedBytes, frame)
            } catch (e: Exception) {
                socket.cancel()
                frames.cancel()
                throw e
            }
        }
    }
}

internal fun decodePersistentPtyControl(text: String): V2PersistentPtyFrame? {
    val frame = Json.parseToJsonElement(text).jsonObject
    return when (frame.string("type")) {
        "attached" -> {
            val role = frame.string("role")
            val replay = frame.getValue("replay").jsonObject
            V2PersistentPtyFrame.Attached(
                attachmentId = frame.string("attachmentID"),
                inputProtocol = frame.getValue("inputProtocol").jsonPrimitive.int,
                info = frame.getValue("info").jsonObject.decodePersistentPty(),
                role = V2PersistentPtyRole.entries.firstOrNull { it.wire == role }
                    ?: throw SerializationException("Unknown persistent PTY role"),
                generation = frame.getValue("generation").jsonPrimitive.long,
                replay = V2PersistentPtyReplay(
                    requestedOffset = replay.getValue("requestedOffset").jsonPrimitive.long,
                    availableOffset = replay.getValue("availableOffset").jsonPrimitive.long,
                    endOffset = replay.getValue("endOffset").jsonPrimitive.long,
                    truncated = replay.getValue("truncated").jsonPrimitive.boolean,
                ),
            )
        }
        "replay_complete" -> V2PersistentPtyFrame.ReplayComplete(frame.getValue("endOffset").jsonPrimitive.long)
        "controller_changed" -> V2PersistentPtyFrame.ControllerChanged(
            frame.optionalString("attachmentID"), frame.getValue("generation").jsonPrimitive.long,
        )
        else -> null
    }
}
