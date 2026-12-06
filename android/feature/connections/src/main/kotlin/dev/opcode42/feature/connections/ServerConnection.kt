package dev.opcode42.feature.connections

import dev.opcode42.core.model.ServerInfo
import dev.opcode42.core.network.HttpConfig
import kotlinx.serialization.Serializable
import java.net.URI
import java.net.URISyntaxException

/**
 * Mirrors opencode's ServerConnection.Http from
 * packages/app/src/context/server.tsx:71-83.
 */
sealed class ServerConnection {
    abstract val http: HttpConfig
    abstract val displayName: String?
    abstract val verifiedVersion: String?

    val protocolLabel: String? get() = verifiedVersion?.let { ServerInfo(it).label }

    /** Stable identifier for deduplication — uses the normalized URL. */
    fun key(): String = when (this) {
        is Http -> http.url
    }

    data class Http(
        override val http: HttpConfig,
        override val displayName: String? = null,
        val directory: String? = null,
        override val verifiedVersion: String? = null,
        val persistentPty: Boolean? = null,
    ) : ServerConnection() {
        override fun toString(): String = "ServerConnection.Http(${http.url})"
    }
}

@Serializable
data class PersistedConnection(
    val url: String,
    val username: String? = null, // Retained to read connections saved by older APKs.
    val password: String? = null,
    val displayName: String? = null,
    val directory: String? = null,
    val verifiedVersion: String? = null,
) {
    override fun toString(): String = "PersistedConnection"
}

fun PersistedConnection.toServerConnection() = ServerConnection.Http(
    http = HttpConfig(url, password = password),
    displayName = displayName,
    directory = directory,
    verifiedVersion = verifiedVersion,
)

fun ServerConnection.Http.toPersisted() = PersistedConnection(
    url = http.url,
    password = http.password,
    displayName = displayName,
    directory = directory,
    verifiedVersion = verifiedVersion,
)

/** Use the URL as a base path, with an implicit HTTP scheme for bare host names. */
fun normalizeServerUrl(raw: String): String {
    val trimmed = raw.trim()
    val url = if ("://" in trimmed) trimmed else "http://$trimmed"
    val parsed = try {
        URI(url)
    } catch (e: URISyntaxException) {
        throw IllegalArgumentException("Invalid server URL", e)
    }
    val scheme = requireNotNull(parsed.scheme).lowercase()
    require(scheme == "http" || scheme == "https")
    require(parsed.host != null && (parsed.port == -1 || parsed.port in 1..65535))
    require(parsed.rawUserInfo == null && parsed.rawQuery == null && parsed.rawFragment == null)
    return "$scheme://${url.substringAfter("://").trimEnd('/')}"
}
