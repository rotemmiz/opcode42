package dev.opcode42.core.network

import dev.opcode42.core.model.AppEvent
import dev.opcode42.core.model.FormInfo
import dev.opcode42.core.model.V2PermissionRequest
import dev.opcode42.core.model.V2ToolPhase
import dev.opcode42.core.model.toPermissionRequest
import dev.opcode42.core.model.Message
import dev.opcode42.core.model.MessageTime
import dev.opcode42.core.model.ModelRef
import dev.opcode42.core.model.Opcode42Json
import dev.opcode42.core.model.PromptDelivery
import dev.opcode42.core.model.SessionInboxItem
import dev.opcode42.core.model.SessionRevert
import kotlinx.serialization.SerializationException
import kotlinx.serialization.json.JsonNull
import kotlinx.serialization.json.JsonArray
import kotlinx.serialization.KSerializer
import kotlinx.serialization.json.JsonObject
import kotlinx.serialization.json.JsonPrimitive
import kotlinx.serialization.json.intOrNull
import kotlinx.serialization.json.longOrNull

internal data class V2StreamFrame(
    val id: String,
    val connected: Boolean = false,
    val event: AppEvent? = null,
)

internal fun parseV2StreamFrame(raw: String): V2StreamFrame? {
    val envelope = try {
        Opcode42Json.parseToJsonElement(raw) as? JsonObject ?: return null
    } catch (_: SerializationException) {
        return null
    }
    val id = envelope.text("id") ?: return null
    val type = envelope.text("type") ?: return null
    val payload = envelope["data"] ?: return null
    if (type in catalogEvents && payload != JsonNull) return V2StreamFrame(id, event = AppEvent.V2CatalogChanged)
    val data = payload as? JsonObject ?: return null
    if (type == "server.connected") {
        val stream = data.text("stream") ?: return null
        return V2StreamFrame(id, connected = stream.isNotBlank())
    }
    if (type == "form.created") {
        val payload = data["form"] as? JsonObject ?: return null
        return V2StreamFrame(id, event = decodeDecision(FormInfo.serializer(), payload)?.let { AppEvent.V2FormCreated(it) })
    }
    val sessionId = data.text("sessionID") ?: return V2StreamFrame(id)
    val event = when (type) {
        "session.agent.selected" -> data.text("agent")?.let { AppEvent.V2SessionAgentSelected(sessionId, it) }
        "session.model.selected" -> (data["model"] as? JsonObject)?.modelRef()?.let {
            AppEvent.V2SessionModelSelected(sessionId, it)
        }
        "form.replied", "form.cancelled" -> data.text("id")?.let { AppEvent.V2FormSettled(sessionId, it) }
        "permission.asked" -> decodeDecision(V2PermissionRequest.serializer(), data)?.let {
            AppEvent.PermissionAsked(it.toPermissionRequest())
        }
        "permission.replied" -> data.text("requestID")?.let { AppEvent.V2PermissionReplied(sessionId, it) }
        "session.revert.staged" -> {
            val value = data["revert"] as? JsonObject ?: return V2StreamFrame(id)
            val staged = try {
                Opcode42Json.decodeFromJsonElement(SessionRevert.serializer(), value)
            } catch (_: SerializationException) {
                return V2StreamFrame(id)
            }
            AppEvent.V2RevertChanged(sessionId, staged)
        }
        "session.revert.cleared" -> AppEvent.V2RevertChanged(sessionId)
        "session.revert.committed" -> AppEvent.V2RevertChanged(sessionId, committed = true)
        "session.inbox.enqueued" -> inboxEnqueued(envelope, data, sessionId)
        "session.inbox.delivered", "session.inbox.cancelled" -> data.text("inboxID")?.let {
            AppEvent.V2InboxResolved(sessionId, it, delivered = type == "session.inbox.delivered")
        }
        "session.inbox.delivery.changed" -> {
            val inboxId = data.text("inboxID") ?: return V2StreamFrame(id)
            val delivery = data.delivery() ?: return V2StreamFrame(id)
            AppEvent.V2InboxDeliveryChanged(sessionId, inboxId, delivery)
        }
        "session.execution.started" -> AppEvent.SessionStatus(sessionId, "running")
        "session.execution.succeeded", "session.execution.interrupted" -> AppEvent.V2TurnFinished(sessionId)
        "session.execution.failed" -> AppEvent.V2TurnFinished(
            sessionId, (data["error"] as? JsonObject)?.text("message") ?: "The turn failed.",
        )
        "session.retry.scheduled" -> AppEvent.SessionStatus(
            sessionId, "retry", (data["attempt"] as? JsonPrimitive)?.intOrNull,
        )
        "session.tool.input.started", "session.tool.called", "session.tool.progress",
        "session.tool.success", "session.tool.failed" -> toolUpdate(type, envelope, data, sessionId)
        "session.step.started" -> createAssistant(sessionId, data)
        "session.text.started", "session.reasoning.started",
        "session.text.delta", "session.reasoning.delta",
        "session.text.ended", "session.reasoning.ended",
        -> transcriptPart(type, sessionId, data)
        else -> null
    }
    return V2StreamFrame(id, event = event)
}

private fun inboxEnqueued(envelope: JsonObject, data: JsonObject, sessionId: String): AppEvent? {
    val item = data["item"] as? JsonObject ?: return null
    val payload = item["payload"] as? JsonObject
    return AppEvent.V2InboxEnqueued(SessionInboxItem(
        id = data.text("inboxID") ?: return null,
        sessionId = sessionId,
        created = (envelope["created"] as? JsonPrimitive)?.longOrNull ?: return null,
        type = item.text("type") ?: return null,
        delivery = item.delivery() ?: return null,
        text = payload?.text("text"),
    ))
}

private fun JsonObject.delivery(): PromptDelivery? {
    val value = text("delivery") ?: return null
    return PromptDelivery.entries.firstOrNull { it.wire == value }
}

private fun createAssistant(sessionId: String, data: JsonObject): AppEvent? {
    val messageId = data.text("assistantMessageID") ?: return null
    val timestamp = (data["started"] as? JsonPrimitive)?.longOrNull ?: return null
    val model = data["model"] as? JsonObject
    return AppEvent.V2AssistantStarted(
        Message(
            id = messageId,
            sessionID = sessionId,
            role = "assistant",
            time = MessageTime(timestamp),
            parts = emptyList(),
            agent = data.text("agent"),
            modelID = model?.text("id"),
            providerID = model?.text("providerID"),
        ),
    )
}

private fun toolUpdate(type: String, envelope: JsonObject, data: JsonObject, sessionId: String): AppEvent? {
    val messageId = data.text("assistantMessageID") ?: return null
    val callId = data.text("id") ?: return null
    val phase = when (type) {
        "session.tool.input.started" -> V2ToolPhase.Pending
        "session.tool.success" -> V2ToolPhase.Completed
        "session.tool.failed" -> V2ToolPhase.Failed
        else -> V2ToolPhase.Running
    }
    val output = (data["content"] as? JsonArray)
        ?.mapNotNull { (it as? JsonObject)?.text("text") }
        ?.joinToString("\n")
        ?.takeIf { it.isNotEmpty() }
    return AppEvent.V2ToolUpdated(
        sessionId, messageId, callId, phase,
        name = data.text("name"),
        input = data["input"] as? JsonObject,
        metadata = data["metadata"] as? JsonObject,
        output = output,
        error = (data["error"] as? JsonObject)?.text("message"),
        created = (envelope["created"] as? JsonPrimitive)?.longOrNull,
    )
}

private fun transcriptPart(type: String, sessionId: String, data: JsonObject): AppEvent? {
    val messageId = data.text("assistantMessageID") ?: return null
    val ordinal = (data["ordinal"] as? JsonPrimitive)?.intOrNull?.takeIf { it >= 0 } ?: return null
    val phase = type.substringAfterLast('.')
    val text = when (phase) {
        "delta" -> data.text("delta") ?: return null
        "ended" -> data.text("text") ?: return null
        else -> ""
    }
    return AppEvent.V2TranscriptText(
        sessionId = sessionId,
        messageId = messageId,
        ordinal = ordinal,
        reasoning = type.startsWith("session.reasoning."),
        text = text,
        append = phase == "delta",
    )
}

private fun JsonObject.text(key: String): String? =
    (get(key) as? JsonPrimitive)?.takeIf { it.isString }?.content


private val catalogEvents = setOf("model.updated", "provider.updated", "agent.updated", "plugin.updated")


private fun JsonObject.modelRef(): ModelRef? {
    val provider = text("providerID") ?: return null
    val model = text("id") ?: return null
    return ModelRef(provider, model, text("variant"))
}

private fun <T> decodeDecision(serializer: KSerializer<T>, data: JsonObject): T? = try {
    Opcode42Json.decodeFromJsonElement(serializer, data)
} catch (_: SerializationException) {
    null
}
