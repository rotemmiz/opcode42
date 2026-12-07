package dev.opcode42.feature.notifications

import android.content.Context
import android.util.Log
import androidx.annotation.StringRes
import com.google.firebase.FirebaseApp
import com.google.firebase.FirebaseOptions

/**
 * Runtime gate for Firebase Cloud Messaging.
 *
 * The app's build variant can override the Firebase client resources. Blank
 * defaults keep push disabled for unconfigured installations.
 */
object PushConfig {
    private const val TAG = "PushConfig"

    internal fun resource(context: Context, @StringRes id: Int): String? =
        context.getString(id).takeIf { it.isNotBlank() }

    /**
     * Reports whether FCM is configured for this build. False on the
     * no-google-services path; callers must skip all FCM work when false.
     */
    fun isConfigured(context: Context): Boolean = options(context) != null

    private fun options(context: Context): FirebaseOptions? {
        val appId = resource(context, R.string.firebase_application_id) ?: return null
        val apiKey = resource(context, R.string.firebase_api_key) ?: return null
        val projectId = resource(context, R.string.firebase_project_id) ?: return null
        val builder = FirebaseOptions.Builder()
            .setApplicationId(appId)
            .setApiKey(apiKey)
            .setProjectId(projectId)
        resource(context, R.string.firebase_messaging_sender_id)?.let { builder.setGcmSenderId(it) }
        return builder.build()
    }

    /**
     * Idempotently initializes the default FirebaseApp from the resource-backed
     * options. Returns true when Firebase is (now) available, false when push is
     * not configured. Safe to call repeatedly.
     */
    fun ensureInitialized(context: Context): Boolean {
        val existing = runCatching { FirebaseApp.getInstance() }.getOrNull()
        if (existing != null) return true
        val options = options(context) ?: return false
        return try {
            FirebaseApp.initializeApp(context.applicationContext, options)
            true
        } catch (t: Throwable) {
            Log.w(TAG, "Firebase init failed; push disabled: ${t.message}")
            false
        }
    }
}
