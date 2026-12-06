package dev.opcode42.core.network

import dev.opcode42.core.store.AppStore
import dev.opcode42.core.store.ConnectionState
import kotlinx.coroutines.flow.MutableStateFlow
import kotlinx.coroutines.flow.first
import kotlinx.coroutines.runBlocking
import kotlinx.coroutines.withTimeout
import okhttp3.OkHttpClient
import kotlin.test.Test

/** Run with OPCODE_LIVE_OPENCODE pointing to a released V2 server on a disposable workspace. */
class SseLiveOpencodeTest {
    @Test
    fun `native handshake connects after cold start and reconnect`() = runBlocking<Unit> {
        val base = System.getenv("OPCODE_LIVE_OPENCODE")?.trim()?.trimEnd('/')
        if (base.isNullOrEmpty()) return@runBlocking

        val store = AppStore()
        val provider = LiveConnectionProvider(base, System.getenv("OPCODE_LIVE_OPENCODE_PASSWORD"))
        store.activateConnection(provider.active.generation)
        val manager = SseManager(OkHttpClient(), provider, store)

        try {
            manager.start()
            withTimeout(8_000) {
                store.state.first { it.connectionState == ConnectionState.Connected }
            }
            // A second start after dropping the socket must also receive a native handshake.
            manager.stop()
            store.activateConnection(null)
            store.activateConnection(provider.active.generation)
            manager.reconnect()
            withTimeout(8_000) {
                store.state.first { it.connectionState == ConnectionState.Connected }
            }
        } finally {
            manager.stop()
        }
    }

    private class LiveConnectionProvider(url: String, password: String?) : ActiveConnectionProvider {
        override val active = ServerConnectionConfig(url, HttpConfig(url, password = password), generation = Any())
        override val activeFlow = MutableStateFlow<ServerConnectionConfig?>(active)
    }
}
