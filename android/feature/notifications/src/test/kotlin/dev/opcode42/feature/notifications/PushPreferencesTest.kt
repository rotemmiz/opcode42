package dev.opcode42.feature.notifications

import androidx.datastore.core.DataMigration
import androidx.datastore.core.DataStore
import androidx.datastore.preferences.core.PreferenceDataStoreFactory
import androidx.datastore.preferences.core.Preferences
import androidx.datastore.preferences.core.edit
import androidx.datastore.preferences.core.stringPreferencesKey
import java.io.File
import java.util.Base64
import javax.crypto.AEADBadTagException
import javax.crypto.spec.SecretKeySpec
import kotlinx.coroutines.CoroutineScope
import kotlinx.coroutines.Dispatchers
import kotlinx.coroutines.Job
import kotlinx.coroutines.async
import kotlinx.coroutines.cancelAndJoin
import kotlinx.coroutines.flow.first
import kotlinx.coroutines.runBlocking
import org.junit.Assert.assertArrayEquals
import org.junit.Assert.assertEquals
import org.junit.Assert.assertFalse
import org.junit.Assert.assertNotEquals
import org.junit.Assert.assertNull
import org.junit.Assert.assertTrue
import org.junit.Rule
import org.junit.Test
import org.junit.rules.TemporaryFolder

class PushPreferencesTest {
    @get:Rule val temp = TemporaryFolder()

    private val wrappingKey = SecretKeySpec(ByteArray(32) { it.toByte() }, "AES")
    private val encryption = PushKeyEncryption { wrappingKey }
    private val primary = "https://opcode.example/server-one"
    private val secondary = "https://opcode.example/server-two"
    private val digest = "f0".repeat(32)

    @Test
    fun concurrentCreationPersistsSeparateEndpointIdentitiesAndRegistration() = runBlocking {
        val file = temp.root.resolve("identities.preferences_pb")
        val (primaryDevice, secondaryDevice) = withStore(file) { store ->
            val devices = PushPreferences(store, encryption)
            val first = async { devices.getOrCreate(primary) }
            val duplicate = async { devices.getOrCreate(primary) }
            val other = devices.getOrCreate(secondary)
            val device = first.await()
            val same = duplicate.await()

            assertEquals(device.deviceId, same.deviceId)
            assertArrayEquals(device.keyPair.private.encoded, same.keyPair.private.encoded)
            assertNotEquals(device.deviceId, other.deviceId)
            assertFalse(device.keyPair.private.encoded.contentEquals(other.keyPair.private.encoded))
            assertNull(devices.registeredDevice(device.deviceId))
            devices.setRegistration(primary, "server-public-key", 2000L, digest)

            val stored = store.data.first().asMap().values
            assertFalse(stored.contains(Base64.getEncoder().encodeToString(device.keyPair.private.encoded)))
            assertTrue(stored.contains(digest))
            device to other
        }
        withStore(file) { store ->
            val devices = PushPreferences(store, encryption)
            val registration = checkNotNull(devices.registeredDevice(primaryDevice.deviceId))
            assertEquals(primary, registration.serverKey)
            assertEquals("server-public-key", registration.serverPublicKey)
            assertEquals(2000L, registration.expiresAt)
            assertEquals(digest, registration.tokenDigest)
            assertArrayEquals(primaryDevice.keyPair.private.encoded, registration.keyPair.private.encoded)
            assertEquals(secondaryDevice.deviceId, devices.getOrCreate(secondary).deviceId)
            assertNull(devices.registeredDevice(secondaryDevice.deviceId))

            devices.clearRegistration(primary)
            assertNull(devices.registered(primary))
            assertNull(devices.registeredDevice(primaryDevice.deviceId))
            assertEquals(primaryDevice.deviceId, devices.getOrCreate(primary).deviceId)
        }
    }

    @Test
    fun refusesCiphertextRelocatedToAnotherEndpoint() = runBlocking {
        withStore(temp.root.resolve("tamper.preferences_pb")) { store ->
            val devices = PushPreferences(store, encryption)
            devices.getOrCreate(primary)
            devices.getOrCreate(secondary)

            store.edit { prefs ->
                val protectedKeys = prefs.asMap().keys.filter { it.name.endsWith(".protected_key") }
                    .map { stringPreferencesKey(it.name) }
                val first = checkNotNull(prefs[protectedKeys[0]])
                val second = checkNotNull(prefs[protectedKeys[1]])
                prefs[protectedKeys[0]] = second
                prefs[protectedKeys[1]] = first
            }

            assertTrue(runCatching { devices.getOrCreate(primary) }.exceptionOrNull() is AEADBadTagException)
            assertTrue(runCatching { devices.getOrCreate(secondary) }.exceptionOrNull() is AEADBadTagException)
        }
    }

    @Test
    fun migrationRemovesLegacyRawTokenAndUnscopedIdentity() = runBlocking {
        val file = temp.root.resolve("legacy.preferences_pb")
        val oldId = stringPreferencesKey("device_id")
        val oldToken = stringPreferencesKey("registered_token")
        withStore(file) { store ->
            store.edit {
                it[oldId] = "old-id"
                it[oldToken] = "legacy-fcm-token"
            }
        }
        withStore(file, listOf(RemoveLegacyPushIdentity)) { store ->
            val devices = PushPreferences(store, encryption)
            assertNull(devices.registered(primary))
            assertNotEquals("old-id", devices.getOrCreate(primary).deviceId)
            val migrated = store.data.first()
            assertNull(migrated[oldId])
            assertNull(migrated[oldToken])
            assertFalse(file.readText().contains("legacy-fcm-token"))
        }
    }

    private suspend fun <T> withStore(
        file: File,
        migrations: List<DataMigration<Preferences>> = emptyList(),
        block: suspend (DataStore<Preferences>) -> T,
    ): T {
        val job = Job()
        val store = PreferenceDataStoreFactory.create(
            migrations = migrations,
            scope = CoroutineScope(Dispatchers.IO + job),
            produceFile = { file },
        )
        return try {
            block(store)
        } finally {
            job.cancelAndJoin()
        }
    }
}
