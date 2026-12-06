package dev.opcode42.feature.notifications

import android.os.Build
import dev.opcode42.core.sdk.BaseUrlProvider
import dev.opcode42.core.sdk.HttpException
import dev.opcode42.core.sdk.Opcode42Client
import dev.opcode42.core.sdk.ServerRequestTarget
import dev.opcode42.core.sdk.V2PushBell
import dev.opcode42.core.sdk.V2PushDevice
import dev.opcode42.core.sdk.V2PushLevel
import dev.opcode42.core.sdk.V2PushRegistration
import java.io.IOException
import java.security.MessageDigest
import javax.inject.Inject
import javax.inject.Singleton
import kotlinx.coroutines.CancellationException
import kotlinx.coroutines.NonCancellable
import kotlinx.coroutines.sync.Mutex
import kotlinx.coroutines.sync.withLock
import kotlinx.coroutines.withContext

@Singleton
class PushRegistrar @Inject constructor(
    private val client: Opcode42Client,
    private val prefs: PushIdentityStore,
    private val tokenProvider: PushTokenProvider,
    private val baseUrlProvider: BaseUrlProvider,
    private val relay: PushCallbackProvisioner,
) {
    private val writes = Mutex()
    private var revokedActive: Pair<String, Any?>? = null

    suspend fun sync(): Boolean = reconcile({ emptyList() }, verifyActive = true).changed

    internal suspend fun reconcile(
        savedTargets: () -> List<ServerRequestTarget>,
        verifyActive: Boolean = false,
    ): PushReconciliation {
        if (!relay.configured) return PushReconciliation()
        val urls = savedTargets().mapTo(mutableSetOf()) { it.url }
        baseUrlProvider.requestTarget()?.url?.let(urls::add)
        if (urls.isEmpty()) return PushReconciliation()

        val token = pushResult { tokenProvider.currentToken() }.getOrNull()
            ?: return PushReconciliation(retry = true)
        val digest = MessageDigest.getInstance("SHA-256").digest(token.encodeToByteArray())
            .joinToString(separator = "") { "%02x".format(it) }
        var changed = false
        var retry = false
        for (url in urls) {
            val result = pushResult {
                writes.withLock { reconcileEndpoint(url, savedTargets, verifyActive, token, digest) }
            }
            changed = changed || result.getOrDefault(false)
            retry = retry || result.exceptionOrNull()?.isRetryable() == true
        }
        return PushReconciliation(changed, retry)
    }

    private suspend fun reconcileEndpoint(
        url: String,
        savedTargets: () -> List<ServerRequestTarget>,
        verifyActive: Boolean,
        token: String,
        digest: String,
    ): Boolean {
        val active = baseUrlProvider.requestTarget()?.takeIf { it.url == url }
        val revoked = revokedActive
        if (active != null && revoked?.first == url && revoked.second === active.identity) return false
        val target = active ?: savedTargets().firstOrNull { it.url == url } ?: return false
        val registered = prefs.registered(url)
        if (active == null && registered == null) return false
        val due = registered == null || registered.tokenDigest != digest ||
            registered.expiresAt - System.currentTimeMillis() <= RENEW_MARGIN_MS
        if (!due && !(verifyActive && active != null)) return false
        val settings = client.pushV2.info(target)
        if (!due && settings.devices.any { it.id == registered?.deviceId }) return false
        if (registered == null && !stillActive(target)) return false

        val local = registered?.device ?: prefs.getOrCreate(target.url)
        val callback = relay.provision(local.deviceId, token)
        if (registered == null && !stillActive(target)) return false
        val record = client.pushV2.register(
            target,
            local.deviceId,
            V2PushRegistration(
                callbackURL = callback.url,
                expiresAt = callback.expiresAt,
                publicKey = V2PushCrypto.publicKeyBase64(local.keyPair.public),
                name = Build.MODEL?.takeIf { it.isNotBlank() } ?: "Android",
            ),
        )
        withContext(NonCancellable) {
            V2PushCrypto.deriveKey(local.keyPair.private, record.publicKey, local.deviceId)
            prefs.setRegistration(target.url, record.publicKey, callback.expiresAt, digest)
        }
        return true
    }

    private fun stillActive(target: ServerRequestTarget): Boolean =
        baseUrlProvider.requestTarget()?.let { it.url == target.url && it.identity === target.identity } == true

    suspend fun device(identity: Any?): Result<V2PushDevice?> = pushResult {
        val (target, record) = registration(identity) ?: return@pushResult null
        client.pushV2.info(target).devices.firstOrNull { it.id == record.deviceId }
    }

    suspend fun setDevice(identity: Any?, paused: Boolean? = null, level: V2PushLevel? = null): Result<V2PushDevice?> =
        pushResult {
            val (target, record) = registration(identity) ?: return@pushResult null
            client.pushV2.updateDevice(target, record.deviceId, paused, level)
        }

    suspend fun setSession(identity: Any?, sessionId: String, bell: V2PushBell?): Result<Unit> = pushResult {
        val (target, record) = registration(identity) ?: return@pushResult
        if (bell == null) client.pushV2.clearDeviceBell(target, record.deviceId, sessionId)
        else client.pushV2.setDeviceBell(target, record.deviceId, sessionId, bell)
        Unit
    }

    private suspend fun registration(identity: Any?): Pair<ServerRequestTarget, PushRegistrationRecord>? {
        val target = baseUrlProvider.requestTarget() ?: return null
        check(target.identity === identity) { "The active server changed." }
        val registered = prefs.registered(target.url) ?: return null
        return target to registered
    }

    suspend fun unregister(target: ServerRequestTarget? = baseUrlProvider.requestTarget()): String? {
        target ?: return null
        return writes.withLock {
            val result = pushResult {
                val record = prefs.registered(target.url)
                if (record != null) {
                    try {
                        client.pushV2.revoke(target, record.deviceId)
                    } catch (error: HttpException) {
                        if (error.code != 404) throw error
                    }
                }
                withContext(NonCancellable) {
                    if (record != null) prefs.clearRegistration(target.url)
                    holdUntilConnectionRemoved(target.url)
                }
                record?.deviceId
            }
            result.getOrElse { throw PushRevocationException(it) }
        }
    }

    internal suspend fun forgetLocally(url: String): String? = writes.withLock {
        val deviceId = pushResult { prefs.registered(url)?.deviceId }.getOrNull()
        withContext(NonCancellable) {
            prefs.clearRegistration(url)
            holdUntilConnectionRemoved(url)
        }
        deviceId
    }

    private fun holdUntilConnectionRemoved(url: String) {
        // ConnectionManager publishes removal after the callback returns. Until then, a
        // scheduled pass must leave this activation revoked.
        baseUrlProvider.requestTarget()?.takeIf { it.url == url }?.let { active ->
            revokedActive = active.url to active.identity
        }
    }

    private companion object {
        const val RENEW_MARGIN_MS = 3 * 60 * 60 * 1_000L
    }
}

internal data class PushReconciliation(val changed: Boolean = false, val retry: Boolean = false)

class PushRevocationException(cause: Throwable) : IOException(
    "Couldn’t revoke notifications. Check the connection and retry removal.", cause,
)

private fun Throwable.isRetryable(): Boolean = when (this) {
    is HttpException -> code in 500..599 || code == 408 || code == 429
    is IOException -> true
    else -> false
}

private suspend fun <T> pushResult(request: suspend () -> T): Result<T> = try {
    Result.success(request())
} catch (cancelled: CancellationException) {
    throw cancelled
} catch (error: Exception) {
    Result.failure(error)
}
