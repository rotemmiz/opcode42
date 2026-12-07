package dev.opcode42.feature.notifications

import android.content.Context
import dagger.Binds
import dagger.Module
import dagger.hilt.InstallIn
import dagger.hilt.android.qualifiers.ApplicationContext
import dagger.hilt.components.SingletonComponent
import dev.opcode42.core.model.Opcode42Json
import java.io.ByteArrayOutputStream
import java.io.IOException
import java.net.URI
import javax.inject.Inject
import javax.inject.Singleton
import javax.net.ssl.HttpsURLConnection
import kotlinx.coroutines.Dispatchers
import kotlinx.coroutines.withContext
import kotlinx.serialization.json.buildJsonObject
import kotlinx.serialization.json.jsonObject
import kotlinx.serialization.json.jsonPrimitive
import kotlinx.serialization.json.longOrNull
import kotlinx.serialization.json.put

interface PushCallbackProvisioner {
    val configured: Boolean
    suspend fun provision(deviceId: String, fcmToken: String): PushCallback
}

/** The provisioner reserves an HTTPS callback that relays an opaque box to this FCM token. */
@Singleton
class PushRelay @Inject constructor(@ApplicationContext private val context: Context) : PushCallbackProvisioner {
    private val provisioningUrl: URI?
        get() = PushConfig.resource(context, R.string.opcode42_push_relay_provision_url)?.let(::httpsUri)

    override val configured: Boolean get() = provisioningUrl != null

    override suspend fun provision(deviceId: String, fcmToken: String): PushCallback = withContext(Dispatchers.IO) {
        val endpoint = provisioningUrl ?: throw IOException("Push relay is unavailable.")
        val connection = endpoint.toURL().openConnection() as HttpsURLConnection
        try {
            connection.requestMethod = "POST"
            connection.instanceFollowRedirects = false
            connection.connectTimeout = 8_000
            connection.readTimeout = 8_000
            connection.doOutput = true
            connection.setRequestProperty("Content-Type", "application/json")
            connection.setRequestProperty("Accept", "application/json")
            val request = buildJsonObject {
                put("deviceID", deviceId)
                put("token", fcmToken)
                put("platform", "android")
            }.toString().encodeToByteArray()
            connection.setFixedLengthStreamingMode(request.size)
            connection.outputStream.use { it.write(request) }
            if (connection.responseCode !in 200..299) throw IOException("Push relay provisioning failed.")
            val bytes = connection.inputStream.use { input ->
                val output = ByteArrayOutputStream()
                val buffer = ByteArray(2_048)
                while (true) {
                    val size = input.read(buffer)
                    if (size == -1) break
                    if (output.size() + size > MAX_RESPONSE_BYTES) throw IOException("Push relay response is too large.")
                    output.write(buffer, 0, size)
                }
                output.toByteArray()
            }
            val body = Opcode42Json.parseToJsonElement(bytes.decodeToString()).jsonObject
            val callback = httpsUri(body.getValue("callbackURL").jsonPrimitive.content)
                ?: throw IOException("Push relay returned an invalid callback.")
            val expires = body.getValue("expiresAt").jsonPrimitive.longOrNull
                ?.takeIf { it > System.currentTimeMillis() }
                ?: throw IOException("Push relay returned an expired callback.")
            PushCallback(callback.toASCIIString(), expires)
        } finally {
            connection.disconnect()
        }
    }

    private fun httpsUri(value: String): URI? = runCatching { URI(value) }.getOrNull()?.takeIf {
        it.scheme.equals("https", ignoreCase = true) && it.host != null &&
            it.rawUserInfo == null && it.rawFragment == null
    }

    private companion object {
        const val MAX_RESPONSE_BYTES = 8_192
    }
}

class PushCallback(val url: String, val expiresAt: Long)

@Module
@InstallIn(SingletonComponent::class)
abstract class PushRelayModule {
    @Binds
    abstract fun bindProvisioner(impl: PushRelay): PushCallbackProvisioner
}
