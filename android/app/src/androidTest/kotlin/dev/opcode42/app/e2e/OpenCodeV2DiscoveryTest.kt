package dev.opcode42.app.e2e

import android.net.ConnectivityManager
import android.net.Network
import android.net.NetworkCapabilities
import android.net.nsd.NsdManager
import android.net.nsd.NsdServiceInfo
import android.os.Build
import android.os.SystemClock
import androidx.test.platform.app.InstrumentationRegistry
import androidx.test.uiautomator.By
import androidx.test.uiautomator.Until
import org.junit.Assert.assertEquals
import org.junit.Assert.assertTrue
import org.junit.Assume.assumeTrue
import org.junit.Test
import java.io.IOException
import java.net.InetSocketAddress
import java.net.NetworkInterface
import java.net.ServerSocket
import java.net.Socket
import java.net.URI
import java.util.UUID
import java.util.concurrent.CompletableFuture
import java.util.concurrent.Executors
import java.util.concurrent.TimeUnit
import java.util.concurrent.atomic.AtomicInteger

class OpenCodeV2DiscoveryTest : AndroidJourney() {
    @Test
    fun discoversBothServiceTypesAndConnectsToTheAdvertisedEndpoint() {
        val arguments = InstrumentationRegistry.getArguments()
        assumeTrue(
            "Run via scripts/android-e2e.sh v2-discovery on a dedicated emulator",
            arguments.getString("nativeDiscovery") == "true" &&
                Build.VERSION.SDK_INT >= Build.VERSION_CODES.UPSIDE_DOWN_CAKE &&
                Build.HARDWARE in setOf("ranchu", "goldfish"),
        )
        val context = InstrumentationRegistry.getInstrumentation().targetContext
        val manager = checkNotNull(context.getSystemService(NsdManager::class.java))
        val connectivity = checkNotNull(context.getSystemService(ConnectivityManager::class.java))
        val network = awaitEmulatorWifi(connectivity)
        val nonce = UUID.randomUUID().toString().take(8)

        GuestForwarder(URI(url)).use { forwarder ->
            see("Connect to server")
            val httpName = "opencode-e2e-http-$nonce"
            val opcodeName = "opcode42-e2e-native-$nonce"
            Advertisement(manager, network, httpName, "_http._tcp", forwarder.port).use { first ->
                val firstEndpoint = expectAdvertisement(httpName, forwarder.port)
                val existingChallenges = forwarder.challenges.get()
                Advertisement(manager, network, opcodeName, "_opencode._tcp", forwarder.port).use {
                    forwarder.awaitChallengeAfter(existingChallenges)
                    first.close()
                    assertTrue("HTTP advertisement stayed visible after removal", device.wait(Until.gone(By.text(httpName)), 15_000))
                    report("Removed native DNS-SD advertisement $httpName after both were probed")

                    val endpoint = expectAdvertisement(opcodeName, forwarder.port)
                    assertEquals(firstEndpoint, endpoint)
                }
            }
            assertTrue("Endpoint stayed visible after both advertisements were removed", device.wait(
                Until.gone(By.text(opcodeName)), 15_000,
            ))

            Advertisement(manager, network, opcodeName, "_opencode._tcp", forwarder.port).use {
                val endpoint = expectAdvertisement(opcodeName, forwarder.port)
                click(opcodeName)
                connectToAdvertisedEndpoint(endpoint, checkNotNull(arguments.getString("serverVersion")))
            }
        }
    }

    @Test
    fun discoversOnWifiAndConnectsToTheAdvertisedEndpoint() {
        val arguments = InstrumentationRegistry.getArguments()
        val serviceName = arguments.getString("lanServiceName")
        assumeTrue("Run with a host DNS-SD advertisement on a physical Android device", !serviceName.isNullOrBlank())
        assertTrue("A physical Android device is required", Build.HARDWARE !in setOf("ranchu", "goldfish"))

        val context = InstrumentationRegistry.getInstrumentation().targetContext
        val connectivity = checkNotNull(context.getSystemService(ConnectivityManager::class.java))
        val network = connectivity.activeNetwork?.let(connectivity::getNetworkCapabilities)
        assertTrue("The active network must be Wi-Fi", network?.hasTransport(NetworkCapabilities.TRANSPORT_WIFI) == true)

        val endpoint = URI(url)
        val address = endpoint.host?.split('.').orEmpty()
        assertTrue(
            "Use the host's LAN IPv4 HTTP URL",
            endpoint.scheme == "http" && endpoint.port > 0 &&
                address.size == 4 && address.first() != "127" &&
                address.all { part -> part.toIntOrNull()?.let { it in 0..255 } == true },
        )
        val serverVersion = checkNotNull(arguments.getString("serverVersion"))
        val sessionId = checkNotNull(arguments.getString("lanSessionId"))
        check(password.isNotEmpty()) { "The LAN fixture requires a password" }

        see("Connect to server")
        see("Nearby servers")
        see(url)
        assertTrue("The LAN URL must come from the discovered row", field("server-url").text != url)
        click(checkNotNull(serviceName))
        connectToAdvertisedEndpoint(url, serverVersion, sessionId)

        val stored = request("GET", "/api/session/$sessionId").getJSONObject("data")
        assertEquals(sessionId, stored.getString("id"))
        assertEquals(FIXTURE_TITLE, stored.getString("title"))
        report("E2E Verified direct LAN discovery over Wi-Fi, V2 $serverVersion, and the seeded session")
    }

    private fun awaitEmulatorWifi(connectivity: ConnectivityManager): Network {
        // A hostless Wi-Fi network can be ready before Android makes it the default route.
        val deadline = SystemClock.uptimeMillis() + 15_000
        do {
            connectivity.allNetworks.firstOrNull { network ->
                connectivity.getNetworkCapabilities(network)?.hasTransport(NetworkCapabilities.TRANSPORT_WIFI) == true
            }?.let { return it }
            SystemClock.sleep(100)
        } while (SystemClock.uptimeMillis() < deadline)
        error("The emulator must have an active Wi-Fi interface for DNS-SD")
    }

    private fun connectToAdvertisedEndpoint(endpoint: String, serverVersion: String, sessionId: String? = null) {
        assertEquals(endpoint, field("server-url").text)
        click("Show advanced")
        field("server-password").text = "incorrect-fixture-password"
        click("Connect")
        see("Check the server password and try again.")
        field("server-password").text = password
        click("Connect")
        element(By.desc("Navigation menu"))

        openRail()
        if (sessionId == null) click(FIXTURE_TITLE) else clickTarget(By.res("session-row:$sessionId"))
        element(By.res("chat-title").text(FIXTURE_TITLE))
        settings()
        if (device.hasObject(By.res("settings-section:Servers"))) {
            clickTarget(By.res("settings-section:Servers"))
        }
        see("V2 · $serverVersion")
    }

    private fun expectAdvertisement(name: String, port: Int): String {
        val row = By.text(name)
        assertTrue("NSD did not discover $name", device.wait(Until.hasObject(row), 15_000))
        see("Nearby servers")
        val endpoint = element(By.textEndsWith(":$port")).text
        val advertised = URI(endpoint)
        val host = checkNotNull(advertised.host).removeSurrounding("[", "]").substringBefore('%')
        val guestAddresses = NetworkInterface.getNetworkInterfaces().toList()
            .flatMap { it.inetAddresses.toList() }
            .filterNot { it.isLoopbackAddress }
            .mapNotNull { it.hostAddress?.substringBefore('%') }
        assertTrue("Discovery must resolve a guest address, got $endpoint", host in guestAddresses)
        assertEquals(port, advertised.port)
        report("Discovered native DNS-SD advertisement $name at $endpoint")
        return endpoint
    }

    private class Advertisement(
        private val manager: NsdManager,
        network: Network,
        name: String,
        type: String,
        port: Int,
    ) : AutoCloseable {
        private val registered = CompletableFuture<String>()
        private val unregistered = CompletableFuture<Unit>()
        private var closed = false
        private val listener = object : NsdManager.RegistrationListener {
            override fun onServiceRegistered(info: NsdServiceInfo) {
                registered.complete(info.serviceName)
            }

            override fun onRegistrationFailed(info: NsdServiceInfo, errorCode: Int) {
                registered.completeExceptionally(AssertionError("NSD registration failed: $errorCode"))
            }

            override fun onServiceUnregistered(info: NsdServiceInfo) {
                unregistered.complete(Unit)
            }

            override fun onUnregistrationFailed(info: NsdServiceInfo, errorCode: Int) {
                unregistered.completeExceptionally(AssertionError("NSD unregistration failed: $errorCode"))
            }
        }

        init {
            val info = NsdServiceInfo().apply {
                serviceName = name
                serviceType = type
                setNetwork(network)
                setPort(port)
            }
            manager.registerService(info, NsdManager.PROTOCOL_DNS_SD, listener)
            try {
                assertEquals(name, registered.get(10, TimeUnit.SECONDS))
            } catch (error: Throwable) {
                runCatching { manager.unregisterService(listener) }
                throw error
            }
        }

        override fun close() {
            if (closed) return
            closed = true
            manager.unregisterService(listener)
            unregistered.get(10, TimeUnit.SECONDS)
        }
    }

    private class GuestForwarder(private val upstream: URI) : AutoCloseable {
        private val listener = ServerSocket(0)
        private val peers = mutableSetOf<Socket>()
        private val workers = Executors.newCachedThreadPool()
        val port = listener.localPort
        val challenges = AtomicInteger()

        init {
            workers.execute {
                while (!listener.isClosed) {
                    val incoming = try {
                        listener.accept()
                    } catch (_: IOException) {
                        break
                    }
                    val outgoing = Socket()
                    synchronized(peers) {
                        if (listener.isClosed) {
                            incoming.close()
                            outgoing.close()
                            return@execute
                        }
                        peers.add(incoming)
                        peers.add(outgoing)
                        workers.execute { forward(incoming, outgoing) }
                    }
                }
            }
        }

        private fun forward(incoming: Socket, outgoing: Socket) {
            try {
                outgoing.connect(InetSocketAddress(upstream.host, upstream.port), 5_000)
                synchronized(peers) {
                    if (!listener.isClosed) workers.execute { copy(incoming, outgoing) }
                }
                copyResponses(outgoing, incoming)
            } catch (_: IOException) {
                // A discovery or UI request can close its connection at any time.
            } finally {
                synchronized(peers) {
                    peers.remove(incoming)
                    peers.remove(outgoing)
                    incoming.close()
                    outgoing.close()
                }
            }
        }

        private fun copy(source: Socket, destination: Socket) {
            try {
                source.getInputStream().copyTo(destination.getOutputStream())
                destination.shutdownOutput()
            } catch (_: IOException) {
                // Closing the fixture interrupts a blocked copy.
            }
        }

        fun awaitChallengeAfter(count: Int) {
            val deadline = SystemClock.uptimeMillis() + 10_000
            while (challenges.get() <= count && SystemClock.uptimeMillis() < deadline) {
                SystemClock.sleep(50)
            }
            assertTrue("The second advertisement did not receive an authentication challenge", challenges.get() > count)
        }

        private fun copyResponses(source: Socket, destination: Socket) {
            val challengeLine = "HTTP/1.1 401 "
            var tail = ""
            val buffer = ByteArray(4096)
            try {
                val input = source.getInputStream()
                val output = destination.getOutputStream()
                while (true) {
                    val length = input.read(buffer)
                    if (length < 0) break
                    output.write(buffer, 0, length)
                    tail += String(buffer, 0, length, Charsets.ISO_8859_1)
                    var start = tail.indexOf(challengeLine)
                    while (start >= 0) {
                        challenges.incrementAndGet()
                        tail = tail.substring(start + challengeLine.length)
                        start = tail.indexOf(challengeLine)
                    }
                    tail = tail.takeLast(challengeLine.length - 1)
                }
                destination.shutdownOutput()
            } catch (_: IOException) {
                // Closing the fixture interrupts a blocked copy.
            }
        }

        override fun close() {
            listener.close()
            synchronized(peers) {
                peers.forEach { it.close() }
                workers.shutdownNow()
            }
        }
    }

    private companion object {
        const val FIXTURE_TITLE = "Android V2 LAN discovery fixture"
    }
}
