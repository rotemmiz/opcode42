package dev.opcode42.core.model

import kotlinx.serialization.Serializable
import kotlinx.serialization.json.JsonObject

/** Raw SSE event envelope — shape: { id, type, properties, directory? } */
@Serializable
data class SseEvent(
    val id: String? = null,
    val type: String,
    val properties: JsonObject = JsonObject(emptyMap()),
    val directory: String? = null,
)

/** Typed wrappers for events the app handles. */
sealed class AppEvent {
    /** Server lifecycle */
    data object ServerConnecting : AppEvent()
    data object ServerConnected : AppEvent()
    data object ServerHeartbeat : AppEvent()
    data object GlobalDisposed : AppEvent()
    data object V2CatalogChanged : AppEvent()
    data class V2SessionAgentSelected(val sessionId: String, val agent: String) : AppEvent()
    data class V2SessionModelSelected(val sessionId: String, val model: ModelRef) : AppEvent()

    /** Session */
    data class SessionUpdated(val session: Session) : AppEvent()
    data class SessionRemoved(val sessionId: String) : AppEvent()
    data class V2RevertChanged(
        val sessionId: String,
        val staged: SessionRevert? = null,
        val committed: Boolean = false,
    ) : AppEvent()
    data class SessionStatus(val sessionId: String, val status: String, val retryAttempt: Int? = null) : AppEvent()

    data class V2InboxEnqueued(val item: SessionInboxItem) : AppEvent()
    data class V2InboxResolved(val sessionId: String, val inboxId: String, val delivered: Boolean) : AppEvent()
    data class V2InboxDeliveryChanged(
        val sessionId: String,
        val inboxId: String,
        val delivery: PromptDelivery,
    ) : AppEvent()

    data class V2TurnFinished(val sessionId: String, val error: String? = null) : AppEvent()
    data class V2AssistantStarted(val message: Message) : AppEvent()

    data class V2TranscriptText(
        val sessionId: String,
        val messageId: String,
        val ordinal: Int,
        val reasoning: Boolean,
        val text: String,
        val append: Boolean,
    ) : AppEvent()

    /** Message */
    data class MessageUpdated(val message: Message) : AppEvent()
    data class MessageRemoved(val sessionId: String, val messageId: String) : AppEvent()

    /** Part */
    data class PartUpdated(val part: Part) : AppEvent()
    // messageId lets the reducer index straight into the message-keyed parts map instead of
    // scanning every message; it may be blank on legacy/partial wire events (reducer falls back).
    data class PartRemoved(val partId: String, val messageId: String) : AppEvent()
    data class PartDelta(val partId: String, val messageId: String, val delta: String) : AppEvent()

    /** Permission / question */
    data class PermissionAsked(val permission: PermissionRequest) : AppEvent()
    data class PermissionReplied(val requestId: String) : AppEvent()
    data class V2PermissionReplied(val sessionId: String, val requestId: String) : AppEvent()
    data class V2FormCreated(val form: FormInfo) : AppEvent()
    data class V2FormSettled(val sessionId: String, val formId: String) : AppEvent()
    data class QuestionAsked(val question: QuestionRequest) : AppEvent()
    data class QuestionReplied(val requestId: String) : AppEvent()
    data class QuestionRejected(val requestId: String) : AppEvent()
    data class PermissionsReconciled(val bySession: Map<String, List<PermissionRequest>>) : AppEvent()
    data class QuestionsReconciled(val bySession: Map<String, List<QuestionRequest>>) : AppEvent()

    /** Diff data loaded from /session/{id}/diff */
    data class SessionDiffLoaded(val messageId: String, val diffs: List<SnapshotFileDiff>) : AppEvent()

    /** Unrecognized event — stored for debug */
    data class Unknown(val raw: SseEvent) : AppEvent()
}

@Serializable
data class PermissionRequest(
    val id: String,
    val sessionID: String,
    val permission: String = "",
    val patterns: List<String> = emptyList(),
    val metadata: JsonObject? = null,
    val always: List<String> = emptyList(),
    val tool: QuestionTool? = null,
    val message: String? = null,
) {
    val title: String? get() = permission.takeIf { it.isNotBlank() }
    val description: String? get() = message ?: patterns.joinToString(", ").takeIf { it.isNotBlank() }
}

@Serializable
data class QuestionRequest(
    val id: String,
    val sessionID: String,
    val questions: List<QuestionInfo> = emptyList(),
    val tool: QuestionTool? = null,
) {
    /**
     * Backward-compat fallback: older events/clients surfaced a single `message` string.
     * The wire contract's primary path is `questions[0].question`; this synthesizes the
     * legacy field from it so existing call sites (e.g. `SessionPendingActions` in the
     * rail) keep working while the structured sheet is rolled out.
     */
    val message: String? get() = questions.firstOrNull()?.question
}

@Serializable
data class QuestionInfo(
    val question: String,
    val header: String,
    val options: List<QuestionOption> = emptyList(),
    val multiple: Boolean? = null,
    val custom: Boolean? = null,
)

@Serializable
data class QuestionOption(
    val label: String,
    val description: String = "",
)

@Serializable
data class QuestionTool(
    val messageID: String,
    val callID: String,
)
