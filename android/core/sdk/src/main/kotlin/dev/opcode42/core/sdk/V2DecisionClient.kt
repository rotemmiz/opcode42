package dev.opcode42.core.sdk

import dev.opcode42.core.model.FormDetail
import dev.opcode42.core.model.FormInfo
import dev.opcode42.core.model.Opcode42Json
import dev.opcode42.core.model.PermissionDecision
import dev.opcode42.core.model.V2PermissionRequest
import kotlinx.serialization.KSerializer
import kotlinx.serialization.json.JsonObject
import kotlinx.serialization.json.buildJsonObject
import kotlinx.serialization.json.jsonArray
import kotlinx.serialization.json.jsonObject
import kotlinx.serialization.json.put

class V2DecisionClient internal constructor(private val transport: HttpTransport) {
    suspend fun forms(target: ServerRequestTarget, sessionId: String): List<FormInfo> =
        list(target, "/api/session/$sessionId/form", FormInfo.serializer())
            .filter { it.sessionID == sessionId }

    suspend fun form(target: ServerRequestTarget, sessionId: String, formId: String): FormDetail =
        transport.readV2(target, "/api/session/$sessionId/form/$formId") {
            Opcode42Json.decodeFromJsonElement(FormDetail.serializer(), it.jsonObject.getValue("data"))
        }

    suspend fun replyForm(
        target: ServerRequestTarget,
        sessionId: String,
        formId: String,
        answer: JsonObject,
    ) = transport.postV2NoContent(
        target, "/api/session/$sessionId/form/$formId/reply", buildJsonObject { put("answer", answer) },
    )

    suspend fun cancelForm(target: ServerRequestTarget, sessionId: String, formId: String) =
        transport.deleteV2(target, "/api/session/$sessionId/form/$formId")

    suspend fun permissions(target: ServerRequestTarget, sessionId: String): List<V2PermissionRequest> =
        list(target, "/api/session/$sessionId/permission", V2PermissionRequest.serializer())
            .filter { it.sessionID == sessionId }

    suspend fun permissionsAt(target: ServerRequestTarget, directory: String): List<V2PermissionRequest> =
        list(target, "/api/permission/request", V2PermissionRequest.serializer(), mapOf("location[directory]" to directory))

    suspend fun replyPermission(
        target: ServerRequestTarget,
        sessionId: String,
        requestId: String,
        decision: PermissionDecision,
        message: String? = null,
    ) = transport.postV2NoContent(
        target, "/api/session/$sessionId/permission/$requestId/reply", buildJsonObject {
            put("decision", decision.wire)
            message?.takeIf { it.isNotBlank() }?.let { put("message", it) }
        },
    )

    private suspend fun <T> list(
        target: ServerRequestTarget,
        path: String,
        serializer: KSerializer<T>,
        query: Map<String, String> = emptyMap(),
    ): List<T> =
        transport.readV2(target, path, query) { body ->
            body.jsonObject.getValue("data").jsonArray.map { Opcode42Json.decodeFromJsonElement(serializer, it) }
        }
}
