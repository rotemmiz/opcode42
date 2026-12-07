package dev.opcode42.core.data

import dev.opcode42.core.model.AppEvent
import dev.opcode42.core.model.ModelRef
import dev.opcode42.core.model.PermissionRequest
import dev.opcode42.core.model.SessionRevert
import dev.opcode42.core.model.SessionBrowseFilter
import dev.opcode42.core.model.Session
import dev.opcode42.core.sdk.BaseUrlProvider
import dev.opcode42.core.sdk.HttpTransport
import dev.opcode42.core.sdk.Opcode42Client
import dev.opcode42.core.store.AppStore
import kotlinx.coroutines.CompletableDeferred
import kotlinx.coroutines.coroutineScope
import kotlinx.coroutines.flow.first
import kotlinx.coroutines.launch
import kotlinx.coroutines.runBlocking
import kotlinx.coroutines.test.runTest
import kotlinx.serialization.json.JsonPrimitive
import okhttp3.OkHttpClient
import okhttp3.mockwebserver.Dispatcher
import okhttp3.mockwebserver.MockResponse
import okhttp3.mockwebserver.MockWebServer
import okhttp3.mockwebserver.RecordedRequest
import okhttp3.mockwebserver.QueueDispatcher
import java.util.concurrent.CountDownLatch
import java.util.concurrent.TimeUnit
import java.util.concurrent.atomic.AtomicInteger
import org.junit.After
import org.junit.Assert.assertEquals
import org.junit.Assert.assertTrue
import org.junit.Before
import org.junit.Test

/** Exercises V2 browse requests and store reconciliation across pages and locations. */
class DefaultSessionRepositoryTest {

    private lateinit var server: MockWebServer
    private lateinit var store: AppStore
    private lateinit var repo: DefaultSessionRepository

    @Before fun setUp() {
        server = MockWebServer()
        server.start()
        val baseUrl = object : BaseUrlProvider {
            override val baseUrl = server.url("/").toString().trimEnd('/')
        }
        store = AppStore()
        repo = DefaultSessionRepository(Opcode42Client(HttpTransport(OkHttpClient(), OkHttpClient(), baseUrl)), store)
    }

    @After fun tearDown() { server.shutdown() }

    @Test fun refreshAll_pagesWithOpaqueCursorAndReplacesThePreviousLocation() = runTest {
        server.dispatcher = object : Dispatcher() {
            override fun dispatch(request: RecordedRequest): MockResponse {
                val url = checkNotNull(request.requestUrl)
                return when {
                    url.encodedPath == "/api/project" -> json(
                        """[{"id":"p1","canonical":"/a","sandboxes":[],"time":{"created":1}},
                        {"id":"p2","canonical":"/b","sandboxes":[],"time":{"created":2}}]""",
                    )
                    url.encodedPath != "/api/session" -> MockResponse().setResponseCode(404)
                    url.queryParameterNames == setOf("cursor") && url.queryParameter("cursor") == "opaque+/=" ->
                        json(page("s2", "/a", null))
                    url.queryParameter("project") == "p1" && url.queryParameter("directory") == "/a b/λ" ->
                        json(page("s1", "/a", "opaque+/="))
                    url.queryParameter("project") == "p2" -> json(page("s3", "/b", null))
                    else -> MockResponse().setResponseCode(400)
                }
            }
        }

        val first = SessionBrowseFilter(projectId = "p1", directory = "/a b/λ")
        assertTrue(repo.refreshAll(first).isSuccess)
        assertEquals(listOf("s1"), repo.snapshot.first().sessions.map { it.id })
        assertEquals("opaque+/=", store.state.value.sessionCursor)

        val rejected = SessionBrowseFilter(projectId = "missing")
        assertTrue(repo.refreshAll(rejected, append = true).isSuccess)
        assertEquals("opaque+/=", store.state.value.sessionCursor)

        assertTrue(repo.refreshAll(first, append = true).isSuccess)
        assertEquals(listOf("s1", "s2"), repo.snapshot.first().sessions.map { it.id })
        assertEquals(null, store.state.value.sessionCursor)

        assertTrue(repo.refreshAll(SessionBrowseFilter(projectId = "p2")).isSuccess)
        assertEquals(listOf("s3"), repo.snapshot.first().sessions.map { it.id })
        assertEquals(listOf("/a", "/b"), store.state.value.projects.map { it.worktree })

        assertTrue(repo.refreshAll(rejected).isFailure)
        assertEquals(emptyList<String>(), repo.snapshot.first().sessions.map { it.id })
        assertEquals(null, store.state.value.sessionCursor)
    }

    @Test fun pagedSessionReadRetainsAnAgentAndModelReceivedInFlight() = runBlocking {
        val readingPage = CountDownLatch(1)
        val releasePage = CountDownLatch(1)
        server.dispatcher = object : Dispatcher() {
            override fun dispatch(request: RecordedRequest): MockResponse = when (request.requestUrl?.encodedPath) {
                "/api/project" -> json("[]")
                "/api/session" -> {
                    readingPage.countDown()
                    if (releasePage.await(5, TimeUnit.SECONDS)) json(
                        """{"data":[{"id":"ses1","title":"Fresh title","location":{"directory":"/work"},"agent":"stale","model":{"providerID":"fixture","id":"stale"}}],"cursor":{}}""",
                    ) else MockResponse().setResponseCode(503)
                }
                else -> MockResponse().setResponseCode(404)
            }
        }

        val load = launch(kotlinx.coroutines.Dispatchers.Default) { assertTrue(repo.refreshAll().isSuccess) }
        assertTrue(readingPage.await(5, TimeUnit.SECONDS))
        store.dispatch(AppEvent.V2SessionModelSelected("ses1", ModelRef("fixture", "selected")))
        store.dispatch(AppEvent.V2SessionAgentSelected("ses1", "build"))
        releasePage.countDown()
        load.join()

        val session = repo.snapshot.first().sessions.single()
        assertEquals(ModelRef("fixture", "selected"), session.model)
        assertEquals("build", session.agent)
        assertEquals("Fresh title", session.title)
    }

    @Test fun refreshRetriesAfterAConcurrentCreate() = runBlocking {
        assertRefreshRetriesAfterWrite(
            initialIds = listOf("kept"),
            expectedIds = listOf("kept", "created"),
            writeResponse = { request ->
                if (request.path == "/api/session" && request.method == "POST") json(session("created", "New"))
                else null
            },
        ) {
            assertEquals("created", repo.create("/alternate").getOrThrow().id)
        }
    }

    @Test fun refreshRetriesAfterAConcurrentDelete() = runBlocking {
        assertRefreshRetriesAfterWrite(
            initialIds = listOf("kept", "deleted"),
            expectedIds = listOf("kept"),
            writeResponse = { request ->
                if (request.path == "/api/session/deleted" && request.method == "DELETE")
                    MockResponse().setResponseCode(204)
                else null
            },
        ) {
            assertEquals(setOf("deleted"), repo.delete("deleted").getOrThrow())
        }
    }

    private suspend fun assertRefreshRetriesAfterWrite(
        initialIds: List<String>,
        expectedIds: List<String>,
        writeResponse: (RecordedRequest) -> MockResponse?,
        mutate: suspend () -> Unit,
    ) = coroutineScope {
        val staleRequested = CountDownLatch(1)
        val releaseStale = CountDownLatch(1)
        val freshRequested = CountDownLatch(1)
        val releaseFresh = CountDownLatch(1)
        val pageReads = AtomicInteger()
        fun listing(ids: List<String>): MockResponse {
            val rows = ids.joinToString(",") { """{"id":"$it","location":{"directory":"/work"}}""" }
            return json("""{"data":[$rows],"cursor":{}}""")
        }

        server.dispatcher = object : Dispatcher() {
            override fun dispatch(request: RecordedRequest): MockResponse = when {
                request.path == "/api/project" -> json("[]")
                request.requestUrl?.encodedPath == "/api/session" && request.method == "GET" ->
                    when (pageReads.incrementAndGet()) {
                        1 -> listing(initialIds)
                        2 -> {
                            staleRequested.countDown()
                            if (releaseStale.await(5, TimeUnit.SECONDS)) listing(initialIds)
                            else MockResponse().setResponseCode(503)
                        }
                        3 -> {
                            freshRequested.countDown()
                            if (releaseFresh.await(5, TimeUnit.SECONDS)) listing(expectedIds)
                            else MockResponse().setResponseCode(503)
                        }
                        else -> MockResponse().setResponseCode(500)
                    }
                else -> writeResponse(request) ?: MockResponse().setResponseCode(404)
            }
        }

        repo.refreshAll().getOrThrow()
        suspend fun visibleIds() = repo.snapshot.first().sessions.mapTo(mutableSetOf()) { it.id }
        val expected = expectedIds.toSet()
        val load = launch(kotlinx.coroutines.Dispatchers.Default) { repo.refreshAll().getOrThrow() }
        try {
            assertTrue(staleRequested.await(5, TimeUnit.SECONDS))
            mutate()
            assertEquals(expected, visibleIds())

            releaseStale.countDown()
            val retried = freshRequested.await(5, TimeUnit.SECONDS)
            assertEquals(expected, visibleIds())
            assertTrue("The listing must retry when a write commits during its read", retried)
        } finally {
            releaseStale.countDown()
            releaseFresh.countDown()
        }
        load.join()

        assertEquals(expected, visibleIds())
        assertEquals(3, pageReads.get())
    }

    private fun json(body: String) = MockResponse()
        .setHeader("Content-Type", "application/json")
        .setBody(body)

    private fun page(id: String, directory: String, cursor: String?): String {
        val next = cursor?.let { JsonPrimitive(it).toString() } ?: "null"
        return """{"data":[{"id":"$id","location":{"directory":"$directory"}}],"cursor":{"next":$next}}"""
    }

    @Test fun refreshAll_failsWhenEveryQueryFails() = runTest {
        // Both catalogue and list are unavailable.
        server.dispatcher = object : Dispatcher() {
            override fun dispatch(request: RecordedRequest): MockResponse =
                MockResponse().setResponseCode(500).setBody("down")
        }

        val result = repo.refreshAll()

        assertTrue(result.isFailure)
        assertEquals(emptyList<String>(), store.state.value.sessions.map { it.id })
    }

    @Test fun v2WritesUseScopedCreateAndForkAndReconcileEmptyPatchResponses() = runTest {
        browseEmptyActiveList()

        server.enqueue(json(session("parent", "Initial")))
        val created = repo.create("/work with spaces/λ", requestId = "ses_retry").getOrThrow()
        assertEquals("/resolved", created.directory)
        assertEquals(listOf("parent"), repo.snapshot.first().sessions.map { it.id })
        val create = server.takeRequest()
        assertEquals("/api/session", create.path)
        assertEquals("POST", create.method)
        assertEquals("""{"location":{"directory":"/work with spaces/λ"},"id":"ses_retry"}""", create.body.readUtf8())

        server.enqueue(MockResponse().setResponseCode(204))
        server.enqueue(json(session("parent", "Renamed")))
        assertEquals("Renamed", repo.rename("parent", "Renamed", "/stale").getOrThrow().title)
        val rename = server.takeRequest()
        assertEquals("PATCH", rename.method)
        assertEquals("/api/session/parent", rename.path)
        assertEquals("""{"title":"Renamed"}""", rename.body.readUtf8())
        assertEquals("/api/session/parent", server.takeRequest().path)

        server.enqueue(json(session("fork", "Forked")))
        assertEquals("fork", repo.fork("parent").getOrThrow().id)
        val fork = server.takeRequest()
        assertEquals("/api/session/parent/fork", fork.path)
        assertEquals("{}", fork.body.readUtf8())
    }

    @Test fun v2ArchiveAndRestoreUseBooleanThenDeleteRemovesCachedChildren() = runTest {
        browseEmptyActiveList()
        store.dispatch(AppEvent.SessionUpdated(Session("child", parentID = "parent")))

        server.enqueue(MockResponse().setResponseCode(204))
        server.enqueue(json(session("parent", "Archived", archived = true)))
        assertEquals(10L, repo.archive("parent").getOrThrow().time?.archived)
        assertEquals("""{"archived":true}""", server.takeRequest().body.readUtf8())
        assertEquals("GET", server.takeRequest().method)
        assertTrue(repo.snapshot.first().sessions.isEmpty())

        server.enqueue(MockResponse().setResponseCode(204))
        server.enqueue(json(session("parent", "Restored")))
        assertEquals(null, repo.restore("parent").getOrThrow().time?.archived)
        assertEquals("""{"archived":false}""", server.takeRequest().body.readUtf8())
        assertEquals("GET", server.takeRequest().method)
        assertEquals(listOf("parent"), repo.snapshot.first().sessions.map { it.id })

        server.enqueue(MockResponse().setResponseCode(204))
        assertEquals(setOf("parent", "child"), repo.delete("parent").getOrThrow())
        val delete = server.takeRequest()
        assertEquals("DELETE", delete.method)
        assertEquals("/api/session/parent", delete.path)
        assertTrue(store.state.value.sessions.isEmpty())
    }

    private suspend fun browseEmptyActiveList() {
        server.dispatcher = object : Dispatcher() {
            override fun dispatch(request: RecordedRequest) = when (request.requestUrl?.encodedPath) {
                "/api/project" -> json("[]")
                "/api/session" -> json("""{"data":[],"cursor":{}}""")
                else -> MockResponse().setResponseCode(404)
            }
        }
        assertTrue(repo.refreshAll(SessionBrowseFilter(archived = false)).isSuccess)
        repeat(2) { server.takeRequest() }
        server.dispatcher = QueueDispatcher()
    }

    private fun session(id: String, title: String, archived: Boolean = false): String {
        val archiveField = if (archived) ""","archived":10""" else ""
        return """{"data":{"id":"$id","title":"$title","location":{"directory":"/resolved"},"time":{"created":1$archiveField}}}"""
    }

    @Test fun reconcilePendingReplacesOnlyTheRequestedSessionsState() = runTest {
        store.dispatch(AppEvent.PermissionAsked(PermissionRequest(id = "per_1", sessionID = "ses_1", permission = "read")))
        store.dispatch(AppEvent.PermissionAsked(PermissionRequest(id = "per_2", sessionID = "ses_2", permission = "read")))

        server.dispatcher = object : Dispatcher() {
            override fun dispatch(request: RecordedRequest): MockResponse = when (request.path) {
                "/api/session/ses_1/permission" -> json("""{"data":[]}""")
                "/api/session/ses_1/form" -> json("""{"data":[{"id":"frm_1","title":"Continue","sessionID":"ses_1",
                    "fields":[{"key":"note","type":"string"}]}]}""")
                else -> MockResponse().setResponseCode(404)
            }
        }

        assertTrue(repo.reconcilePending("ses_1").isSuccess)
        assertTrue(store.state.value.permissions["ses_1"].orEmpty().isEmpty())
        assertEquals("per_2", store.state.value.permissions.getValue("ses_2").single().id)
        assertEquals("frm_1", store.state.value.forms.getValue("ses_1").single().id)
    }

    @Test fun failedPermissionReadDoesNotClearTheLastKnownPendingDecision() = runTest {
        store.dispatch(AppEvent.PermissionAsked(PermissionRequest(id = "per_1", sessionID = "ses_1", permission = "read")))
        server.dispatcher = object : Dispatcher() {
            override fun dispatch(request: RecordedRequest): MockResponse = when (request.path) {
                "/api/session/ses_1/form" -> json("""{"data":[]}""")
                else -> MockResponse().setResponseCode(503)
            }
        }

        assertTrue(repo.reconcilePending("ses_1").isFailure)
        assertEquals("per_1", store.state.value.permissions.getValue("ses_1").single().id)
    }
    @Test fun pendingReadMergesDistinctStreamEventsAndDoesNotDuplicateAPermission() = runTest {
        val started = CompletableDeferred<Unit>()
        val response = CompletableDeferred<Unit>()
        val old = PermissionRequest(id = "per_old", sessionID = "ses_1", permission = "read")
        val pending = PermissionRequest(id = "per_pending", sessionID = "ses_1", permission = "write")
        val streamed = PermissionRequest(id = "per_new", sessionID = "ses_1", permission = "read")
        val read = launch {
            store.refreshPermissions("ses_1", null) {
                started.complete(Unit)
                response.await()
                listOf(old, pending, streamed)
            }
        }

        started.await()
        store.dispatch(AppEvent.PermissionAsked(streamed))
        store.dispatch(AppEvent.V2PermissionReplied("ses_1", "per_old"))
        response.complete(Unit)
        read.join()
        store.dispatch(AppEvent.PermissionAsked(streamed))

        assertEquals(listOf(pending, streamed), store.state.value.permissions.getValue("ses_1"))
    }

    @Test fun staleRenderedDecisionCannotPostToTheNewConnection() = runTest {
        val previousConnection = Any()
        val answer = kotlinx.serialization.json.buildJsonObject {}
        assertTrue(repo.replyPermission(previousConnection, "ses_1", "per_1", "always").isFailure)
        assertTrue(repo.replyForm(previousConnection, "ses_1", "frm_1", answer).isFailure)
        assertTrue(repo.cancelForm(previousConnection, "ses_1", "frm_1").isFailure)
        assertEquals(0, server.requestCount)
    }

    @Test fun reconnectClearsSettledRailPermissionsFromTheLocation() = runTest {
        val id = "ses_unopened"
        store.dispatch(AppEvent.SessionUpdated(Session(id = id, directory = "/work")))
        store.dispatch(AppEvent.PermissionAsked(PermissionRequest(id = "per_old", sessionID = id, permission = "read")))
        server.enqueue(json("""{"location":{"directory":"/work"},"data":[]}"""))

        assertTrue(repo.reconcileRailPermissions("/work").isSuccess)

        val request = server.takeRequest()
        assertEquals("/api/permission/request", request.requestUrl?.encodedPath)
        assertEquals("/work", request.requestUrl?.queryParameter("location[directory]"))
        assertTrue(store.state.value.permissions[id].orEmpty().isEmpty())
    }

    @Test fun commitRevertRejectsAChangedBoundaryWithoutWriting() = runTest {
        val displayed = SessionRevert("msg_old")
        store.dispatch(AppEvent.SessionUpdated(Session(id = "ses1", revert = displayed)))
        server.enqueue(json(
            """{"data":{"id":"ses1","location":{"directory":"/work"},"revert":{"messageID":"msg_new"}}}""",
        ))

        assertTrue(repo.commitRevert(null, "ses1", displayed).isFailure)
        assertEquals(1, server.requestCount)
        assertEquals("GET", server.takeRequest().method)
        assertEquals("msg_new", store.state.value.sessions.single().revert?.messageId)
    }

}
