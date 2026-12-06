package dev.opcode42.feature.notifications

import android.content.Intent

/** An authenticated tap retains the receiving device and session scope. */
object PushDeepLink {
    private const val SESSION = "dev.opcode42.push.SESSION_ID"
    private const val DEVICE = "dev.opcode42.push.DEVICE_ID"
    private const val NOTIFICATION = "dev.opcode42.push.NOTIFICATION_ID"
    private const val PROOF = "dev.opcode42.push.PROOF"

    data class Target(val sessionId: String, val deviceId: String, val notificationId: String, val proof: String)

    fun applyTo(intent: Intent, target: Target) {
        intent.putExtra(SESSION, target.sessionId)
        intent.putExtra(DEVICE, target.deviceId)
        intent.putExtra(NOTIFICATION, target.notificationId)
        intent.putExtra(PROOF, target.proof)
    }

    fun fromIntent(intent: Intent?): Target? {
        if (intent == null) return null
        val session = intent.getStringExtra(SESSION)?.takeIf { it.isNotBlank() && it.length <= 512 } ?: return null
        val device = intent.getStringExtra(DEVICE)?.takeIf { it.length == 36 } ?: return null
        val notification = intent.getStringExtra(NOTIFICATION)?.takeIf { it.isNotBlank() && it.length <= 512 } ?: return null
        val proof = intent.getStringExtra(PROOF)?.takeIf { it.length == 44 } ?: return null
        return Target(session, device, notification, proof)
    }
}
