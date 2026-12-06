package dev.opcode42.feature.notifications

import android.content.ComponentName
import android.content.Context
import android.content.pm.PackageManager
import android.util.Log
import androidx.lifecycle.DefaultLifecycleObserver
import androidx.lifecycle.LifecycleOwner
import androidx.lifecycle.ProcessLifecycleOwner
import dev.opcode42.core.sdk.ServerRequestTarget
import dev.opcode42.core.sdk.V2PushBell
import dev.opcode42.core.sdk.V2PushDevice
import dev.opcode42.core.sdk.V2PushLevel
import dev.opcode42.feature.connections.ServerConnectionManager
import dagger.hilt.android.qualifiers.ApplicationContext
import kotlinx.coroutines.CoroutineScope
import kotlinx.coroutines.Dispatchers
import kotlinx.coroutines.Job
import kotlinx.coroutines.SupervisorJob
import kotlinx.coroutines.channels.Channel
import kotlinx.coroutines.flow.MutableStateFlow
import kotlinx.coroutines.flow.asStateFlow
import kotlinx.coroutines.flow.collect
import kotlinx.coroutines.flow.update
import kotlinx.coroutines.launch
import kotlinx.coroutines.sync.Mutex
import kotlinx.coroutines.sync.withLock
import kotlinx.coroutines.withContext
import javax.inject.Inject
import javax.inject.Singleton

/**
 * App-facing entry point for push. The app calls [start] once on launch and
 * [revokeServer] on sign-out/teardown. Everything is gated on Firebase being configured
 * for this build ([PushConfig]) so the no-google-services build is a clean no-op.
 */
@Singleton
class PushController @Inject constructor(
    @ApplicationContext private val context: Context,
    private val registrar: PushRegistrar,
    private val relay: PushCallbackProvisioner,
    private val connections: ServerConnectionManager,
    private val jobs: PushLeaseScheduler,
    private val delivery: V2PushDelivery,
) {
    private val scope = CoroutineScope(SupervisorJob() + Dispatchers.IO)
    private val foreground = Channel<Unit>(Channel.CONFLATED)
    private val reconciliation = Mutex()
    private var monitor: Job? = null
    private var messagingEnabled: Boolean? = null
    private val _registrationRevision = MutableStateFlow(0L)
    val registrationRevision = _registrationRevision.asStateFlow()

    /** True when this build can do live FCM (a Firebase config is present). */
    val isPushAvailable: Boolean
        get() = relay.configured && PushConfig.isConfigured(context)

    /**
     * Initializes Firebase (if configured), enables the FCM receiver component,
     * and registers the current token with the daemon. No-ops without config.
     * Safe to call on every app start / foreground.
     */
    @Synchronized
    fun start() {
        if (!isPushAvailable) {
            jobs.cancel()
            setMessagingServiceEnabled(false)
            Log.d(TAG, "Push not configured; skipping FCM init")
            return
        }
        jobs.ensurePeriodic()
        if (PushConfig.ensureInitialized(context)) setMessagingServiceEnabled(true)
        if (monitor == null) {
            monitor = scope.launch {
                launch(Dispatchers.Main) {
                    ProcessLifecycleOwner.get().lifecycle.addObserver(object : DefaultLifecycleObserver {
                        override fun onStart(owner: LifecycleOwner) {
                            foreground.trySend(Unit)
                        }
                    })
                }
                launch {
                    connections.activeFlow.collect { if (it != null) foreground.trySend(Unit) }
                }
                for (ignored in foreground) {
                    if (reconcile(verifyActive = true).retry) jobs.runSoon()
                }
            }
        }
    }

    internal fun onTokenRefreshed() {
        if (isPushAvailable) jobs.runSoon(replace = true)
    }

    internal suspend fun reconcileScheduled(jobId: Int): Boolean =
        reconcile(verifyActive = jobs.verifiesActive(jobId)).retry

    private suspend fun reconcile(verifyActive: Boolean): PushReconciliation = withContext(Dispatchers.IO) {
        if (!isPushAvailable) return@withContext PushReconciliation()
        reconciliation.withLock {
            val result = if (PushConfig.ensureInitialized(context)) {
                setMessagingServiceEnabled(true)
                registrar.reconcile(::savedTargets, verifyActive)
            } else {
                PushReconciliation(retry = true)
            }
            if (result.changed || verifyActive) _registrationRevision.update { it + 1 }
            result
        }
    }

    private fun savedTargets(): List<ServerRequestTarget> = connections.connections.value.map { connection ->
        ServerRequestTarget(connection.http.url, connection.http.password, null)
    }

    /** Revoke before deleting the connection's saved credentials. */
    suspend fun revokeServer(url: String, password: String?) {
        clearPostedNotifications(registrar.unregister(ServerRequestTarget(url, password, null)))
    }

    /** Called after the user chooses to remove an endpoint whose daemon cannot be reached. */
    suspend fun forgetServerLocally(url: String) {
        clearPostedNotifications(registrar.forgetLocally(url))
    }

    private suspend fun clearPostedNotifications(deviceId: String?) {
        if (deviceId != null) delivery.clearFor(deviceId)
        _registrationRevision.update { it + 1 }
    }

    suspend fun device(identity: Any?): Result<PushDeviceOptions?> =
        registrar.device(identity).map { it?.toOptions() }

    suspend fun setDevice(identity: Any?, paused: Boolean? = null, level: PushDeliveryLevel? = null): Result<PushDeviceOptions?> =
        registrar.setDevice(identity, paused, level?.wire).map { it?.toOptions() }

    suspend fun setSession(
        identity: Any?,
        sessionId: String,
        level: PushDeliveryLevel?,
    ): Result<Unit> = registrar.setSession(identity, sessionId, level?.let { V2PushBell(it.wire) })

    private fun V2PushDevice.toOptions(): PushDeviceOptions = PushDeviceOptions(
        paused,
        PushDeliveryLevel.entries.first { it.wire == settings.default },
        sessions.mapValues { (_, bell) -> PushDeliveryLevel.entries.first { it.wire == bell.level } },
    )

    @Synchronized
    private fun setMessagingServiceEnabled(enabled: Boolean) {
        if (messagingEnabled == enabled) return
        val component = ComponentName(context, Opcode42MessagingService::class.java)
        val state = if (enabled) {
            PackageManager.COMPONENT_ENABLED_STATE_ENABLED
        } else {
            PackageManager.COMPONENT_ENABLED_STATE_DISABLED
        }
        runCatching {
            context.packageManager.setComponentEnabledSetting(
                component, state, PackageManager.DONT_KILL_APP,
            )
            messagingEnabled = enabled
        }.onFailure { Log.w(TAG, "Could not toggle FCM service: ${it.message}") }
    }

    private companion object {
        const val TAG = "PushController"
    }
}

enum class PushDeliveryLevel(internal val wire: V2PushLevel, val label: String) {
    All(V2PushLevel.All, "All activity"),
    Attention(V2PushLevel.Attention, "Needs attention"),
    None(V2PushLevel.None, "None"),
}

data class PushDeviceOptions(
    val paused: Boolean,
    val level: PushDeliveryLevel,
    val sessions: Map<String, PushDeliveryLevel>,
)
