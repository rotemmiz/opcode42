package dev.opcode42.core.sdk

import javax.inject.Inject
import javax.inject.Singleton
import kotlinx.serialization.json.*

data class V2PersistentPtySize(val rows: Int, val cols: Int)
data class V2PersistentPtyOutput(val head: Long, val tail: Long)

data class V2PersistentPtyInfo(
    val id: String,
    val sessionId: String,
    val title: String,
    val userTitle: String?,
    val foregroundProcess: String?,
    val command: String,
    val args: List<String>,
    val cwd: String,
    val status: String,
    val pid: Long,
    val exitCode: Long?,
    val size: V2PersistentPtySize,
    val output: V2PersistentPtyOutput,
)

enum class V2PersistentPtyRole(internal val wire: String) {
    Controller("controller"),
    Observer("observer"),
}

/** Experimental terminals stored independently of the OpenCode listener process. */
@Singleton
class V2PersistentPtyClient @Inject constructor(private val transport: HttpTransport) {
    suspend fun create(
        target: ServerRequestTarget,
        sessionId: String,
        cwd: String,
        title: String,
        command: String? = null,
        args: List<String> = emptyList(),
        environment: Map<String, String> = emptyMap(),
        size: V2PersistentPtySize? = null,
    ): V2PersistentPtyInfo = transport.postV2(target, terminalRoute(sessionId), buildJsonObject {
        put("cwd", cwd)
        put("title", title)
        put("args", buildJsonArray { args.forEach { add(it) } })
        put("env", buildJsonObject { environment.forEach { (key, value) -> put(key, value) } })
        command?.let { put("command", it) }
        size?.let { put("size", encodeSize(it.rows, it.cols)) }
    }) { it.persistentData().jsonObject.decodePersistentPty() }

    suspend fun list(target: ServerRequestTarget, sessionId: String): List<V2PersistentPtyInfo> =
        transport.readV2(target, terminalRoute(sessionId)) {
            it.persistentData().jsonArray.map { info -> info.jsonObject.decodePersistentPty() }
        }

    suspend fun get(target: ServerRequestTarget, ptyId: String): V2PersistentPtyInfo =
        transport.readV2(target, persistentRoute(ptyId)) { it.persistentData().jsonObject.decodePersistentPty() }

    suspend fun resize(
        target: ServerRequestTarget,
        ptyId: String,
        rows: Int,
        cols: Int,
        attachmentId: String? = null,
    ): V2PersistentPtyInfo = transport.putV2(target, persistentRoute(ptyId), buildJsonObject {
        put("size", encodeSize(rows, cols))
        attachmentId?.let { put("attachmentID", it) }
    }) { it.persistentData().jsonObject.decodePersistentPty() }

    suspend fun remove(target: ServerRequestTarget, ptyId: String) =
        transport.deleteV2(target, persistentRoute(ptyId))

    /** [cursor] is a byte offset. Each attachment negotiates its own single-use ticket. */
    suspend fun attach(
        target: ServerRequestTarget,
        ptyId: String,
        cursor: Long? = null,
        attachmentId: String? = null,
        role: V2PersistentPtyRole = V2PersistentPtyRole.Controller,
        takeover: Boolean = false,
    ): V2PersistentPtyConnection {
        require(cursor == null || cursor >= 0) { "Persistent PTY cursor must be a nonnegative byte offset" }
        val path = persistentRoute(ptyId)
        val ticket = transport.postV2(target, "$path/connect-token", body = null,
            headers = mapOf("X-Opencode-Ticket" to "1")) { it.persistentData().jsonObject.string("ticket") }
        val query = buildMap {
            put("ticket", ticket)
            put("role", role.wire)
            cursor?.let { put("cursor", it.toString()) }
            attachmentId?.let { put("attachment_id", it) }
            if (takeover) put("takeover", "true")
        }
        return V2PersistentPtyConnection.open { listener ->
            transport.ptyWebSocket(target, "$path/connect", query, listener)
        }
    }
}

private fun terminalRoute(sessionId: String): String = "/api/experimental/session/$sessionId/terminal"
private fun persistentRoute(ptyId: String): String = "/api/experimental/persistent-pty/$ptyId"
private fun JsonElement.persistentData(): JsonElement = jsonObject.getValue("data")

private fun encodeSize(rows: Int, cols: Int): JsonObject = buildJsonObject {
    put("rows", rows)
    put("cols", cols)
}

internal fun JsonObject.decodePersistentPty(): V2PersistentPtyInfo {
    val size = getValue("size").jsonObject
    val output = getValue("output").jsonObject
    return V2PersistentPtyInfo(
        id = string("id"),
        sessionId = string("sessionID"),
        title = string("title"),
        userTitle = optionalString("userTitle"),
        foregroundProcess = optionalString("foregroundProcess"),
        command = string("command"),
        args = getValue("args").jsonArray.map { it.jsonPrimitive.content },
        cwd = string("cwd"),
        status = string("status"),
        pid = getValue("pid").jsonPrimitive.long,
        exitCode = get("exitCode")?.jsonPrimitive?.longOrNull,
        size = V2PersistentPtySize(size.getValue("rows").jsonPrimitive.int, size.getValue("cols").jsonPrimitive.int),
        output = V2PersistentPtyOutput(output.getValue("head").jsonPrimitive.long, output.getValue("tail").jsonPrimitive.long),
    )
}
