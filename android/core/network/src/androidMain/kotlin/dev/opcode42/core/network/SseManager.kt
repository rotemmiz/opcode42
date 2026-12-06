package dev.opcode42.core.network

import android.util.Log
import androidx.lifecycle.DefaultLifecycleObserver
import androidx.lifecycle.LifecycleOwner
import androidx.lifecycle.ProcessLifecycleOwner
import dev.opcode42.core.model.AppEvent
import dev.opcode42.core.store.AppStore
import kotlinx.coroutines.CompletableDeferred
import kotlinx.coroutines.CoroutineScope
import kotlinx.coroutines.Dispatchers
import kotlinx.coroutines.Job
import kotlinx.coroutines.SupervisorJob
import kotlinx.coroutines.channels.Channel
import kotlinx.coroutines.currentCoroutineContext
import kotlinx.coroutines.delay
import kotlinx.coroutines.ensureActive
import kotlinx.coroutines.flow.collectLatest
import kotlinx.coroutines.isActive
import kotlinx.coroutines.launch
import kotlinx.coroutines.withTimeoutOrNull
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
private const val EVENT_QUEUE_SIZE = 4_096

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
        val recentEvents = LinkedHashSet<String>()
        store.dispatchForConnection(generation, AppEvent.ServerConnecting)
        while (currentCoroutineContext().isActive) {
            val connected = connectOnce(generation, request, recentEvents)
            currentCoroutineContext().ensureActive()
            store.dispatchForConnection(generation, AppEvent.ServerConnecting)
            if (connected) backoff = RECONNECT_DELAY_BASE_MS
            delay(backoff)
            if (!connected) backoff = (backoff * 2).coerceAtMost(RECONNECT_DELAY_MAX_MS)
        }
    }

    private suspend fun connectOnce(
        generation: Any,
        request: Request,
        recentEvents: MutableSet<String>,
    ): Boolean {
        val handshake = CompletableDeferred<Boolean>()
        val frames = Channel<V2StreamFrame>(EVENT_QUEUE_SIZE)
        val source = eventSources.newEventSource(request, object : EventSourceListener() {
            override fun onEvent(es: EventSource, id: String?, type: String?, data: String) {
                val frame = parseV2StreamFrame(data) ?: return
                if (frame.connected) {
                    handshake.complete(true)
                } else if (frame.event != null && !frames.trySend(frame).isSuccess) {
                    // Recover through the normal reconnect reconciliation when the consumer falls behind.
                    frames.close()
                    es.cancel()
                }
            }

            override fun onClosed(es: EventSource) {
                handshake.complete(false)
                frames.close()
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
            for (frame in frames) {
                val event = frame.event ?: continue
                if (!recentEvents.add(frame.id)) continue
                if (recentEvents.size > EVENT_QUEUE_SIZE) {
                    recentEvents.remove(recentEvents.first())
                }
                store.dispatchForConnection(generation, event)
            }
            return true
        } finally {
            frames.cancel()
            source.cancel()
        }
    }
}
