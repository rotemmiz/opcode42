package dev.opcode42.app.e2e

import android.os.SystemClock
import androidx.test.platform.app.InstrumentationRegistry
import androidx.test.uiautomator.By
import androidx.test.uiautomator.Until
import dagger.hilt.android.EntryPointAccessors
import java.net.URLEncoder
import kotlinx.coroutines.runBlocking
import org.json.JSONObject
import org.junit.Assert.assertEquals
import org.junit.Assert.assertTrue
import org.junit.Test

class OpenCodeV2SessionWriteTest : AndroidJourney() {
    @Test
    fun managesSessionsOnReleasedOpenCode() {
        connect()

        val alternate = findSession("Alternate V2 session")
        val directory = alternate.getJSONObject("location").getString("directory")
        val context = InstrumentationRegistry.getInstrumentation().targetContext.applicationContext
        val repository = EntryPointAccessors.fromApplication(context, SessionRepositoryEntryPoint::class.java)
            .sessionRepository()
        // The visible draft creates a session only on the first prompt. Exercise the same create
        // entry point without including prompt admission or a provider in this journey.
        val created = runBlocking { repository.create(directory).getOrThrow() }
        val initial = session(created.id)
        assertEquals(alternate.getString("projectID"), initial.getString("projectID"))
        assertEquals(directory, initial.getJSONObject("location").getString("directory"))
        openRail()
        clickTarget(By.res("session-row:${created.id}"))
        element(By.res("chat-title").text("Session"))

        val renamed = "Android V2 renamed session"
        overflow("Rename session")
        element(By.clazz("android.widget.EditText")).text = renamed
        click("Save")
        element(By.res("chat-title").text(renamed))
        assertEquals(renamed, session(created.id).getString("title"))

        overflow("Archive session")
        click("Archive")
        element(By.res("chat-title").text("New session"))
        assertTrue(session(created.id).getJSONObject("time").getLong("archived") > 0)

        switchSessionList("Show archived", "Show active")
        openSession(created.id, renamed)
        overflow("Restore session")
        waitForRestoredSession(created.id)
        switchSessionList("Show active", "Show archived")
        openSession(created.id, renamed)
        deleteSession(created.id)

        val originalId = "ses_android_v2_read"
        val originalTitle = "Primary V2 transcript"
        openRail()
        sessionSearch.text = originalTitle
        element(By.res("session-search").text(originalTitle))
        openSession(originalId, originalTitle)
        overflow("Fork session")
        val forkTitle = "$originalTitle (fork #1)"
        element(By.res("chat-title").text(forkTitle))
        see("Primary transcript line 22")
        val forkId = findSession(forkTitle).getString("id")
        val origin = session(forkId).getJSONObject("fork")
        assertEquals(originalId, origin.getString("sessionID"))
        assertEquals("msg_android_v2_read_22", origin.getJSONObject("boundary").getString("messageID"))
        assertEquals("Primary transcript line 22", request("GET", "/api/session/$forkId/message?limit=1&order=desc")
            .getJSONArray("data").getJSONObject(0).getString("text"))
        deleteSession(forkId)
        assertEquals(originalTitle, session(originalId).getString("title"))
    }

    private fun openSession(id: String, title: String) {
        clickTarget(By.res("session-row:$id"))
        element(By.res("chat-title").text(title))
    }

    private fun switchSessionList(action: String, nextAction: String) {
        openRail()
        see(action)
        val toggle = By.res("session-archive-toggle").enabled(true).hasChild(By.text(action))
        val changed = Until.hasObject(By.text(nextAction))
        repeat(3) {
            device.wait(Until.findObject(toggle), 1_000)?.click()
            if (device.wait(changed, 1_000)) return
        }
        element(By.text(nextAction))
    }

    private fun session(id: String): JSONObject = request("GET", "/api/session/$id").getJSONObject("data")

    private fun findSession(title: String): JSONObject {
        val query = URLEncoder.encode(title, Charsets.UTF_8.name())
        val sessions = request("GET", "/api/session?search=$query").getJSONArray("data")
        assertEquals("Sessions matching $title", 1, sessions.length())
        return sessions.getJSONObject(0).also { assertEquals(title, it.getString("title")) }
    }

    private fun waitForRestoredSession(id: String) {
        val deadline = SystemClock.uptimeMillis() + 10_000
        do {
            if (session(id).getJSONObject("time").isNull("archived")) return
            SystemClock.sleep(100)
        } while (SystemClock.uptimeMillis() < deadline)
        throw AssertionError("Session $id is still archived on the server")
    }

    private fun deleteSession(id: String) {
        overflow("Delete session")
        click("Delete")
        element(By.res("chat-title").text("New session"))
        request("GET", "/api/session/$id", accepted = setOf(404))
    }
}
