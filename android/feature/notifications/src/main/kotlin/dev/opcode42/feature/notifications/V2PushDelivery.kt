package dev.opcode42.feature.notifications

import android.content.Context
import dagger.hilt.android.qualifiers.ApplicationContext
import java.security.MessageDigest
import java.util.Base64
import javax.crypto.Mac
import javax.crypto.spec.SecretKeySpec
import javax.inject.Inject
import javax.inject.Singleton
import kotlinx.coroutines.CancellationException
import kotlinx.coroutines.sync.Mutex
import kotlinx.coroutines.sync.withLock

data class VerifiedPushTap(val serverKey: String, val sessionId: String)

@Singleton
class V2PushDelivery @Inject constructor(
    @ApplicationContext private val context: Context,
    private val identities: PushIdentityStore,
) {
    private val history = PushDeliveryHistory(context)
    private val publication = Mutex()

    suspend fun receive(deviceId: String, encrypted: String) {
        if (deviceId.length != 36) return
        useRegistration(deviceId) { record, key ->
            val notification = V2PushCrypto.decrypt(encrypted, deviceId, key) ?: return@useRegistration
            publication.withLock {
                val registered = identities.registeredDevice(deviceId)
                if (registered == null || registered.serverPublicKey != record.serverPublicKey ||
                    registered.expiresAt <= System.currentTimeMillis()
                ) return@withLock
                publish(record.deviceId, key, notification)
            }
        }
    }

    suspend fun clearFor(deviceId: String) {
        publication.withLock { NotificationPublisher(context).clearDevice(deviceId) }
    }

    private suspend fun publish(deviceId: String, key: ByteArray, notification: V2PushEnvelope) {
        val publisher = NotificationPublisher(context)
        when (notification) {
            is V2PushEnvelope.Notification -> {
                val target = PushDeepLink.Target(
                    notification.sessionId, deviceId, notification.id,
                    proof(key, deviceId, notification.id, notification.sessionId),
                )
                history.dispatch(deviceId, listOf(notification.id), notification.time, clearing = false) {
                    publisher.show(deviceId, notification.id, notification.title, notification.body, target)
                }
            }
            is V2PushEnvelope.Clear -> {
                history.dispatch(deviceId, notification.ids, notification.time, clearing = true) {
                    publisher.clear(deviceId, it)
                }
            }
        }
    }

    suspend fun verify(target: PushDeepLink.Target): VerifiedPushTap? =
        useRegistration(target.deviceId) { record, key ->
            val expected = proof(key, target.deviceId, target.notificationId, target.sessionId)
            if (MessageDigest.isEqual(expected.encodeToByteArray(), target.proof.encodeToByteArray())) {
                VerifiedPushTap(record.serverKey, target.sessionId)
            } else null
        }

    private suspend fun <T> useRegistration(
        deviceId: String,
        block: suspend (PushRegistrationRecord, ByteArray) -> T,
    ): T? = try {
        val record = identities.registeredDevice(deviceId)
        if (record == null || record.expiresAt <= System.currentTimeMillis()) null
        else {
            val key = V2PushCrypto.deriveKey(record.keyPair.private, record.serverPublicKey, deviceId)
            try {
                block(record, key)
            } finally {
                key.fill(0)
            }
        }
    } catch (cancelled: CancellationException) {
        throw cancelled
    } catch (_: Exception) {
        null
    }

    private fun proof(key: ByteArray, device: String, notification: String, session: String): String {
        val mac = Mac.getInstance("HmacSHA256")
        mac.init(SecretKeySpec(key, "HmacSHA256"))
        val input = listOf("Opcode42 tap v2", device, notification, session).joinToString("") { "${it.length}:$it" }
        return Base64.getEncoder().encodeToString(mac.doFinal(input.encodeToByteArray()))
    }
}
