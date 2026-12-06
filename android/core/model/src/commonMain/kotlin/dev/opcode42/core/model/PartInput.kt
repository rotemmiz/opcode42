package dev.opcode42.core.model

data class FilePartInput(
    val mime: String,
    val url: String,
    val name: String? = null,
    val mention: FileMention? = null,
)

data class FileMention(val start: Int, val end: Int, val text: String)

/** A file path relative to a location resolved by the connected daemon. */
data class ServerFileSuggestion(val path: String, val directory: String)
