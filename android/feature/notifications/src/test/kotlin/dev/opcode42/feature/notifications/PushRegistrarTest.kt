package dev.opcode42.feature.notifications

import dev.opcode42.core.sdk.BaseUrlProvider
import dev.opcode42.core.sdk.HttpTransport
import dev.opcode42.core.sdk.Opcode42Client
import dev.opcode42.core.sdk.ServerRequestTarget
import java.security.KeyPair
import java.security.KeyPairGenerator
import java.security.spec.ECGenParameterSpec
import java.util.UUID
import kotlinx.coroutines.runBlocking
import kotlinx.serialization.json.Json
import kotlinx.serialization.json.jsonObject
import kotlinx.serialization.json.jsonPrimitive
import okhttp3.Credentials
import okhttp3.OkHttpClient
import okhttp3.mockwebserver.MockResponse
import okhttp3.mockwebserver.MockWebServer
import org.junit.Assert.assertEquals
import org.junit.Assert.assertFalse
import org.junit.Assert.assertNotEquals
import org.junit.Assert.assertNotNull
import org.junit.Assert.assertTrue
import org.junit.Test

class PushRegistrarTest {
    @Test fun nativeRegistrationRenewsOnlyTheCorrectDeviceAndRevokesIt() = runBlocking {
        MockWebServer().use { server ->
            val stores = FakeIdentities()
            val expiry = System.currentTimeMillis() + 86_400_000
            val relay = FakeRelay(expiry)
            val url = server.url("/").toString().trimEnd('/')
            val connection = connected(url)
            val client = OkHttpClient()
            val registrar = PushRegistrar(
                Opcode42Client(HttpTransport(client, client, connection)), stores,
                tokenProvider = object : PushTokenProvider {
                    override suspend fun currentToken() = "synthetic-fcm-registration"
                },
                connection, relay,
            )
            val public = V2PushCrypto.publicKeyBase64(keyPair().public)
            server.enqueue(info())
            server.enqueue(response("""{"data":{"publicKey":"$public"}}"""))

            assertTrue(registrar.sync())
            val enrolled = stores.registered(url)
            assertNotNull(enrolled)
            val device = requireNotNull(enrolled)
            val info = server.takeRequest()
            val registration = server.takeRequest()
            assertEquals("/api/experimental/push", info.path)
            assertEquals("/api/experimental/push/device/${device.deviceId}", registration.path)
            assertEquals("PUT", registration.method)
            assertEquals(Credentials.basic("opencode", "fixture"), registration.getHeader("Authorization"))
            val body = Json.parseToJsonElement(registration.body.readUtf8()).jsonObject
            assertEquals("android", body.getValue("platform").jsonPrimitive.content)
            assertEquals("https://relay.example.invalid/callback", body.getValue("callbackURL").jsonPrimitive.content)
            assertEquals(expiry.toString(), body.getValue("expiresAt").jsonPrimitive.content)
            assertEquals(public, device.serverPublicKey)
            assertNotEquals("synthetic-fcm-registration", device.tokenDigest)

            server.enqueue(info(device.deviceId, expiry))
            assertFalse(registrar.sync())
            assertEquals("GET", server.takeRequest().method)
            assertEquals(1, relay.provisions)

            server.enqueue(MockResponse().setResponseCode(204))
            registrar.unregister()
            val revoke = server.takeRequest()
            assertEquals("DELETE", revoke.method)
            assertEquals("/api/experimental/push/device/${device.deviceId}", revoke.path)
            assertEquals(null, stores.registered(url))
        }
    }

    @Test fun scheduledPassRenewsAnUnchangedActiveConnectionNearExpiryAndRetriesTransientFailure() = runBlocking {
        MockWebServer().use { server ->
            val target = server.url("/").toString().trimEnd('/')
            val connection = connected(target)
            val stores = FakeIdentities()
            val expiry = System.currentTimeMillis() + 86_400_000
            val public = V2PushCrypto.publicKeyBase64(keyPair().public)
            val relay = FakeRelay(expiry)
            val registrar = registrar(connection, stores, relay)
            val device = stores.getOrCreate(target)
            stores.setRegistration(target, public, System.currentTimeMillis() + 60_000, currentDigest)

            server.enqueue(MockResponse().setResponseCode(503))
            assertEquals(PushReconciliation(retry = true), registrar.reconcile({ emptyList() }))
            assertEquals(0, relay.provisions)
            assertEquals("GET", server.takeRequest().method)

            server.enqueue(info(device.deviceId, expiry))
            server.enqueue(response("""{"data":{"publicKey":"$public"}}"""))
            assertEquals(PushReconciliation(changed = true), registrar.reconcile({ emptyList() }))
            assertEquals("GET", server.takeRequest().method)
            assertEquals("PUT", server.takeRequest().method)
            assertEquals(expiry, stores.registered(target)?.expiresAt)
            assertEquals(PushReconciliation(), registrar.reconcile({ emptyList() }))
            assertEquals(3, server.requestCount)
        }
    }

    @Test fun tokenRotationRenewsBothRegisteredServersAndSkipsAnUnusedSavedServer() = runBlocking {
        MockWebServer().use { server ->
            val primary = server.url("/primary").toString()
            val secondary = server.url("/secondary").toString()
            val unused = server.url("/unused").toString()
            val stores = FakeIdentities()
            val expiry = System.currentTimeMillis() + 86_400_000
            val public = V2PushCrypto.publicKeyBase64(keyPair().public)
            val relay = FakeRelay(expiry)
            val registrar = registrar(connected(primary), stores, relay)
            val primaryDevice = stores.getOrCreate(primary)
            val secondaryDevice = stores.getOrCreate(secondary)
            stores.setRegistration(primary, public, expiry, "00".repeat(32))
            stores.setRegistration(secondary, public, expiry, "00".repeat(32))
            listOf(primaryDevice, secondaryDevice).forEach {
                server.enqueue(info(it.deviceId, expiry))
                server.enqueue(response("""{"data":{"publicKey":"$public"}}"""))
            }

            val endpoints = listOf(
                ServerRequestTarget(primary, "fixture", null),
                ServerRequestTarget(secondary, "separate", null),
                ServerRequestTarget(unused, "unused", null),
            )
            assertEquals(PushReconciliation(changed = true), registrar.reconcile({ endpoints }))
            assertEquals(2, relay.provisions)
            assertEquals(currentDigest, stores.registered(primary)?.tokenDigest)
            assertEquals(currentDigest, stores.registered(secondary)?.tokenDigest)
            assertEquals(null, stores.registered(unused))

            assertEquals("/primary/api/experimental/push", server.takeRequest().path)
            assertEquals("/primary/api/experimental/push/device/${primaryDevice.deviceId}", server.takeRequest().path)
            assertEquals("/secondary/api/experimental/push", server.takeRequest().path)
            val secondaryWrite = server.takeRequest()
            assertEquals("/secondary/api/experimental/push/device/${secondaryDevice.deviceId}", secondaryWrite.path)
            assertEquals(Credentials.basic("opencode", "separate"), secondaryWrite.getHeader("Authorization"))
            assertEquals(4, server.requestCount)
        }
    }

    @Test fun failedRevocationRetainsRegistrationUntilRemoteRetryOrExplicitLocalRemoval() = runBlocking {
        MockWebServer().use { server ->
            val url = server.url("/").toString().trimEnd('/')
            val stores = FakeIdentities()
            val connection = connected(url)
            val expiry = System.currentTimeMillis() + 86_400_000
            val relay = FakeRelay(expiry)
            val registrar = registrar(connection, stores, relay)
            val public = V2PushCrypto.publicKeyBase64(keyPair().public)
            val localDevice = stores.getOrCreate(url)
            stores.setRegistration(url, public, expiry, currentDigest)

            server.enqueue(MockResponse().setResponseCode(503))
            assertTrue(runCatching { registrar.unregister() }.exceptionOrNull() is PushRevocationException)
            assertEquals(localDevice.deviceId, stores.registered(url)?.deviceId)
            server.enqueue(MockResponse().setResponseCode(404))
            assertEquals(localDevice.deviceId, registrar.unregister())
            assertEquals(null, stores.registered(url))
            assertEquals(PushReconciliation(), registrar.reconcile({ emptyList() }, verifyActive = true))

            stores.setRegistration(url, public, expiry, currentDigest)
            assertEquals(localDevice.deviceId, registrar.forgetLocally(url))
            assertEquals(null, stores.registered(url))
            assertEquals(2, server.requestCount)
        }
    }

    private fun registrar(connection: BaseUrlProvider, stores: FakeIdentities, relay: FakeRelay): PushRegistrar {
        val http = OkHttpClient()
        val tokens = object : PushTokenProvider {
            override suspend fun currentToken() = "synthetic-fcm-registration"
        }
        return PushRegistrar(Opcode42Client(HttpTransport(http, http, connection)), stores, tokens, connection, relay)
    }

    private fun connected(url: String): BaseUrlProvider = object : BaseUrlProvider {
        private val generation = Any()
        override val baseUrl = url
        override fun requestTarget() = ServerRequestTarget(url, "fixture", generation)
    }

    private fun info(deviceId: String? = null, expiry: Long = 0): MockResponse {
        val device = if (deviceId == null) "" else
            """{"id":"$deviceId","name":"Android","platform":"android","expiresAt":$expiry,"settings":{"default":"attention"},"paused":false,"sessions":{},"time":{"created":1,"updated":1}}"""
        return response("""{"data":{"settings":{"paused":false},"devices":[$device],"sessions":{}}}""")
    }

    private fun response(body: String) = MockResponse().setHeader("Content-Type", "application/json").setBody(body)

    private class FakeRelay(private val expiry: Long) : PushCallbackProvisioner {
        override val configured = true
        var provisions = 0
            private set

        override suspend fun provision(deviceId: String, fcmToken: String): PushCallback {
            provisions++
            return PushCallback("https://relay.example.invalid/callback", expiry)
        }
    }

    private class FakeIdentities : PushIdentityStore {
        private val devices = mutableMapOf<String, PushLocalDevice>()
        private val records = mutableMapOf<String, PushRegistrationRecord>()

        override suspend fun getOrCreate(serverKey: String): PushLocalDevice = devices.getOrPut(serverKey) {
            PushLocalDevice(serverKey, UUID.randomUUID().toString(), keyPair())
        }

        override suspend fun registered(serverKey: String): PushRegistrationRecord? = records[serverKey]
        override suspend fun registeredDevice(deviceId: String): PushRegistrationRecord? =
            records.values.firstOrNull { it.deviceId == deviceId }

        override suspend fun setRegistration(serverKey: String, serverPublicKey: String, expiresAt: Long, tokenDigest: String) {
            records[serverKey] = PushRegistrationRecord(getOrCreate(serverKey), serverPublicKey, expiresAt, tokenDigest)
        }

        override suspend fun clearRegistration(serverKey: String) {
            records.remove(serverKey)
        }
    }

    private companion object {
        const val currentDigest = "1be371390310c61564b429e0addc1600e02fc7d2a5b30a02c07800d06a437cc6"
        fun keyPair(): KeyPair = KeyPairGenerator.getInstance("EC").apply {
            initialize(ECGenParameterSpec("secp256r1"))
        }.generateKeyPair()
    }
}
