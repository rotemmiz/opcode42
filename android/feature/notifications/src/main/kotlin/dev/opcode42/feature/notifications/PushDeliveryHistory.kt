package dev.opcode42.feature.notifications

import android.content.Context
import kotlinx.coroutines.Dispatchers
import kotlinx.coroutines.sync.Mutex
import kotlinx.coroutines.sync.withLock
import kotlinx.coroutines.withContext
import org.json.JSONObject

/**
 * Remembers which authenticated callbacks have already been applied. A clear wins
 * over a duplicate notification with the same timestamp, regardless of arrival order.
 */
internal class PushDeliveryHistory(context: Context) {
    private val preferences = context.getSharedPreferences("opcode42_push_delivery", Context.MODE_PRIVATE)
    private val mutex = Mutex()

    suspend fun dispatch(deviceId: String, ids: List<String>, timestamp: Long, clearing: Boolean, publish: (List<String>) -> Unit) {
        withContext(Dispatchers.IO) {
            mutex.withLock {
                val entries = read()
                val accepted = ids.distinct().filter { id ->
                    val previous = entries["$deviceId:$id"]
                    previous == null || timestamp > previous.time ||
                        (timestamp == previous.time && clearing && !previous.cleared)
                }
                if (accepted.isEmpty()) return@withLock
                for (id in accepted) entries["$deviceId:$id"] = CallbackWatermark(timestamp, clearing)
                val stored = JSONObject()
                entries.entries.sortedByDescending { it.value.time }.take(MAX_WATERMARKS).forEach { (key, entry) ->
                    stored.put(key, JSONObject().put("time", entry.time).put("cleared", entry.cleared))
                }
                val saved = preferences.edit().putString(WATERMARKS, stored.toString()).commit()
                if (saved) publish(accepted)
            }
        }
    }

    private fun read(): MutableMap<String, CallbackWatermark> {
        val stored = preferences.getString(WATERMARKS, null) ?: return mutableMapOf()
        val values = runCatching { JSONObject(stored) }.getOrNull() ?: return mutableMapOf()
        val map = mutableMapOf<String, CallbackWatermark>()
        values.keys().forEach { key ->
            val item = values.optJSONObject(key) ?: return@forEach
            map[key] = CallbackWatermark(item.optLong("time"), item.optBoolean("cleared"))
        }
        return map
    }

    private data class CallbackWatermark(val time: Long, val cleared: Boolean)

    private companion object {
        const val WATERMARKS = "watermarks"
        const val MAX_WATERMARKS = 512
    }
}
