package dev.opcode42.core.sdk

import dev.opcode42.core.model.Opcode42Json
import java.util.concurrent.TimeUnit
import kotlinx.coroutines.CompletableDeferred
import kotlinx.coroutines.flow.take
import kotlinx.coroutines.flow.toList
import kotlinx.coroutines.runBlocking
import kotlinx.coroutines.withTimeout
import okhttp3.Credentials
import okhttp3.OkHttpClient
import okhttp3.Response
import okhttp3.WebSocket
import okhttp3.WebSocketListener
import okhttp3.mockwebserver.MockResponse
import okhttp3.mockwebserver.MockWebServer
import okhttp3.mockwebserver.RecordedRequest
import okio.ByteString
import okio.ByteString.Companion.toByteString
import org.junit.Assert.assertArrayEquals
import org.junit.Assert.assertEquals
import org.junit.Assert.assertFalse
import org.junit.Assert.assertNull
import org.junit.Assert.assertTrue
import org.junit.Test

class V2PersistentPtyClientTest {
    private val sessionId = "ses_terminal_fixture"
    private val directory = "/fixture/PTY scope λ"
    private val ptyId = "pty_persistent_fixture"
    private val terminalPath = "/api/experimental/session/$sessionId/terminal"
    private val ptyPath = "/api/experimental/persistent-pty/$ptyId"
    private val attachmentId = "fixture-attachment"

    @Test fun createsSessionOwnedTerminalAndUpdatesViewportUsingTheAttachment() = runBlocking {
        MockWebServer().use { server ->
            val (client, target) = server.client()
            server.enqueue(json(data(info())))
            val created = client.create(target, sessionId, cwd = directory, title = "Fixture persistent shell")
            assertEquals(V2PersistentPtyInfo(ptyId, sessionId, "Fixture persistent shell", null, null,
                "/bin/sh", listOf("-l"), directory, "running", 301, null, V2PersistentPtySize(24, 80),
                V2PersistentPtyOutput(0, 10)), created)
            assertEquals(parse("""{"cwd":"$directory","title":"Fixture persistent shell","args":[],"env":{}}"""),
                parse(server.authenticated("POST", terminalPath).body.readUtf8()))

            server.enqueue(json(data("[${info()}]")))
            assertEquals(listOf(created), client.list(target, sessionId))
            server.authenticated("GET", terminalPath)
            server.enqueue(json(data(info())))
            assertEquals(created, client.get(target, ptyId))
            server.authenticated("GET", ptyPath)

            server.enqueue(json(data(info(rows = 22, cols = 81))))
            assertEquals(V2PersistentPtySize(22, 81), client.resize(target, ptyId, 22, 81, attachmentId).size)
            assertEquals(parse("""{"size":{"rows":22,"cols":81},"attachmentID":"$attachmentId"}"""),
                parse(server.authenticated("PUT", ptyPath).body.readUtf8()))

            server.enqueue(MockResponse().setResponseCode(204))
            client.remove(target, ptyId)
            assertEquals(0L, server.authenticated("DELETE", ptyPath).bodySize)
        }
    }

    @Test fun attachesWithByteReplayAndOnlySendsInputWhenThisAttachmentControlsTheTerminal() = runBlocking {
        MockWebServer().use { server ->
            val (client, target) = server.client()
            val peer = CompletableDeferred<WebSocket>()
            val input = CompletableDeferred<ByteString>()
            val closed = CompletableDeferred<Unit>()
            server.enqueue(json(data("""{"ticket":"persistent/+=","expires_in":60}""")))
            server.enqueue(MockResponse().withWebSocketUpgrade(object : WebSocketListener() {
                override fun onOpen(webSocket: WebSocket, response: Response) {
                    webSocket.send(attached())
                    // Split one UTF-8 character across frames. The SDK must preserve both bytes.
                    webSocket.send(byteArrayOf(0xce.toByte()).toByteString())
                    webSocket.send(byteArrayOf(0xbb.toByte()).toByteString())
                    webSocket.send("""{"type":"replay_complete","endOffset":18}""")
                    peer.complete(webSocket)
                }

                override fun onMessage(webSocket: WebSocket, bytes: ByteString) {
                    input.complete(bytes)
                }

                override fun onClosing(webSocket: WebSocket, code: Int, reason: String) {
                    webSocket.close(1000, null)
                }

                override fun onClosed(webSocket: WebSocket, code: Int, reason: String) {
                    closed.complete(Unit)
                }

                override fun onFailure(webSocket: WebSocket, t: Throwable, response: okhttp3.Response?) {
                    closed.complete(Unit)
                }
            }))
            val connection = client.attach(target, ptyId, cursor = 12, attachmentId = attachmentId,
                role = V2PersistentPtyRole.Observer)
            try {
                assertEquals(attachmentId, connection.attachment.attachmentId)
                assertEquals(V2PersistentPtyRole.Observer, connection.attachment.role)
                assertEquals(V2PersistentPtyReplay(12, 16, 18, true), connection.attachment.replay)
                assertFalse(connection.send(byteArrayOf(1)))
                val socket = withTimeout(5_000) { peer.await() }
                socket.send("""{"type":"controller_changed","attachmentID":"$attachmentId","generation":2}""")
                val frames = withTimeout(5_000) { connection.frames.take(5).toList() }
                assertEquals(connection.attachment, frames[0])
                assertArrayEquals(byteArrayOf(0xce.toByte()), (frames[1] as V2PersistentPtyFrame.Binary).bytes)
                assertArrayEquals(byteArrayOf(0xbb.toByte()), (frames[2] as V2PersistentPtyFrame.Binary).bytes)
                assertEquals(V2PersistentPtyFrame.ReplayComplete(18), frames[3])
                assertEquals(V2PersistentPtyFrame.ControllerChanged(attachmentId, 2), frames[4])
                assertTrue(connection.send("fixture input\n".toByteArray()))
                assertEquals("fixture input\n", withTimeout(5_000) { input.await() }.utf8())

                socket.send("""{"type":"controller_changed","attachmentID":null,"generation":1}""")
                socket.send("""{"type":"replay_complete","endOffset":18}""")
                assertEquals(
                    listOf(V2PersistentPtyFrame.ReplayComplete(18)),
                    withTimeout(5_000) { connection.frames.take(1).toList() },
                )
                assertTrue(connection.controlsTerminal)

                socket.send("""{"type":"controller_changed","attachmentID":null,"generation":3}""")
                assertEquals(
                    listOf(V2PersistentPtyFrame.ControllerChanged(null, 3)),
                    withTimeout(5_000) { connection.frames.toList() },
                )
                assertTrue(connection.lostControl)
                assertFalse(connection.controlsTerminal)
                assertFalse(connection.send(byteArrayOf(1)))

                val ticket = server.authenticated("POST", "$ptyPath/connect-token")
                assertEquals("1", ticket.getHeader("X-Opencode-Ticket"))
                assertEquals(0L, ticket.bodySize)
                val upgrade = server.nextRequest()
                val url = checkNotNull(upgrade.requestUrl)
                assertEquals("/nested$ptyPath/connect", url.encodedPath)
                assertEquals(mapOf("ticket" to "persistent/+=", "cursor" to "12", "attachment_id" to attachmentId,
                    "role" to "observer"), url.queryParameterNames.associateWith(url::queryParameter))
                assertNull(upgrade.getHeader("Authorization"))
            } finally {
                connection.detach()
            }
            withTimeout(5_000) { closed.await() }
            assertFalse(connection.send(byteArrayOf(1)))
            assertEquals(2, server.requestCount)
        }
    }

    private fun MockWebServer.client(): Pair<V2PersistentPtyClient, ServerRequestTarget> {
        val target = ServerRequestTarget(url("/nested").toString(), "fixture-password", Any())
        val active = object : BaseUrlProvider { override val baseUrl = target.url }
        val http = OkHttpClient.Builder().addInterceptor { chain ->
            chain.proceed(chain.request().newBuilder().header("Authorization", "Basic wrong").build())
        }.build()
        return V2PersistentPtyClient(HttpTransport(http, http, active)) to target
    }

    private fun MockWebServer.nextRequest(): RecordedRequest = checkNotNull(takeRequest(5, TimeUnit.SECONDS))

    private fun MockWebServer.authenticated(method: String, path: String): RecordedRequest = nextRequest().also {
        assertEquals(method, it.method)
        assertEquals("/nested$path", it.path)
        assertEquals(Credentials.basic("opencode", "fixture-password"), it.getHeader("Authorization"))
    }

    private fun info(rows: Int = 24, cols: Int = 80) = """{
        "id":"$ptyId","title":"Fixture persistent shell","command":"/bin/sh","args":["-l"],
        "cwd":"$directory","status":"running","pid":301,"sessionID":"$sessionId",
        "userTitle":null,"foregroundProcess":null,"size":{"cols":$cols,"rows":$rows},
        "output":{"head":0,"tail":10}}"""

    private fun attached() = """{"type":"attached","attachmentID":"$attachmentId","inputProtocol":0,
        "info":${info()},"role":"observer","generation":1,
        "replay":{"requestedOffset":12,"availableOffset":16,"endOffset":18,"truncated":true}}"""

    private fun data(value: String) = """{"data":$value}"""
    private fun json(body: String) = MockResponse().setHeader("Content-Type", "application/json").setBody(body)
    private fun parse(text: String) = Opcode42Json.parseToJsonElement(text)
}
