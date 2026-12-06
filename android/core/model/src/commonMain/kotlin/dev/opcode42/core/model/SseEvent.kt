package dev.opcode42.core.model

import kotlinx.serialization.Serializable
import kotlinx.serialization.json.JsonObject

/** Typed wrappers for events the app handles. */
sealed class AppEvent {
    /** Server lifecycle */
    data object ServerConnecting : AppEvent()
    data object ServerConnected : AppEvent()
    data object V2CatalogChanged : AppEvent()
    data class V2SessionAgentSelected(val sessionId: String, val agent: String) : AppEvent()
    data class V2SessionModelSelected(val sessionId: String, val model: ModelRef) : AppEvent()

    /** Session */
    data class SessionUpdated(val session: Session) : AppEvent()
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

    data class V2ToolUpdated(
        val sessionId: String,
        val messageId: String,
        val callId: String,
        val phase: V2ToolPhase,
        val name: String? = null,
        val input: JsonObject? = null,
        val metadata: JsonObject? = null,
        val output: String? = null,
        val error: String? = null,
        val created: Long? = null,
    ) : AppEvent()

    data class V2TranscriptText(
        val sessionId: String,
        val messageId: String,
        val ordinal: Int,
        val reasoning: Boolean,
        val text: String,
        val append: Boolean,
    ) : AppEvent()

    /** Permissions and forms */
    data class PermissionAsked(val permission: PermissionRequest) : AppEvent()
    data class V2PermissionReplied(val sessionId: String, val requestId: String) : AppEvent()
    data class V2FormCreated(val form: FormInfo) : AppEvent()
    data class V2FormSettled(val sessionId: String, val formId: String) : AppEvent()
}

@Serializable
data class PermissionRequest(
    val id: String,
    val sessionID: String,
    val permission: String = "",
    val patterns: List<String> = emptyList(),
    val metadata: JsonObject? = null,
    val always: List<String> = emptyList(),
    val tool: PermissionTool? = null,
    val message: String? = null,
) {
    val title: String? get() = permission.takeIf { it.isNotBlank() }
    val description: String? get() = message ?: patterns.joinToString(", ").takeIf { it.isNotBlank() }
}

@Serializable
data class PermissionTool(
    val messageID: String,
    val callID: String,
)

enum class V2ToolPhase { Pending, Running, Completed, Failed }
