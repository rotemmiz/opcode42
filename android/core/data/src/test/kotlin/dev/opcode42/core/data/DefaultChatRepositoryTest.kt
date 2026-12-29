package dev.opcode42.core.data

import dev.opcode42.core.model.AppEvent
import dev.opcode42.core.model.TextPart
import dev.opcode42.core.model.ToolPart
import dev.opcode42.core.model.ToolStateCompleted
import dev.opcode42.core.model.ToolStateRunning
import dev.opcode42.core.model.V2ToolPhase
import dev.opcode42.core.model.Message
import dev.opcode42.core.model.MessageTime
import dev.opcode42.core.model.ModelRef
import dev.opcode42.core.model.PromptDelivery
import dev.opcode42.core.model.SessionInboxItem
import dev.opcode42.core.model.Session
import dev.opcode42.core.sdk.BaseUrlProvider
import dev.opcode42.core.sdk.HttpTransport
import dev.opcode42.core.sdk.Opcode42Client
import dev.opcode42.core.store.AppStore
import dev.opcode42.core.store.ConnectionState
import kotlinx.coroutines.CompletableDeferred
import kotlinx.coroutines.ExperimentalCoroutinesApi
import kotlinx.coroutines.flow.first
import kotlinx.coroutines.launch
import kotlinx.coroutines.runBlocking
import kotlinx.coroutines.test.runCurrent
import kotlinx.coroutines.test.runTest
import okhttp3.OkHttpClient
import okhttp3.mockwebserver.Dispatcher
import okhttp3.mockwebserver.RecordedRequest
import okhttp3.mockwebserver.MockResponse
import okhttp3.mockwebserver.MockWebServer
import okhttp3.mockwebserver.SocketPolicy
import java.util.concurrent.CountDownLatch
import java.util.concurrent.TimeUnit
import org.junit.After
import org.junit.Assert.assertEquals
import org.junit.Assert.assertFalse
import org.junit.Assert.assertTrue
import org.junit.Before
import org.junit.Test

/**
 * Tests optimistic-send rollback, transcript loading and diff review implemented outside
 * `ChatViewModel` into [DefaultChatRepository]. Real REST client over a [MockWebServer] + real
 * [AppStore].
 */
class DefaultChatRepositoryTest {

    private lateinit var server: MockWebServer
    private lateinit var store: AppStore
    private lateinit var repo: DefaultChatRepository

    @Before fun setUp() {
        server = MockWebServer()
        server.start()
        val baseUrl = object : BaseUrlProvider {
            override val baseUrl = server.url("/").toString().trimEnd('/')
        }
        store = AppStore()
        val client = Opcode42Client(HttpTransport(OkHttpClient(), OkHttpClient(), baseUrl))
        repo = DefaultChatRepository(client, store)
    }

    @After fun tearDown() { server.shutdown() }

    @OptIn(ExperimentalCoroutinesApi::class)
    @Test fun observesReconnectWhenTheConnectingStateIsConflated() = runTest {
        store.dispatch(AppEvent.ServerConnected)
        val states = mutableListOf<ConnectionState>()
        backgroundScope.launch { repo.connectionState.collect { states += it } }
        runCurrent()
        assertEquals(1, states.size)

        store.dispatch(AppEvent.ServerConnecting)
        store.dispatch(AppEvent.ServerConnected)
        runCurrent()

        assertEquals(2, states.size)
        assertTrue(states.all { it is ConnectionState.Connected })
    }

    @Test fun send_keepsOptimisticBubbleUntilTheAdmittedItemAppearsInHistory() = runBlocking {
        server.enqueue(json("""{"data":{"id":"msg_1","sessionID":"ses1","time":{"created":1},"type":"user","payload":{"text":"hello"},"delivery":"steer"}}"""))
        server.enqueue(json("""{"data":[]}"""))
        server.enqueue(json("""{"data":{"ses1":{"type":"running"}}}"""))

        val result = repo.send(
            "ses1", "hello", directory = null, attachments = emptyList(),
            model = null, agent = null, requestId = "msg_1",
        )

        assertTrue(result.isSuccess)
        val request = server.takeRequest()
        assertEquals("/api/session/ses1/prompt", request.path)
        assertTrue(request.body.readUtf8().contains(""" "id":"msg_1" """.trim()))
        assertEquals("hello", store.state.value.optimisticMessages["ses1"]?.single()?.text)

        server.enqueue(json("""{"data":{"id":"ses1","location":{"directory":"/work"}}}"""))
        server.enqueue(json("""{"data":[{"id":"msg_1","type":"user","time":{"created":1},"text":"hello"}],"cursor":{}}"""))
        assertTrue(repo.loadMessages("ses1", null).isSuccess)
        assertTrue(repo.observe("ses1").first().optimistic.isEmpty())
    }

    @Test fun send_recoversAnAcceptedPromptWhenTheAdmissionResponseIsLost() = runBlocking {
        val inbox = """{"data":[{"id":"msg_lost","sessionID":"ses1","time":{"created":1},"type":"user",
            "payload":{"text":"hello"},"delivery":"queue"}]}"""
        server.enqueue(MockResponse().setSocketPolicy(SocketPolicy.DISCONNECT_AFTER_REQUEST))
        server.enqueue(json(inbox))
        server.enqueue(json(inbox))
        server.enqueue(json("""{"data":{"ses1":{"type":"running"}}}"""))

        val result = repo.send(
            "ses1", "hello", directory = null, attachments = emptyList(),
            model = null, agent = null, requestId = "msg_lost",
        )

        assertTrue(result.isSuccess)
        assertEquals(listOf("POST", "GET", "GET", "GET"), List(4) { server.takeRequest().method })
        assertEquals("msg_lost", repo.observe("ses1").first().inbox.single().id)
    }

    @Test fun sendRecoversACompletedReplyWhileTheEventStreamIsDown() = runBlocking {
        server.enqueue(json("""{"data":{"id":"msg_fast","sessionID":"ses1","time":{"created":1},"type":"user",
            "payload":{"text":"hello"},"delivery":"steer"}}"""))
        server.enqueue(json("""{"data":[]}"""))
        server.enqueue(json("""{"data":{}}"""))
        server.enqueue(json("""{"data":{"id":"ses1","location":{"directory":"/work"}}}"""))
        server.enqueue(json("""{"data":[
            {"id":"msg_reply","type":"assistant","time":{"created":2,"completed":3},"agent":"build",
             "model":{"providerID":"fixture","id":"scripted"},"content":[{"type":"text","text":"reply"}]},
            {"id":"msg_fast","type":"user","time":{"created":1},"text":"hello"}
        ],"cursor":{}}"""))

        assertTrue(repo.send("ses1", "hello", null, emptyList(), null, null, requestId = "msg_fast").isSuccess)

        val snapshot = repo.observe("ses1").first()
        assertEquals(listOf("msg_fast", "msg_reply"), snapshot.messages.map { it.id })
        assertTrue(snapshot.optimistic.isEmpty())
    }

    @Test fun lateModelAcknowledgmentKeepsTheNewerStreamSelection() = runBlocking {
        val updateStarted = CountDownLatch(1)
        val releaseAck = CountDownLatch(1)
        val local = ModelRef("fixture", "earlier")
        val streamed = ModelRef("fixture", "newer")
        store.dispatch(AppEvent.SessionUpdated(Session(id = "ses1", model = local)))
        server.dispatcher = object : Dispatcher() {
            override fun dispatch(request: RecordedRequest): MockResponse = when (request.requestUrl?.encodedPath) {
                "/api/session/ses1/model" -> {
                    updateStarted.countDown()
                    if (releaseAck.await(5, TimeUnit.SECONDS)) MockResponse().setResponseCode(204)
                    else MockResponse().setResponseCode(500)
                }
                "/api/session/ses1/prompt" -> json(
                    """{"data":{"id":"msg_1","sessionID":"ses1","time":{"created":1},"type":"user","payload":{"text":"hello"},"delivery":"steer"}}""",
                )
                "/api/session/ses1/inbox" -> json("""{"data":[]}""")
                "/api/session/active" -> json("""{"data":{"ses1":{"type":"running"}}}""")
                else -> MockResponse().setResponseCode(404)
            }
        }

        val send = launch(kotlinx.coroutines.Dispatchers.Default) {
            assertTrue(repo.send("ses1", "hello", null, emptyList(), local, null, requestId = "msg_1").isSuccess)
        }
        assertTrue(updateStarted.await(5, TimeUnit.SECONDS))
        store.dispatch(AppEvent.V2SessionModelSelected("ses1", streamed))
        releaseAck.countDown()
        send.join()

        assertEquals(streamed, repo.observe("ses1").first().session?.model)
    }

    @Test fun newerSelectionWinsOverStaleDetailForCachedAndUncachedSessions() = runBlocking {
        val model = ModelRef("fixture", "selected")
        store.dispatch(AppEvent.SessionUpdated(Session(id = "cached", model = model)))
        for (sessionId in listOf("cached", "uncached")) {
            val readingHistory = CountDownLatch(1)
            val releaseHistory = CountDownLatch(1)
            server.dispatcher = object : Dispatcher() {
                override fun dispatch(request: RecordedRequest): MockResponse = when (request.requestUrl?.encodedPath) {
                    "/api/session/$sessionId" -> json(
                        """{"data":{"id":"$sessionId","title":"Fresh title","location":{"directory":"/work"},"model":{"providerID":"fixture","id":"stale"}}}""",
                    )
                    "/api/session/$sessionId/message" -> {
                        readingHistory.countDown()
                        if (releaseHistory.await(5, TimeUnit.SECONDS)) json("""{"data":[],"cursor":{}}""")
                        else MockResponse().setResponseCode(503)
                    }
                    else -> MockResponse().setResponseCode(404)
                }
            }
            val load = launch(kotlinx.coroutines.Dispatchers.Default) {
                assertTrue(repo.loadMessages(sessionId, null).isSuccess)
            }
            assertTrue(readingHistory.await(5, TimeUnit.SECONDS))
            store.dispatch(AppEvent.V2SessionModelSelected(sessionId, model))
            releaseHistory.countDown()
            load.join()

            val session = repo.observe(sessionId).first().session
            assertEquals(model, session?.model)
            assertEquals("Fresh title", session?.title)
        }
    }

    @Test fun olderInboxReadCannotOverwriteTheLatestRead() = runTest {
        val waiting = CompletableDeferred<Unit>()
        val release = CompletableDeferred<Unit>()
        val stale = launch {
            store.refreshInbox("ses1", null) {
                waiting.complete(Unit)
                release.await()
                emptyList()
            }
        }
        waiting.await()
        val queued = SessionInboxItem("msg_queued", "ses1", 1, "user", PromptDelivery.Queue, "follow-up")
        store.refreshInbox("ses1", null) { listOf(queued) }

        release.complete(Unit)
        stale.join()
        assertEquals(listOf(queued), repo.observe("ses1").first().inbox)
    }

    @Test fun send_rollsBackOptimisticBubbleOnFailure() = runTest {
        server.enqueue(MockResponse().setResponseCode(500).setBody("boom"))

        val result = repo.send("ses1", "hello", directory = null, attachments = emptyList(), model = null, agent = null)

        assertTrue(result.isFailure)
        assertTrue(store.state.value.optimisticMessages["ses1"].orEmpty().isEmpty())
    }

    @Test fun observe_projectsPartsToThisSessionOnly() = runTest {
        // Parts for two sessions live in the same store; observe(ses1) must expose only ses1's.
        store.dispatch(AppEvent.V2TranscriptText("ses1", "m1", 0, reasoning = false, text = "a", append = false))
        store.dispatch(AppEvent.V2TranscriptText("ses2", "m2", 0, reasoning = false, text = "b", append = false))

        val snap = repo.observe("ses1").first()

        assertTrue(snap.parts.containsKey("m1"))
        assertFalse(snap.parts.containsKey("m2"))
    }

    @Test fun refreshSessionStatus_readsV2ActiveMapAndTreatsAnAbsentSessionAsIdle() = runTest {
        server.enqueue(json("""{"data":{"ses1":{"type":"running"}}}"""))
        server.enqueue(json("""{"data":{}}"""))

        assertTrue(repo.refreshSessionStatus("ses1", "/dir").isSuccess)
        assertEquals("running", repo.observe("ses1").first().status)
        assertEquals("/api/session/active", server.takeRequest().requestUrl?.encodedPath)

        assertTrue(repo.refreshSessionStatus("ses1", "/dir").isSuccess)
        assertEquals("idle", repo.observe("ses1").first().status)
    }

    @Test fun loadMessages_opensAuthoritativeSessionAndPrependsOlderHistory() = runTest {
        server.enqueue(json("""{"data":{"id":"s1","location":{"directory":"/real"}}}"""))
        server.enqueue(json("""{"data":[{"id":"m2","type":"user","time":{"created":2},"text":"new"}],"cursor":{"next":"older+=/"}}"""))
        server.enqueue(json("""{"data":[{"id":"m3","type":"user","time":{"created":1},"text":"old"}],"cursor":{"next":null}}"""))
        assertTrue(repo.loadMessages("s1", "/previous-directory").isSuccess)
        assertTrue(repo.observe("s1").first().hasOlderMessages)
        assertEquals("/real", repo.observe("s1").first().session?.directory)
        assertEquals("/api/session/s1", server.takeRequest().path)
        assertEquals("desc", server.takeRequest().requestUrl?.queryParameter("order"))

        assertTrue(repo.loadMessages("s1", null, older = true).isSuccess)
        assertEquals("older+=/", server.takeRequest().requestUrl?.queryParameter("cursor"))
        val snapshot = repo.observe("s1").first()
        assertFalse(snapshot.hasOlderMessages)
        assertEquals(listOf("old","new"), snapshot.messages.map { (it.parts.single() as TextPart).text })
    }

    private fun json(body: String) = MockResponse()
        .setHeader("Content-Type", "application/json")
        .setBody(body)

    @Test fun loadMessages_refreshAfterGapStartsPagingFromTheNewPage() = runTest {
        val session = """{"data":{"id":"s1","location":{"directory":"/work"}}}"""
        server.enqueue(json(session))
        server.enqueue(json("""{"data":[{"id":"old","type":"user","time":{"created":1},"text":"old"}],"cursor":{"next":"stale"}}"""))
        server.enqueue(json(session))
        server.enqueue(json("""{"data":[{"id":"new","type":"user","time":{"created":3},"text":"new"}],"cursor":{"next":"bridge"}}"""))
        server.enqueue(json("""{"data":[{"id":"mid","type":"user","time":{"created":2},"text":"mid"}],"cursor":{"next":"reaches-old"}}"""))

        assertTrue(repo.loadMessages("s1", null).isSuccess)
        assertTrue(repo.loadMessages("s1", null).isSuccess)
        assertEquals(listOf("new"), repo.observe("s1").first().messages.map { it.id })
        assertTrue(repo.loadMessages("s1", null, older = true).isSuccess)
        repeat(4) { server.takeRequest() }
        assertEquals("bridge", server.takeRequest().requestUrl?.queryParameter("cursor"))
        assertEquals(listOf("mid", "new"), repo.observe("s1").first().messages.map { it.id })
    }

    @Test fun reconnectDropsRemovedTurnsFromAnOverlappingHistoryPage() = runTest {
        val session = """{"data":{"id":"ses1","location":{"directory":"/work"}}}"""
        server.enqueue(json(session))
        server.enqueue(json("""{"data":[
          {"id":"msg_later","type":"user","time":{"created":2},"text":"removed"},
          {"id":"msg_earlier","type":"user","time":{"created":1},"text":"retained"}
        ],"cursor":{}}"""))
        assertTrue(repo.loadMessages("ses1", null).isSuccess)

        server.enqueue(json(session))
        server.enqueue(json("""{"data":[
          {"id":"msg_earlier","type":"user","time":{"created":1},"text":"retained"}
        ],"cursor":{}}"""))
        assertTrue(repo.loadMessages("ses1", null).isSuccess)

        assertEquals(listOf("msg_earlier"), repo.observe("ses1").first().messages.map { it.id })
    }

    @Test fun reconnectHistorySettlesOneToolWhileItsAssistantStepIsStillRunning() = runBlocking {
        val runningShell = AppEvent.V2ToolUpdated("ses1", "msg_reply", "call_shell", V2ToolPhase.Running, name = "shell")
        val secondTool = AppEvent.V2ToolUpdated("ses1", "msg_reply", "call_other", V2ToolPhase.Running, name = "read")
        store.dispatch(runningShell)
        store.dispatch(secondTool)
        assertEquals(2, store.state.value.parts.getValue("msg_reply").size)

        server.enqueue(json("""{"data":{"id":"ses1","location":{"directory":"/work"}}}"""))
        server.enqueue(json("""{"data":[{"id":"msg_reply","type":"assistant","time":{"created":1},
            "content":[{"type":"tool","id":"call_shell","name":"shell","state":{
                "status":"completed","content":[{"type":"text","text":"durable stdout"}]}}]}],"cursor":{}}"""))
        assertTrue(repo.loadMessages("ses1", null).isSuccess)
        store.dispatch(runningShell)

        val durable = repo.observe("ses1").first().messages.single()
        assertEquals(null, durable.time.completed)
        assertEquals("durable stdout", ((durable.parts.single() as ToolPart).state as ToolStateCompleted).output)
        val live = store.state.value.parts.getValue("msg_reply").single() as ToolPart
        assertEquals("call_other", live.callID)
        assertTrue(live.state is ToolStateRunning)
    }

    @Test fun loadMessages_doesNotOverwriteAnOverlappingMutation() = runTest {
        val readingPage = CompletableDeferred<Unit>()
        val releasePage = CountDownLatch(1)
        val before = Session("s1", title = "Before", directory = "/real")
        store.dispatch(AppEvent.SessionUpdated(before))
        server.dispatcher = object : Dispatcher() {
            override fun dispatch(request: RecordedRequest): MockResponse {
                if (request.path == "/api/session/s1") {
                    return json("""{"data":{"id":"s1","title":"Before","location":{"directory":"/real"}}}""")
                }
                readingPage.complete(Unit)
                check(releasePage.await(5, TimeUnit.SECONDS))
                return json("""{"data":[],"cursor":{}}""")
            }
        }

        val history = launch { assertTrue(repo.loadMessages("s1", null).isSuccess) }
        readingPage.await()
        store.dispatch(AppEvent.SessionUpdated(before.copy(title = "Renamed")))
        store.dispatch(AppEvent.V2AssistantStarted(Message("m1", "s1", "assistant", MessageTime(1), emptyList())))
        store.dispatch(AppEvent.V2TranscriptText("s1", "m1", 0, reasoning = false, text = "Live", append = true))
        releasePage.countDown()
        history.join()

        val snapshot = repo.observe("s1").first()
        assertEquals("Renamed", snapshot.session?.title)
        assertEquals("m1", snapshot.messages.single().id)
        assertEquals("Live", (snapshot.parts.getValue("m1").single() as TextPart).text)
    }

    @Test fun statusSnapshot_doesNotOverwriteASseUpdateDuringTheFetch() = runTest {
        val fetching = CompletableDeferred<Unit>()
        val snapshot = CompletableDeferred<AppEvent.SessionStatus>()
        val refresh = launch {
            store.refreshSessionStatus("ses1") {
                fetching.complete(Unit)
                snapshot.await()
            }
        }
        fetching.await()
        store.dispatch(AppEvent.SessionStatus("ses1", "retry", retryAttempt = 2))
        snapshot.complete(AppEvent.SessionStatus("ses1", "idle"))
        refresh.join()

        val status = repo.observe("ses1").first()
        assertEquals("retry", status.status)
        assertEquals(2, status.retryAttempt)
    }

    @Test fun turnDiffUsesOnlyTheSelectedUserMessage() = runTest {
        store.updateForConnection(null) { state ->
            val messages = listOf(
                Message("msg_user", "ses1", "user", MessageTime(1), emptyList()),
                Message("msg_assistant", "ses1", "assistant", MessageTime(2), emptyList()),
                Message("msg_next", "ses1", "user", MessageTime(3), emptyList()),
            )
            state.copy(messages = mapOf("ses1" to messages))
        }
        server.enqueue(json("""{"data":[]}"""))

        assertTrue(repo.turnDiff("ses1", "msg_user").getOrThrow().isEmpty())

        val request = server.takeRequest().requestUrl
        assertEquals("/api/session/ses1/diff", request?.encodedPath)
        assertEquals("msg_user", request?.queryParameter("from"))
        assertEquals(null, request?.queryParameter("to"))
    }

    @Test fun turnDiffFailureRemainsVisibleAndCanBeRetried() = runTest {
        server.enqueue(MockResponse().setResponseCode(503).setBody("unavailable"))
        server.enqueue(json("""{"data":[]}"""))

        assertTrue(repo.turnDiff("ses1", "msg_user").isFailure)
        assertTrue(repo.turnDiff("ses1", "msg_user").isSuccess)
        assertEquals(2, server.requestCount)
    }
}
