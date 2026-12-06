package dev.opcode42.feature.terminal

import android.os.SystemClock
import android.util.Log
import androidx.compose.runtime.getValue
import androidx.compose.runtime.mutableStateOf
import androidx.compose.runtime.setValue
import androidx.lifecycle.ViewModel
import androidx.lifecycle.viewModelScope
import dagger.hilt.android.lifecycle.HiltViewModel
import dev.opcode42.core.data.TerminalRepository
import dev.opcode42.core.data.TerminalSession
import dev.opcode42.core.data.toUserMessage
import dev.opcode42.core.sdk.TerminalEmulator
import dev.opcode42.core.sdk.V2PtyConnection
import dev.opcode42.core.sdk.V2PtyFrame
import dev.opcode42.feature.connections.ServerConnectionManager
import javax.inject.Inject
import kotlinx.coroutines.CancellationException
import kotlinx.coroutines.Job
import kotlinx.coroutines.NonCancellable
import kotlinx.coroutines.currentCoroutineContext
import kotlinx.coroutines.withContext
import kotlinx.coroutines.delay
import kotlinx.coroutines.flow.MutableStateFlow
import kotlinx.coroutines.flow.StateFlow
import kotlinx.coroutines.flow.asStateFlow
import kotlinx.coroutines.launch

data class TerminalStatus(
    val message: String,
    val connected: Boolean = false,
    val canReconnect: Boolean = false,
    val canClose: Boolean = false,
)

@HiltViewModel
class TerminalViewModel @Inject constructor(
    private val terminalRepo: TerminalRepository,
    private val connectionManager: ServerConnectionManager,
) : ViewModel() {
    private var terminal: TerminalSession? = null
    private var endpointIdentity: Any? = null
    private var directory: String? = null
    private var socket: V2PtyConnection? = null
    private var connectJob: Job? = null
    private var resizeJob: Job? = null
    private var viewport: Pair<Int, Int>? = null
    private var attachRevision = 0L
    private var acknowledgedViewport: Pair<Long, Pair<Int, Int>>? = null
    private var lastCursor: Long? = null
    private val emulator = TerminalEmulator()

    var revision by mutableStateOf(0L)
        private set

    val lines: List<String>
        get() {
            @Suppress("UNUSED_EXPRESSION") revision
            return emulator.render()
        }

    private val _status = MutableStateFlow(TerminalStatus("Connecting…"))
    val status: StateFlow<TerminalStatus> = _status.asStateFlow()

    init {
        viewModelScope.launch {
            connectionManager.activeFlow.collect {
                val identity = endpointIdentity ?: return@collect
                if (connectionManager.active?.generation === identity) return@collect
                connectJob?.cancel()
                resizeJob?.cancel()
                socket?.close()
                terminal?.let(terminalRepo::closeWhenUnused)
                terminal = null
                lastCursor = null
                emulator.clear()
                revision++
                _status.value = TerminalStatus("The terminal’s server changed.")
            }
        }
    }

    fun connect(directory: String) {
        if (this.directory == directory) return
        val endpoint = connectionManager.active?.generation ?: run {
            _status.value = TerminalStatus("Connect to a server to open a terminal.")
            return
        }
        connectJob?.cancel()
        resizeJob?.cancel()
        socket?.close()
        terminal?.let(terminalRepo::closeWhenUnused)
        terminal = null
        acknowledgedViewport = null
        lastCursor = null
        emulator.clear()
        revision++
        this.directory = directory
        endpointIdentity = endpoint
        startConnection(directory, endpoint)
    }

    fun reconnect() {
        val directory = this.directory ?: return
        val endpoint = endpointIdentity ?: return
        if (connectionManager.active?.generation !== endpoint || !_status.value.canReconnect) return
        connectJob?.cancel()
        socket?.close()
        startConnection(directory, endpoint)
    }

    private fun startConnection(directory: String, identity: Any) {
        _status.value = TerminalStatus("Connecting…")
        connectJob = viewModelScope.launch {
            try {
                val shell = terminal ?: createTerminal(directory, identity)
                var failed = 0
                while (connectionManager.active?.generation === identity) {
                    val subscribed = terminalRepo.connect(shell, lastCursor)
                    if (subscribed.isSuccess) {
                        val connection = subscribed.getOrThrow()
                        socket = connection
                        attachRevision++
                        sendResize()
                        val openedAt = SystemClock.elapsedRealtime()
                        val replay = StringBuilder()
                        _status.value = TerminalStatus("Connected", connected = true, canReconnect = true, canClose = true)
                        try {
                            connection.frames.collect { frame ->
                                when (frame) {
                                    is V2PtyFrame.Cursor -> {
                                        if (replay.isNotEmpty()) appendOutput(replay.toString())
                                        replay.clear()
                                        lastCursor = frame.offset
                                    }
                                    is V2PtyFrame.Text -> {
                                        if (lastCursor == null) {
                                            replay.append(frame.text)
                                        } else {
                                            appendOutput(frame.text)
                                        }
                                    }
                                }
                            }
                        } catch (error: CancellationException) {
                            throw error
                        } catch (error: Exception) {
                            Log.w("TerminalVM", "Socket disconnected", error)
                        } finally {
                            connection.close()
                            if (socket === connection) socket = null
                        }
                        failed = if (SystemClock.elapsedRealtime() - openedAt >= 2_000) 0 else failed + 1
                    } else {
                        failed++
                    }
                    val details = terminalRepo.details(shell)
                    if (details.isSuccess && details.getOrNull()?.status != "running") {
                        val exit = details.getOrNull()?.exitCode
                        _status.value = TerminalStatus(
                            exit?.let { "Shell exited with code $it" } ?: "Shell exited",
                            canClose = details.getOrNull() != null,
                        )
                        return@launch
                    }
                    if (failed >= 4) {
                        _status.value = TerminalStatus("Terminal disconnected", canReconnect = true, canClose = true)
                        return@launch
                    }
                    _status.value = TerminalStatus("Reconnecting…", canClose = true)
                    delay(250L shl failed)
                }
            } catch (error: CancellationException) {
                throw error
            } catch (error: Exception) {
                Log.w("TerminalVM", "Could not connect to terminal", error)
                _status.value = TerminalStatus(error.toUserMessage(), canReconnect = terminal != null, canClose = terminal != null)
            }
        }
    }

    private suspend fun createTerminal(directory: String, identity: Any): TerminalSession {
        val owner = currentCoroutineContext()[Job]
        return withContext(NonCancellable) {
            val created = terminalRepo.create(directory, identity).getOrThrow()
            if (owner?.isActive != true || connectionManager.active?.generation !== identity) {
                terminalRepo.closeWhenUnused(created)
                throw CancellationException("The terminal route closed")
            }
            terminal = created
            created
        }
    }

    private fun appendOutput(text: String) {
        emulator.feed(text)
        lastCursor = lastCursor?.plus(text.length)
        revision++
    }

    fun sendInput(text: String): Boolean =
        socket?.send(text.toByteArray(Charsets.UTF_8)) == true

    fun resize(rows: Int, cols: Int) {
        if (rows <= 0 || cols <= 0) return
        val size = rows to cols
        if (size == viewport) return
        viewport = size
        sendResize()
    }

    private fun sendResize() {
        val shell = terminal ?: return
        if (resizeJob?.isActive == true) return
        resizeJob = viewModelScope.launch {
            while (terminal === shell) {
                val size = viewport ?: break
                val wanted = attachRevision to size
                if (acknowledgedViewport == wanted) break
                val result = terminalRepo.resize(shell, size.first, size.second)
                if (result.isSuccess) {
                    acknowledgedViewport = wanted
                } else {
                    Log.w("TerminalVM", "Could not resize terminal", result.exceptionOrNull())
                    if (wanted == (attachRevision to viewport)) break
                }
            }
        }
    }

    fun closeShell(onClosed: () -> Unit) {
        val shell = terminal ?: return
        if (!_status.value.canClose) return
        _status.value = TerminalStatus("Closing…")
        connectJob?.cancel()
        resizeJob?.cancel()
        socket?.close()
        viewModelScope.launch {
            terminalRepo.close(shell).onSuccess {
                terminal = null
                onClosed()
            }.onFailure {
                _status.value = TerminalStatus(it.toUserMessage(), canReconnect = true, canClose = true)
            }
        }
    }

    override fun onCleared() {
        socket?.close()
        terminal?.let(terminalRepo::closeWhenUnused)
        super.onCleared()
    }
}
