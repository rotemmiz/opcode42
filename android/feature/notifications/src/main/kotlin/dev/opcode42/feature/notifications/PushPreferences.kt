package dev.opcode42.feature.notifications

import android.content.Context
import android.security.keystore.KeyGenParameterSpec
import android.security.keystore.KeyProperties
import androidx.datastore.core.DataMigration
import androidx.datastore.core.DataStore
import androidx.datastore.preferences.core.Preferences
import androidx.datastore.preferences.core.edit
import androidx.datastore.preferences.core.longPreferencesKey
import androidx.datastore.preferences.core.stringPreferencesKey
import androidx.datastore.preferences.preferencesDataStore
import dagger.hilt.android.qualifiers.ApplicationContext
import java.security.KeyFactory
import java.security.KeyPair
import java.security.KeyPairGenerator
import java.security.KeyStore
import java.security.MessageDigest
import java.security.spec.ECGenParameterSpec
import java.security.spec.PKCS8EncodedKeySpec
import java.security.spec.X509EncodedKeySpec
import java.util.Base64
import java.util.UUID
import javax.crypto.Cipher
import javax.crypto.KeyGenerator
import javax.crypto.SecretKey
import javax.crypto.spec.GCMParameterSpec
import javax.inject.Inject
import javax.inject.Singleton
import kotlinx.coroutines.Dispatchers
import kotlinx.coroutines.flow.first
import kotlinx.coroutines.withContext

private const val SCOPE_PREFIX = "v2.endpoint."
private const val SERVER_SUFFIX = ".server"
private const val DEVICE_SUFFIX = ".device_id"
private const val MAX_ENDPOINT_LENGTH = 2048
private const val MAX_KEY_LENGTH = 1024
private val deviceIdPattern = Regex("[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}")
private val tokenDigestPattern = Regex("[0-9a-f]{64}")

private val Context.pushDataStore: DataStore<Preferences> by preferencesDataStore(
    name = "opcode42_push",
    produceMigrations = { listOf(RemoveLegacyPushIdentity) },
)

internal object RemoveLegacyPushIdentity : DataMigration<Preferences> {
    private val legacyDeviceId = stringPreferencesKey("device_id")
    private val legacyToken = stringPreferencesKey("registered_token")

    override suspend fun shouldMigrate(currentData: Preferences): Boolean =
        legacyDeviceId in currentData || legacyToken in currentData

    override suspend fun migrate(currentData: Preferences): Preferences = currentData.toMutablePreferences().apply {
        remove(legacyDeviceId)
        remove(legacyToken)
    }

    override suspend fun cleanUp() = Unit
}

data class PushLocalDevice(val serverKey: String, val deviceId: String, val keyPair: KeyPair)

data class PushRegistrationRecord(
    val device: PushLocalDevice,
    val serverPublicKey: String,
    val expiresAt: Long,
    val tokenDigest: String,
) {
    val serverKey: String get() = device.serverKey
    val deviceId: String get() = device.deviceId
    val keyPair: KeyPair get() = device.keyPair
}

interface PushIdentityStore {
    suspend fun getOrCreate(serverKey: String): PushLocalDevice
    suspend fun registered(serverKey: String): PushRegistrationRecord?
    suspend fun registeredDevice(deviceId: String): PushRegistrationRecord?
    suspend fun setRegistration(serverKey: String, serverPublicKey: String, expiresAt: Long, tokenDigest: String)
    suspend fun clearRegistration(serverKey: String)
}

@Singleton
class PushPreferences internal constructor(
    private val store: DataStore<Preferences>,
    private val encryption: PushKeyEncryption,
) : PushIdentityStore {
    @Inject
    constructor(@ApplicationContext context: Context) : this(
        context.pushDataStore,
        PushKeyEncryption(::androidWrappingKey),
    )

    override suspend fun getOrCreate(serverKey: String): PushLocalDevice = withContext(Dispatchers.IO) {
        val scope = PushScope(serverKey)
        val current = store.data.first()
        if (current[scope.server] != null) return@withContext current.readDevice(scope)

        val persisted = store.edit { prefs ->
            if (prefs[scope.server] == null) {
                val deviceId = UUID.randomUUID().toString()
                val pair = KeyPairGenerator.getInstance("EC").apply { initialize(ECGenParameterSpec("secp256r1")) }
                    .generateKeyPair()
                val publicKey = Base64.getEncoder().encodeToString(pair.public.encoded)
                val privateKey = pair.private.encoded
                val protectedKey = try {
                    encryption.seal(privateKey, scope.aad(deviceId, publicKey))
                } finally {
                    privateKey.fill(0)
                }
                prefs[scope.server] = serverKey
                prefs[scope.deviceId] = deviceId
                prefs[scope.publicKey] = publicKey
                prefs[scope.protectedKey] = protectedKey
            }
        }
        persisted.readDevice(scope)
    }

    override suspend fun registered(serverKey: String): PushRegistrationRecord? = withContext(Dispatchers.IO) {
        store.data.first().readRegistration(PushScope(serverKey))
    }

    override suspend fun registeredDevice(deviceId: String): PushRegistrationRecord? = withContext(Dispatchers.IO) {
        if (!deviceIdPattern.matches(deviceId)) return@withContext null
        val prefs = store.data.first()
        val entry = prefs.asMap().entries.singleOrNull { (key, value) ->
            key.name.startsWith(SCOPE_PREFIX) && key.name.endsWith(DEVICE_SUFFIX) && value == deviceId
        } ?: return@withContext null
        val serverKey = prefs[stringPreferencesKey(entry.key.name.removeSuffix(DEVICE_SUFFIX) + SERVER_SUFFIX)]
            ?: return@withContext null
        val scope = PushScope(serverKey)
        if (entry.key != scope.deviceId) return@withContext null
        prefs.readRegistration(scope)
    }

    override suspend fun setRegistration(serverKey: String, serverPublicKey: String, expiresAt: Long, tokenDigest: String) {
        require(serverPublicKey.isNotBlank() && serverPublicKey.length <= MAX_KEY_LENGTH) { "Invalid push public key." }
        require(expiresAt > 0) { "Invalid push expiration." }
        require(tokenDigestPattern.matches(tokenDigest)) { "Expected a SHA-256 token digest." }
        val scope = PushScope(serverKey)
        store.edit { prefs ->
            check(prefs[scope.server] == serverKey && prefs[scope.deviceId] != null) { "No local push identity." }
            prefs[scope.serverPublicKey] = serverPublicKey
            prefs[scope.expiresAt] = expiresAt
            prefs[scope.tokenDigest] = tokenDigest
        }
    }

    override suspend fun clearRegistration(serverKey: String) {
        val scope = PushScope(serverKey)
        store.edit { prefs ->
            if (prefs[scope.server] == serverKey) {
                prefs.remove(scope.serverPublicKey)
                prefs.remove(scope.expiresAt)
                prefs.remove(scope.tokenDigest)
            }
        }
    }

    private fun Preferences.readRegistration(scope: PushScope): PushRegistrationRecord? {
        val serverPublicKey = get(scope.serverPublicKey)?.takeIf { it.isNotBlank() && it.length <= MAX_KEY_LENGTH }
            ?: return null
        val expiresAt = get(scope.expiresAt)?.takeIf { it > 0 } ?: return null
        val tokenDigest = get(scope.tokenDigest)?.takeIf(tokenDigestPattern::matches) ?: return null
        return PushRegistrationRecord(readDevice(scope), serverPublicKey, expiresAt, tokenDigest)
    }

    private fun Preferences.readDevice(scope: PushScope): PushLocalDevice {
        check(get(scope.server) == scope.serverKey) { "The push identity does not match this server." }
        val deviceId = get(scope.deviceId)?.takeIf(deviceIdPattern::matches) ?: error("Missing push device ID.")
        val publicKey = get(scope.publicKey)?.takeIf { it.length <= MAX_KEY_LENGTH } ?: error("Missing push public key.")
        val protectedKey = get(scope.protectedKey)?.takeIf { it.length <= MAX_KEY_LENGTH } ?: error("Missing push private key.")
        val factory = KeyFactory.getInstance("EC")
        val publicPart = factory.generatePublic(X509EncodedKeySpec(Base64.getDecoder().decode(publicKey)))
        val privateBytes = encryption.open(protectedKey, scope.aad(deviceId, publicKey))
        val privatePart = try {
            factory.generatePrivate(PKCS8EncodedKeySpec(privateBytes))
        } finally {
            privateBytes.fill(0)
        }
        return PushLocalDevice(scope.serverKey, deviceId, KeyPair(publicPart, privatePart))
    }
}

private class PushScope(val serverKey: String) {
    init {
        require(serverKey.isNotBlank() && serverKey.length <= MAX_ENDPOINT_LENGTH) { "Invalid push server key." }
    }

    private val digest = MessageDigest.getInstance("SHA-256").digest(serverKey.encodeToByteArray())
    private val prefix = SCOPE_PREFIX + Base64.getUrlEncoder().withoutPadding().encodeToString(digest)
    val server = stringPreferencesKey(prefix + SERVER_SUFFIX)
    val deviceId = stringPreferencesKey(prefix + DEVICE_SUFFIX)
    val publicKey = stringPreferencesKey("$prefix.public_key")
    val protectedKey = stringPreferencesKey("$prefix.protected_key")
    val serverPublicKey = stringPreferencesKey("$prefix.server_public_key")
    val expiresAt = longPreferencesKey("$prefix.expires_at")
    val tokenDigest = stringPreferencesKey("$prefix.token_digest")

    fun aad(deviceId: String, publicKey: String): ByteArray = "$prefix:$deviceId:$publicKey".encodeToByteArray()
}

internal class PushKeyEncryption(private val wrappingKey: (create: Boolean) -> SecretKey) {
    fun seal(privateKey: ByteArray, aad: ByteArray): String {
        val cipher = Cipher.getInstance("AES/GCM/NoPadding")
        cipher.init(Cipher.ENCRYPT_MODE, wrappingKey(true))
        check(cipher.iv.size == GCM_IV_BYTES)
        cipher.updateAAD(aad)
        return Base64.getEncoder().encodeToString(cipher.iv + cipher.doFinal(privateKey))
    }

    fun open(protectedKey: String, aad: ByteArray): ByteArray {
        val payload = Base64.getDecoder().decode(protectedKey)
        require(payload.size > GCM_IV_BYTES + GCM_TAG_BITS / 8) { "Invalid protected push key." }
        val cipher = Cipher.getInstance("AES/GCM/NoPadding")
        cipher.init(Cipher.DECRYPT_MODE, wrappingKey(false), GCMParameterSpec(GCM_TAG_BITS, payload, 0, GCM_IV_BYTES))
        cipher.updateAAD(aad)
        return cipher.doFinal(payload, GCM_IV_BYTES, payload.size - GCM_IV_BYTES)
    }

    private companion object {
        const val GCM_IV_BYTES = 12
        const val GCM_TAG_BITS = 128
    }
}

private const val WRAPPING_ALIAS = "dev.opcode42.push.v2.wrap"
private val wrappingKeyLock = Any()

private fun androidWrappingKey(create: Boolean): SecretKey = synchronized(wrappingKeyLock) {
    val store = KeyStore.getInstance("AndroidKeyStore").apply { load(null) }
    val stored = store.getKey(WRAPPING_ALIAS, null)
    if (stored != null) {
        check(stored is SecretKey) { "Invalid Android push wrapping key." }
        return@synchronized stored
    }
    check(create && !store.containsAlias(WRAPPING_ALIAS)) { "The Android push wrapping key is unavailable." }
    val configuration = KeyGenParameterSpec.Builder(
        WRAPPING_ALIAS, KeyProperties.PURPOSE_ENCRYPT or KeyProperties.PURPOSE_DECRYPT,
    )
        .setBlockModes(KeyProperties.BLOCK_MODE_GCM)
        .setEncryptionPaddings(KeyProperties.ENCRYPTION_PADDING_NONE)
        .setKeySize(256)
        .build()
    KeyGenerator.getInstance(KeyProperties.KEY_ALGORITHM_AES, "AndroidKeyStore").apply { init(configuration) }
        .generateKey()
}
