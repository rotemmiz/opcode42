package dev.opcode42.feature.connections

import org.junit.Assert.assertEquals
import org.junit.Assert.assertFalse
import org.junit.Test

class MdnsAdvertisementsTest {
    private val key = MdnsAdvertisements.Key("_http._tcp", "opencode-fixture")
    private val server = DiscoveredServer(key.name, "192.168.10.42", 4096)

    @Test
    fun lateProbeCannotRestoreAnAdvertisementAfterLoss() {
        val advertisements = MdnsAdvertisements()
        val pending = advertisements.found(key)

        advertisements.lost(key)
        advertisements.verified(pending, server)

        assertFalse(advertisements.contains(pending))
        assertEquals(emptyList<DiscoveredServer>(), advertisements.visibleServers())
    }

    @Test
    fun earlyProbeCannotSupplyTheEndpointOfAReplacementAdvertisement() {
        val advertisements = MdnsAdvertisements()
        val previous = advertisements.found(key)
        advertisements.lost(key)
        val replacement = advertisements.found(key)

        advertisements.verified(previous, server)
        assertEquals(emptyList<DiscoveredServer>(), advertisements.visibleServers())

        val newAddress = server.copy(host = "192.168.10.43")
        advertisements.verified(replacement, newAddress)
        assertEquals(listOf(newAddress), advertisements.visibleServers())
    }

    @Test
    fun losingOneDnsRecordKeepsItsVerifiedEndpointWhileAnAliasIsPresent() {
        val advertisements = MdnsAdvertisements()
        val aliasKey = key.copy(type = "_opencode._tcp")
        val first = advertisements.found(key)
        val alias = advertisements.found(aliasKey)
        advertisements.verified(first, server)
        advertisements.verified(alias, server)
        assertEquals(listOf(server), advertisements.visibleServers())

        advertisements.lost(key)
        assertEquals(listOf(server), advertisements.visibleServers())

        advertisements.lost(aliasKey)
        assertEquals(emptyList<DiscoveredServer>(), advertisements.visibleServers())
    }

    @Test
    fun duplicateAnnouncementKeepsTheLastVerifiedEndpointUntilItIsReplaced() {
        val advertisements = MdnsAdvertisements()
        val initial = advertisements.found(key)
        advertisements.verified(initial, server)

        val refresh = advertisements.found(key)
        val newAddress = server.copy(host = "192.168.10.43")
        advertisements.verified(initial, newAddress)
        assertEquals(listOf(server), advertisements.visibleServers())

        advertisements.verified(refresh, newAddress)
        assertEquals(listOf(newAddress), advertisements.visibleServers())
    }
}
