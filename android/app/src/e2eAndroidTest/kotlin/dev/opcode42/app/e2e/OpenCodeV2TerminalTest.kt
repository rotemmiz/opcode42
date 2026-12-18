package dev.opcode42.app.e2e

import androidx.test.uiautomator.By
import androidx.test.uiautomator.Direction
import androidx.test.uiautomator.Until
import java.net.URLEncoder
import java.util.regex.Pattern
import org.json.JSONObject
import org.junit.Assert.assertEquals
import org.junit.Assert.assertNotEquals
import org.junit.Assert.assertTrue
import org.junit.Test

class OpenCodeV2TerminalTest : AndroidJourney() {
    @Test
    fun typesResizesAndResumesTheSameReleasedV2Terminal() {
        val title = "Primary V2 session 20"
        connect()
        openRail()
        scrollTo(By.text(title), By.res("session-list"), Direction.UP).click()
        element(By.res("chat-title").text(title))
        val session = request("GET", "/api/session").getJSONArray("data").let { rows ->
            List(rows.length(), rows::getJSONObject).single { it.getString("title") == title }
        }
        val directory = session.getJSONObject("location").getString("directory")
        val scope = "?location%5Bdirectory%5D=" + URLEncoder.encode(directory, Charsets.UTF_8.name())
        overflow("Open terminal")
        element(By.res("terminal-status").text("Connected"))

        val terminals = request("GET", "/api/pty$scope").getJSONArray("data")
        val terminal = List(terminals.length(), terminals::getJSONObject).single { it.getString("cwd") == directory }
        val id = terminal.getString("id")
        val detail = "/api/pty/$id$scope"
        assertEquals("running", terminal.getString("status"))

        command("printf 'PORTRAIT_SIZE_%s\\n' \"\$(stty size)\"")
        val portrait = dimensions("PORTRAIT").removePrefix("PORTRAIT_SIZE_")
        try {
            device.setOrientationLeft()
            element(By.res("terminal-status").text("Connected"))
            command("printf 'LANDSCAPE_SIZE_%s\\n' \"\$(stty size)\"")
            val landscape = dimensions("LANDSCAPE").removePrefix("LANDSCAPE_SIZE_")
            assertNotEquals("The released shell did not receive a viewport resize", portrait, landscape)
        } finally {
            device.setOrientationNatural()
            device.unfreezeRotation()
        }

        command("printf 'before-%s\\n' 'reconnect-λ'; sleep 2; printf 'after-%s\\n' 'reconnect-λ'")
        see("before-reconnect-λ")
        pauseAndResumeActivity()
        element(By.res("terminal-status").text("Connected"))
        icon("Reconnect terminal")
        see("after-reconnect-λ")
        assertEquals(1, device.findObjects(By.text("before-reconnect-λ")).size)
        assertEquals(1, device.findObjects(By.text("after-reconnect-λ")).size)
        assertEquals(id, request("GET", detail).getJSONObject("data").getString("id"))
        report("The same released PTY received a viewport resize and replayed Unicode output across reconnect.")

        command("exit 7")
        see("Shell exited with code 7")
        assertEquals(7, request("GET", detail).getJSONObject("data").getInt("exitCode"))
        icon("Close shell")
        element(By.res("chat-title").text(title))
        request("GET", detail, accepted = setOf(404))
        report("The released server retained the exit code until the APK removed the terminal.")

        overflow("Open terminal")
        element(By.res("terminal-status").text("Connected"))
        back()
        element(By.res("chat-title").text(title))
        val deadline = android.os.SystemClock.uptimeMillis() + 5_000
        while (request("GET", "/api/pty$scope").getJSONArray("data").length() != 0) {
            assertTrue("Leaving the terminal route left a running standard shell", android.os.SystemClock.uptimeMillis() < deadline)
            android.os.SystemClock.sleep(100)
        }
        report("Leaving the standard terminal route removed its remote shell.")
    }

    private fun command(text: String) {
        val input = element(By.res("terminal-input").enabled(true))
        input.text = text
        element(By.res("terminal-input").text(text))
        clickTarget(By.res("terminal-send").clickable(true).enabled(true))
    }

    private fun dimensions(orientation: String): String {
        val marker = By.text(Pattern.compile("^${orientation}_SIZE_[0-9]+ [0-9]+$"))
        val result = device.wait(Until.findObject(marker), 5_000)
        assertTrue("Missing $orientation stty size", result != null)
        return checkNotNull(result).text
    }
}
