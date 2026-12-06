package dev.opcode42.app.e2e

import androidx.test.uiautomator.By
import org.json.JSONObject
import org.junit.Test

class DaemonSmokeTest : AndroidJourney() {
    @Test
    fun opensAndManagesASessionOnTheConfiguredDaemon() {
        val title = "Android smoke ${System.currentTimeMillis()}"
        // Seed a unique, empty session without requiring a paid model. Cleanup covers
        // failures before the Android UI reaches Delete.
        val id = request("POST", "/session", "{}").getString("id")
        var deleted = false
        withCleanup(cleanup = {
            if (!deleted) request("DELETE", "/session/$id", accepted = setOf(200, 204, 404))
        }) {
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
            request("GET", "/session/$id", accepted = setOf(404))
            deleted = true
        }
    }
}
