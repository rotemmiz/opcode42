package dev.opcode42.core.sdk

import dev.opcode42.core.model.Opcode42Json
import java.io.File
import kotlinx.coroutines.runBlocking
import kotlinx.serialization.json.JsonNull
import kotlinx.serialization.json.JsonObject
import kotlinx.serialization.json.int
import kotlinx.serialization.json.jsonArray
import kotlinx.serialization.json.jsonObject
import kotlinx.serialization.json.jsonPrimitive
import okhttp3.Credentials
import okhttp3.OkHttpClient
import okhttp3.mockwebserver.MockResponse
import okhttp3.mockwebserver.MockWebServer
import org.junit.Assert.assertEquals
import org.junit.Assert.assertFalse
import org.junit.Assert.assertTrue
import org.junit.Test

class V2PushClientTest {
    private val records by lazy {
        val fixture = generateSequence(File(requireNotNull(System.getProperty("user.dir")))) { it.parentFile }
            .map { File(it, "conformance/rewrite/fixtures/android-push-v2.4.5.json") }
            .first { it.isFile }
        Opcode42Json.parseToJsonElement(fixture.readText()).jsonObject.getValue("http").jsonArray
            .map { it.jsonObject }
            .associateBy { it.string("name") }
    }

    @Test fun registrationAndRenewalBindToTheCapturedServerAndKeepThePublicKey() = runBlocking {
        MockWebServer().use { server ->
            MockWebServer().use { unrelated ->
                val base = object : BaseUrlProvider {
                    override val baseUrl: String = unrelated.url("/").toString()
                }
                val http = OkHttpClient()
                val client = Opcode42Client(HttpTransport(http, http, base)).pushV2
                val target = ServerRequestTarget(server.url("/").toString(), fixturePassword, Any())
                server.enqueueCapture("empty-info")
                val register = server.enqueueCapture("register")
                val renew = server.enqueueCapture("renew-same-key")
                server.enqueueCapture("info-with-bells")
                server.enqueueCapture("unauthorized-info")
                val registration = Opcode42Json.decodeFromJsonElement(
                    V2PushRegistration.serializer(), register.getValue("request"),
                )

                assertTrue(client.info(target).devices.isEmpty())
                server.assertCaptured(records.getValue("empty-info"))
                val handshake = client.register(target, deviceId, registration)
                server.assertCaptured(register)
                assertTrue(handshake.publicKey.isNotBlank())
                assertEquals(handshake, client.register(target, deviceId, registration))
                server.assertCaptured(renew)
                val info = client.info(target)
                server.assertCaptured(records.getValue("info-with-bells"))
                assertEquals(V2PushLevel.Attention, info.devices.single().settings.default)
                assertEquals(V2PushLevel.All, info.devices.single().sessions.getValue(sessionId).level)
                assertEquals(V2PushLevel.None, info.sessions.getValue(sessionId).level)

                val anonymous = ServerRequestTarget(target.url, null, Any())
                val denial = runCatching { client.info(anonymous) }.exceptionOrNull()
                assertEquals(401, (denial as HttpException).code)
                server.assertCaptured(records.getValue("unauthorized-info"), authenticated = false)
                assertEquals(0, unrelated.requestCount)
            }
        }
    }

    @Test fun managesDeviceAndSharedBellsAndRevokesTheDevice() = runBlocking {
        MockWebServer().use { server ->
            val client = client(server)
            val target = ServerRequestTarget(server.url("/").toString(), fixturePassword, Any())
            val change = server.enqueueCapture("patch-device")
            val deviceSet = server.enqueueCapture("set-device-bell")
            val sharedSet = server.enqueueCapture("set-shared-bell")
            val deviceClear = server.enqueueCapture("clear-device-bell")
            val sharedClear = server.enqueueCapture("clear-shared-bell")
            val settings = server.enqueueCapture("pause-every-device")
            val remove = server.enqueueCapture("revoke")

            val device = client.updateDevice(target, deviceId, paused = false, defaultLevel = V2PushLevel.Attention)
            server.assertCaptured(change)
            assertEquals(deviceId, device.id)
            assertFalse(device.paused)
            assertEquals(V2PushPlatform.Android, device.platform)
            assertEquals(V2PushLevel.Attention, device.settings.default)
            assertEquals(V2PushLevel.All, client.setDeviceBell(target, deviceId, sessionId, V2PushBell(V2PushLevel.All)).level)
            server.assertCaptured(deviceSet)
            assertEquals(V2PushLevel.None, client.setSessionBell(target, sessionId, V2PushBell(V2PushLevel.None)).level)
            server.assertCaptured(sharedSet)
            client.clearDeviceBell(target, deviceId, sessionId)
            server.assertCaptured(deviceClear)
            client.clearSessionBell(target, sessionId)
            server.assertCaptured(sharedClear)
            assertTrue(client.setSettings(target, V2PushSettings(paused = true)).paused)
            server.assertCaptured(settings)
            client.revoke(target, deviceId)
            server.assertCaptured(remove)
        }
    }

    @Test fun registrationExposesNativeValidationErrorWithoutRetryingWrites() = runBlocking {
        MockWebServer().use { server ->
            val client = client(server)
            val target = ServerRequestTarget(server.url("/").toString(), fixturePassword, Any())
            val bad = server.enqueueCapture("reject-http-callback")
            val registration = Opcode42Json.decodeFromJsonElement(
                V2PushRegistration.serializer(), bad.getValue("request"),
            )

            val denial = runCatching { client.register(target, deviceId, registration) }.exceptionOrNull()
            assertEquals(400, (denial as HttpException).code)
            server.assertCaptured(bad)
            assertEquals(1, server.requestCount)
        }
    }

    private fun client(server: MockWebServer): V2PushClient {
        val http = OkHttpClient()
        val base = object : BaseUrlProvider {
            override val baseUrl: String = server.url("/").toString()
        }
        return Opcode42Client(HttpTransport(http, http, base)).pushV2
    }

    private fun MockWebServer.enqueueCapture(name: String): JsonObject {
        val record = records.getValue(name)
        val response = MockResponse().setResponseCode(record.getValue("status").jsonPrimitive.int)
        record.getValue("mediaType").takeUnless { it == JsonNull }?.let {
            response.setHeader("Content-Type", it.jsonPrimitive.content)
        }
        record.getValue("body").takeUnless { it == JsonNull }?.let { response.setBody(it.toString()) }
        enqueue(response)
        return record
    }

    private fun MockWebServer.assertCaptured(record: JsonObject, authenticated: Boolean = true) {
        val request = takeRequest()
        assertEquals(record.string("method"), request.method)
        assertEquals(record.string("path"), request.path)
        val expectedAuth = if (authenticated) Credentials.basic("opencode", fixturePassword) else null
        assertEquals(expectedAuth, request.getHeader("Authorization"))
        val body = request.body.readUtf8()
        val decoded = if (body.isEmpty()) JsonNull else Opcode42Json.parseToJsonElement(body)
        assertEquals(record.getValue("request"), decoded)
    }

    private companion object {
        const val deviceId = "10000000-0000-4000-8000-000000000045"
        const val sessionId = "ses_android_push_fixture"
        const val fixturePassword = "mock-fixture-password"
    }
}
