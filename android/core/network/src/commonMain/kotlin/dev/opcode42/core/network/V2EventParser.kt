package dev.opcode42.core.network

import dev.opcode42.core.model.AppEvent
import dev.opcode42.core.model.Message
import dev.opcode42.core.model.MessageTime
import dev.opcode42.core.model.Opcode42Json
import kotlinx.serialization.SerializationException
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
    val data = envelope["data"] as? JsonObject ?: return null
    if (type == "server.connected") {
        val stream = data.text("stream") ?: return null
        return V2StreamFrame(id, connected = stream.isNotBlank())
    }
    val sessionId = data.text("sessionID") ?: return V2StreamFrame(id)
    val event = when (type) {
        "session.execution.started" -> AppEvent.SessionStatus(sessionId, "running")
        "session.execution.succeeded",
        "session.execution.failed",
        "session.execution.interrupted",
        -> AppEvent.V2TurnFinished(sessionId)
        "session.step.started" -> createAssistant(sessionId, data)
        "session.text.started", "session.reasoning.started",
        "session.text.delta", "session.reasoning.delta",
        "session.text.ended", "session.reasoning.ended",
        -> transcriptPart(type, sessionId, data)
        else -> null
    }
    return V2StreamFrame(id, event = event)
}

private fun createAssistant(sessionId: String, data: JsonObject): AppEvent? {
    val messageId = data.text("assistantMessageID") ?: return null
    val timestamp = (data["started"] as? JsonPrimitive)?.longOrNull ?: return null
    val model = data["model"] as? JsonObject
    return AppEvent.MessageUpdated(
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
