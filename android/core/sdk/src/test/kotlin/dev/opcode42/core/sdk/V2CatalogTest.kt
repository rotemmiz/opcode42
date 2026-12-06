package dev.opcode42.core.sdk

import dev.opcode42.core.model.ModelRef
import dev.opcode42.core.model.Opcode42Json
import java.io.File
import java.io.IOException
import java.util.concurrent.CountDownLatch
import java.util.concurrent.TimeUnit
import java.util.concurrent.atomic.AtomicInteger
import kotlinx.coroutines.CancellationException
import kotlinx.coroutines.Dispatchers
import kotlinx.coroutines.async
import kotlinx.coroutines.awaitAll
import kotlinx.coroutines.runBlocking
import kotlinx.coroutines.withContext
import kotlinx.serialization.json.int
import kotlinx.serialization.json.jsonArray
import kotlinx.serialization.json.jsonObject
import kotlinx.serialization.json.jsonPrimitive
import okhttp3.Credentials
import okhttp3.OkHttpClient
import okhttp3.mockwebserver.Dispatcher
import okhttp3.mockwebserver.MockResponse
import okhttp3.mockwebserver.MockWebServer
import okhttp3.mockwebserver.RecordedRequest
import okio.Buffer
import org.junit.Assert.assertEquals
import org.junit.Assert.assertFalse
import org.junit.Assert.assertNotNull
import org.junit.Assert.assertNull
import org.junit.Assert.assertSame
import org.junit.Assert.assertTrue
import org.junit.Test

class V2CatalogTest {
    @Test fun mapsReleasedCatalogAliasesVariantsAndAgentNamesInTheCapturedWorkspace() = runBlocking {
        val file = generateSequence(File(".").absoluteFile) { it.parentFile }
            .map { File(it, "conformance/rewrite/fixtures/android-catalog-v2.4.5.json") }
            .first { it.isFile }
        val fixture = Opcode42Json.parseToJsonElement(file.readText()).jsonObject
        val probes = fixture.getValue("probes").jsonArray.map { it.jsonObject }
            .associateBy { it.getValue("path").jsonPrimitive.content }
        val directory = probes.getValue("/api/location").getValue("body").jsonObject
            .getValue("directory").jsonPrimitive.content

        MockWebServer().use { server ->
            val target = ServerRequestTarget(server.url("/").toString(), "fixture-password", Any())
            val client = OkHttpClient()
            val active = object : BaseUrlProvider {
                override val baseUrl = target.url
                override fun requestTarget() = target
            }
            server.dispatcher = object : Dispatcher() {
                override fun dispatch(request: RecordedRequest): MockResponse {
                    val url = checkNotNull(request.requestUrl)
                    val probe = probes[url.encodedPath] ?: return MockResponse().setResponseCode(404)
                    val query = probe.getValue("query").jsonObject.mapValues { it.value.jsonPrimitive.content }
                    if (url.queryParameterNames != query.keys ||
                        query.any { (name, value) -> url.queryParameterValues(name) != listOf(value) }
                    ) return MockResponse().setResponseCode(400)
                    if (request.getHeader("Authorization") != Credentials.basic("opencode", "fixture-password")) {
                        return MockResponse().setResponseCode(401)
                    }
                    return MockResponse().setResponseCode(probe.getValue("status").jsonPrimitive.int)
                        .setHeader("Content-Type", probe.getValue("mediaType").jsonPrimitive.content)
                        .setBody(probe.getValue("body").toString())
                }
            }

            val snapshot = V2Catalog(HttpTransport(client, client, active)).get(target, directory)
            val provider = snapshot.providers.all.single()
            assertEquals(directory, snapshot.directory)
            assertEquals("Catalog Fixture Provider", provider.name)
            assertEquals(ModelRef("fixture", "catalog-scripted"), snapshot.defaultModel)
            assertEquals(setOf("catalog-scripted"), provider.models.keys)
            assertEquals(listOf("catalog-fast"), provider.models.getValue("catalog-scripted").variantIds)
            val capabilities = snapshot.modelCapabilities.getValue(V2CatalogModelKey("fixture", "catalog-scripted"))
            assertTrue(capabilities.tools)
            assertEquals(setOf("text"), capabilities.input)
            val agents = snapshot.agents.associateBy { it.id }
            assertEquals("Build", agents.getValue("build").name)
            assertEquals(ModelRef("fixture", "catalog-scripted", "catalog-fast"), agents.getValue("catalog-builder").model)
            assertEquals(setOf("build", "catalog-builder"), snapshot.agents.filter { it.isPrimary }.map { it.id }.toSet())
            assertEquals(probes.keys, probes.keys.map { server.nextRequest().requestUrl?.encodedPath }.toSet())
            assertEquals(probes.size, server.requestCount)
        }
    }

    @Test fun mapsScopedSnapshotsAndReloadsAfterConnectionOrLocationChanges() = runBlocking {
        MockWebServer().use { server ->
            val catalog = CatalogFixture(server)
            val scoped = catalog.reader.get(catalog.target, "/alias path/λ")

            assertEquals("/resolved path/λ", scoped.directory)
            assertEquals(ModelRef("fixture", "catalog-model"), scoped.defaultModel)
            assertEquals(mapOf("fixture" to "catalog-model"), scoped.providers.default)
            val provider = scoped.providers.all.single()
            assertEquals("Fixture Provider", provider.name)
            val model = provider.models.getValue("catalog-model")
            assertEquals(setOf("catalog-model"), provider.models.keys)
            assertEquals(32768.0, model.limit.context, 0.0)
            assertEquals(listOf("default", "fast"), model.variantIds)
            val capabilities = scoped.modelCapabilities.getValue(V2CatalogModelKey("fixture", "catalog-model"))
            assertEquals(setOf("text", "image"), capabilities.input)
            assertTrue(capabilities.tools)
            assertEquals("build", scoped.agents.first().id)
            assertEquals("Builder", scoped.agents.first().name)
            assertEquals(ModelRef("fixture", "catalog-model", "fast"), scoped.agents.first().model)
            assertTrue(scoped.agents.first().isPrimary)
            assertFalse(scoped.agents.last().isPrimary)
            assertFalse(scoped.toString().contains("must-not-retain"))

            assertSame(scoped, catalog.reader.get(catalog.target, scoped.directory))
            assertSame(scoped, catalog.reader.get(catalog.target, "/alias path/λ"))
            val first = server.nextRequest()
            assertEquals("/nested/api/location", first.requestUrl?.encodedPath)
            assertEquals("/alias path/λ", first.requestUrl?.queryParameter("location[directory]"))
            val routes = (1..4).map {
                val request = server.nextRequest()
                assertEquals(setOf("location[directory]"), request.requestUrl?.queryParameterNames)
                assertEquals(scoped.directory, request.requestUrl?.queryParameter("location[directory]"))
                assertEquals(Credentials.basic("opencode", "first-password"), request.getHeader("Authorization"))
                checkNotNull(request.requestUrl).encodedPath
            }
            assertEquals(setOf("/nested/api/model", "/nested/api/provider", "/nested/api/model/default",
                "/nested/api/agent"), routes.toSet())
            assertEquals(5, server.requestCount)

            val defaultWorkspace = catalog.reader.get(catalog.target)
            assertEquals("/default", defaultWorkspace.directory)
            assertNull(defaultWorkspace.defaultModel)
            assertEquals(emptyMap<String, String>(), defaultWorkspace.providers.default)
            assertNull(server.nextRequest().requestUrl?.queryParameter("location[directory]"))
            repeat(4) { server.nextRequest() }

            catalog.reader.invalidate(catalog.target, scoped.directory)
            catalog.reader.get(catalog.target, scoped.directory)
            repeat(5) { server.nextRequest() }
            assertEquals(3, catalog.modelRequests.get())

            catalog.target = ServerRequestTarget(server.url("/nested").toString(), null, Any())
            catalog.reader.get(catalog.target, scoped.directory)
            repeat(5) { assertNull(server.nextRequest().getHeader("Authorization")) }
            assertEquals(4, catalog.modelRequests.get())
        }
    }

    @Test fun coalescesRequestsForALargeCatalogAndKeepsAll10001Models() = runBlocking {
        MockWebServer().use { server ->
            val catalog = CatalogFixture(server, count = 10_001)
            val snapshots = List(3) { async { catalog.reader.get(catalog.target, "/many models") } }.awaitAll()

            val snapshot = snapshots.first()
            snapshots.forEach { assertSame(snapshot, it) }
            assertEquals(10_001, snapshot.providers.all.single().models.size)
            assertEquals("Catalog model 10000", snapshot.providers.all.single().models.getValue("catalog-model-10000").name)
            assertEquals(10_001, snapshot.modelCapabilities.size)
            assertEquals(1, catalog.modelRequests.get())
            assertEquals(5, server.requestCount)
        }
    }

    @Test fun connectionSwitchDiscardsAResponseAlreadyInFlight() = runBlocking {
        MockWebServer().use { server ->
            val modelRequested = CountDownLatch(1)
            val releaseModel = CountDownLatch(1)
            val catalog = CatalogFixture(server, beforeModels = { number ->
                if (number == 1) {
                    modelRequested.countDown()
                    check(releaseModel.await(5, TimeUnit.SECONDS))
                }
            })
            val oldTarget = catalog.target
            val oldResult = async { runCatching { catalog.reader.get(oldTarget, "/workspace") } }
            try {
                assertTrue(withContext(Dispatchers.IO) { modelRequested.await(5, TimeUnit.SECONDS) })
                catalog.target = ServerRequestTarget(oldTarget.url, "new-password", Any())
            } finally {
                releaseModel.countDown()
            }
            assertTrue(oldResult.await().exceptionOrNull() is CancellationException)
            assertEquals("/workspace", catalog.reader.get(catalog.target, "/workspace").directory)
            assertEquals(2, catalog.modelRequests.get())
        }
    }

    @Test fun rejectsAnOversizedChunkedCatalogAndRetriesInsteadOfCachingFailure() = runBlocking {
        MockWebServer().use { server ->
            val catalog = CatalogFixture(server, oversizedFirstLoad = true)
            val failure = runCatching { catalog.reader.get(catalog.target, "/oversized") }.exceptionOrNull()
            assertTrue("Expected an oversized catalog error, got $failure", failure is IOException)
            assertTrue(failure?.message.orEmpty().contains("16 MiB"))
            assertEquals("catalog-model", catalog.reader.get(catalog.target, "/oversized")
                .providers.all.single().models.values.single().id)
            assertEquals(2, catalog.modelRequests.get())
        }
    }

    private fun MockWebServer.nextRequest(): RecordedRequest = takeRequest(5, TimeUnit.SECONDS).let {
        assertNotNull("Expected a catalog request", it)
        checkNotNull(it)
    }

    private class CatalogFixture(
        server: MockWebServer,
        count: Int = 1,
        oversizedFirstLoad: Boolean = false,
        beforeModels: (Int) -> Unit = {},
    ) {
        var target = ServerRequestTarget(server.url("/nested").toString(), "first-password", Any())
        val modelRequests = AtomicInteger()
        val reader: V2Catalog

        init {
            val active = object : BaseUrlProvider {
                override val baseUrl get() = target.url
                override fun requestTarget() = target
            }
            val client = OkHttpClient.Builder().addInterceptor { chain ->
                chain.proceed(chain.request().newBuilder().header("Authorization", "Basic wrong").build())
            }.build()
            reader = V2Catalog(HttpTransport(client, client, active))
            val models = buildString {
                append('[')
                repeat(count) { index ->
                    if (index > 0) append(',')
                    append(if (index == 0) model() else model("-$index", " $index"))
                }
                append(',').append(model("-disabled", enabled = false))
                append(',').append(model("-disabled-provider", provider = "disabled"))
                append(']')
            }
            server.dispatcher = object : Dispatcher() {
                override fun dispatch(request: RecordedRequest): MockResponse {
                    val url = checkNotNull(request.requestUrl)
                    val directory = when (val requested = url.queryParameter("location[directory]")) {
                        "/alias path/λ" -> "/resolved path/λ"
                        null -> "/default"
                        else -> requested
                    }
                    val location = """{"directory":"$directory"}"""
                    val response = MockResponse().setHeader("Content-Type", "application/json")
                    val data = when (url.encodedPath.removePrefix("/nested")) {
                        "/api/location" -> return response.setBody(location)
                        "/api/model" -> {
                            val requestNumber = modelRequests.incrementAndGet()
                            beforeModels(requestNumber)
                            if (requestNumber == 1 && oversizedFirstLoad) {
                                val body = Buffer().writeUtf8("""{"location":$location,"data":[]}""")
                                val padding = " ".repeat(1024)
                                repeat(16 * 1024) { body.writeUtf8(padding) }
                                return response.setChunkedBody(body, 8192)
                            }
                            models
                        }
                        "/api/model/default" -> if (directory == "/default") "null" else model()
                        "/api/provider" -> """[
                            {"id":"fixture","name":"Fixture Provider","activation":"auto","package":"fixture","settings":{"apiKey":"must-not-retain"}},
                            {"id":"disabled","name":"Disabled Provider","activation":"disabled","package":"fixture"}
                        ]"""
                        "/api/agent" -> """[
                            {"id":"build","name":"Builder","mode":"primary","hidden":false,"request":{"settings":{},"headers":{},"body":{"token":"must-not-retain"}},"permissions":[],"model":{"providerID":"fixture","id":"catalog-model","variant":"fast"}},
                            {"id":"hidden","name":"Hidden","mode":"all","hidden":true,"request":{"settings":{},"headers":{},"body":{}},"permissions":[]}
                        ]"""
                        else -> return response.setResponseCode(404)
                    }
                    return response.setBody("""{"location":$location,"data":$data}""")
                }
            }
        }

        private fun model(
            idSuffix: String = "",
            nameSuffix: String = "",
            enabled: Boolean = true,
            provider: String = "fixture",
        ) = """{"id":"catalog-model$idSuffix","modelID":"upstream-model$idSuffix","providerID":"$provider","name":"Catalog model$nameSuffix",
            "limit":{"context":32768,"output":4096},"capabilities":{"tools":true,"input":["text","image"],"output":["text"]},
            "variants":[{"id":"default"},{"id":"fast","headers":{"Authorization":"must-not-retain"}}],
            "enabled":$enabled,"status":"active","time":{"released":1730000000000},"cost":[]}"""
    }
}
