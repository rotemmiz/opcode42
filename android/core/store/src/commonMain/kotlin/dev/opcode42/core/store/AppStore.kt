package dev.opcode42.core.store

import dev.opcode42.core.model.AppEvent
import dev.opcode42.core.model.SessionInboxItem
import kotlinx.coroutines.NonCancellable
import kotlinx.coroutines.flow.MutableStateFlow
import kotlinx.coroutines.flow.StateFlow
import kotlinx.coroutines.flow.asStateFlow
import kotlinx.coroutines.sync.Mutex
import kotlinx.coroutines.sync.withLock
import kotlinx.coroutines.withContext

/**
 * Holds the reduced [AppState] and serializes mutations through a [Mutex].
 *
 * This is pure multiplatform Kotlin (commonMain) — no Android framework or DI
 * dependencies. On Android it is provided as a `@Singleton` via a Hilt module
 * in androidMain (see StoreModule); a future iOS app constructs it directly.
 */
class AppStore {
    private val _state = MutableStateFlow(AppState())
    val state: StateFlow<AppState> = _state.asStateFlow()

    private val mutex = Mutex()
    private val statusRefreshes = mutableMapOf<String, Any>()
    private val inboxRefreshes = mutableMapOf<String, Any>()

    /** Discard the previous endpoint's data before the new endpoint is exposed to screens. */
    suspend fun activateConnection(identity: Any?) = mutex.withLock {
        if (_state.value.connectionIdentity !== identity) {
            statusRefreshes.clear()
            inboxRefreshes.clear()
            _state.value = AppState(connectionIdentity = identity)
        }
    }

    suspend fun updateForConnection(identity: Any?, update: (AppState) -> AppState) = mutex.withLock {
        val current = _state.value
        if (current.connectionIdentity !== identity) return@withLock false
        _state.value = update(current)
        true
    }

    /** A V2 delete cascades to child sessions and their transcript state. */
    suspend fun removeSessionTree(identity: Any?, sessionId: String): Set<String>? = mutex.withLock {
        val current = _state.value
        if (current.connectionIdentity !== identity) return@withLock null
        val children = current.sessions.groupBy { it.parentID }
        val deleted = mutableSetOf(sessionId)
        val pending = ArrayDeque<String>()
        pending.add(sessionId)
        while (pending.isNotEmpty()) {
            children[pending.removeFirst()].orEmpty().forEach { child ->
                if (deleted.add(child.id)) pending.add(child.id)
            }
        }
        val deletedMessages = deleted.flatMapTo(mutableSetOf()) { id ->
            current.messages[id].orEmpty().map { it.id }
        }
        for (id in deleted) {
            statusRefreshes.remove(id)
            inboxRefreshes.remove(id)
        }
        _state.value = current.copy(
            sessions = current.sessions.filterNot { it.id in deleted },
            listedSessionIds = current.listedSessionIds - deleted,
            messages = current.messages - deleted,
            parts = current.parts.filterValues { entries -> entries.none { it.sessionID in deleted } },
            permissions = current.permissions - deleted,
            questions = current.questions - deleted,
            historyCursors = current.historyCursors - deleted,
            sessionStatus = current.sessionStatus - deleted,
            retryAttempts = current.retryAttempts - deleted,
            completedTurns = current.completedTurns - deleted,
            sessionSelectionRevisions = current.sessionSelectionRevisions - deleted,
            turnErrors = current.turnErrors - deleted,
            inbox = current.inbox - deleted,
            optimisticMessages = current.optimisticMessages - deleted,
            diffs = current.diffs - deletedMessages,
        )
        deleted
    }

    suspend fun dispatchForConnection(identity: Any?, event: AppEvent) = mutex.withLock {
        if (_state.value.connectionIdentity === identity) applyEvent(event)
    }

    suspend fun dispatch(event: AppEvent) = mutex.withLock {
        applyEvent(event)
    }

    private fun applyEvent(event: AppEvent) {
        when (event) {
            is AppEvent.SessionStatus -> statusRefreshes.remove(event.sessionId)
            is AppEvent.V2TurnFinished -> statusRefreshes.remove(event.sessionId)
            is AppEvent.SessionRemoved -> statusRefreshes.remove(event.sessionId)
            is AppEvent.V2InboxEnqueued -> inboxRefreshes.remove(event.item.sessionId)
            is AppEvent.V2InboxResolved -> inboxRefreshes.remove(event.sessionId)
            is AppEvent.V2InboxDeliveryChanged -> inboxRefreshes.remove(event.sessionId)
            is AppEvent.GlobalDisposed -> {
                statusRefreshes.clear()
                inboxRefreshes.clear()
            }
            else -> Unit
        }
        _state.value = reduce(_state.value, event)
    }

    /** Fill a gap in the stream without overwriting a status event received during the fetch. */
    suspend fun refreshSessionStatus(
        sessionId: String,
        connectionIdentity: Any? = null,
        fetch: suspend () -> AppEvent.SessionStatus,
    ) {
        val refresh = Any()
        mutex.withLock {
            if (_state.value.connectionIdentity !== connectionIdentity) return
            statusRefreshes[sessionId] = refresh
        }
        var status: AppEvent.SessionStatus? = null
        try {
            status = fetch()
        } finally {
            withContext(NonCancellable) {
                mutex.withLock {
                    if (statusRefreshes[sessionId] === refresh) {
                        statusRefreshes.remove(sessionId)
                        status?.let { _state.value = reduce(_state.value, it) }
                    }
                }
            }
        }
    }

    /** Keep the latest inbox read and let subsequent stream events take precedence. */
    suspend fun refreshInbox(
        sessionId: String,
        identity: Any?,
        fetch: suspend () -> List<SessionInboxItem>,
    ) {
        val read = Any()
        mutex.withLock {
            if (_state.value.connectionIdentity !== identity) return
            inboxRefreshes[sessionId] = read
        }
        var items: List<SessionInboxItem>? = null
        try {
            items = fetch()
        } finally {
            withContext(NonCancellable) {
                mutex.withLock {
                    if (inboxRefreshes[sessionId] === read) {
                        inboxRefreshes.remove(sessionId)
                        items?.let { latest ->
                            val current = _state.value
                            _state.value = current.copy(inbox = current.inbox + (sessionId to latest))
                        }
                    }
                }
            }
        }
    }

    /** Add an optimistic message before the server confirms it. */
    suspend fun addOptimistic(sessionID: String, text: String): String = mutex.withLock {
        val id = "msg${currentTimeMillis()}_${randomIdSuffix()}"
        val optimistic = OptimisticMessage(id = id, sessionID = sessionID, text = text)
        val current = _state.value
        val list = current.optimisticMessages[sessionID] ?: emptyList()
        _state.value = current.copy(
            optimisticMessages = current.optimisticMessages + (sessionID to list + optimistic)
        )
        id
    }

    /** Remove an optimistic message on failure. */
    suspend fun removeOptimistic(sessionID: String, id: String) = mutex.withLock {
        val current = _state.value
        val list = (current.optimisticMessages[sessionID] ?: emptyList()).filter { it.id != id }
        _state.value = current.copy(
            optimisticMessages = current.optimisticMessages + (sessionID to list)
        )
    }
}

/** Platform wall-clock millis (Android: System.currentTimeMillis). */
internal expect fun currentTimeMillis(): Long

/** Platform-generated short random suffix used to disambiguate optimistic IDs. */
internal expect fun randomIdSuffix(): String
