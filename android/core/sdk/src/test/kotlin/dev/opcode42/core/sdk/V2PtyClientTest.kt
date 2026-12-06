package dev.opcode42.core.sdk

import dev.opcode42.core.model.Opcode42Json
import java.io.IOException
import java.util.concurrent.TimeUnit
import kotlinx.coroutines.CompletableDeferred
import kotlinx.coroutines.flow.toList
import kotlinx.coroutines.runBlocking
import kotlinx.coroutines.withTimeout
import okhttp3.Credentials
import okhttp3.OkHttpClient
import okhttp3.Request
import okhttp3.WebSocket
import okhttp3.WebSocketListener
import okhttp3.mockwebserver.MockResponse
import okhttp3.mockwebserver.MockWebServer
import okhttp3.mockwebserver.RecordedRequest
import okhttp3.mockwebserver.SocketPolicy
import okio.ByteString
import okio.ByteString.Companion.encodeUtf8
import org.junit.Assert.assertEquals
import org.junit.Assert.assertFalse
import org.junit.Assert.assertNotNull
import org.junit.Assert.assertNull
import org.junit.Assert.assertTrue
import org.junit.Test

class V2PtyClientTest {
    private val directory = "/fixture/PTY scope λ"
    private val alias = "/fixture/workspace alias"
    private val ptyId = "pty_fixture"
    private val ptyPath = "/api/pty/$ptyId"
    private val running = """{"id":"$ptyId","title":"Fixture shell","command":"/bin/sh","args":["-l"],"cwd":"$directory","status":"running","pid":301}"""

    @Test fun handlesScopedPtyLifecycleAndRetainedExitCode() = runBlocking {
        MockWebServer().use { server ->
            val (client, target) = server.client()
            server.enqueue(json(located(running)))
            val created = client.create(target, alias, cwd = directory, command = "/bin/sh", args = listOf("-l"),
                title = "Fixture shell", environment = mapOf("TERM" to "xterm"))
            assertEquals(V2PtyInfo(ptyId, directory, "Fixture shell", "/bin/sh", listOf("-l"), directory,
                "running", 301, null), created)
            val create = server.request("POST", "/api/pty", alias)
            assertEquals(parse("""{"cwd":"$directory","command":"/bin/sh","args":["-l"],"title":"Fixture shell","env":{"TERM":"xterm"}}"""),
                parse(create.body.readUtf8()))

            server.enqueue(json(located("[$running]")))
            assertEquals(listOf(created), client.list(target, directory))
            server.request("GET", "/api/pty", directory)

            server.enqueue(json(located(running)))
            assertEquals(created, client.resize(target, ptyId, rows = 22, cols = 81, directory = directory))
            assertEquals(parse("""{"size":{"rows":22,"cols":81}}"""),
                parse(server.request("PUT", ptyPath, directory).body.readUtf8()))

            val exited = running.replace("\"running\"", "\"exited\",\"exitCode\":7")
            server.enqueue(json(located(exited)))
            assertEquals(created.copy(status = "exited", exitCode = 7), client.get(target, ptyId, directory))
            server.request("GET", ptyPath, directory)

            server.enqueue(MockResponse().setResponseCode(204))
            client.remove(target, ptyId, directory)
            assertEquals(0L, server.request("DELETE", ptyPath, directory).bodySize)
        }
    }

    @Test fun negotiatesFreshTicketsAndKeepsReplayCursorAndOutputInOrder() = runBlocking {
        MockWebServer().use { server ->
            val (client, target) = server.client()
            val input = CompletableDeferred<ByteString>()
            server.enqueue(ticket("first/+="))
            server.enqueue(MockResponse().withWebSocketUpgrade(object : WebSocketListener() {
                override fun onOpen(webSocket: WebSocket, response: okhttp3.Response) {
                    webSocket.send("ready λ\r\n")
                    webSocket.send("\u0000{\"cursor\":9}".encodeUtf8())
                }

                override fun onMessage(webSocket: WebSocket, bytes: ByteString) {
                    input.complete(bytes)
                    webSocket.send("typed:fixture\r\n")
                    webSocket.close(1000, null)
                }

                override fun onClosing(webSocket: WebSocket, code: Int, reason: String) {
                    webSocket.close(1000, null)
                }
            }))
            val connection = client.connect(target, ptyId, alias)
            try {
                assertTrue(connection.send("fixture\n".toByteArray()))
                assertEquals(listOf(V2PtyFrame.Text("ready λ\r\n"), V2PtyFrame.Cursor(9), V2PtyFrame.Text("typed:fixture\r\n")),
                    withTimeout(5_000) { connection.frames.toList() })
                assertEquals("fixture\n", input.await().utf8())
                server.assertTicketRequest(alias)
                server.assertUpgrade("first/+=", null)
            } finally {
                connection.close()
            }

            server.enqueue(ticket("second/+="))
            server.enqueue(MockResponse().withWebSocketUpgrade(object : WebSocketListener() {
                override fun onOpen(webSocket: WebSocket, response: okhttp3.Response) {
                    webSocket.send("\u0000{\"cursor\":24}".encodeUtf8())
                    webSocket.close(1000, null)
                }
            }))
            val resumed = client.connect(target, ptyId, directory, cursor = 24)
            try {
                assertEquals(listOf(V2PtyFrame.Cursor(24)), withTimeout(5_000) { resumed.frames.toList() })
                server.assertTicketRequest(directory)
                server.assertUpgrade("second/+=", "24")
            } finally {
                resumed.close()
            }
        }
    }

    @Test fun reportsUpgradeFailureWithoutRetryingOrReusingItsTicket() = runBlocking {
        MockWebServer().use { server ->
            val (client, target) = server.client()
            server.enqueue(ticket("rejected"))
            server.enqueue(MockResponse().setResponseCode(403).setBody("Forbidden"))
            val result = runCatching { client.connect(target, ptyId, directory, cursor = -1) }
            assertEquals(403, (result.exceptionOrNull() as HttpException).code)
            server.assertTicketRequest(directory)
            server.assertUpgrade("rejected", "-1")
            assertEquals(2, server.requestCount)
        }
    }

    @Test fun singleUseTicketIssuanceIsNotReplayedAfterServiceUnavailable() = runBlocking {
        MockWebServer().use { server ->
            val (client, target) = server.client()
            server.enqueue(MockResponse().setResponseCode(503).setHeader("Retry-After", "0"))
            server.enqueue(ticket("unused"))
            val result = runCatching { client.connectToken(target, ptyId) }
            assertEquals(503, (result.exceptionOrNull() as HttpException).code)
            server.assertTicketRequest(null)
            assertEquals(1, server.requestCount)
        }
    }

    @Test fun overflowClosesTheSocketAfterDeliveringTheBufferedPrefixInOrder() = runBlocking {
        MockWebServer().use { server ->
            val (client, target) = server.client()
            val socketClosed = CompletableDeferred<Unit>()
            server.enqueue(ticket("overflow"))
            server.enqueue(MockResponse().withWebSocketUpgrade(object : WebSocketListener() {
                override fun onOpen(webSocket: WebSocket, response: okhttp3.Response) {
                    webSocket.send("\u0000{\"cursor\":0}".encodeUtf8())
                    repeat(256) { webSocket.send("chunk-$it") }
                }

                override fun onFailure(webSocket: WebSocket, t: Throwable, response: okhttp3.Response?) {
                    socketClosed.complete(Unit)
                }
            }))
            val connection = client.connect(target, ptyId, directory)
            try {
                withTimeout(5_000) { socketClosed.await() }
                val prefix = mutableListOf<V2PtyFrame>()
                val failure = runCatching {
                    withTimeout(5_000) { connection.frames.collect(prefix::add) }
                }.exceptionOrNull()
                assertTrue(failure is IOException)
                assertEquals(V2PtyFrame.Cursor(0), prefix.first())
                val text = prefix.drop(1)
                assertTrue(text.isNotEmpty() && text.size < 256)
                assertEquals(text.indices.map { V2PtyFrame.Text("chunk-$it") }, text)
            } finally {
                connection.close()
            }
        }
    }

    @Test fun upgradeTimeoutIsAnIoFailureTheCallerCanRetry() = runBlocking {
        MockWebServer().use { server ->
            server.enqueue(MockResponse().setSocketPolicy(SocketPolicy.NO_RESPONSE))
            val client = OkHttpClient()
            val request = Request.Builder().url(server.url("/upgrade")).build()
            val failure = runCatching {
                V2PtyConnection.open(timeoutMillis = 150) { client.newWebSocket(request, it) }
            }.exceptionOrNull()
            assertTrue(failure is IOException)
            assertEquals("PTY WebSocket upgrade timed out", failure?.message)
        }
    }

    @Test fun parsesOnlyNativeNonnegativeNumericCursorControls() {
        assertEquals(9_000_000_000L, decodeV2PtyCursor("\u0000{\"cursor\":9000000000}".encodeUtf8()))
        assertNull(decodeV2PtyCursor("{\"cursor\":9}".encodeUtf8()))
        assertNull(decodeV2PtyCursor("\u0000{\"cursor\":\"9\"}".encodeUtf8()))
        assertNull(decodeV2PtyCursor("\u0000{\"cursor\":-1}".encodeUtf8()))
        assertNull(decodeV2PtyCursor("\u0000{\"cursor\":9.1}".encodeUtf8()))
        assertNull(decodeV2PtyCursor("\u0000{\"nested\":{\"cursor\":9}}".encodeUtf8()))
    }

    private fun MockWebServer.client(): Pair<V2PtyClient, ServerRequestTarget> {
        val target = ServerRequestTarget(url("/nested").toString(), "fixture-password", Any())
        val active = object : BaseUrlProvider {
            override val baseUrl = url("/another-server").toString()
            override fun requestTarget() = ServerRequestTarget(baseUrl, "wrong-password", Any())
        }
        val http = OkHttpClient.Builder().addInterceptor { chain ->
            chain.proceed(chain.request().newBuilder().header("Authorization", "Basic wrong").build())
        }.build()
        return V2Client(HttpTransport(http, http, active)).pty to target
    }

    private fun MockWebServer.nextRequest(): RecordedRequest = takeRequest(5, TimeUnit.SECONDS).let {
        assertNotNull(it)
        checkNotNull(it)
    }

    private fun MockWebServer.request(method: String, path: String, scope: String?): RecordedRequest = nextRequest().also {
        assertEquals(method, it.method)
        assertEquals("/nested$path", it.requestUrl?.encodedPath)
        assertEquals(scope, it.requestUrl?.queryParameter("location[directory]"))
        assertEquals(if (scope == null) emptySet() else setOf("location[directory]"), it.requestUrl?.queryParameterNames)
        assertEquals(Credentials.basic("opencode", "fixture-password"), it.getHeader("Authorization"))
        assertNull(it.getHeader("X-Opencode-Directory"))
    }

    private fun MockWebServer.assertTicketRequest(scope: String?) {
        val request = request("POST", "$ptyPath/connect-token", scope)
        assertEquals("1", request.getHeader("X-Opencode-Ticket"))
        assertEquals(0L, request.bodySize)
    }

    private fun MockWebServer.assertUpgrade(ticket: String, cursor: String?) {
        val request = nextRequest()
        val url = checkNotNull(request.requestUrl)
        assertEquals("/nested$ptyPath/connect", url.encodedPath)
        assertEquals(directory, url.queryParameter("location[directory]"))
        assertEquals(ticket, url.queryParameter("ticket"))
        assertEquals(cursor, url.queryParameter("cursor"))
        assertFalse(url.queryParameterNames.contains("auth_token"))
        assertNull(request.getHeader("Authorization"))
        assertNull(request.getHeader("X-Opencode-Directory"))
    }

    private fun located(data: String) = """{"location":{"directory":"$directory"},"data":$data}"""
    private fun json(body: String) = MockResponse().setHeader("Content-Type", "application/json").setBody(body)
    private fun ticket(value: String) = json(located("""{"ticket":"$value","expires_in":60}"""))
    private fun parse(text: String) = Opcode42Json.parseToJsonElement(text)
}
