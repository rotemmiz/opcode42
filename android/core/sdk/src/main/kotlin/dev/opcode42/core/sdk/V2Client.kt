package dev.opcode42.core.sdk

import dev.opcode42.core.model.FilePartInput
import dev.opcode42.core.model.ModelRef
import dev.opcode42.core.model.Opcode42Json
import dev.opcode42.core.model.PromptDelivery
import dev.opcode42.core.model.SessionInboxItem
import dev.opcode42.core.model.AppEvent
import dev.opcode42.core.model.Project
import dev.opcode42.core.model.ProjectTime
import dev.opcode42.core.model.ServerInfo
import dev.opcode42.core.model.Session
import kotlinx.serialization.SerializationException
import kotlinx.serialization.json.*
import java.io.IOException

class IncompatibleServerException(cause: Throwable? = null) :
    IOException("This server did not return OpenCode V2 discovery information.", cause)

data class CursorPage<T>(val items: List<T>, val next: String?)

data class V2Location(val directory: String, val projectId: String)

data class WorkspaceOption(val directory: String, val name: String)

class V2Client internal constructor(private val transport: HttpTransport) {
    fun target(): ServerRequestTarget = transport.requestTarget()

    suspend fun discover(url: String, password: String?): ServerInfo = try {
        transport.readV2(ServerRequestTarget(url, password, null), "/api/info", parse = ::decodeServerInfo)
    } catch (e: SerializationException) {
        throw IncompatibleServerException(e)
    }

    suspend fun projects(target: ServerRequestTarget): List<Project> =
        transport.readV2(target, "/api/project") { json ->
            json.jsonArray.map { entry ->
                val project = entry.jsonObject
                Project(
                    id = project.string("id"),
                    worktree = project.string("canonical"),
                    sandboxes = project.getValue("sandboxes").jsonArray.map { it.jsonPrimitive.content },
                    vcs = project.optionalString("vcs"),
                    time = Opcode42Json.decodeFromJsonElement(ProjectTime.serializer(), project.getValue("time")),
                    name = project.optionalString("name"),
                )
            }
        }

    suspend fun location(target: ServerRequestTarget, directory: String? = null): V2Location =
        transport.readV2(target, "/api/location", locationQuery(directory)) { json ->
            val location = json.jsonObject
            V2Location(location.string("directory"), location.getValue("project").jsonObject.string("id"))
        }

    suspend fun references(target: ServerRequestTarget, directory: String): List<WorkspaceOption> =
        transport.readV2(target, "/api/reference", locationQuery(directory)) { json ->
            json.jsonObject.getValue("data").jsonArray.map {
                val reference = it.jsonObject
                WorkspaceOption(reference.string("path"), reference.string("name"))
            }
        }

    suspend fun worktrees(target: ServerRequestTarget, projectId: String): List<WorkspaceOption> =
        transport.readV2(target, "/api/worktree", mapOf("projectID" to projectId)) { json ->
            json.jsonArray.map {
                val directory = it.jsonObject.string("directory")
                WorkspaceOption(directory, directory.substringAfterLast('/'))
            }
        }

    suspend fun sessions(
        target: ServerRequestTarget,
        cursor: String? = null,
        projectId: String? = null,
        directory: String? = null,
        search: String? = null,
        archived: Boolean? = null,
    ): CursorPage<Session> {
        val query = if (cursor != null) mapOf("cursor" to cursor) else buildMap {
            put("limit", PAGE_SIZE)
            put("order", "desc")
            archived?.let { put("archived", it.toString()) }
            projectId?.let { put("project", it) }
            directory?.let { put("directory", it) }
            search?.takeIf { it.isNotBlank() }?.let { put("search", it) }
        }
        return transport.readV2(target, "/api/session", query) { page(it, ::decodeV2Session) }
    }

    suspend fun session(target: ServerRequestTarget, sessionId: String): Session =
        transport.readV2(target, "/api/session/$sessionId") { decodeV2Session(it.jsonObject.getValue("data")) }

    suspend fun createSession(
        target: ServerRequestTarget,
        directory: String? = null,
        title: String? = null,
        id: String? = null,
    ): Session = transport.postV2(target, "/api/session", buildJsonObject {
        directory?.let { put("location", buildJsonObject { put("directory", it) }) }
        title?.let { put("title", it) }
        id?.let { put("id", it) }
    }) { decodeV2Session(it.jsonObject.getValue("data")) }

    suspend fun forkSession(target: ServerRequestTarget, sessionId: String, before: String? = null): Session =
        transport.postV2(target, "/api/session/$sessionId/fork", buildJsonObject {
            before?.let { put("before", it) }
        }) { decodeV2Session(it.jsonObject.getValue("data")) }

    suspend fun renameSession(target: ServerRequestTarget, sessionId: String, title: String): Session {
        transport.patchV2(target, "/api/session/$sessionId", buildJsonObject { put("title", title) })
        return session(target, sessionId)
    }

    suspend fun archiveSession(target: ServerRequestTarget, sessionId: String, archived: Boolean): Session {
        transport.patchV2(target, "/api/session/$sessionId", buildJsonObject { put("archived", archived) })
        return session(target, sessionId)
    }

    suspend fun deleteSession(target: ServerRequestTarget, sessionId: String) =
        transport.deleteV2(target, "/api/session/$sessionId")

    suspend fun admitPrompt(
        target: ServerRequestTarget,
        sessionId: String,
        requestId: String,
        text: String,
        attachments: List<FilePartInput> = emptyList(),
        delivery: PromptDelivery = PromptDelivery.Steer,
        resume: Boolean = true,
    ): SessionInboxItem = transport.postV2(
        target, "/api/session/$sessionId/prompt",
        encodeV2Prompt(requestId, text, attachments, delivery, resume),
    ) {
        decodeV2InboxItem(it.jsonObject.getValue("data")).also { item ->
            if (item.sessionId != sessionId || item.id != requestId || item.type != "user") {
                throw SerializationException("V2 returned an unrelated prompt admission")
            }
        }
    }

    suspend fun inbox(target: ServerRequestTarget, sessionId: String): List<SessionInboxItem> =
        transport.readV2(target, "/api/session/$sessionId/inbox") {
            it.jsonObject.getValue("data").jsonArray.map(::decodeV2InboxItem)
        }

    suspend fun updateInboxDelivery(
        target: ServerRequestTarget,
        sessionId: String,
        inboxId: String,
        delivery: PromptDelivery,
    ) = transport.patchV2(target, "/api/session/$sessionId/inbox/$inboxId", buildJsonObject {
        put("delivery", delivery.wire)
    })

    suspend fun cancelInboxItem(target: ServerRequestTarget, sessionId: String, inboxId: String) =
        transport.deleteV2(target, "/api/session/$sessionId/inbox/$inboxId")

    suspend fun switchAgent(target: ServerRequestTarget, sessionId: String, agent: String) =
        transport.postV2NoContent(target, "/api/session/$sessionId/agent", buildJsonObject { put("agent", agent) })

    suspend fun switchModel(target: ServerRequestTarget, sessionId: String, model: ModelRef) =
        transport.postV2NoContent(target, "/api/session/$sessionId/model", buildJsonObject {
            put("model", buildJsonObject {
                put("providerID", model.providerID)
                put("id", model.modelID)
                model.variant?.let { put("variant", it) }
            })
        })

    suspend fun interrupt(target: ServerRequestTarget, sessionId: String, resume: Boolean = false): Boolean =
        transport.postV2(
            target, "/api/session/$sessionId/interrupt", body = null,
            query = if (resume) mapOf("resume" to "true") else emptyMap(),
        ) { it.jsonObject.getValue("interrupted").jsonPrimitive.boolean }

    suspend fun sessionStatus(target: ServerRequestTarget, sessionId: String): AppEvent.SessionStatus =
        transport.readV2(target, "/api/session/active") { json ->
            val active = json.jsonObject.getValue("data").jsonObject[sessionId] as? JsonObject
            AppEvent.SessionStatus(sessionId, active?.optionalString("type") ?: "idle")
        }

    suspend fun messages(target: ServerRequestTarget, sessionId: String, cursor: String? = null) =
        transport.readV2(
            target, "/api/session/$sessionId/message",
            if (cursor == null) mapOf("limit" to PAGE_SIZE, "order" to "desc") else mapOf("cursor" to cursor),
        ) { page(it) { message -> decodeV2Message(sessionId, message.jsonObject) } }

    private fun locationQuery(directory: String?) =
        directory?.let { mapOf("location[directory]" to it) }.orEmpty()

    private fun <T : Any> page(json: JsonElement, decode: (JsonElement) -> T?): CursorPage<T> {
        val obj = json.jsonObject
        val rows = obj.getValue("data").jsonArray
        val cursor = obj.getValue("cursor").jsonObject.optionalString("next")
        return CursorPage(rows.mapNotNull(decode), cursor.takeIf { rows.isNotEmpty() })
    }

    private companion object {
        const val PAGE_SIZE = "20"
    }
}

private fun decodeServerInfo(json: JsonElement): ServerInfo {
    val info = json as? JsonObject ?: throw IncompatibleServerException()
    val version = info.optionalString("version")?.takeIf { it.isNotBlank() }
        ?: throw IncompatibleServerException()
    val pid = info["pid"] as? JsonPrimitive
    val urls = info["urls"] as? JsonArray
    val paths = info["paths"] as? JsonObject
    if (pid == null || pid.isString || pid.longOrNull?.let { it in 0L..9_007_199_254_740_991L } != true ||
        urls == null || urls.any { it !is JsonPrimitive || !it.isString } || paths?.optionalString("tmp") == null
    ) throw IncompatibleServerException()
    return ServerInfo(version)
}

internal fun JsonObject.optionalString(key: String): String? =
    (get(key) as? JsonPrimitive)?.takeIf { it.isString }?.content

internal fun JsonObject.string(key: String): String =
    optionalString(key) ?: throw SerializationException("Missing or invalid $key")
