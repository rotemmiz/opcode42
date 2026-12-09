package dev.opcode42.feature.connections

import android.net.Network

/** Advertisement identity is independent of the endpoint we show after probing. */
internal class MdnsAdvertisements {
    data class Key(val type: String, val name: String, val network: Network? = null)

    class Announcement(val key: Key, var endpoint: DiscoveredServer? = null)

    private val announcements = mutableMapOf<Key, Announcement>()

    fun found(key: Key): Announcement =
        Announcement(key, announcements[key]?.endpoint).also { announcements[key] = it }

    fun lost(key: Key) {
        announcements.remove(key)
    }

    fun contains(announcement: Announcement): Boolean = announcements[announcement.key] === announcement

    fun verified(announcement: Announcement, server: DiscoveredServer) {
        if (contains(announcement)) announcement.endpoint = server
    }

    fun visibleServers(): List<DiscoveredServer> =
        announcements.values.mapNotNull { it.endpoint }.distinctBy { it.host to it.port }
}
