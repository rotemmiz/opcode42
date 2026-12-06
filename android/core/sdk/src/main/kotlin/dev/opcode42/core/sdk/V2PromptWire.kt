package dev.opcode42.core.sdk

import dev.opcode42.core.model.FilePartInput
import dev.opcode42.core.model.PromptDelivery
import dev.opcode42.core.model.SessionInboxItem
import kotlinx.serialization.SerializationException
import kotlinx.serialization.json.JsonArray
import kotlinx.serialization.json.JsonElement
import kotlinx.serialization.json.JsonObject
import kotlinx.serialization.json.add
import kotlinx.serialization.json.buildJsonArray
import kotlinx.serialization.json.buildJsonObject
import kotlinx.serialization.json.double
import kotlinx.serialization.json.jsonObject
import kotlinx.serialization.json.jsonPrimitive
import kotlinx.serialization.json.put

internal fun encodeV2Prompt(
    id: String,
    text: String,
    attachments: List<FilePartInput>,
    delivery: PromptDelivery,
    resume: Boolean,
): JsonObject = buildJsonObject {
    put("id", id)
    put("text", text)
    put("delivery", delivery.wire)
    put("resume", resume)
    if (attachments.isNotEmpty()) put("files", encodeV2Files(attachments))
}

internal fun encodeV2Files(attachments: List<FilePartInput>): JsonArray = buildJsonArray {
    attachments.forEach { attachment ->
        add(buildJsonObject {
            put("uri", attachment.url)
            attachment.name?.let { put("name", it) }
            attachment.mention?.let { mention ->
                put("mention", buildJsonObject {
                    put("start", mention.start)
                    put("end", mention.end)
                    put("text", mention.text)
                })
            }
        })
    }
}

internal fun decodeV2InboxItem(json: JsonElement): SessionInboxItem {
    val item = json.jsonObject
    val rawDelivery = item.string("delivery")
    val delivery = PromptDelivery.entries.firstOrNull { it.wire == rawDelivery }
        ?: throw SerializationException("Unknown V2 inbox delivery")
    return SessionInboxItem(
        id = item.string("id"),
        sessionId = item.string("sessionID"),
        created = item.getValue("time").jsonObject.getValue("created").jsonPrimitive.double.toLong(),
        type = item.string("type"),
        delivery = delivery,
        text = (item["payload"] as? JsonObject)?.optionalString("text"),
    )
}
