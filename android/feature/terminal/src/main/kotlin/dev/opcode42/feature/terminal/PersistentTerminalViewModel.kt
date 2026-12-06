package dev.opcode42.feature.terminal

import android.util.Log
import androidx.compose.runtime.getValue
import androidx.compose.runtime.mutableIntStateOf
import androidx.compose.runtime.setValue
import androidx.lifecycle.SavedStateHandle
import androidx.lifecycle.ViewModel
import androidx.lifecycle.viewModelScope
import dagger.hilt.android.lifecycle.HiltViewModel
import dev.opcode42.core.data.PersistentTerminalRepository
import dev.opcode42.core.data.PersistentTerminalSession
import dev.opcode42.core.data.toUserMessage
import dev.opcode42.core.network.ActiveConnectionProvider
import dev.opcode42.core.sdk.V2PersistentPtyConnection
import dev.opcode42.core.sdk.V2PersistentPtyFrame
import dev.opcode42.core.sdk.V2PersistentPtyInfo
import dev.opcode42.core.sdk.V2PersistentPtyRole
import java.io.IOException
import javax.inject.Inject
import kotlinx.coroutines.CancellationException
import kotlinx.coroutines.Job
import kotlinx.coroutines.flow.MutableStateFlow
import kotlinx.coroutines.flow.asStateFlow
import kotlinx.coroutines.launch

internal data class PersistentTerminalStatus(
    val message: String,
    val controller: Boolean = false,
    val observer: Boolean = false,
    val canReconnect: Boolean = false,
    val canClose: Boolean = false,
)

@HiltViewModel
class PersistentTerminalViewModel @Inject constructor(
    savedState: SavedStateHandle,
    private val repository: PersistentTerminalRepository,
    private val activeConnection: ActiveConnectionProvider,
) : ViewModel() {
    private val sessionId = checkNotNull(savedState.get<String>("sessionId"))
    private val endpoint = activeConnection.active?.generation
    private val output = PersistentTerminalOutput()
    private var terminal: PersistentTerminalSession? = null
    private var connection: V2PersistentPtyConnection? = null
    private var connectionJob: Job? = null
    private var resizeJob: Job? = null
    private var attempt: Any? = null
    private var viewport: Pair<Int, Int>? = null
    private var foreground = false
    private var preferObserver = false
    private var closing = false

    private val _status = MutableStateFlow(PersistentTerminalStatus("Connecting…"))
    internal val status = _status.asStateFlow()
    var revision by mutableIntStateOf(0)
        private set
    val lines: List<String> get() = output.lines()

    init {
        viewModelScope.launch {
            activeConnection.activeFlow.collect { active ->
                if (active?.generation !== activeConnection.active?.generation) return@collect
                if (active?.generation !== endpoint || active?.persistentPty != true) {
                    detach()
                    preferObserver = false
                    terminal = null
                    output.reset()
                    revision++
                    _status.value = PersistentTerminalStatus("Persistent terminal is unavailable on this connection.")
                }
            }
        }
    }

    internal fun resume() {
        foreground = true
        if (connectionJob?.isActive != true && !closing) open()
    }

    internal fun pause() {
        foreground = false
        detach()
    }

    internal fun reconnect() = open()

    internal fun takeControl() {
        if (_status.value.observer) open(takeover = true)
    }

    private fun open(takeover: Boolean = false) {
        val active = activeConnection.active
        val identity = endpoint
        if (!foreground || closing || identity == null || active?.generation !== identity || active.persistentPty != true) {
            _status.value = PersistentTerminalStatus("Persistent terminal is unavailable on this connection.")
            return
        }
        detach()
        val token = Any()
        attempt = token
        _status.value = PersistentTerminalStatus("Connecting…")
        connectionJob = viewModelScope.launch {
            var subscribed: V2PersistentPtyConnection? = null
            try {
                val known = terminal
                val shell = known ?: repository.findOrCreate(sessionId, identity).getOrThrow().also { terminal = it }
                val info = if (known == null) shell.info else repository.details(shell).getOrThrow()
                if (info == null || info.status == "exited") {
                    showDetached(info)
                    return@launch
                }
                val link = repository.attach(
                    shell, output.nextOffset, takeover, observerOnly = preferObserver && !takeover,
                ).getOrThrow()
                subscribed = link
                connection = link
                link.frames.collect { frame ->
                    when (frame) {
                        is V2PersistentPtyFrame.Attached -> {
                            output.beginReplay(frame.replay)
                            revision++
                            preferObserver = frame.role == V2PersistentPtyRole.Observer
                            showConnected(!preferObserver)
                        }
                        is V2PersistentPtyFrame.Binary -> {
                            output.append(frame.bytes)
                            revision++
                        }
                        is V2PersistentPtyFrame.ReplayComplete -> {
                            if (output.nextOffset != frame.endOffset) {
                                output.reset()
                                revision++
                                throw IOException("Persistent terminal replay offset changed")
                            }
                            sendViewport()
                        }
                        is V2PersistentPtyFrame.ControllerChanged -> {
                            showConnected(frame.attachmentId == link.attachment.attachmentId)
                            sendViewport()
                        }
                    }
                }
                if (link.lostControl && attempt === token && foreground) {
                    preferObserver = true
                    viewModelScope.launch {
                        if (attempt === token && foreground) open()
                    }
                } else {
                    showDetached(repository.details(shell).getOrThrow())
                }
            } catch (error: CancellationException) {
                throw error
            } catch (error: Exception) {
                if (attempt === token) {
                    Log.w("PersistentTerminal", "Attachment failed", error)
                    _status.value = PersistentTerminalStatus(error.toUserMessage(), canReconnect = true)
                }
            } finally {
                subscribed?.detach()
                if (attempt === token) {
                    connection = null
                    resizeJob?.cancel()
                    resizeJob = null
                }
            }
        }
    }

    private fun showConnected(controller: Boolean) {
        _status.value = PersistentTerminalStatus(
            message = if (controller) "Connected · controlling" else "Connected · read only",
            controller = controller,
            observer = !controller,
            canReconnect = true,
            canClose = controller,
        )
    }

    private fun showDetached(info: V2PersistentPtyInfo?) {
        _status.value = when {
            info == null -> {
                terminal = null
                output.reset()
                revision++
                PersistentTerminalStatus("The persistent shell was removed.", canReconnect = true)
            }
            info.status == "exited" -> PersistentTerminalStatus(
                info.exitCode?.let { "Shell exited with code $it" } ?: "Shell exited", canClose = true,
            )
            else -> PersistentTerminalStatus("Disconnected", canReconnect = true)
        }
    }

    internal fun send(text: String): Boolean = connection?.send(text.toByteArray(Charsets.UTF_8)) == true

    internal fun resize(rows: Int, cols: Int) {
        val size = rows to cols
        if (rows <= 0 || cols <= 0 || viewport == size) return
        viewport = size
        sendViewport()
    }

    private fun sendViewport() {
        val link = connection ?: return
        val shell = terminal ?: return
        if (!link.controlsTerminal || resizeJob?.isActive == true) return
        resizeJob = viewModelScope.launch {
            var sent: Pair<Int, Int>? = null
            while (connection === link && link.controlsTerminal && viewport != sent) {
                val size = viewport ?: break
                repository.resize(shell, size.first, size.second, link.attachment.attachmentId)
                    .onFailure { Log.w("PersistentTerminal", "Could not resize attachment", it) }
                sent = size
            }
        }
    }

    internal fun closeShell(onClosed: () -> Unit) {
        val shell = terminal ?: return
        val status = _status.value
        if (!status.canClose || closing || (status.controller && connection?.controlsTerminal != true)) return
        closing = true
        detach()
        _status.value = PersistentTerminalStatus("Closing…")
        viewModelScope.launch {
            try {
                repository.close(shell).onSuccess {
                    terminal = null
                    output.reset()
                    revision++
                    onClosed()
                }.onFailure {
                    _status.value = PersistentTerminalStatus(it.toUserMessage(), canReconnect = true)
                }
            } finally {
                closing = false
            }
        }
    }

    private fun detach() {
        attempt = null
        connection?.detach()
        connection = null
        connectionJob?.cancel()
        connectionJob = null
        resizeJob?.cancel()
        resizeJob = null
    }

    override fun onCleared() {
        detach()
        super.onCleared()
    }
}
