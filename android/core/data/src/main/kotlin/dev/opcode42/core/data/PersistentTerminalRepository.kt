package dev.opcode42.core.data

import dev.opcode42.core.sdk.HttpException
import dev.opcode42.core.sdk.Opcode42Client
import dev.opcode42.core.sdk.ServerRequestTarget
import dev.opcode42.core.sdk.V2PersistentPtyClient
import dev.opcode42.core.sdk.V2PersistentPtyAttachException
import dev.opcode42.core.sdk.V2PersistentPtyInfo
import dev.opcode42.core.sdk.V2PersistentPtyRole
import javax.inject.Inject
import javax.inject.Singleton
import kotlinx.coroutines.NonCancellable
import kotlinx.coroutines.sync.Mutex
import kotlinx.coroutines.sync.withLock
import kotlinx.coroutines.withContext

class PersistentTerminalSession internal constructor(
    internal val target: ServerRequestTarget,
    val info: V2PersistentPtyInfo,
)

@Singleton
class PersistentTerminalRepository @Inject constructor(
    private val client: Opcode42Client,
    private val persistent: V2PersistentPtyClient,
) {
    private val creation = Mutex()

    suspend fun findOrCreate(sessionId: String, identity: Any): Result<PersistentTerminalSession> = resultOf {
        val target = client.v2.target()
        check(target.identity === identity) { "The terminal's server changed." }
        creation.withLock {
            val session = client.v2.session(target, sessionId)
            check(session.id == sessionId) { "The terminal's session changed." }
            val directory = checkNotNull(session.directory) { "The session has no workspace." }
            val existing = persistent.list(target, sessionId).filter { it.sessionId == sessionId }
            val terminal = existing.firstOrNull { it.status == "running" } ?: existing.firstOrNull()
                ?: withContext(NonCancellable) {
                    // Finish creation before a subsequent open lists the session's terminals.
                    persistent.create(target, sessionId, directory, title = "Persistent terminal")
                }
            check(terminal.sessionId == sessionId) { "The terminal's session changed." }
            PersistentTerminalSession(target, terminal)
        }
    }

    suspend fun attach(
        terminal: PersistentTerminalSession,
        cursor: Long?,
        takeover: Boolean,
        observerOnly: Boolean,
    ) = resultOf {
        val role = if (observerOnly) V2PersistentPtyRole.Observer else V2PersistentPtyRole.Controller
        try {
            persistent.attach(terminal.target, terminal.info.id, cursor, role = role, takeover = takeover)
        } catch (error: V2PersistentPtyAttachException) {
            // The released server rejects a competing controller with 4404. Retry with
            // a fresh observer ticket without interrupting the existing controller.
            if (takeover || observerOnly || error.closeCode != 4404) throw error
            persistent.attach(terminal.target, terminal.info.id, cursor, role = V2PersistentPtyRole.Observer)
        }
    }

    suspend fun details(terminal: PersistentTerminalSession): Result<V2PersistentPtyInfo?> = resultOf {
        try {
            persistent.get(terminal.target, terminal.info.id)
        } catch (error: HttpException) {
            if (error.code == 404) null else throw error
        }
    }

    suspend fun resize(terminal: PersistentTerminalSession, rows: Int, cols: Int, attachmentId: String) = resultOf {
        persistent.resize(terminal.target, terminal.info.id, rows, cols, attachmentId)
    }

    suspend fun close(terminal: PersistentTerminalSession): Result<Unit> = resultOf {
        try {
            persistent.remove(terminal.target, terminal.info.id)
        } catch (error: HttpException) {
            if (error.code != 404) throw error
        }
    }
}
