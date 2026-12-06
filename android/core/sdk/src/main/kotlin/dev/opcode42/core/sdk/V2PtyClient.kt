package dev.opcode42.core.sdk

import kotlinx.serialization.json.*

/** A standard PTY, including its authoritative server location and retained exit state. */
data class V2PtyInfo(
    val id: String,
    val directory: String,
    val title: String,
    val command: String,
    val args: List<String>,
    val cwd: String,
    val status: String,
    val pid: Long,
    val exitCode: Long?,
)

/** A short-lived, single-use ticket. Its value is omitted from the default string representation. */
class V2PtyConnectToken(val ticket: String, val expiresIn: Long, val directory: String)

class V2PtyClient internal constructor(private val transport: HttpTransport) {
    suspend fun create(
        target: ServerRequestTarget,
        directory: String? = null,
        cwd: String? = directory,
        command: String? = null,
        args: List<String>? = null,
        title: String? = null,
        environment: Map<String, String>? = null,
    ): V2PtyInfo = transport.postV2(target, "/api/pty", buildJsonObject {
        cwd?.let { put("cwd", it) }
        command?.let { put("command", it) }
        args?.let { values -> put("args", buildJsonArray { values.forEach { add(it) } }) }
        title?.let { put("title", it) }
        environment?.let { values -> put("env", buildJsonObject { values.forEach { (name, value) -> put(name, value) } }) }
    }, query = locationQuery(directory)) { it.decodePty() }

    suspend fun list(target: ServerRequestTarget, directory: String? = null): List<V2PtyInfo> =
        transport.readV2(target, "/api/pty", locationQuery(directory)) {
            val envelope = it.jsonObject
            val resolved = envelope.directory()
            envelope.getValue("data").jsonArray.map { entry -> entry.jsonObject.decodePty(resolved) }
        }

    suspend fun get(target: ServerRequestTarget, ptyId: String, directory: String? = null): V2PtyInfo =
        transport.readV2(target, "/api/pty/$ptyId", locationQuery(directory)) { it.decodePty() }

    suspend fun resize(
        target: ServerRequestTarget,
        ptyId: String,
        rows: Int,
        cols: Int,
        directory: String? = null,
    ): V2PtyInfo = transport.putV2(target, "/api/pty/$ptyId", buildJsonObject {
        put("size", buildJsonObject {
            put("rows", rows)
            put("cols", cols)
        })
    }, query = locationQuery(directory)) { it.decodePty() }

    suspend fun remove(target: ServerRequestTarget, ptyId: String, directory: String? = null) =
        transport.deleteV2(target, "/api/pty/$ptyId", locationQuery(directory))

    suspend fun connectToken(target: ServerRequestTarget, ptyId: String, directory: String? = null): V2PtyConnectToken =
        transport.postV2(
            target, "/api/pty/$ptyId/connect-token", body = null, query = locationQuery(directory),
            headers = mapOf("X-Opencode-Ticket" to "1"),
        ) {
            val envelope = it.jsonObject
            val data = envelope.getValue("data").jsonObject
            V2PtyConnectToken(data.string("ticket"), data.getValue("expires_in").jsonPrimitive.long, envelope.directory())
        }

    /** Connect with a fresh ticket. Omit [cursor] for retained output or pass -1 to start at the end. */
    suspend fun connect(
        target: ServerRequestTarget,
        ptyId: String,
        directory: String? = null,
        cursor: Long? = null,
    ): V2PtyConnection {
        require(cursor == null || cursor >= -1) { "PTY cursor must be -1 or a nonnegative offset" }
        val token = connectToken(target, ptyId, directory)
        val query = buildMap {
            put("ticket", token.ticket)
            putAll(locationQuery(token.directory))
            cursor?.let { put("cursor", it.toString()) }
        }
        return V2PtyConnection.open { listener ->
            transport.ptyWebSocket(target, "/api/pty/$ptyId/connect", query, listener)
        }
    }
}

private fun locationQuery(directory: String?): Map<String, String> =
    directory?.let { mapOf("location[directory]" to it) }.orEmpty()

private fun JsonObject.directory(): String = getValue("location").jsonObject.string("directory")

private fun JsonElement.decodePty(): V2PtyInfo {
    val envelope = jsonObject
    return envelope.getValue("data").jsonObject.decodePty(envelope.directory())
}

private fun JsonObject.decodePty(directory: String) = V2PtyInfo(
    id = string("id"),
    directory = directory,
    title = string("title"),
    command = string("command"),
    args = getValue("args").jsonArray.map { it.jsonPrimitive.content },
    cwd = string("cwd"),
    status = string("status"),
    pid = getValue("pid").jsonPrimitive.long,
    exitCode = get("exitCode")?.jsonPrimitive?.longOrNull,
)
