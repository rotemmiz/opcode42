package dev.opcode42.core.store

import dev.opcode42.core.model.FormInfo
import dev.opcode42.core.model.Message
import dev.opcode42.core.model.ModelRef
import dev.opcode42.core.model.Part
import dev.opcode42.core.model.PermissionRequest
import dev.opcode42.core.model.Project
import dev.opcode42.core.model.QuestionRequest
import dev.opcode42.core.model.Session
import dev.opcode42.core.model.SessionBrowseFilter
import dev.opcode42.core.model.SessionInboxItem
import dev.opcode42.core.model.SnapshotFileDiff

/** Top-level immutable application state — mirrors GlobalStore + TUI sync store. */
data class AppState(
    val connectionIdentity: Any? = null,
    /** All known sessions, sorted by ID (lexicographically monotonic). */
    val sessions: List<Session> = emptyList(),

    /** sessionID → sorted message list */
    val messages: Map<String, List<Message>> = emptyMap(),

    /** messageID → sorted part list */
    val parts: Map<String, List<Part>> = emptyMap(),

    /** sessionID → pending permission requests */
    val permissions: Map<String, List<PermissionRequest>> = emptyMap(),
    val forms: Map<String, List<FormInfo>> = emptyMap(),

    /** sessionID → pending question requests */
    val questions: Map<String, List<QuestionRequest>> = emptyMap(),

    /** sessionID → status string ("running" | "idle" | etc.) */
    val sessionStatus: Map<String, String> = emptyMap(),

    /** sessionID → retry attempt count when the status is "retry" (null otherwise or when the
     *  server omits it). Carried from the `session.status` event's nested `status.attempt` field. */
    val retryAttempts: Map<String, Int?> = emptyMap(),
    val completedTurns: Map<String, Long> = emptyMap(),
    val turnErrors: Map<String, String> = emptyMap(),
    val inbox: Map<String, List<SessionInboxItem>> = emptyMap(),

    /** sessionID → list of optimistic (un-confirmed) messages awaiting server echo */
    val optimisticMessages: Map<String, List<OptimisticMessage>> = emptyMap(),

    val connectionState: ConnectionState = ConnectionState.Disconnected,

    /** messageID → diff file list loaded from /session/{id}/diff */
    val diffs: Map<String, List<SnapshotFileDiff>> = emptyMap(),

    val projects: List<Project> = emptyList(),
    val catalogRevision: Long = 0L,
    val sessionSelections: Map<String, SessionSelection> = emptyMap(),
    val listedSessionIds: Set<String> = emptySet(),
    val sessionBrowseFilter: SessionBrowseFilter? = null,
    val sessionCursor: String? = null,
    val revertRevisions: Map<String, Long> = emptyMap(),
    val historyEpochs: Map<String, Long> = emptyMap(),
    val historyCursors: Map<String, String?> = emptyMap(),
)

/** Latest option events, including events for sessions whose detail is still loading. */
data class SessionSelection(
    val agent: String? = null,
    val model: ModelRef? = null,
    val agentRevision: Long = 0,
    val modelRevision: Long = 0,
)

fun Session.withSelectionEvents(previous: SessionSelection?, latest: SessionSelection?): Session {
    if (latest == null || latest == previous) return this
    return copy(
        agent = if (latest.agentRevision != (previous?.agentRevision ?: 0L)) latest.agent else agent,
        model = if (latest.modelRevision != (previous?.modelRevision ?: 0L)) latest.model else model,
    )
}

data class OptimisticMessage(
    val id: String,
    val sessionID: String,
    val text: String,
    val confirmed: Boolean = false,
)

sealed class ConnectionState {
    data object Disconnected : ConnectionState()
    data object Connecting : ConnectionState()
    data object Connected : ConnectionState()
    data class Failed(val cause: Throwable? = null) : ConnectionState()
}
