package dev.opcode42.core.sdk

import dev.opcode42.core.model.*
import kotlinx.serialization.json.*

internal fun decodeV2Session(json: JsonElement): Session {
    val session = json.jsonObject
    return Opcode42Json.decodeFromJsonElement(Session.serializer(), session).copy(
        directory = session.getValue("location").jsonObject.string("directory"),
        path = session.optionalString("subpath"),
        model = (session["model"] as? JsonObject)?.let {
            ModelRef(it.string("providerID"), it.string("id"), it.optionalString("variant"))
        },
    )
}

internal fun decodeV2Message(sessionId: String, message: JsonObject): Message? {
    val id = message.string("id")
    val kind = message.string("type")
    val time = message.getValue("time").jsonObject
    val created = time.getValue("created").jsonPrimitive.double.toLong()
    val model = message["model"] as? JsonObject
    val error = message["error"] as? JsonObject
    val parts: List<Part> = when (kind) {
        "user" -> buildList<Part> {
            val text = message.string("text")
            if (text.isNotEmpty()) add(TextPart("$id:text", sessionId, id, text = text))
            (message["files"] as? JsonArray)?.forEachIndexed { index, file ->
                val entry = file.jsonObject
                val mime = entry.string("mime")
                add(FilePart(
                    "$id:file:$index", sessionId, id, mime = mime,
                    filename = entry.optionalString("name"),
                    url = "data:$mime;base64,${entry.string("data")}",
                ))
            }
        }
        "assistant" -> message.getValue("content").jsonArray.mapIndexedNotNull { index, part ->
            decodeAssistantPart(v2ContentPartId(id, index), sessionId, id, part.jsonObject)
        }
        // Lifecycle messages are consumed by the V2 state layer. They are not chat bubbles.
        else -> return null
    }
    return Message(
        id = id,
        sessionID = sessionId,
        role = kind,
        time = MessageTime(created, time["completed"]?.jsonPrimitive?.doubleOrNull?.toLong()),
        parts = parts,
        error = error?.let { AssistantError(it.optionalString("type"), it.optionalString("message")) },
        modelID = model?.optionalString("id"),
        providerID = model?.optionalString("providerID"),
        agent = message.optionalString("agent"),
        tokens = (message["tokens"] as? JsonObject)?.let {
            Opcode42Json.decodeFromJsonElement(TokenUsage.serializer(), it)
        },
    )
}

private fun decodeAssistantPart(id: String, sessionId: String, messageId: String, part: JsonObject): Part? =
    when (part.string("type")) {
        "text" -> TextPart(id, sessionId, messageId, text = part.string("text"))
        "reasoning" -> ReasoningPart(id, sessionId, messageId, text = part.string("text"))
        "tool" -> ToolPart(
            v2ToolPartId(messageId, part.string("id")), sessionId, messageId,
            callID = part.string("id"), tool = part.string("name"),
            state = decodeToolState(part.getValue("state").jsonObject),
        )
        else -> null
    }

private fun decodeToolState(state: JsonObject): ToolState {
    val input = state["input"] as? JsonObject
    val metadata = state["metadata"] as? JsonObject
    return when (state.string("status")) {
        "running" -> ToolStateRunning(input = input, metadata = metadata)
        "completed" -> ToolStateCompleted(
            input = input,
            output = state.getValue("content").jsonArray.mapNotNull {
                it.jsonObject.optionalString("text")
            }.joinToString("\n"),
            metadata = metadata,
        )
        "error" -> ToolStateError(
            input = input, error = (state["error"] as? JsonObject)?.optionalString("message"),
            metadata = metadata,
        )
        else -> ToolStatePending(input = input)
    }
}
