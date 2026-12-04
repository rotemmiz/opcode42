package dev.opcode42.app.e2e

import android.util.Base64
import androidx.test.uiautomator.By
import java.net.HttpURLConnection
import java.net.URL
import org.json.JSONObject
import org.junit.Test

class DaemonSmokeTest : AndroidJourney() {
    @Test
    fun opensAndManagesASessionOnTheConfiguredDaemon() {
        val title = "Android smoke ${System.currentTimeMillis()}"
        // Seed a unique, empty session without requiring a paid model. Cleanup covers
        // failures before the Android UI reaches Delete.
        val id = request("POST", "/session", "{}").getString("id")
        try {
            request("PATCH", "/session/$id", JSONObject().put("title", title).toString())
            connect()
            openRail()
            sessionSearch.text = "Android smoke"
            clickTarget(By.res("session-row:$id"))
            element(By.res("chat-title").text(title))
            overflow("Rename session")
            element(By.clazz("android.widget.EditText")).text = "$title renamed"
            click("Save")
            element(By.res("chat-title").text("$title renamed"))
            overflow("Delete session")
            click("Delete")
            see("New session")
        } finally {
            request("DELETE", "/session/$id", missingIsOK = true)
        }
    }

    private fun request(method: String, path: String, body: String? = null, missingIsOK: Boolean = false): JSONObject {
        val connection = URL("$url$path").openConnection() as HttpURLConnection
        try {
            connection.requestMethod = method
            connection.connectTimeout = 5_000
            connection.readTimeout = 20_000
            if (password.isNotEmpty()) {
                val token = Base64.encodeToString("${username.ifEmpty { "opencode" }}:$password".toByteArray(), Base64.NO_WRAP)
                connection.setRequestProperty("Authorization", "Basic $token")
            }
            if (body != null) {
                connection.doOutput = true
                connection.setRequestProperty("Content-Type", "application/json")
                connection.outputStream.use { it.write(body.toByteArray()) }
            }
            val status = connection.responseCode
            if (status == 404 && missingIsOK) return JSONObject()
            check(status in 200..299) { "$method $path returned HTTP $status" }
            return if (method == "DELETE") JSONObject()
            else connection.inputStream.bufferedReader().use { JSONObject(it.readText()) }
        } finally {
            connection.disconnect()
        }
    }
}
