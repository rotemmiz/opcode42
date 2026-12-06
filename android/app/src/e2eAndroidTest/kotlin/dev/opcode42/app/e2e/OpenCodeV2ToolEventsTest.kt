package dev.opcode42.app.e2e

import androidx.test.uiautomator.By
import org.junit.Assert.assertEquals
import org.junit.Test

class OpenCodeV2ToolEventsTest : AndroidJourney() {
    @Test
    fun displaysNativeShellToolWhileRunningAndAfterCompletion() {
        connect()
        send("Android V2 live tool event fixture")
        val command = By.textContains("sleep 8; printf")
        element(command)
        val active = request("GET", "/api/session/active").getJSONObject("data").keys().asSequence().toList()
        assertEquals("The tool card appeared before the session finished", 1, active.size)
        val id = active.single()
        report("The command rendered while the released server reported the turn active.")

        see("tool event fixture complete")
        clickTarget(command)
        see("event fixture tool output")

        val messages = request("GET", "/api/session/$id/message?order=asc").getJSONArray("data")
        val tools = List(messages.length(), messages::getJSONObject).flatMap { message ->
            val content = message.optJSONArray("content") ?: return@flatMap emptyList()
            List(content.length(), content::getJSONObject).filter { it.getString("type") == "tool" }
        }
        val shell = tools.single()
        assertEquals("shell", shell.getString("name"))
        val state = shell.getJSONObject("state")
        assertEquals("completed", state.getString("status"))
        val output = state.getJSONArray("content")
        assertEquals(1, output.length())
        assertEquals("event fixture tool output\n", output.getJSONObject(0).getString("text"))
        report("The expanded tool card showed the same output recorded in durable history.")
    }
}
