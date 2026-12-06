package dev.opcode42.core.data

import dev.opcode42.core.sdk.HttpException
import dev.opcode42.core.sdk.Opcode42Client
import dev.opcode42.core.sdk.ServerRequestTarget
import dev.opcode42.core.sdk.V2PtyConnection
import dev.opcode42.core.sdk.V2PtyInfo
import javax.inject.Inject
import kotlinx.coroutines.CoroutineScope
import kotlinx.coroutines.Dispatchers
import kotlinx.coroutines.SupervisorJob
import kotlinx.coroutines.launch
import javax.inject.Singleton

/** Remote shell and its captured endpoint. A server switch cannot retarget its ID. */
class TerminalSession internal constructor(
    internal val target: ServerRequestTarget,
    val info: V2PtyInfo,
)

interface TerminalRepository {
    suspend fun create(directory: String, connectionIdentity: Any): Result<TerminalSession>
    suspend fun connect(terminal: TerminalSession, cursor: Long?): Result<V2PtyConnection>
    suspend fun details(terminal: TerminalSession): Result<V2PtyInfo?>
    suspend fun resize(terminal: TerminalSession, rows: Int, cols: Int): Result<Unit>
    suspend fun close(terminal: TerminalSession): Result<Unit>
    fun closeWhenUnused(terminal: TerminalSession)
}

@Singleton
class DefaultTerminalRepository @Inject constructor(
    private val client: Opcode42Client,
) : TerminalRepository {
    private val cleanup = CoroutineScope(SupervisorJob() + Dispatchers.IO)

    override suspend fun create(directory: String, connectionIdentity: Any): Result<TerminalSession> = resultOf {
        val target = client.v2.target()
        check(target.identity === connectionIdentity) { "The terminal's server changed." }
        TerminalSession(target, client.v2.pty.create(target, directory))
    }

    override suspend fun connect(terminal: TerminalSession, cursor: Long?): Result<V2PtyConnection> =
        resultOf { client.v2.pty.connect(terminal.target, terminal.info.id, terminal.info.directory, cursor) }

    override suspend fun details(terminal: TerminalSession): Result<V2PtyInfo?> = resultOf {
        try {
            client.v2.pty.get(terminal.target, terminal.info.id, terminal.info.directory)
        } catch (error: HttpException) {
            if (error.code == 404) null else throw error
        }
    }

    override suspend fun resize(terminal: TerminalSession, rows: Int, cols: Int): Result<Unit> = resultOf {
        client.v2.pty.resize(terminal.target, terminal.info.id, rows, cols, terminal.info.directory)
        Unit
    }

    override suspend fun close(terminal: TerminalSession): Result<Unit> = resultOf {
        try {
            client.v2.pty.remove(terminal.target, terminal.info.id, terminal.info.directory)
        } catch (error: HttpException) {
            if (error.code != 404) throw error
        }
    }
    override fun closeWhenUnused(terminal: TerminalSession) {
        cleanup.launch { close(terminal) }
    }

}
