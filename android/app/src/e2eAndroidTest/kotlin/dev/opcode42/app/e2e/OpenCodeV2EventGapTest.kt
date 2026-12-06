package dev.opcode42.app.e2e

import android.os.SystemClock
import androidx.test.uiautomator.By
import androidx.test.uiautomator.BySelector
import java.util.regex.Pattern
import org.junit.Assert.assertEquals
import org.junit.Assert.assertFalse
import org.junit.Assert.assertTrue
import org.junit.Test

class OpenCodeV2EventGapTest : AndroidJourney() {
    private val transcript = By.res("chat-transcript")

    @Test
    fun reconnectsAfterLosingLiveEventsDuringATurn() {
        connect()
        val sent = "Android V2 event gap fixture"
        send(sent)
        waitUntil("The APK did not render a partial reply") {
            transcriptMatches(By.text(Pattern.compile("scripted\\s*"))) > 0
        }
        val sessions = request("GET", "/api/session").getJSONArray("data")
        assertEquals(1, sessions.length())
        val id = sessions.getJSONObject(0).getString("id")
        val session = "/api/session/$id"
        val active = "/api/session/active"
        assertTrue("The paced turn must be active before cutting the stream", isActive(active, id))

        val control = "/__fixture/events"
        val dropped = request("POST", "$control/pause")
        val originallyOpened = dropped.getInt("opened")
        val originalRejections = dropped.getInt("rejected")
        assertTrue("The proxy must close an established APK socket", dropped.getInt("closed") > 0)
        assertTrue("The paced turn must still be active after closing the socket", isActive(active, id))
        val draft = "Draft edited during the event gap"
        val reply = "scripted turn complete"
        try {
            prompt.text = "Initial unsent draft"
            element(By.res("chat-prompt").text("Initial unsent draft"))
            prompt.text = draft
            element(By.res("chat-prompt").text(draft))
            waitUntil("The APK did not attempt to reconnect while events were withheld") {
                request("GET", control).getInt("rejected") > originalRejections
            }
            waitUntil("The turn did not reach durable completion during the event gap") {
                request("GET", session).getJSONObject("data").optString("outcome") == "succeeded"
            }
            assertEquals(originallyOpened, request("GET", control).getInt("opened"))
            assertFalse("The APK already shows the reply before reconnection", transcriptMatches(By.text(reply)) > 0)
            report("Closed the actual live APK event socket and rejected a retry while the durable turn completed.")
        } finally {
            request("POST", "$control/resume")
        }

        waitUntil("The APK did not restore its event socket") { request("GET", control).getInt("opened") > originallyOpened }
        waitUntil("The APK did not catch up to the completed reply") { transcriptMatches(By.text(reply)) > 0 }
        element(By.res("chat-prompt").text(draft))
        assertEquals("Rendered user text", 1, transcriptMatches(By.text(sent)))
        assertEquals("Rendered assistant reply", 1, transcriptMatches(By.text(reply)))
        val messages = request("GET", "$session/message?order=asc").getJSONArray("data")
        val rows = List(messages.length(), messages::getJSONObject)
        assertEquals(rows.size, rows.map { it.getString("id") }.toSet().size)
        assertEquals(listOf(sent), rows.filter { it.getString("type") == "user" }.map { it.getString("text") })
        val replies = rows.filter { it.getString("type") == "assistant" }.map { assistant ->
            val parts = assistant.getJSONArray("content")
            List(parts.length(), parts::getJSONObject)
                .filter { it.getString("type") == "text" }.joinToString("") { it.getString("text") }
        }.filter { it.isNotEmpty() }
        assertEquals(listOf(reply), replies)
        report("The APK reconnected and rendered the durable prompt and reply once, with the edited draft intact.")
    }

    private fun isActive(path: String, id: String) = request("GET", path).getJSONObject("data").has(id)

    private fun transcriptMatches(selection: BySelector) =
        device.findObject(transcript)?.findObjects(selection)?.size ?: 0

    private fun waitUntil(message: String, condition: () -> Boolean) {
        val deadline = SystemClock.uptimeMillis() + 30_000
        do {
            if (condition()) return
            SystemClock.sleep(150)
        } while (SystemClock.uptimeMillis() < deadline)
        throw AssertionError(message)
    }
}
