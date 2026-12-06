package dev.opcode42.core.store

import dev.opcode42.core.model.*

/**
 * Pure function — mirrors applyGlobalEvent + applyDirectoryEvent from
 * opencode's packages/app/src/context/global-sync/event-reducer.ts.
 *
 * All list mutations use binary search on lexicographically-sorted IDs to
 * mirror Binary.search in the opencode event reducer.
 */
fun reduce(state: AppState, event: AppEvent): AppState = when (event) {
    is AppEvent.ServerConnecting -> state.copy(connectionState = ConnectionState.Connecting)
    is AppEvent.ServerConnected -> state.copy(
        connectionState = ConnectionState.Connected,
        catalogRevision = state.catalogRevision + 1,
    )
    is AppEvent.ServerHeartbeat -> state
    is AppEvent.V2CatalogChanged -> state.copy(catalogRevision = state.catalogRevision + 1)
    is AppEvent.GlobalDisposed -> AppState(connectionIdentity = state.connectionIdentity)

    is AppEvent.SessionUpdated -> state.copy(
        sessions = state.sessions.upsertById(event.session) { it.id }
    )
    is AppEvent.V2SessionAgentSelected -> {
        val previous = state.sessionSelections[event.sessionId] ?: SessionSelection()
        val updated = previous.copy(agent = event.agent, agentRevision = previous.agentRevision + 1)
        state.withSessionSelection(event.sessionId, previous, updated)
    }
    is AppEvent.V2SessionModelSelected -> {
        val previous = state.sessionSelections[event.sessionId] ?: SessionSelection()
        val updated = previous.copy(model = event.model, modelRevision = previous.modelRevision + 1)
        state.withSessionSelection(event.sessionId, previous, updated)
    }
    is AppEvent.SessionRemoved -> state.copy(
        sessions = state.sessions.filter { it.id != event.sessionId },
        sessionSelections = state.sessionSelections - event.sessionId,
        permissions = state.permissions - event.sessionId,
        forms = state.forms - event.sessionId,
    )
    is AppEvent.V2RevertChanged -> {
        val id = event.sessionId
        val updated = state.copy(
            sessions = state.sessions.map { if (it.id == id) it.copy(revert = event.staged) else it },
            revertRevisions = state.revertRevisions + (id to ((state.revertRevisions[id] ?: 0L) + 1L)),
        )
        if (!event.committed) updated else {
            val removed = updated.messages[id].orEmpty().mapTo(mutableSetOf()) { it.id }
            updated.copy(
                messages = updated.messages - id,
                parts = updated.parts - removed,
                diffs = updated.diffs - removed,
                historyCursors = updated.historyCursors - id,
                historyEpochs = updated.historyEpochs + (id to ((updated.historyEpochs[id] ?: 0L) + 1L)),
            )
        }
    }
    is AppEvent.SessionStatus -> state.copy(
        sessionStatus = state.sessionStatus + (event.sessionId to event.status),
        retryAttempts = state.retryAttempts + (event.sessionId to event.retryAttempt),
        turnErrors = if (event.status == "running") state.turnErrors - event.sessionId else state.turnErrors,
    )

    is AppEvent.V2InboxEnqueued -> {
        val sessionId = event.item.sessionId
        val previous = state.inbox[sessionId].orEmpty()
        val items = (previous.filterNot { it.id == event.item.id } + event.item).sortedBy { it.created }
        state.withV2Inbox(sessionId, items)
    }
    is AppEvent.V2InboxResolved -> {
        val items = state.inbox[event.sessionId].orEmpty()
        val item = items.firstOrNull { it.id == event.inboxId }
        val optimistic = state.optimisticMessages[event.sessionId].orEmpty()
        val current = state.withV2Inbox(event.sessionId, items.filterNot { it.id == event.inboxId })
            .copy(optimisticMessages =
                state.optimisticMessages + (event.sessionId to optimistic.filterNot { it.id == event.inboxId }),
            )
        val text = item?.text
        if (!event.delivered || item == null || item.type != "user" || text.isNullOrEmpty()) current
        else {
            val messages = current.messages[event.sessionId].orEmpty()
            val message = Message(
                event.inboxId, event.sessionId, "user", MessageTime(item.created),
                listOf(TextPart("${event.inboxId}:text", event.sessionId, event.inboxId, text = text)),
            )
            current.copy(messages = current.messages + (event.sessionId to
                mergeV2Messages(messages, listOf(message))))
        }
    }
    is AppEvent.V2InboxDeliveryChanged -> state.withV2Inbox(event.sessionId,
        state.inbox[event.sessionId].orEmpty().map {
            if (it.id == event.inboxId) it.copy(delivery = event.delivery) else it
        },
    )

    is AppEvent.V2AssistantStarted -> {
        val sessionId = event.message.sessionID
        val messages = mergeV2Messages(state.messages[sessionId].orEmpty(), listOf(event.message))
        state.copy(messages = state.messages + (sessionId to messages))
    }

    is AppEvent.V2TurnFinished -> state.copy(
        sessionStatus = state.sessionStatus + (event.sessionId to "idle"),
        retryAttempts = state.retryAttempts - event.sessionId,
        completedTurns = state.completedTurns + (event.sessionId to ((state.completedTurns[event.sessionId] ?: 0L) + 1L)),
        turnErrors = event.error?.let { state.turnErrors + (event.sessionId to it) }
            ?: (state.turnErrors - event.sessionId),
    )

    is AppEvent.V2TranscriptText -> {
        val partId = v2ContentPartId(event.messageId, event.ordinal)
        val parts = state.parts[event.messageId].orEmpty()
        val live = parts.firstOrNull { it.id == partId }.v2Text()
        val stored = state.messages[event.sessionId].orEmpty()
            .firstOrNull { it.id == event.messageId }?.parts
            ?.firstOrNull { it.id == partId }.v2Text()
        val prefix = if (stored.startsWith(live)) stored else live
        val text = if (event.append) prefix + event.text else event.text
        val part = if (event.reasoning) {
            ReasoningPart(partId, event.sessionId, event.messageId, text = text)
        } else {
            TextPart(partId, event.sessionId, event.messageId, text = text)
        }
        state.copy(parts = state.parts + (event.messageId to parts.upsertById(part) { it.id }))
    }

    is AppEvent.MessageUpdated -> {
        val sessionMessages = state.messages[event.message.sessionID] ?: emptyList()
        // SSE `message.updated` events carry only metadata (role, modelID, etc.) and have
        // no `parts` field — the parts arrive separately via `message.part.updated`. Preserve
        // the existing parts so REST-loaded content is not wiped by metadata-only SSE events.
        val incoming = if (event.message.parts.isEmpty()) {
            val existing = sessionMessages.firstOrNull { it.id == event.message.id }
            if (existing != null && existing.parts.isNotEmpty()) event.message.copy(parts = existing.parts)
            else event.message
        } else event.message
        val updated = sessionMessages.upsertById(incoming) { it.id }
        // Remove optimistic entry when the server echoes back the user message
        val optimistic = state.optimisticMessages[event.message.sessionID] ?: emptyList()
        val confirmedOptimistic = if (event.message.role == "user") emptyList() else optimistic
        state.copy(
            messages = state.messages + (event.message.sessionID to updated),
            optimisticMessages = if (confirmedOptimistic.size != optimistic.size)
                state.optimisticMessages + (event.message.sessionID to confirmedOptimistic)
            else state.optimisticMessages,
        )
    }
    is AppEvent.MessageRemoved -> {
        // The event carries sessionID — index straight in; scan only if it's blank (legacy wire).
        val sessionID = event.sessionId.takeIf { state.messages.containsKey(it) }
            ?: state.messages.entries.firstOrNull { (_, msgs) -> msgs.any { it.id == event.messageId } }?.key
            ?: return state
        state.copy(
            messages = state.messages + (sessionID to
                (state.messages[sessionID] ?: emptyList()).filter { it.id != event.messageId })
        )
    }

    is AppEvent.PartUpdated -> {
        val msgParts = state.parts[event.part.messageID] ?: emptyList()
        state.copy(
            parts = state.parts + (event.part.messageID to msgParts.upsertById(event.part) { it.id })
        )
    }
    is AppEvent.PartRemoved -> {
        val messageID = state.messageIdForPart(event.messageId, event.partId) ?: return state
        state.copy(
            parts = state.parts + (messageID to
                (state.parts[messageID] ?: emptyList()).filter { it.id != event.partId })
        )
    }
    is AppEvent.PartDelta -> {
        // Append delta text to the TextPart identified by partId. This is the hottest event on
        // the stream, so index straight into the message-keyed parts bucket via the carried
        // messageId; the full scan is a fallback only when messageId is blank/unknown.
        val messageID = state.messageIdForPart(event.messageId, event.partId) ?: return state
        val updated = (state.parts[messageID] ?: emptyList()).map { part ->
            if (part.id == event.partId && part is TextPart)
                part.copy(text = part.text + event.delta)
            else part
        }
        state.copy(parts = state.parts + (messageID to updated))
    }

    is AppEvent.PermissionAsked -> {
        val request = event.permission
        val pending = state.permissions[request.sessionID].orEmpty()
        val updated = if (pending.any { it.id == request.id }) {
            pending.map { if (it.id == request.id) request else it }
        } else {
            pending + request
        }
        state.copy(permissions = state.permissions + (request.sessionID to updated))
    }
    is AppEvent.PermissionReplied -> state.copy(
        permissions = state.permissions.mapValues { (_, reqs) ->
            reqs.filter { it.id != event.requestId }
        }
    )

    is AppEvent.V2PermissionReplied -> {
        val remaining = state.permissions[event.sessionId].orEmpty().filterNot { it.id == event.requestId }
        val permissions = if (remaining.isEmpty()) state.permissions - event.sessionId
        else state.permissions + (event.sessionId to remaining)
        state.copy(permissions = permissions)
    }
    is AppEvent.V2FormCreated -> {
        val pending = state.forms[event.form.sessionID].orEmpty().filterNot { it.id == event.form.id } + event.form
        state.copy(forms = state.forms + (event.form.sessionID to pending))
    }
    is AppEvent.V2FormSettled -> state.copy(
        forms = state.forms + (event.sessionId to state.forms[event.sessionId].orEmpty().filterNot { it.id == event.formId }),
    )

    is AppEvent.QuestionAsked -> {
        val list = state.questions[event.question.sessionID] ?: emptyList()
        state.copy(
            questions = state.questions + (event.question.sessionID to list + event.question)
        )
    }
    is AppEvent.QuestionReplied, is AppEvent.QuestionRejected -> {
        val id = when (event) {
            is AppEvent.QuestionReplied -> event.requestId
            is AppEvent.QuestionRejected -> event.requestId
            else -> return state
        }
        state.copy(
            questions = state.questions.mapValues { (_, qs) -> qs.filter { it.id != id } }
        )
    }

    is AppEvent.PermissionsReconciled -> state.copy(permissions = event.bySession)
    is AppEvent.QuestionsReconciled -> state.copy(questions = event.bySession)

    is AppEvent.SessionDiffLoaded -> state.copy(
        diffs = state.diffs + (event.messageId to event.diffs)
    )

    is AppEvent.Unknown -> state
}

/**
 * Resolve the message bucket holding [partId]. Prefers the [messageId] carried on the event —
 * an O(1) map lookup — and only falls back to an O(total-parts) scan when that id is blank or
 * the bucket doesn't exist yet (e.g. a delta racing ahead of its `message.part.updated`).
 */
private fun AppState.messageIdForPart(messageId: String, partId: String): String? =
    messageId.takeIf { parts.containsKey(it) }
        ?: parts.entries.firstOrNull { (_, ps) -> ps.any { it.id == partId } }?.key

// ─── Sorted list helpers ───────────────────────────────────────────────────────

/** Binary-search upsert into a list sorted by String key (lexicographic). */
private fun <T> List<T>.upsertById(item: T, key: (T) -> String): List<T> {
    val k = key(item)
    var lo = 0; var hi = size - 1
    while (lo <= hi) {
        val mid = (lo + hi) ushr 1
        val midKey = key(this[mid])
        when {
            midKey == k -> return toMutableList().also { it[mid] = item }
            midKey < k -> lo = mid + 1
            else -> hi = mid - 1
        }
    }
    // lo is the sorted insertion point
    return toMutableList().also { it.add(lo, item) }
}


private fun AppState.withV2Inbox(sessionId: String, items: List<SessionInboxItem>): AppState =
    copy(inbox = inbox + (sessionId to items))


private fun Part?.v2Text(): String = when (this) {
    is TextPart -> text
    is ReasoningPart -> text
    else -> ""
}

private fun AppState.withSessionSelection(
    sessionId: String,
    previous: SessionSelection,
    updated: SessionSelection,
): AppState = copy(
    sessions = sessions.map { if (it.id == sessionId) it.withSelectionEvents(previous, updated) else it },
    sessionSelections = sessionSelections + (sessionId to updated),
)
