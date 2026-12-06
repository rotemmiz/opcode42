package dev.opcode42.app.e2e

import android.content.ContentValues
import android.os.Build
import android.os.SystemClock
import android.provider.MediaStore
import android.util.Base64
import androidx.test.filters.SdkSuppress
import androidx.test.platform.app.InstrumentationRegistry
import androidx.test.uiautomator.By
import androidx.test.uiautomator.BySelector
import java.util.regex.Pattern
import org.json.JSONArray
import org.json.JSONObject
import org.junit.Assert.assertArrayEquals
import org.junit.Assert.assertEquals
import org.junit.Assert.assertTrue
import org.junit.Test

@SdkSuppress(minSdkVersion = Build.VERSION_CODES.Q)
class OpenCodeV2ActiveFoldTest : AndroidJourney() {
    private val sessionId = "ses_android_media_rotation"
    private val session = "/api/session/$sessionId"
    private val title = By.res("chat-title").text("Android rotation fixture")
    private val transcript = By.res("chat-transcript")

    @Test
    fun foldsAndUnfoldsWhileTheImageTurnIsActive() {
        checkPosture("OPENED")
        val instrumentation = InstrumentationRegistry.getInstrumentation()
        val resolver = instrumentation.targetContext.contentResolver
        val file = "v2-active-fold-${System.nanoTime()}.png"
        val image = instrumentation.context.assets.open("v2-media-fixture.png").use { it.readBytes() }
        val uri = checkNotNull(resolver.insert(MediaStore.Downloads.EXTERNAL_CONTENT_URI, ContentValues().apply {
            put(MediaStore.MediaColumns.DISPLAY_NAME, file)
            put(MediaStore.MediaColumns.MIME_TYPE, "image/png")
        }))
        val restoreSize = Regex("Override size: (\\d+x\\d+)").find(device.executeShellCommand("wm size"))
            ?.groupValues?.get(1) ?: "reset"
        var simulatedCover = false
        try {
            checkNotNull(resolver.openOutputStream(uri)).use { it.write(image) }
            connect()
            openRail()
            clickTarget(By.res("session-row:$sessionId"))
            element(title)
            icon("Attach file")
            pickDownload(file)
            element(By.desc("Remove $file"))

            val taskId = withActivity { it.taskId }
            val openWidth = device.displayWidth
            val openHeight = device.displayHeight
            val input = "Describe the image during a fold"
            val draft = "Keep this draft through closing and opening"
            send(input)
            waitUntil("The ongoing image reply did not render its first delta") {
                visible(By.text(Pattern.compile("scripted\\s*"))) > 0
            }
            prompt.text = draft
            checkActiveChat("Before folding", taskId, draft)

            report("E2E request emulator fold")
            checkPosture("CLOSED")
            val resizeDeadline = SystemClock.uptimeMillis() + 2_000
            while (device.displayWidth >= openWidth && SystemClock.uptimeMillis() < resizeDeadline) {
                SystemClock.sleep(100)
            }
            simulatedCover = device.displayWidth >= openWidth
            if (simulatedCover) {
                device.executeShellCommand("wm size ${openWidth / 2}x$openHeight")
                report("The native CLOSED posture kept one display. Applied a simulated cover width.")
            }
            waitUntil("The closed layout did not become narrower") { device.displayWidth < openWidth }
            val closedWidth = device.displayWidth
            checkActiveChat("CLOSED ($closedWidth px)", taskId, draft)

            report("E2E request emulator unfold")
            checkPosture("OPENED")
            if (simulatedCover) device.executeShellCommand("wm size $restoreSize")
            waitUntil("The open layout did not return to its original width") { device.displayWidth == openWidth }
            checkActiveChat("OPENED ($openWidth px)", taskId, draft)

            val reply = "scripted turn complete"
            waitUntil("The final reply did not render after opening", 35_000) {
                visible(By.text(reply)) == 1
            }
            waitUntil("OpenCode did not finish the image turn") {
                request("GET", session).getJSONObject("data").optString("outcome") == "succeeded"
            }
            element(By.res("chat-prompt").text(draft))
            assertEquals("Visible user prompt count", 1, visible(By.text(input)))
            assertEquals("Visible assistant reply count", 1, visible(By.text(reply)))
            val messages = items(request("GET", "$session/message?order=desc&limit=20").getJSONArray("data"))
            assertEquals(messages.size, messages.map { it.getString("id") }.toSet().size)
            val user = messages.single { it.optString("text") == input }
            val attachment = items(user.getJSONArray("files")).single()
            assertEquals(file, attachment.getString("name"))
            assertEquals("image/png", attachment.getString("mime"))
            assertArrayEquals(image, Base64.decode(attachment.getString("data"), Base64.DEFAULT))
            val text = messages.filter { it.getString("type") == "assistant" }
                .flatMap { items(it.getJSONArray("content")) }
                .filter { it.getString("type") == "text" }
                .map { it.getString("text") }
            assertEquals(listOf(reply), text)
            report("The same session finished with one visible and durable prompt and reply, the selected PNG intact, and the draft still unsent.")
        } finally {
            if (simulatedCover) device.executeShellCommand("wm size $restoreSize")
            resolver.delete(uri, null, null)
        }
    }

    private fun checkActiveChat(stage: String, task: Int, draft: String) {
        element(title)
        element(By.res("chat-prompt").text(draft))
        assertEquals(stage, task, withActivity { it.taskId })
        assertTrue("$stage must precede turn completion",
            request("GET", "/api/session/active").getJSONObject("data").has(sessionId))
        report("$stage kept the same Android task, active session and unsent draft.")
    }

    private fun checkPosture(name: String) = waitUntil("Android did not commit the native $name posture") {
        val state = device.executeShellCommand("cmd device_state state")
        state.lineSequence().any { it.startsWith("Committed state:") && it.contains("name='$name'") }
    }

    private fun visible(selector: BySelector) = device.findObject(transcript)?.findObjects(selector)?.size ?: 0

    private fun items(rows: JSONArray): List<JSONObject> = List(rows.length(), rows::getJSONObject)

    private fun waitUntil(message: String, timeout: Long = 15_000, condition: () -> Boolean) {
        val deadline = SystemClock.uptimeMillis() + timeout
        do {
            if (condition()) return
            SystemClock.sleep(100)
        } while (SystemClock.uptimeMillis() < deadline)
        throw AssertionError(message)
    }
}
