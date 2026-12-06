package dev.opcode42.core.model

data class SessionBrowseFilter(
    val projectId: String? = null,
    val directory: String? = null,
    val search: String? = null,
    val archived: Boolean? = null,
)
