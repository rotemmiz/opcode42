package dev.opcode42.core.sdk

import dev.opcode42.core.model.Opcode42Json
import kotlinx.serialization.EncodeDefault
import kotlinx.serialization.ExperimentalSerializationApi
import kotlinx.serialization.KSerializer
import kotlinx.serialization.SerialName
import kotlinx.serialization.Serializable
import kotlinx.serialization.json.JsonElement
import kotlinx.serialization.json.JsonObject
import kotlinx.serialization.json.jsonObject

@Serializable
enum class V2PushLevel {
    @SerialName("all")
    All,
    @SerialName("attention")
    Attention,
    @SerialName("none")
    None,
}

@Serializable
enum class V2PushPlatform {
    @SerialName("android")
    Android,
    @SerialName("ios")
    Ios,
}

@Serializable
data class V2PushDeviceSettings(val default: V2PushLevel)

@Serializable
data class V2PushBell(val level: V2PushLevel, val until: Long? = null)

@Serializable
data class V2PushSettings(val paused: Boolean, val until: Long? = null)

@OptIn(ExperimentalSerializationApi::class)
@Serializable
data class V2PushRegistration(
    val callbackURL: String,
    val expiresAt: Long,
    val publicKey: String,
    val name: String,
    @EncodeDefault val platform: V2PushPlatform = V2PushPlatform.Android,
    val settings: V2PushDeviceSettings? = null,
)

@Serializable
data class V2PushRegistered(val publicKey: String)

@Serializable
data class V2PushDeviceTime(val created: Long, val updated: Long)

@Serializable
data class V2PushDevice(
    val id: String,
    val name: String,
    val platform: V2PushPlatform,
    val expiresAt: Long,
    val settings: V2PushDeviceSettings,
    val paused: Boolean,
    val sessions: Map<String, V2PushBell>,
    val time: V2PushDeviceTime,
)

@Serializable
data class V2PushInfo(
    val settings: V2PushSettings,
    val devices: List<V2PushDevice>,
    val sessions: Map<String, V2PushBell>,
)

@Serializable
private data class V2PushDevicePatch(
    val paused: Boolean? = null,
    val settings: V2PushDeviceSettings? = null,
)

/** Native experimental push routes. All requests use the explicitly captured server target. */
class V2PushClient internal constructor(private val transport: HttpTransport) {
    suspend fun info(target: ServerRequestTarget): V2PushInfo =
        transport.readV2(target, root) { it.decodeData(V2PushInfo.serializer()) }

    suspend fun register(
        target: ServerRequestTarget,
        deviceId: String,
        registration: V2PushRegistration,
    ): V2PushRegistered =
        transport.putV2(target, device(deviceId), registration.encodeObject(V2PushRegistration.serializer())) {
            it.decodeData(V2PushRegistered.serializer())
        }

    suspend fun updateDevice(
        target: ServerRequestTarget,
        deviceId: String,
        paused: Boolean? = null,
        defaultLevel: V2PushLevel? = null,
    ): V2PushDevice {
        val patch = V2PushDevicePatch(paused, defaultLevel?.let(::V2PushDeviceSettings))
        return transport.patchV2(target, device(deviceId), patch.encodeObject(V2PushDevicePatch.serializer())) {
            it.decodeData(V2PushDevice.serializer())
        }
    }

    suspend fun revoke(target: ServerRequestTarget, deviceId: String) =
        transport.deleteV2(target, device(deviceId))

    suspend fun setDeviceBell(
        target: ServerRequestTarget,
        deviceId: String,
        sessionId: String,
        bell: V2PushBell,
    ): V2PushBell = putBell(target, device(deviceId) + session(sessionId), bell)

    suspend fun clearDeviceBell(target: ServerRequestTarget, deviceId: String, sessionId: String) =
        transport.deleteV2(target, device(deviceId) + session(sessionId))

    suspend fun setSessionBell(target: ServerRequestTarget, sessionId: String, bell: V2PushBell): V2PushBell =
        putBell(target, root + session(sessionId), bell)

    suspend fun clearSessionBell(target: ServerRequestTarget, sessionId: String) =
        transport.deleteV2(target, root + session(sessionId))

    suspend fun setSettings(target: ServerRequestTarget, settings: V2PushSettings): V2PushSettings =
        transport.putV2(target, "$root/settings", settings.encodeObject(V2PushSettings.serializer())) {
            it.decodeData(V2PushSettings.serializer())
        }

    private suspend fun putBell(target: ServerRequestTarget, path: String, bell: V2PushBell): V2PushBell =
        transport.putV2(target, path, bell.encodeObject(V2PushBell.serializer())) {
            it.decodeData(V2PushBell.serializer())
        }

    private fun device(id: String): String {
        require(deviceIdPattern.matches(id)) { "Expected a lowercase canonical device UUID." }
        return "$root/device/$id"
    }

    private fun session(id: String): String {
        require(id.startsWith("ses") && '/' !in id) { "Expected a single session ID." }
        return "/session/$id"
    }

    private fun <T> T.encodeObject(serializer: KSerializer<T>): JsonObject =
        Opcode42Json.encodeToJsonElement(serializer, this).jsonObject

    private fun <T> JsonElement.decodeData(serializer: KSerializer<T>): T =
        Opcode42Json.decodeFromJsonElement(serializer, jsonObject.getValue("data"))

    private companion object {
        const val root = "/api/experimental/push"
        val deviceIdPattern = Regex("[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}")
    }
}
