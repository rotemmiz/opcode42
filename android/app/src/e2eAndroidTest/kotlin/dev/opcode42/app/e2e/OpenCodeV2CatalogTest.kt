package dev.opcode42.app.e2e

import android.os.SystemClock
import androidx.test.uiautomator.By
import org.json.JSONObject
import org.junit.Assert.assertEquals
import org.junit.Assert.assertTrue
import org.junit.Test

class OpenCodeV2CatalogTest : AndroidJourney() {
    @Test
    fun persistsModelVariantAndAgentPickedInChatAndCompletesTheTurn() {
        val id = "ses_android_v2_catalog"
        val session = "/api/session/$id"
        val title = "Android V2 catalog picker"
        val promptText = "Android V2 catalog picker probe"
        val expectedReply = "scripted turn complete"
        connect()
        openRail()
        clickTarget(By.res("session-row:$id"))
        element(By.res("chat-title").text(title))

        val original = request("GET", session).getJSONObject("data")
        assertEquals("scripted", original.getJSONObject("model").getString("id"))
        assertEquals("build", original.getString("agent"))

        command("models")
        field("model-search").text = "Catalog Alias"
        click("Scripted Catalog Alias")
        command("variant")
        click("catalog-fast")
        command("agents")
        click("Catalog-builder", substring = true)
        send(promptText)
        see(expectedReply)
        request("POST", "/api/experimental/session/$id/wait", accepted = setOf(204))

        val persisted = request("GET", session).getJSONObject("data")
        assertSelection(persisted)
        assertEquals("succeeded", persisted.getString("outcome"))
        val data = request("GET", "$session/message?order=asc").getJSONArray("data")
        val messages = List(data.length(), data::getJSONObject)
        val user = messages.single { it.getString("type") == "user" }
        assertEquals(promptText, user.getString("text"))
        val assistant = messages.single { it.getString("type") == "assistant" }
        assertSelection(assistant)
        assertEquals("stop", assistant.getString("finish"))
        assertTrue(assistant.getJSONObject("time").getLong("completed") > 0)
        val parts = assistant.getJSONArray("content")
        val text = List(parts.length(), parts::getJSONObject)
            .filter { it.getString("type") == "text" }.joinToString("") { it.getString("text") }
        assertEquals(expectedReply, text)
        val tokens = assistant.getJSONObject("tokens")
        assertEquals(100, tokens.getInt("input"))
        assertEquals(8, tokens.getInt("output"))

        command("variant")
        click("Default")
        send("Android V2 default variant probe")
        waitForVariant(session, "default")
        request("POST", "/api/experimental/session/$id/wait", accepted = setOf(204))

        report("Verified the chosen model, variant, and agent in the V2 session and completed transcript.")
    }

    private fun waitForVariant(session: String, expected: String) {
        val deadline = SystemClock.uptimeMillis() + 10_000
        do {
            val model = request("GET", session).getJSONObject("data").getJSONObject("model")
            if (model.optString("variant") == expected) return
            SystemClock.sleep(150)
        } while (SystemClock.uptimeMillis() < deadline)
        throw AssertionError("The session did not switch to model variant $expected")
    }

    private fun assertSelection(data: JSONObject) {
        val model = data.getJSONObject("model")
        assertEquals("fixture", model.getString("providerID"))
        assertEquals("catalog-scripted", model.getString("id"))
        assertEquals("catalog-fast", model.getString("variant"))
        assertEquals("catalog-builder", data.getString("agent"))
    }
}
