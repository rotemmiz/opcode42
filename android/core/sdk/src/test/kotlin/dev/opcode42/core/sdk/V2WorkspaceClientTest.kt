package dev.opcode42.core.sdk

import dev.opcode42.core.model.FileMention
import dev.opcode42.core.model.FilePartInput
import dev.opcode42.core.model.Opcode42Json
import dev.opcode42.core.model.PromptDelivery
import dev.opcode42.core.model.VcsInfo
import java.util.concurrent.TimeUnit
import kotlinx.coroutines.test.runTest
import kotlinx.serialization.json.jsonObject
import okhttp3.Credentials
import okhttp3.OkHttpClient
import okio.Buffer
import okio.GzipSink
import okio.buffer
import okhttp3.mockwebserver.MockResponse
import okhttp3.mockwebserver.MockWebServer
import okhttp3.mockwebserver.RecordedRequest
import org.junit.Assert.assertEquals
import org.junit.Assert.assertNull
import org.junit.Assert.assertTrue
import org.junit.Test

class V2WorkspaceClientTest {
    private val directory = "/fixture/review branch λ"
    private val sessionId = "ses_workspace"
    private val userId = "msg_review_turn"
    private val base = "/api/session/$sessionId"
    private val file = "notes λ.txt"
    private val diffRow = """{"file":"$file","patch":"@@ -1 +1 @@\n-old\n+new\n","additions":1,"deletions":1,"status":"modified","more":true}"""

    @Test fun looksUpScopedCommandsAndRankedFilesThenSubmitsCommandAndMention() = runTest {
        MockWebServer().use { server ->
            val (client, target) = server.scopedClient()
            server.enqueue(json(located("""[{"name":"review-fixture","description":"Review this checkout"}]""")))
            val command = client.commands(target, directory).single()
            assertEquals("review-fixture", command.name)
            assertEquals("Review this checkout", command.description)
            assertEquals(mapOf("location[directory]" to directory), server.checkedRequest("GET", "/api/command").query())

            server.enqueue(json(located("""[{"path":"$file","type":"file"}]""")))
            val hit = client.findFiles(target, "notes λ", directory, V2FileType.File, limit = 20).single()
            assertEquals(V2FileEntry(file, V2FileType.File, directory), hit)
            assertEquals(
                mapOf("location[directory]" to directory, "query" to "notes λ", "type" to "file", "limit" to "20"),
                server.checkedRequest("GET", "/api/fs/find").query(),
            )

            server.enqueue(json(located("""[{"path":"scripts","type":"directory"}]""")))
            assertEquals(V2FileType.Directory, client.listFiles(target, directory, ".").single().type)
            assertEquals(mapOf("location[directory]" to directory, "path" to "."),
                server.checkedRequest("GET", "/api/fs/list").query())

            val text = "See @$file"
            val uri = "file:///fixture/review%20branch%20%CE%BB/notes%20%CE%BB.txt"
            val attachment = FilePartInput("text/plain", uri, file, FileMention(4, text.length, "@$file"))
            val files = """[{"uri":"$uri","name":"$file","mention":{"start":4,"end":${text.length},"text":"@$file"}}]"""
            server.enqueue(MockResponse().setResponseCode(204))
            client.runCommand(target, sessionId, command.name, text, listOf(attachment), PromptDelivery.Queue)
            val execution = server.checkedRequest("POST", "$base/command")
            assertEquals(emptyMap<String, String?>(), execution.query())
            assertEquals(
                parse("""{"name":"review-fixture","text":"$text","delivery":"queue","files":$files}"""),
                parse(execution.body.readUtf8()),
            )
            assertEquals(parse(files), encodeV2Prompt("msg_prompt", text, listOf(attachment), PromptDelivery.Steer, true)["files"])
        }
    }

    @Test fun keepsWorkingDiffDistinctFromStatusAndSessionTurnDiff() = runTest {
        MockWebServer().use { server ->
            val (client, target) = server.scopedClient()
            server.enqueue(json(located("""{"provider":"git","branch":{"current":"fixture/review","default":"main"}}""")))
            assertEquals(VcsInfo("fixture/review", "main"), client.vcsInfo(target, directory))
            assertEquals(mapOf("location[directory]" to directory), server.checkedRequest("GET", "/api/vcs").query())

            server.enqueue(json(located("""["fixture/review","main"]""")))
            assertEquals(listOf("fixture/review", "main"), client.vcsBranches(target, directory, "fixture/", 2))
            assertEquals(mapOf("location[directory]" to directory, "search" to "fixture/", "limit" to "2"),
                server.checkedRequest("GET", "/api/vcs/branch").query())

            server.enqueue(json(located("""[{"file":"$file","additions":1,"deletions":1,"status":"modified"}]""")))
            assertNull(client.vcsStatus(target, directory).single().patch)
            assertEquals(mapOf("location[directory]" to directory), server.checkedRequest("GET", "/api/vcs/status").query())

            server.enqueue(json(located("[$diffRow]")))
            val working = client.vcsDiff(target, directory, context = 3, untracked = V2Untracked.Files).single()
            assertEquals(file, working.file)
            assertTrue(working.more)
            assertTrue(working.patch.orEmpty().contains("+new"))
            assertEquals(mapOf("location[directory]" to directory, "mode" to "working", "context" to "3", "untracked" to "files"),
                server.checkedRequest("GET", "/api/vcs/diff").query())

            server.enqueue(json("""{"data":[$diffRow]}"""))
            assertEquals(working, client.sessionDiff(target, sessionId, from = userId, to = "msg_later", context = 0).single())
            assertEquals(mapOf("from" to userId, "to" to "msg_later", "context" to "0"),
                server.checkedRequest("GET", "$base/diff").query())

            server.enqueue(json("""{"_tag":"ServiceUnavailableError","message":"VCS unavailable"}""").setResponseCode(503))
            val failure = runCatching { client.vcsDiff(target, directory) }.exceptionOrNull() as HttpException
            assertEquals(503, failure.code)
        }
    }

    @Test fun stagesRevertAsItsOwnStateAndClearsOrCommitsWithoutABody() = runTest {
        MockWebServer().use { server ->
            val (client, target) = server.scopedClient()
            val state = """{"messageID":"$userId","snapshot":"snapshot","files":[$diffRow]}"""
            server.enqueue(json("""{"data":$state}"""))
            val staged = client.stageRevert(target, sessionId, userId, files = false)
            assertEquals(userId, staged.messageId)
            assertEquals("snapshot", staged.snapshot)
            assertTrue(staged.files.orEmpty().single().more)
            val request = server.checkedRequest("POST", "$base/revert/stage")
            assertEquals(parse("""{"messageID":"$userId","files":false}"""), parse(request.body.readUtf8()))

            server.enqueue(json("""{"data":{"id":"$sessionId","location":{"directory":"$directory"},"revert":$state}}"""))
            assertEquals(staged, client.session(target, sessionId).revert)
            server.checkedRequest("GET", base)

            server.enqueue(MockResponse().setResponseCode(204))
            client.clearRevert(target, sessionId)
            assertEquals(0L, server.checkedRequest("DELETE", "$base/revert").bodySize)
            server.enqueue(MockResponse().setResponseCode(204))
            client.commitRevert(target, sessionId)
            assertEquals(0L, server.checkedRequest("POST", "$base/revert/commit").bodySize)
        }
    }

    @Test fun transfersNativeTranscriptWithoutDroppingLifecycleOrUnknownFields() = runTest {
        MockWebServer().use { server ->
            val (client, target) = server.scopedClient()
            val native = """{"info":{"id":"$sessionId","projectID":"catalog","location":{"directory":"$directory"},"metadata":{"fixture":true}},
                "messages":[{"id":"$userId","type":"user","text":"Review"},{"id":"msg_idle","type":"idle","outcome":"succeeded","metadata":{"fixture":true}}]}"""
            server.enqueue(json("""{"data":$native}"""))
            val export = client.exportSession(target, sessionId, sanitize = true)
            assertEquals(parse(native), export)
            assertEquals(mapOf("sanitize" to "true"), server.checkedRequest("GET", "/api/experimental/session/$sessionId/export").query())

            val destination = "/fixture/import destination"
            server.enqueue(json("""{"data":{"id":"$sessionId","location":{"directory":"$destination"}}}"""))
            assertEquals(destination, client.importSession(target, export, destination).directory)
            val body = parse(server.checkedRequest("POST", "/api/experimental/session/import").body.readUtf8()).jsonObject
            assertEquals(parse("""{"directory":"$destination"}"""), body["location"])
            assertEquals(export, body.filterKeys { it != "location" })
        }
    }

    private fun MockWebServer.scopedClient(): Pair<V2Client, ServerRequestTarget> {
        val target = ServerRequestTarget(url("/nested").toString(), "fixture-password", Any())
        val active = object : BaseUrlProvider {
            override val baseUrl = target.url
            override fun requestTarget() = target
        }
        val http = OkHttpClient.Builder().addInterceptor { chain ->
            chain.proceed(chain.request().newBuilder().header("Authorization", "Basic wrong").build())
        }.build()
        return V2Client(HttpTransport(http, http, active)) to target
    }

    private fun MockWebServer.checkedRequest(method: String, route: String): RecordedRequest =
        checkNotNull(takeRequest(5, TimeUnit.SECONDS)).also {
            assertEquals(method, it.method)
            assertEquals("/nested$route", it.requestUrl?.encodedPath)
            assertEquals(Credentials.basic("opencode", "fixture-password"), it.getHeader("Authorization"))
            assertNull(it.getHeader("X-Opencode-Directory"))
        }

    private fun RecordedRequest.query(): Map<String, String?> = checkNotNull(requestUrl).let { url ->
        url.queryParameterNames.associateWith(url::queryParameter)
    }

    private fun located(data: String) = """{"location":{"directory":"$directory"},"data":$data}"""
    private fun parse(text: String) = Opcode42Json.parseToJsonElement(text)
    private fun json(body: String) = MockResponse().setHeader("Content-Type", "application/json").setBody(body)
    @Test fun boundsTheDecodedTranscriptBeforeParsingChunkedGzip() = runTest {
        MockWebServer().use { server ->
            val provider = object : BaseUrlProvider { override val baseUrl = server.url("/").toString() }
            val http = OkHttpClient()
            val client = V2Client(HttpTransport(http, http, provider))
            val compressed = Buffer()
            GzipSink(compressed).buffer().use { sink ->
                val block = ByteArray(16_384) { 'x'.code.toByte() }
                repeat(650) { sink.write(block) }
            }
            server.enqueue(
                MockResponse().setChunkedBody(compressed, 512)
                    .addHeader("Content-Type", "application/json")
                    .addHeader("Content-Encoding", "gzip"),
            )

            val error = runCatching { client.exportSession(client.target(), "ses1") }.exceptionOrNull()
            assertTrue(error is ResponseTooLargeException)
        }
    }

}
