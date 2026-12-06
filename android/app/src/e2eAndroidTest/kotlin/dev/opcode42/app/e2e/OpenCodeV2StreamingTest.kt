package dev.opcode42.app.e2e

import android.os.SystemClock
import androidx.test.uiautomator.By
import androidx.test.uiautomator.Until
import java.util.regex.Pattern
import org.json.JSONObject
import org.junit.Assert.assertEquals
import org.junit.Assert.assertTrue
import org.junit.Test

class OpenCodeV2StreamingTest : AndroidJourney() {
    @Test
    fun streamsFromTheDraftQueuesAndCancelsThenStopsAnActiveTurn() {
        connect()
        element(By.res("chat-title").text("New session"))
        assertTrue("Expected a fresh streaming server", rows("/api/session").isEmpty())

        val firstPrompt = "Android V2 streaming probe"
        val reply = "scripted turn complete"
        val partial = By.text(Pattern.compile("scripted\\s*"))
        send(firstPrompt)
        element(partial)
        val id = rows("/api/session").single().getString("id")
        val session = "/api/session/$id"
        assertTrue(
            "The first turn was already complete when partial text appeared",
            request("GET", "/api/session/active").getJSONObject("data").has(id),
        )
        report("Observed partial assistant text while the first turn was active.")

        val cancelledPrompt = "Android V2 cancelled follow-up"
        prompt.text = cancelledPrompt
        element(By.res("chat-prompt").text(cancelledPrompt))
        clickTarget(By.desc("Queue follow-up").clickable(true).enabled(true))
        see("Send next")
        see(cancelledPrompt)
        val inboxPath = "$session/inbox"
        val queued = rows(inboxPath).single { it.optJSONObject("payload")?.optString("text") == cancelledPrompt }
        assertEquals("queue", queued.getString("delivery"))
        click("Cancel")
        assertTrue("Cancelled follow-up is still visible", device.wait(Until.gone(By.text(cancelledPrompt)), 5_000))
        val queuedId = queued.getString("id")
        assertTrue("Cancelled follow-up is still in the server inbox", rows(inboxPath).none { it.getString("id") == queuedId })
        report("Observed the queued follow-up on the server, then verified its cancellation.")

        see(reply)
        waitForOutcome(session, "succeeded")
        val history = "$session/message?order=asc"
        val finished = rows(history)
        assertEquals(listOf(firstPrompt), userTexts(finished))
        assertEquals(listOf(reply), assistantTexts(finished))
        report("Verified the completed assistant message in durable history.")

        val stoppedPrompt = "Android V2 interrupted turn"
        send(stoppedPrompt)
        element(partial)
        clickTarget(By.desc("Stop").clickable(true).enabled(true))
        waitForOutcome(session, "interrupted")
        assertTrue("Stop is still visible after interruption", device.wait(Until.gone(By.desc("Stop")), 5_000))
        val interrupted = rows(history)
        assertEquals(listOf(firstPrompt, stoppedPrompt), userTexts(interrupted))
        assertEquals(
            "Only the first turn should have delivered the complete reply",
            1,
            assistantTexts(interrupted).count { it == reply },
        )
        report("Verified interruption and the remaining durable transcript.")
    }

    private fun rows(path: String): List<JSONObject> = request("GET", path).getJSONArray("data").let { data ->
        List(data.length(), data::getJSONObject)
    }

    private fun userTexts(messages: List<JSONObject>): List<String> =
        messages.filter { it.getString("type") == "user" }.map { it.getString("text") }

    private fun assistantTexts(messages: List<JSONObject>): List<String> =
        messages.filter { it.getString("type") == "assistant" }.map { message ->
            val parts = message.getJSONArray("content")
            List(parts.length(), parts::getJSONObject)
                .filter { it.getString("type") == "text" }.joinToString("") { it.getString("text") }
        }

    private fun waitForOutcome(session: String, outcome: String) {
        val deadline = SystemClock.uptimeMillis() + 10_000
        var actual: String
        do {
            actual = request("GET", session).getJSONObject("data").optString("outcome")
            if (actual == outcome) return
            SystemClock.sleep(100)
        } while (SystemClock.uptimeMillis() < deadline)
        assertEquals("Durable session outcome", outcome, actual)
    }
}
