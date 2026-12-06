package dev.opcode42.core.network

import dev.opcode42.core.store.AppStore
import dev.opcode42.core.store.ConnectionState
import kotlinx.coroutines.flow.MutableStateFlow
import kotlinx.coroutines.flow.first
import kotlinx.coroutines.runBlocking
import kotlinx.coroutines.withTimeout
import kotlinx.coroutines.withTimeoutOrNull
import okhttp3.Credentials
import okhttp3.OkHttpClient
import okhttp3.mockwebserver.MockResponse
import okhttp3.mockwebserver.MockWebServer
import java.util.concurrent.TimeUnit
import kotlin.test.Test
import kotlin.test.assertEquals
import kotlin.test.assertNotNull
import kotlin.test.assertNull

class SseColdStartTest {
    // The released V2 server sends an anonymous SSE frame with the event type in the JSON body.
    private val handshake = "data: {\"id\":\"evt_1\",\"type\":\"server.connected\",\"data\":{\"stream\":\"stream_1\"}}\n\n"

    @Test
    fun `reconnect accepts the native handshake on cold start`() = assertConnects { it.reconnect() }

    @Test
    fun `start accepts the native handshake`() = assertConnects { it.start() }

    @Test
    fun `HTTP open and legacy handshake do not establish a V2 connection`() = runBlocking {
        MockWebServer().use { server ->
            val connecting = "data: {\"id\":\"evt_1\",\"type\":\"server.connected\",\"properties\":{}}\n\n"
            server.enqueue(heldStream(connecting))
            val provider = TestConnectionProvider()
            val store = AppStore()
            provider.activate(server, store)
            val manager = manager(provider, store)
            try {
                manager.start()
                val request = assertNotNull(server.takeRequest(5, TimeUnit.SECONDS))
                assertEquals("/api/event", request.path)
                assertNull(withTimeoutOrNull(500) {
                    store.state.first { it.connectionState == ConnectionState.Connected }
                })
            } finally {
                manager.stop()
            }
        }
    }

    @Test
    fun `closed stream reconnects with a new handshake`() = runBlocking {
        MockWebServer().use { server ->
            server.enqueue(MockResponse().setHeader("Content-Type", "text/event-stream").setBody(handshake))
            server.enqueue(heldStream(handshake))
            val provider = TestConnectionProvider()
            val store = AppStore()
            provider.activate(server, store)
            val manager = manager(provider, store)
            try {
                manager.start()
                repeat(2) {
                    assertEquals("/api/event", assertNotNull(server.takeRequest(5, TimeUnit.SECONDS)).path)
                }
                awaitConnected(store)
            } finally {
                manager.stop()
            }
        }
    }

    @Test
    fun `switch cancels stale connection and uses the new endpoint credentials`() = runBlocking {
        MockWebServer().use { first ->
            MockWebServer().use { second ->
                first.enqueue(heldStream(handshake))
                second.enqueue(heldStream(handshake))
                val provider = TestConnectionProvider()
                val store = AppStore()
                provider.activate(first, store, password = "first")
                val manager = manager(provider, store)
                try {
                    manager.start()
                    val oldRequest = assertNotNull(first.takeRequest(5, TimeUnit.SECONDS))
                    assertEquals(Credentials.basic("opencode", "first"), oldRequest.getHeader("Authorization"))
                    awaitConnected(store)

                    provider.activate(second, store)
                    val newRequest = assertNotNull(second.takeRequest(5, TimeUnit.SECONDS))
                    assertEquals("/api/event", newRequest.path)
                    assertNull(newRequest.getHeader("Authorization"))
                    awaitConnected(store)
                    assertEquals(1, first.requestCount)
                } finally {
                    manager.stop()
                }
            }
        }
    }

    private fun assertConnects(bringUp: (SseManager) -> Unit) = runBlocking {
        MockWebServer().use { server ->
            server.enqueue(heldStream(handshake))
            val provider = TestConnectionProvider()
            val store = AppStore()
            provider.activate(server, store)
            val manager = manager(provider, store)
            try {
                bringUp(manager)
                assertEquals("/api/event", assertNotNull(server.takeRequest(5, TimeUnit.SECONDS)).path)
                awaitConnected(store)
            } finally {
                manager.stop()
            }
        }
    }

    private fun heldStream(frame: String) = MockResponse()
        .setHeader("Content-Type", "text/event-stream")
        .setBody(frame + " ".repeat(16_384))
        .throttleBody(128, 200, TimeUnit.MILLISECONDS)

    private suspend fun awaitConnected(store: AppStore) {
        withTimeout(5_000) {
            store.state.first { it.connectionState == ConnectionState.Connected }
        }
    }

    private fun manager(provider: TestConnectionProvider, store: AppStore) = SseManager(
        client = OkHttpClient(),
        connectionProvider = provider,
        store = store,
    )

    private class TestConnectionProvider : ActiveConnectionProvider {
        override val activeFlow = MutableStateFlow<ServerConnectionConfig?>(null)
        override val active get() = activeFlow.value

        suspend fun activate(server: MockWebServer, store: AppStore, password: String? = null) {
            val generation = Any()
            val url = server.url("/").toString().trimEnd('/')
            store.activateConnection(generation)
            activeFlow.value = ServerConnectionConfig(url, HttpConfig(url, password = password), generation = generation)
        }
    }
}
