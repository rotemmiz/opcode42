package dev.opcode42.app.e2e

import android.os.SystemClock
import androidx.test.uiautomator.By
import org.json.JSONObject
import org.junit.Assert.assertEquals
import org.junit.Assert.assertFalse
import org.junit.Assert.assertTrue
import org.junit.Test

class OpenCodeV2PersistentTerminalTest : AndroidJourney() {
    @Test
    fun opensFromARealSessionReattachesTheSameShellAndClosesItExplicitly() {
        connect()
        assertTrue(request("GET", "/api/info").getJSONObject("capabilities").getBoolean("persistentPty"))
        icon("More")
        see("Stashed drafts")
        assertFalse(device.hasObject(By.text("Open persistent terminal")))
        back()

        val title = "Primary V2 session 20"
        openRail()
        click(title)
        element(By.res("chat-title").text(title))
        val session = rows("/api/session").single { it.getString("title") == title }
        val sessionId = session.getString("id")
        val directory = session.getJSONObject("location").getString("directory")
        val terminals = "/api/experimental/session/$sessionId/terminal"
        assertTrue(rows(terminals).isEmpty())

        overflow("Open persistent terminal")
        controlling()
        val terminal = rows(terminals).single()
        val id = terminal.getString("id")
        val detail = "/api/experimental/persistent-pty/$id"
        assertEquals("running", terminal.getString("status"))
        assertEquals(directory, terminal.getString("cwd"))
        command("printf 'first-%s\\n' 'persistent-λ'; sleep 2; printf 'second-%s\\n' 'persistent-λ'")
        see("first-persistent-λ")
        icon("Detach persistent terminal")
        element(By.res("chat-title").text(title))
        assertEquals(id, rows(terminals).single().getString("id"))

        overflow("Open persistent terminal")
        controlling()
        see("second-persistent-λ")
        assertEquals(1, device.findObjects(By.text("first-persistent-λ")).size)
        assertEquals(1, device.findObjects(By.text("second-persistent-λ")).size)
        assertEquals(id, rows(terminals).single().getString("id"))
        report("A detached persistent shell survived navigation and replayed output when reopened.")

        val portrait = request("GET", detail).getJSONObject("data").getJSONObject("size")
        try {
            device.setOrientationLeft()
            controlling()
            val deadline = SystemClock.uptimeMillis() + 7_000
            var size = portrait
            while (sameDimensions(portrait, size) && SystemClock.uptimeMillis() < deadline) {
                SystemClock.sleep(150)
                size = request("GET", detail).getJSONObject("data").getJSONObject("size")
            }
            assertFalse("Viewport did not resize after orientation changed", sameDimensions(portrait, size))
        } finally {
            device.setOrientationNatural()
            device.unfreezeRotation()
        }
        controlling()
        icon("Close persistent shell")
        click("Close shell")
        element(By.res("chat-title").text(title))
        request("GET", detail, accepted = setOf(404))
        assertTrue(rows(terminals).isEmpty())
        report("The persistent shell resized and remained on the server until explicit close.")
    }

    private fun rows(path: String): List<JSONObject> = request("GET", path).getJSONArray("data").let { data ->
        List(data.length(), data::getJSONObject)
    }

    private fun controlling() = element(By.res("persistent-terminal-status").text("Connected · controlling"))

    private fun command(text: String) {
        field("persistent-terminal-input").text = text
        element(By.res("persistent-terminal-input").text(text))
        clickTarget(By.res("persistent-terminal-send").clickable(true).enabled(true))
    }

    private fun sameDimensions(left: JSONObject, right: JSONObject): Boolean =
        left.getInt("rows") == right.getInt("rows") && left.getInt("cols") == right.getInt("cols")
}
