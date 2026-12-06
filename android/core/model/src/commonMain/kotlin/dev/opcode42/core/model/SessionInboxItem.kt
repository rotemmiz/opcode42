package dev.opcode42.core.model

enum class PromptDelivery(val wire: String) {
    Steer("steer"),
    Queue("queue"),
}

data class SessionInboxItem(
    val id: String,
    val sessionId: String,
    val created: Long,
    val type: String,
    val delivery: PromptDelivery,
    val text: String?,
)
