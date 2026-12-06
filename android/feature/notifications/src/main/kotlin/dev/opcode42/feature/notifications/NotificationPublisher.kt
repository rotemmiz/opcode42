package dev.opcode42.feature.notifications

import android.app.NotificationChannel
import android.app.NotificationManager
import android.app.PendingIntent
import android.content.Context
import android.content.Intent
import android.net.Uri
import androidx.core.app.NotificationCompat
import androidx.core.app.NotificationManagerCompat
import androidx.core.content.getSystemService

class NotificationPublisher(private val context: Context) {
    fun show(deviceId: String, notificationId: String, title: String, body: String, target: PushDeepLink.Target) {
        val manager = NotificationManagerCompat.from(context)
        if (!manager.areNotificationsEnabled()) return
        ensureChannel()
        val launch = context.packageManager.getLaunchIntentForPackage(context.packageName) ?: return
        launch.data = Uri.Builder().scheme("opcode42-notification").authority("open")
            .appendPath(deviceId).appendPath(notificationId).build()
        launch.addFlags(Intent.FLAG_ACTIVITY_CLEAR_TOP or Intent.FLAG_ACTIVITY_SINGLE_TOP)
        PushDeepLink.applyTo(launch, target)
        val pending = PendingIntent.getActivity(
            context, 0, launch, PendingIntent.FLAG_UPDATE_CURRENT or PendingIntent.FLAG_IMMUTABLE,
        )
        val notification = NotificationCompat.Builder(context, CHANNEL_ID)
            .setSmallIcon(android.R.drawable.stat_notify_chat)
            .setContentTitle(title.ifBlank { "Opcode42" })
            .setContentText(body)
            .setStyle(NotificationCompat.BigTextStyle().bigText(body))
            .setCategory(NotificationCompat.CATEGORY_MESSAGE)
            .setAutoCancel(true)
            .setContentIntent(pending)
            .build()
        try {
            manager.notify(tag(deviceId, notificationId), EVENT_ID, notification)
        } catch (_: SecurityException) {
            // Android permission was revoked during delivery.
        }
    }

    fun clear(deviceId: String, ids: List<String>) {
        val manager = NotificationManagerCompat.from(context)
        ids.forEach { manager.cancel(tag(deviceId, it), EVENT_ID) }
    }

    fun clearDevice(deviceId: String) {
        val system = context.getSystemService<NotificationManager>() ?: return
        system.activeNotifications.filter { it.tag?.startsWith("$deviceId:") == true }.forEach {
            system.cancel(it.tag, it.id)
        }
    }

    private fun tag(deviceId: String, notificationId: String) = "$deviceId:$notificationId"

    private fun ensureChannel() {
        val manager = context.getSystemService<NotificationManager>() ?: return
        if (manager.getNotificationChannel(CHANNEL_ID) == null) {
            manager.createNotificationChannel(
                NotificationChannel(CHANNEL_ID, "Agent activity", NotificationManager.IMPORTANCE_HIGH),
            )
        }
    }

    private companion object {
        const val CHANNEL_ID = "opcode42_agent_activity"
        const val EVENT_ID = 1
    }
}
