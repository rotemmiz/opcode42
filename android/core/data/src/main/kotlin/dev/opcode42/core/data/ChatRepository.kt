package dev.opcode42.core.data

import dev.opcode42.core.model.AgentInfo
import dev.opcode42.core.model.AppEvent
import dev.opcode42.core.model.CommandInfo
import dev.opcode42.core.model.FilePartInput
import dev.opcode42.core.model.FormInfo
import dev.opcode42.core.model.Message
import dev.opcode42.core.model.ModelRef
import dev.opcode42.core.model.Part
import dev.opcode42.core.model.PermissionRequest
import dev.opcode42.core.model.ProvidersResponse
import dev.opcode42.core.model.PromptDelivery
import dev.opcode42.core.model.Session
import dev.opcode42.core.model.ServerFileSuggestion
import dev.opcode42.core.model.SessionInboxItem
import dev.opcode42.core.model.SnapshotFileDiff
import dev.opcode42.core.model.ToolPart
import dev.opcode42.core.model.VcsInfo
import dev.opcode42.core.model.mergeV2Messages
import dev.opcode42.core.sdk.Opcode42Client
import dev.opcode42.core.sdk.HttpException
import dev.opcode42.core.sdk.ServerRequestTarget
import dev.opcode42.core.sdk.V2FileType
import dev.opcode42.core.store.AppStore
import dev.opcode42.core.store.ConnectionState
import dev.opcode42.core.store.OptimisticMessage
import dev.opcode42.core.store.SessionSelection
import dev.opcode42.core.store.withSelectionEvents
import dev.opcode42.core.store.reduce
import kotlinx.coroutines.CancellationException
import kotlinx.coroutines.NonCancellable
import kotlinx.coroutines.withContext
import kotlinx.coroutines.withTimeoutOrNull
import kotlinx.coroutines.flow.Flow
import kotlinx.coroutines.flow.distinctUntilChanged
import kotlinx.coroutines.flow.map
import java.io.IOException
import java.util.UUID
import javax.inject.Inject
import javax.inject.Singleton

/** Everything one chat screen renders, projected from app state without leaking the store. */
data class ChatSnapshot(
    val session: Session? = null,
    val messages: List<Message> = emptyList(),
    val parts: Map<String, List<Part>> = emptyMap(),
    val optimistic: List<OptimisticMessage> = emptyList(),
    val permissions: List<PermissionRequest> = emptyList(),
    val forms: List<FormInfo> = emptyList(),
    val status: String = "idle",
    val retryAttempt: Int? = null,
    val hasOlderMessages: Boolean = false,
    val completedTurns: Long = 0L,
    val turnError: String? = null,
    val inbox: List<SessionInboxItem> = emptyList(),
    val connectionIdentity: Any? = null,
    val historyRevision: Long = 0L,
)

/**
 * Data-layer owner of a chat session's messages, parts, diffs, and the prompt-send path.
 * Owns the optimistic-send add/rollback and the idempotent diff fetch that previously lived in
 * `ChatViewModel`. Reads are projected from the [AppStore]; the SSE stream feeds the same store.
 */
interface ChatRepository {
    /** Reactive view of one session's chat state. */
    fun observe(sessionId: String): Flow<ChatSnapshot>

    /** Global connection state — the UI reloads messages on each (re)connect. */
    val connectionState: Flow<ConnectionState>

    suspend fun loadMessages(sessionId: String, directory: String?, older: Boolean = false): Result<Unit>

    suspend fun refreshSessionStatus(sessionId: String, directory: String?): Result<Unit>
    suspend fun refreshInbox(sessionId: String): Result<Unit>
    suspend fun updateInboxDelivery(sessionId: String, inboxId: String, delivery: PromptDelivery): Result<Unit>
    suspend fun cancelInboxItem(sessionId: String, inboxId: String): Result<Unit>

    /** D1 — Fetch a subagent (child) session's message transcript and cache it for inline
     *  display in a SubAgentBlock. Returns the messages so the caller (ChatViewModel) can
     *  publish them into [childSessionMessages]. */
    suspend fun loadChildMessages(childSessionId: String): List<Message>

    /** Optimistically post [text], rolling the optimistic bubble back if the request fails. */
    suspend fun send(
        sessionId: String,
        text: String,
        directory: String?,
        attachments: List<FilePartInput>,
        model: ModelRef?,
        agent: String?,
        requestId: String = "msg_${UUID.randomUUID().toString().replace("-", "")}",
        delivery: PromptDelivery = PromptDelivery.Steer,
    ): Result<Unit>

    suspend fun turnDiff(sessionId: String, userMessageId: String): Result<List<SnapshotFileDiff>>

    suspend fun searchFiles(query: String, directory: String?): Result<List<ServerFileSuggestion>>

    /** Current VCS branch info for [directory] — for the chat header. Failure (no `/vcs`) is a normal result. */
    suspend fun vcsInfo(directory: String): Result<VcsInfo>

    /** Working-tree changes for [directory] (the daemon's `git status`) — the CHANGES pane's
     *  net file list. Failure (no `/vcs`) is a normal result the caller treats as "no changes". */
    suspend fun vcsStatus(directory: String): Result<List<SnapshotFileDiff>>

    /** Working-tree changes for [directory] *with patches* (`/vcs/diff`) — the source the
     *  diff viewer renders. Heavier than [vcsStatus]; fetched lazily when a CHANGES row is tapped. */
    suspend fun vcsDiff(directory: String): Result<List<SnapshotFileDiff>>

    suspend fun listCommands(identity: Any?, directory: String?): Result<List<CommandInfo>>
    val catalogRevision: Flow<Long>
    suspend fun invalidateCatalog(revision: Long): Result<Unit>
    suspend fun listProviders(directory: String?): Result<ProvidersResponse>
    suspend fun listAgents(directory: String?): Result<List<AgentInfo>>
    suspend fun runCommand(
        identity: Any?, sessionId: String, name: String, arguments: String, attachments: List<FilePartInput>,
    ): Result<Unit>
}

@Singleton
class DefaultChatRepository @Inject constructor(
    private val client: Opcode42Client,
    private val store: AppStore,
) : ChatRepository {

    override fun observe(sessionId: String): Flow<ChatSnapshot> = store.state.map { s ->
        val messages = s.messages[sessionId] ?: emptyList()
        // Ignore live parts from other sessions so their updates leave this snapshot unchanged.
        val inbox = s.inbox[sessionId].orEmpty()
        val queuedIds = inbox.filter { it.delivery == PromptDelivery.Queue }.mapTo(mutableSetOf()) { it.id }
        ChatSnapshot(
            session = s.sessions.firstOrNull { it.id == sessionId },
            messages = messages,
            parts = s.parts.filterValues { it.firstOrNull()?.sessionID == sessionId },
            optimistic = s.optimisticMessages[sessionId].orEmpty().filterNot { it.id in queuedIds },
            permissions = s.permissions[sessionId].orEmpty(),
            forms = s.forms[sessionId].orEmpty(),
            connectionIdentity = s.connectionIdentity,
            status = s.sessionStatus[sessionId] ?: "idle",
            retryAttempt = s.retryAttempts[sessionId],
            hasOlderMessages = s.historyCursors[sessionId] != null,
            completedTurns = s.completedTurns[sessionId] ?: 0L,
            turnError = s.turnErrors[sessionId],
            inbox = inbox,
            historyRevision = s.historyEpochs[sessionId] ?: 0L,
        )
    }.distinctUntilChanged()

    override val connectionState: Flow<ConnectionState> =
        store.state.map { it.connectionState }.distinctUntilChanged()

    override suspend fun loadMessages(sessionId: String, directory: String?, older: Boolean): Result<Unit> =
        resultOf { readHistory(client.v2.target(), sessionId, older) }

    private suspend fun readHistory(target: ServerRequestTarget, sessionId: String, older: Boolean) {
        val state = store.state.value
        if (state.connectionIdentity !== target.identity) return
        val optionsBefore = state.sessionSelections[sessionId]
        val epoch = state.historyEpochs[sessionId]
        val revertRevision = state.revertRevisions[sessionId]
        val sessionBefore = state.sessions.firstOrNull { it.id == sessionId }
        val messagesBefore = state.messages[sessionId].orEmpty().associateBy { it.id }
        val cursor = if (older) state.historyCursors[sessionId] ?: return else null
        val session = if (older) null else client.v2.session(target, sessionId)
        val page = client.v2.messages(target, sessionId, cursor)
        store.updateForConnection(target.identity) { current ->
            if (current.historyEpochs[sessionId] != epoch) return@updateForConnection current
            val currentSession = current.sessions.firstOrNull { it.id == sessionId }
            if (sessionBefore != null && currentSession == null) return@updateForConnection current
            val metadataChanged = currentSession?.copy(
                agent = sessionBefore?.agent, model = sessionBefore?.model, revert = sessionBefore?.revert,
            ) != sessionBefore
            val updatedSession = (if (metadataChanged) currentSession else session)
                ?.withSelectionEvents(optionsBefore, current.sessionSelections[sessionId])
                ?.let { selected ->
                    if (current.revertRevisions[sessionId] != revertRevision) selected.copy(revert = currentSession?.revert)
                    else selected
                }
            val existing = current.messages[sessionId].orEmpty()
            val incomingIds = page.items.mapTo(HashSet()) { it.id }
            val chronological = compareBy<Message>({ it.time.created }, { it.id })
            val earliest = page.items.minWithOrNull(chronological)
            val overlaps = existing.any { it.id in incomingIds }
            val olderPrefix = if (!older && overlaps && earliest != null && page.next != null) {
                existing.filter { chronological.compare(it, earliest) < 0 }
            } else emptyList()
            val next = when {
                older -> page.next.takeUnless { it == cursor }
                olderPrefix.isNotEmpty() && sessionId in current.historyCursors -> current.historyCursors[sessionId]
                else -> page.next
            }
            // A fresh page replaces the newest range. Keep only already-loaded older pages
            // and stream updates that arrived after the read began.
            val cached = if (older) existing else olderPrefix + existing.filter { messagesBefore[it.id] != it }
            val messages = mergeV2Messages(page.items, cached)
            val retainedIds = messages.mapTo(HashSet()) { it.id }
            val removedIds = existing.map { it.id }.filterNot { it in retainedIds }
            val liveParts = (current.parts - removedIds).toMutableMap()
            for (message in page.items) {
                if (message.time.completed != null) {
                    liveParts.remove(message.id)
                } else if (message.id in liveParts) {
                    // A completed call is durable even while the assistant step is still running.
                    val settled = message.parts.filterIsInstance<ToolPart>()
                        .filter { it.state.isTerminal }.mapTo(HashSet()) { it.id }
                    if (settled.isNotEmpty()) {
                        val remaining = liveParts.getValue(message.id).filterNot { it.id in settled }
                        if (remaining.isEmpty()) liveParts.remove(message.id) else liveParts[message.id] = remaining
                    }
                }
            }
            val optimistic = current.optimisticMessages[sessionId].orEmpty()
                .filterNot { it.id in incomingIds }
            current.copy(
                optimisticMessages = current.optimisticMessages + (sessionId to optimistic),
                parts = liveParts,
                sessions = if (updatedSession == null) current.sessions else
                    (listOf(updatedSession) + current.sessions).distinctBy { it.id }.sortedBy { it.id },
                messages = current.messages + (sessionId to messages),
                historyCursors = current.historyCursors + (sessionId to next),
            )
        }
    }

    override suspend fun refreshSessionStatus(sessionId: String, directory: String?): Result<Unit> = resultOf {
        val target = client.v2.target()
        store.refreshSessionStatus(sessionId, target.identity) { client.v2.sessionStatus(target, sessionId) }
    }

    override suspend fun refreshInbox(sessionId: String): Result<Unit> = resultOf {
        readInbox(client.v2.target(), sessionId)
    }

    override suspend fun updateInboxDelivery(sessionId: String, inboxId: String, delivery: PromptDelivery): Result<Unit> =
        resultOf {
            val target = client.v2.target()
            client.v2.updateInboxDelivery(target, sessionId, inboxId, delivery)
            readInbox(target, sessionId)
        }

    override suspend fun cancelInboxItem(sessionId: String, inboxId: String): Result<Unit> = resultOf {
        val target = client.v2.target()
        client.v2.cancelInboxItem(target, sessionId, inboxId)
        store.dispatchForConnection(target.identity, AppEvent.V2InboxResolved(sessionId, inboxId, delivered = false))
        readInbox(target, sessionId)
    }

    private suspend fun readInbox(target: ServerRequestTarget, sessionId: String) {
        store.refreshInbox(sessionId, target.identity) { client.v2.inbox(target, sessionId) }
    }

    override suspend fun loadChildMessages(childSessionId: String): List<Message> =
        client.v2.messages(client.v2.target(), childSessionId).items.asReversed()

    override suspend fun send(
        sessionId: String,
        text: String,
        directory: String?,
        attachments: List<FilePartInput>,
        model: ModelRef?,
        agent: String?,
        requestId: String,
        delivery: PromptDelivery,
    ): Result<Unit> = resultOf {
        val target = client.v2.target()
        val scoped = store.updateForConnection(target.identity) { current ->
            val bubbles = current.optimisticMessages[sessionId].orEmpty()
            if (text.isBlank() || bubbles.any { it.id == requestId }) current else current.copy(
                optimisticMessages = current.optimisticMessages +
                    (sessionId to bubbles + OptimisticMessage(requestId, sessionId, text)),
            )
        }
        if (!scoped) throw CancellationException("The active server changed")
        try {
            agent?.let {
                applySelection(
                    target, sessionId, AppEvent.V2SessionAgentSelected(sessionId, it), SessionSelection::agentRevision,
                ) {
                    client.v2.switchAgent(target, sessionId, it)
                }
            }
            model?.let {
                applySelection(
                    target, sessionId, AppEvent.V2SessionModelSelected(sessionId, it), SessionSelection::modelRevision,
                ) {
                    client.v2.switchModel(target, sessionId, it)
                }
            }
            try {
                client.v2.admitPrompt(target, sessionId, requestId, text, attachments, delivery)
            } catch (e: IOException) {
                if (e is HttpException || !confirmPrompt(target, sessionId, requestId)) throw e
            }
        } catch (e: Exception) {
            withContext(NonCancellable) {
                store.updateForConnection(target.identity) { current ->
                    val bubbles = current.optimisticMessages[sessionId].orEmpty().filterNot { it.id == requestId }
                    current.copy(optimisticMessages = current.optimisticMessages + (sessionId to bubbles))
                }
            }
            throw e
        }
        // Admission succeeded. A transient reconnect or read failure must not turn the
        // admitted item into a failed send, but refresh pending controls when possible.
        withTimeoutOrNull(1_500) {
            resultOf { readInbox(target, sessionId) }
            var idle = false
            resultOf {
                store.refreshSessionStatus(sessionId, target.identity) {
                    client.v2.sessionStatus(target, sessionId).also { idle = it.status == "idle" }
                }
            }
            if (idle && store.state.value.connectionState !is ConnectionState.Connected) {
                resultOf { readHistory(target, sessionId, older = false) }
            }
        }
        Unit
    }

    private suspend fun applySelection(
        target: ServerRequestTarget,
        sessionId: String,
        event: AppEvent,
        version: (SessionSelection) -> Long,
        update: suspend () -> Unit,
    ) {
        val revision = store.state.value.sessionSelections[sessionId]?.let(version) ?: 0L
        update()
        store.updateForConnection(target.identity) { state ->
            val current = state.sessionSelections[sessionId]?.let(version) ?: 0L
            if (current == revision) reduce(state, event) else state
        }
    }

    private suspend fun confirmPrompt(target: ServerRequestTarget, sessionId: String, requestId: String): Boolean {
        val state = store.state.value
        if (state.connectionIdentity !== target.identity) return false
        if (state.inbox[sessionId].orEmpty().any { it.id == requestId } ||
            state.messages[sessionId].orEmpty().any { it.id == requestId }
        ) return true
        return withTimeoutOrNull(1_500) {
            val pending = resultOf { client.v2.inbox(target, sessionId) }.getOrNull().orEmpty()
            pending.any { it.id == requestId } ||
                resultOf { client.v2.messages(target, sessionId).items }.getOrNull().orEmpty().any { it.id == requestId }
        } ?: false
    }

    override suspend fun turnDiff(sessionId: String, userMessageId: String): Result<List<SnapshotFileDiff>> =
        resultOf {
            val target = client.v2.target()
            val state = store.state.value
            val epoch = state.historyEpochs[sessionId]
            val diffs = client.v2.sessionDiff(target, sessionId, from = userMessageId)
            val current = store.state.value
            if (current.connectionIdentity !== target.identity || current.historyEpochs[sessionId] != epoch) {
                throw CancellationException("The session changed")
            }
            diffs
        }

    override suspend fun searchFiles(query: String, directory: String?): Result<List<ServerFileSuggestion>> =
        resultOf {
            val target = client.v2.target()
            val found = client.v2.findFiles(target, query, directory, V2FileType.File, limit = 20)
            if (store.state.value.connectionIdentity !== target.identity) throw CancellationException("The active server changed")
            found.map { ServerFileSuggestion(it.path, it.directory) }
        }

    override suspend fun vcsInfo(directory: String): Result<VcsInfo> =
        resultOf { client.v2.vcsInfo(client.v2.target(), directory) }

    override suspend fun vcsStatus(directory: String): Result<List<SnapshotFileDiff>> =
        resultOf { client.v2.vcsStatus(client.v2.target(), directory) }

    override suspend fun vcsDiff(directory: String): Result<List<SnapshotFileDiff>> =
        resultOf { client.v2.vcsDiff(client.v2.target(), directory) }

    override suspend fun listCommands(identity: Any?, directory: String?): Result<List<CommandInfo>> =
        resultOf {
            val target = client.v2.target()
            if (target.identity !== identity) throw CancellationException("The active server changed")
            val commands = client.v2.commands(target, directory)
            if (store.state.value.connectionIdentity !== identity) throw CancellationException("The active server changed")
            commands
        }

    override val catalogRevision: Flow<Long> =
        store.state.map { it.catalogRevision }.distinctUntilChanged()

    override suspend fun invalidateCatalog(revision: Long): Result<Unit> =
        resultOf { client.invalidateCatalog(revision) }

    override suspend fun listProviders(directory: String?): Result<ProvidersResponse> =
        resultOf { client.listProviders(directory) }

    override suspend fun listAgents(directory: String?): Result<List<AgentInfo>> =
        resultOf { client.listAgents(directory) }

    override suspend fun runCommand(
        identity: Any?, sessionId: String, name: String, arguments: String, attachments: List<FilePartInput>,
    ): Result<Unit> =
        resultOf {
            val target = client.v2.target()
            check(target.identity === identity && store.state.value.connectionIdentity === identity) {
                "The server changed before the command."
            }
            client.v2.runCommand(target, sessionId, name, arguments, attachments)
        }
}
