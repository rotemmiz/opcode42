package dev.opcode42.core.sdk

import dev.opcode42.core.model.Opcode42Json
import kotlinx.coroutines.test.runTest
import kotlinx.serialization.json.*
import okhttp3.Credentials
import okhttp3.OkHttpClient
import okhttp3.mockwebserver.MockResponse
import okhttp3.mockwebserver.MockWebServer
import org.junit.Assert.*
import org.junit.Test
import java.io.File

class V2ReadClientTest {
    private val capturePath = "conformance/rewrite/fixtures/v2.4.5.json"
    private val capture by lazy {
        val fixture = generateSequence(File(System.getProperty("user.dir"))) { it.parentFile }
            .map { File(it, capturePath) }.first { it.isFile }
        Opcode42Json.parseToJsonElement(fixture.readText()).jsonObject.getValue("probes").jsonArray
    }

    private fun probe(name: String): JsonObject =
        capture.map { it.jsonObject }.single { it.getValue("name").jsonPrimitive.content == name }

    private fun response(probe: JsonObject): MockResponse = MockResponse()
        .setResponseCode(probe.getValue("status").jsonPrimitive.int)
        .setHeader("Content-Type", probe.getValue("media_type").jsonPrimitive.content)

    private fun MockWebServer.client(): V2Client {
        // Credentials supplied by a mutable active-server interceptor must not reach the
        // candidate or any request made with an explicit captured target.
        val http = OkHttpClient.Builder().addInterceptor { chain ->
            chain.proceed(chain.request().newBuilder().header("Authorization", "Basic old-secret").build())
        }.build()
        val provider = object : BaseUrlProvider { override val baseUrl = url("/").toString() }
        return Opcode42Client(HttpTransport(http, http, provider)).v2
    }

    @Test fun sessionMetadataKeepsTheNativeModelVariantAndAgent() {
        val json = Opcode42Json.parseToJsonElement(
            """{"id":"ses_picked","agent":"catalog-builder","model":{"providerID":"fixture","id":"catalog-scripted",
                "variant":"catalog-fast"},"location":{"directory":"/fixture"}}""",
        )
        val session = decodeV2Session(json)
        assertEquals("catalog-builder", session.agent)
        assertEquals(dev.opcode42.core.model.ModelRef("fixture", "catalog-scripted", "catalog-fast"), session.model)
    }

    @Test fun capturesCredentialsBeforeSwitchingBetweenNestedBaseUrls() = runTest {
        MockWebServer().use { server ->
            var target = ServerRequestTarget(server.url("/nested").toString(), null, Any())
            val provider = object : BaseUrlProvider {
                override val baseUrl get() = target.url
                override fun requestTarget() = target
            }
            val http = OkHttpClient()
            val transport = HttpTransport(http, http, provider)
            val olderTarget = transport.requestTarget()
            target = ServerRequestTarget(server.url("/").toString(), "new-endpoint", Any())
            val payload = buildJsonObject { put("target", "old") }
            server.enqueue(MockResponse().setHeader("Content-Type", "application/json").setBody(payload.toString()))
            server.enqueue(MockResponse().setResponseCode(302).setHeader("Location", "/nested/api/provider"))

            assertEquals(payload, transport.readV2(olderTarget, "/api/provider") { it })
            val old = server.takeRequest()
            assertEquals("/nested/api/provider", old.path)
            assertNull(old.getHeader("Authorization"))

            val redirect = runCatching {
                transport.readV2(transport.requestTarget(), "/api/provider") { it }
            }.exceptionOrNull()
            assertEquals(302, (redirect as? HttpException)?.code)
            val active = server.takeRequest()
            assertEquals("/api/provider", active.path)
            assertEquals(Credentials.basic("opencode", "new-endpoint"), active.getHeader("Authorization"))
            assertEquals(2, server.requestCount)
        }
    }

    @Test fun validatesCapturedDiscoveryAndRejectsWrongPasswordAndHtml() = runTest {
        MockWebServer().use { server ->
            val client = server.client()
            val base = server.url("/").toString()
            val discovery = probe("discovery")
            val auth = probe("discovery-without-credentials")
            val fallback = probe("other-listener-discovery")
            server.enqueue(response(discovery).setBody(discovery.getValue("body").toString().replace("\"<server-pid>\"", "123")))
            server.enqueue(response(auth).setBody(auth.getValue("body").toString()))
            server.enqueue(response(fallback).setBody("<!doctype html><title>OpenCode</title>"))
            server.enqueue(response(discovery).setBody("""{"version":"2.4.5"}"""))

            val info = client.discover(base, "fixture")
            assertEquals("V2 · 2.4.5", info.label)
            assertEquals(true, info.persistentPty)
            assertEquals("/api/info", server.takeRequest().path)
            val rejected = runCatching { client.discover(base, null) }.exceptionOrNull()
            assertEquals(401, (rejected as HttpException).code)
            assertNull(server.takeRequest().getHeader("Authorization"))
            assertTrue(runCatching { client.discover(base, "fixture") }.exceptionOrNull() is IncompatibleServerException)
            assertEquals(Credentials.basic("opencode", "fixture"), server.takeRequest().getHeader("Authorization"))
            assertTrue(runCatching { client.discover(base, null) }.exceptionOrNull() is IncompatibleServerException)
        }
    }

    @Test fun decodesCapturedSessionAndFollowsCursorWithoutRepeatingScopeFilters() = runTest {
        MockWebServer().use { server ->
            val client = server.client()
            val target = ServerRequestTarget(server.url("/").toString(), "fixture", Any())
            val first = probe("session-list-after-create")
            val next = probe("session-list-next-page")
            server.enqueue(response(first).setBody(first.getValue("body").toString().replace("\"<timestamp>\"", "123")))
            server.enqueue(response(next).setBody(next.getValue("body").toString()))

            val page = client.sessions(target, projectId = "p1", directory = "/a b/λ")
            val firstUrl = checkNotNull(server.takeRequest().requestUrl)
            assertEquals("/api/session", firstUrl.encodedPath)
            assertEquals("/a b/λ", firstUrl.queryParameter("directory"))
            assertEquals("p1", firstUrl.queryParameter("project"))
            assertEquals("<workspace>", page.items.single().directory)
            assertEquals("<next-cursor>", page.next)

            val last = client.sessions(target, cursor = page.next)
            val secondUrl = checkNotNull(server.takeRequest().requestUrl)
            assertEquals(setOf("cursor"), secondUrl.queryParameterNames)
            assertEquals(page.next, secondUrl.queryParameter("cursor"))
            assertTrue(last.items.isEmpty())
            assertNull(last.next)
        }
    }
}
