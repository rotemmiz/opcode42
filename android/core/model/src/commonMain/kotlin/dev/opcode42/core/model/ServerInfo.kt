package dev.opcode42.core.model

/** Metadata verified by the OpenCode V2 discovery endpoint. */
data class ServerInfo(val version: String) {
    val label: String get() = "V2 · $version"
}
