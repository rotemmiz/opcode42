package dev.opcode42.feature.connections

import android.content.Context
import android.net.nsd.NsdManager
import android.net.nsd.NsdServiceInfo
import android.net.wifi.WifiManager
import dagger.Lazy
import dagger.hilt.android.qualifiers.ApplicationContext
import dev.opcode42.core.sdk.HttpException
import dev.opcode42.core.sdk.Opcode42Client
import kotlinx.coroutines.CancellationException
import kotlinx.coroutines.CoroutineScope
import kotlinx.coroutines.Dispatchers
import kotlinx.coroutines.Job
import kotlinx.coroutines.SupervisorJob
import kotlinx.coroutines.ensureActive
import kotlinx.coroutines.flow.MutableStateFlow
import kotlinx.coroutines.flow.StateFlow
import kotlinx.coroutines.flow.asStateFlow
import kotlinx.coroutines.flow.update
import kotlinx.coroutines.launch
import javax.inject.Inject
import javax.inject.Singleton

/**
 * A discovered mDNS server — the resolved host:port + the service name (e.g. `opencode-4096`).
 */
data class DiscoveredServer(val name: String, val host: String, val port: Int) {
    val url: String get() = if (':' in host) "http://[$host]:$port" else "http://$host:$port"
}

/**
 * LAN mDNS discovery for opencode/Opcode42 daemons. Browses two service types in parallel:
 *  - `_http._tcp` for HTTP services advertised through DNS-SD.
 *  - `_opencode._tcp` for Opcode42 service advertisements.
 *
 * Filters by service-name prefix `opencode-` / `opcode42-` so non-opencode HTTP services on the
 * LAN are not surfaced. Acquires a [WifiManager.MulticastLock] while discovering (multicast
 * packets are dropped on most Android devices without it). Lifecycle-scoped by [start]/[stop].
 */
@Singleton
class MdnsDiscovery @Inject constructor(
    @ApplicationContext private val context: Context,
    private val client: Lazy<Opcode42Client>,
) {
    private val _servers = MutableStateFlow<List<DiscoveredServer>>(emptyList())
    val servers: StateFlow<List<DiscoveredServer>> = _servers.asStateFlow()

    private var nsdManager: NsdManager? = null
    private var multicastLock: WifiManager.MulticastLock? = null
    private val activeListeners = mutableMapOf<String, NsdManager.DiscoveryListener>()
    private var browseJob: Job? = null

    /**
     * Start browsing. Safe to call repeatedly; a no-op if already running.
     *
     * On the Android emulator, mDNS multicast doesn't cross the NAT bridge (the emulator's
     * 10.0.2.x network is isolated from the host's LAN multicast), so [NsdManager] won't see
     * services advertised on the host. As a fallback, probe the emulator's host-loopback
     * address 10.0.2.2 on common opencode ports — that's how the emulator reaches the host.
     * On real devices, the NsdManager path works and the loopback probe is a harmless no-op.
     */
    fun start() {
        if (browseJob != null) return
        val job = SupervisorJob()
        browseJob = job
        val scope = CoroutineScope(job + Dispatchers.IO)
        val manager = context.getSystemService(Context.NSD_SERVICE) as? NsdManager
        nsdManager = manager

        // Multicast lock — without it multicast DNS packets are dropped on most devices.
        val wifi = context.getSystemService(Context.WIFI_SERVICE) as? WifiManager
        multicastLock = wifi?.createMulticastLock("opcode42-mdns")?.apply {
            setReferenceCounted(false)
            acquire()
        }

        if (manager != null) {
            listOf("_http._tcp", "_opencode._tcp").forEach { serviceType ->
                val listener = object : NsdManager.DiscoveryListener {
                    override fun onDiscoveryStarted(serviceType: String) {}
                    override fun onDiscoveryStopped(serviceType: String) {}

                    override fun onStartDiscoveryFailed(serviceType: String, errorCode: Int) {}

                    override fun onStopDiscoveryFailed(serviceType: String, errorCode: Int) {}

                    override fun onServiceFound(info: NsdServiceInfo) {
                        val name = info.serviceName
                        // Only opencode/opcode42 daemons — filter by name prefix.
                        if (!name.startsWith("opencode-") && !name.startsWith("opcode42-")) return
                        resolve(manager, info, scope)
                    }

                    override fun onServiceLost(info: NsdServiceInfo) {
                        if (scope.coroutineContext[Job]?.isActive == true) {
                            _servers.update { servers -> servers.filterNot { it.name == info.serviceName } }
                        }
                    }
                }
                activeListeners[serviceType] = listener
                runCatching { manager.discoverServices(serviceType, NsdManager.PROTOCOL_DNS_SD, listener) }
            }
        }

        // Emulator fallback: probe 10.0.2.2 (host loopback) on common opencode ports.
        // On a real device these ports are unlikely to be open on a random 10.0.2.2, so the
        // probe is a harmless no-op there.
        val host = "10.0.2.2"
        for (port in listOf(4096, 3000, 8080, 443)) {
            probe(DiscoveredServer("opencode-$port (host)", host, port), scope)
        }
    }

    private fun probe(server: DiscoveredServer, scope: CoroutineScope) {
        scope.launch {
            val known = try {
                client.get().discover(server.url, password = null)
                true
            } catch (e: CancellationException) {
                throw e
            } catch (e: HttpException) {
                // Show a challenged candidate so the user can enter credentials and verify it.
                e.code == 401
            } catch (_: Exception) {
                false
            }
            ensureActive()
            if (known) {
                _servers.update { servers -> (servers + server).distinctBy { it.host to it.port } }
            }
        }
    }

    private fun resolve(manager: NsdManager, info: NsdServiceInfo, scope: CoroutineScope) {
        val resolveListener = object : NsdManager.ResolveListener {
            override fun onServiceResolved(serviceInfo: NsdServiceInfo) {
                val host = serviceInfo.host?.hostAddress ?: return
                val port = serviceInfo.port
                probe(DiscoveredServer(serviceInfo.serviceName, host, port), scope)
            }

            override fun onResolveFailed(serviceInfo: NsdServiceInfo, errorCode: Int) {}
        }
        runCatching { manager.resolveService(info, resolveListener) }
    }

    /**
     * Stop browsing and release the multicast lock. Call on screen dispose.
     */
    fun stop() {
        browseJob?.cancel()
        browseJob = null
        activeListeners.forEach { (_, listener) ->
            runCatching { nsdManager?.stopServiceDiscovery(listener) }
        }
        activeListeners.clear()
        multicastLock?.let { if (it.isHeld) it.release() }
        multicastLock = null
        _servers.value = emptyList()
        nsdManager = null
    }
}
