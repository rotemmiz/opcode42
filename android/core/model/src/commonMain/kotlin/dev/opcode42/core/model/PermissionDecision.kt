package dev.opcode42.core.model

import kotlinx.serialization.Serializable
import kotlinx.serialization.json.JsonObject

enum class PermissionDecision(val wire: String) {
    Once("once"),
    Always("always"),
    Reject("reject"),
}

@Serializable
data class V2PermissionRequest(
    val id: String,
    val sessionID: String,
    val action: String,
    val resources: List<String>,
    val save: List<String> = emptyList(),
    val message: String? = null,
    val metadata: JsonObject? = null,
    val source: V2PermissionSource? = null,
)

@Serializable
data class V2PermissionSource(val type: String, val messageID: String, val id: String)

fun V2PermissionRequest.toPermissionRequest(): PermissionRequest = PermissionRequest(
    id = id,
    sessionID = sessionID,
    permission = action,
    patterns = resources,
    metadata = metadata,
    always = save,
    tool = source?.takeIf { it.type == "tool" }?.let { PermissionTool(it.messageID, it.id) },
    message = message,
)
