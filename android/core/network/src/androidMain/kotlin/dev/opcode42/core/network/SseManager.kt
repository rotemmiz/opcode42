package dev.opcode42.core.network

import android.util.Log
import androidx.lifecycle.DefaultLifecycleObserver
import androidx.lifecycle.LifecycleOwner
import androidx.lifecycle.ProcessLifecycleOwner
import dev.opcode42.core.model.AppEvent
import dev.opcode42.core.model.Opcode42Json
import dev.opcode42.core.store.AppStore
import kotlinx.coroutines.CompletableDeferred
import kotlinx.coroutines.CoroutineScope
import kotlinx.coroutines.Dispatchers
import kotlinx.coroutines.Job
import kotlinx.coroutines.SupervisorJob
import kotlinx.coroutines.currentCoroutineContext
import kotlinx.coroutines.delay
import kotlinx.coroutines.ensureActive
import kotlinx.coroutines.flow.collectLatest
import kotlinx.coroutines.isActive
import kotlinx.coroutines.launch
import kotlinx.coroutines.withTimeoutOrNull
import kotlinx.serialization.SerializationException
import kotlinx.serialization.json.JsonObject
import kotlinx.serialization.json.JsonPrimitive
import okhttp3.Credentials
import okhttp3.OkHttpClient
import okhttp3.Request
import okhttp3.Response
import okhttp3.sse.EventSource
import okhttp3.sse.EventSourceListener
import okhttp3.sse.EventSources
import javax.inject.Inject
import javax.inject.Named
import javax.inject.Singleton

private const val TAG = "SseManager"
private const val HANDSHAKE_TIMEOUT_MS = 15_000L
private const val RECONNECT_DELAY_BASE_MS = 1_000L
private const val RECONNECT_DELAY_MAX_MS = 30_000L

/** Follows the verified endpoint's V2 event stream while the app is in the foreground. */
@Singleton
class SseManager @Inject constructor(
    @Named(NetworkModule.STREAMING_CLIENT) client: OkHttpClient,
    private val connectionProvider: ActiveConnectionProvider,
    private val store: AppStore,
) {
    private val scope = CoroutineScope(Dispatchers.IO + SupervisorJob())
    private val eventSources = EventSources.createFactory(
        client.newBuilder().followRedirects(false).followSslRedirects(false).build(),
    )
    private var connectionJob: Job? = null

    fun registerLifecycleObserver() {
        ProcessLifecycleOwner.get().lifecycle.addObserver(object : DefaultLifecycleObserver {
            override fun onStart(owner: LifecycleOwner) = start()
            override fun onStop(owner: LifecycleOwner) = stop()
        })
    }

    @Synchronized
    fun start() {
        val previous = connectionJob
        if (previous?.isActive == true) return
        connectionJob = scope.launch {
            previous?.join()
            connectionProvider.activeFlow.collectLatest { connection ->
                val generation = connection?.generation ?: return@collectLatest
                val request = Request.Builder()
                    .url("${connection.url.trimEnd('/')}/api/event")
                    .apply {
                        connection.http.password?.takeIf { it.isNotEmpty() }?.let {
                            header("Authorization", Credentials.basic("opencode", it))
                        }
                    }
                    .build()
                connectionLoop(generation, request)
            }
        }
    }

    @Synchronized
    fun stop() {
        connectionJob?.cancel()
    }

    @Synchronized
    fun reconnect() {
        stop()
        start()
    }

    private suspend fun connectionLoop(generation: Any, request: Request) {
        var backoff = RECONNECT_DELAY_BASE_MS
        store.dispatchForConnection(generation, AppEvent.ServerConnecting)
        while (currentCoroutineContext().isActive) {
            val connected = connectOnce(generation, request)
            currentCoroutineContext().ensureActive()
            store.dispatchForConnection(generation, AppEvent.ServerConnecting)
            if (connected) backoff = RECONNECT_DELAY_BASE_MS
            delay(backoff)
            if (!connected) backoff = (backoff * 2).coerceAtMost(RECONNECT_DELAY_MAX_MS)
        }
    }

    private suspend fun connectOnce(generation: Any, request: Request): Boolean {
        val handshake = CompletableDeferred<Boolean>()
        val closed = CompletableDeferred<Unit>()
        val source = eventSources.newEventSource(request, object : EventSourceListener() {
            override fun onEvent(es: EventSource, id: String?, type: String?, data: String) {
                // The frame is a V2 JSON envelope. A successful HTTP open alone does not
                // establish that this is the expected event stream.
                if (!handshake.isCompleted && isV2Handshake(data)) handshake.complete(true)
            }

            override fun onClosed(es: EventSource) {
                handshake.complete(false)
                closed.complete(Unit)
            }

            override fun onFailure(es: EventSource, t: Throwable?, response: Response?) {
                Log.w(TAG, "Event stream failed (${response?.code ?: t?.javaClass?.simpleName})")
                onClosed(es)
            }
        })
        try {
            if (withTimeoutOrNull(HANDSHAKE_TIMEOUT_MS) { handshake.await() } != true) return false
            currentCoroutineContext().ensureActive()
            store.dispatchForConnection(generation, AppEvent.ServerConnected)
            // The V2 stream may be idle without emitting a data frame. Wait for the socket
            // to close or this connection to be cancelled after the initial handshake.
            closed.await()
            return true
        } finally {
            source.cancel()
        }
    }

    private fun isV2Handshake(data: String): Boolean {
        val event = try {
            Opcode42Json.parseToJsonElement(data) as? JsonObject ?: return false
        } catch (_: SerializationException) {
            return false
        }
        val id = event["id"] as? JsonPrimitive
        return id?.isString == true && id.content.isNotEmpty() &&
            event["type"] == JsonPrimitive("server.connected") && event["data"] is JsonObject
    }
}
