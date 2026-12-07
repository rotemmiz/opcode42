package dev.opcode42.feature.connections

import android.content.Context
import android.net.nsd.NsdManager
import android.net.nsd.NsdServiceInfo
import android.net.wifi.WifiManager
import android.os.Build
import android.os.ext.SdkExtensions
import androidx.annotation.MainThread
import dagger.Lazy
import dagger.hilt.android.qualifiers.ApplicationContext
import dev.opcode42.core.sdk.HttpException
import dev.opcode42.core.sdk.Opcode42Client
import kotlinx.coroutines.CancellationException
import kotlinx.coroutines.CoroutineScope
import kotlinx.coroutines.Dispatchers
import kotlinx.coroutines.Job
import kotlinx.coroutines.SupervisorJob
import kotlinx.coroutines.flow.MutableStateFlow
import kotlinx.coroutines.flow.StateFlow
import kotlinx.coroutines.flow.asStateFlow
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
     * On real devices, only use addresses returned by NsdManager.
     */
    @MainThread
    fun start() {
        if (browseJob != null) return
        val job = SupervisorJob()
        browseJob = job
        // NSD callbacks and HTTP completions update the same inventory on the main thread.
        val scope = CoroutineScope(job + Dispatchers.Main.immediate)
        val advertisements = MdnsAdvertisements()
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
                        scope.launch {
                            val announcement = advertisements.found(info.key(serviceType))
                            _servers.value = advertisements.visibleServers()
                            resolve(manager, info, scope, advertisements, announcement)
                        }
                    }

                    override fun onServiceLost(info: NsdServiceInfo) {
                        scope.launch {
                            advertisements.lost(info.key(serviceType))
                            _servers.value = advertisements.visibleServers()
                        }
                    }
                }
                activeListeners[serviceType] = listener
                runCatching { manager.discoverServices(serviceType, NsdManager.PROTOCOL_DNS_SD, listener) }
            }
        }

        if (Build.HARDWARE == "ranchu" || Build.HARDWARE == "goldfish") {
            for (port in listOf(4096, 3000, 8080, 443)) {
                val server = DiscoveredServer("opencode-$port (host)", "10.0.2.2", port)
                val announcement = advertisements.found(MdnsAdvertisements.Key("emulator", server.name))
                scope.launch { probe(server, advertisements, announcement) }
            }
        }
    }

    private fun NsdServiceInfo.key(serviceType: String): MdnsAdvertisements.Key {
        val serviceNetwork = if (Build.VERSION.SDK_INT >= Build.VERSION_CODES.TIRAMISU &&
            SdkExtensions.getExtensionVersion(Build.VERSION_CODES.TIRAMISU) >= 3
        ) network else null
        return MdnsAdvertisements.Key(serviceType, serviceName, serviceNetwork)
    }

    private suspend fun probe(
        server: DiscoveredServer,
        advertisements: MdnsAdvertisements,
        announcement: MdnsAdvertisements.Announcement,
    ) {
        if (!advertisements.contains(announcement)) return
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
        if (known) {
            advertisements.verified(announcement, server)
            _servers.value = advertisements.visibleServers()
        }
    }

    private fun resolve(
        manager: NsdManager,
        info: NsdServiceInfo,
        scope: CoroutineScope,
        advertisements: MdnsAdvertisements,
        announcement: MdnsAdvertisements.Announcement,
    ) {
        val resolveListener = object : NsdManager.ResolveListener {
            override fun onServiceResolved(serviceInfo: NsdServiceInfo) {
                val host = serviceInfo.host?.hostAddress ?: return
                val port = serviceInfo.port
                scope.launch {
                    probe(DiscoveredServer(serviceInfo.serviceName, host, port), advertisements, announcement)
                }
            }

            override fun onResolveFailed(serviceInfo: NsdServiceInfo, errorCode: Int) {}
        }
        runCatching { manager.resolveService(info, resolveListener) }
    }

    /**
     * Stop browsing and release the multicast lock. Call on screen dispose.
     */
    @MainThread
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
