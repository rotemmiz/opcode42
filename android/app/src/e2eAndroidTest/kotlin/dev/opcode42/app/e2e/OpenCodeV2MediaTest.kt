package dev.opcode42.app.e2e

import android.content.ContentValues
import android.os.Build
import android.os.SystemClock
import android.provider.MediaStore
import android.util.Base64
import androidx.lifecycle.Lifecycle
import androidx.lifecycle.ProcessLifecycleOwner
import androidx.test.filters.SdkSuppress
import androidx.test.platform.app.InstrumentationRegistry
import androidx.test.uiautomator.By
import androidx.test.uiautomator.Direction
import java.util.regex.Pattern
import org.json.JSONArray
import org.json.JSONObject
import org.junit.Assert.assertArrayEquals
import org.junit.Assert.assertEquals
import org.junit.Assert.assertFalse
import org.junit.Assert.assertTrue
import org.junit.FixMethodOrder
import org.junit.Test
import org.junit.runners.MethodSorters

// The optional desktop journey changes the emulator's task window mode. Run the
// process lifecycle check while the task still uses the default fullscreen mode.
@FixMethodOrder(MethodSorters.NAME_ASCENDING)
class OpenCodeV2MediaTest : AndroidJourney() {
    private val instrumentation = InstrumentationRegistry.getInstrumentation()
    private val rotationSession = "ses_android_media_rotation"

    @SdkSuppress(minSdkVersion = Build.VERSION_CODES.Q)
    @Test
    fun picksAnImageAndCatchesUpAfterBackgroundingAnActiveTurn() {
        connect()
        element(By.res("chat-title").text("New session"))
        val file = "v2-media-${System.nanoTime()}.png"
        val png = instrumentation.context.assets.open("v2-media-fixture.png").use { it.readBytes() }
        val resolver = instrumentation.targetContext.contentResolver
        val uri = checkNotNull(resolver.insert(MediaStore.Downloads.EXTERNAL_CONTENT_URI, ContentValues().apply {
            put(MediaStore.MediaColumns.DISPLAY_NAME, file)
            put(MediaStore.MediaColumns.MIME_TYPE, "image/png")
        }))
        try {
            checkNotNull(resolver.openOutputStream(uri)).use { it.write(png) }
            icon("Attach file")
            pickDownload(file)
            element(By.desc("Remove $file"))

            val input = "Describe the Android fixture image"
            send(input)
            element(By.text(Pattern.compile("scripted\\s*")))
            val sessionId = rows("/api/session").single { it.getString("id") != rotationSession }.getString("id")
            assertTrue("Expected the rendered partial reply to belong to an active turn", isActive(sessionId))
            val draft = "Keep this unsent draft during background reconnect"
            prompt.text = draft
            element(By.res("chat-prompt").text(draft))

            pauseAndResumeActivity {
                waitForProcessForeground(false)
                assertTrue("The turn finished before the app stopped", isActive(sessionId))
                waitForOutcome(sessionId, "succeeded")
                report("The server finished the image turn while the app process lifecycle was stopped.")
            }
            waitForProcessForeground(true)
            element(By.res("chat-prompt").text(draft))
            val reply = "scripted turn complete"
            see(reply)

            val messages = rows("/api/session/$sessionId/message?order=asc")
            val user = messages.single { it.getString("type") == "user" }
            assertEquals(input, user.getString("text"))
            val image = objects(user.getJSONArray("files")).single()
            assertEquals("image/png", image.getString("mime"))
            assertEquals(file, image.getString("name"))
            assertArrayEquals(png, Base64.decode(image.getString("data"), Base64.DEFAULT))
            val answers = messages.filter { it.getString("type") == "assistant" }
            val textParts = answers.flatMap { objects(it.getJSONArray("content")) }
            assertEquals(1, textParts.count { it.optString("text") == reply })
            report("The APK caught up after reconnect, retained the draft, and durable history matched the selected PNG bytes.")
        } finally {
            resolver.delete(uri, null, null)
        }
    }

    @SdkSuppress(minSdkVersion = Build.VERSION_CODES.Q)
    @Test
    fun retainsDraftAttachmentAndScrollAcrossAdaptiveLayoutChanges() {
        val isEmulator = device.executeShellCommand("getprop ro.kernel.qemu").trim() == "1"
        val postures = if (isEmulator) device.executeShellCommand("cmd device_state print-states") else ""
        val closed = postureId(postures, "CLOSED")
        val opened = postureId(postures, "OPENED")
        val file = "v2-adaptive-${System.nanoTime()}.png"
        val resolver = instrumentation.targetContext.contentResolver
        val image = checkNotNull(resolver.insert(MediaStore.Downloads.EXTERNAL_CONTENT_URI, ContentValues().apply {
            put(MediaStore.MediaColumns.DISPLAY_NAME, file)
            put(MediaStore.MediaColumns.MIME_TYPE, "image/png")
        }))
        try {
            instrumentation.context.assets.open("v2-media-fixture.png").use { png ->
                checkNotNull(resolver.openOutputStream(image)).use { png.copyTo(it) }
            }
            device.setOrientationPortrait()
            waitUntil("The display did not enter portrait") { device.displayHeight > device.displayWidth }
            if (closed != null && opened != null) {
                checkFoldedLayouts(closed, opened, file)
            } else {
                val verify = openRotationChat(file)
                device.setOrientationLandscape()
                waitUntil("The display did not enter landscape") { device.displayWidth > device.displayHeight }
                verify("Portrait-to-landscape rotation")
                if (InstrumentationRegistry.getArguments().getString("multiwindow") == "true") {
                    verifyDesktopWindow(verify)
                }
            }
        } finally {
            resolver.delete(image, null, null)
            device.setOrientationNatural()
            device.unfreezeRotation()
        }
    }

    private fun postureId(states: String, name: String) =
        Regex("identifier=(\\d+), name='$name'").find(states)?.groupValues?.get(1)?.toInt()

    private fun checkFoldedLayouts(closed: Int, opened: Int, file: String) {
        val sizes = device.executeShellCommand("wm size")
        val originalOverride = Regex("Override size: (\\d+x\\d+)").find(sizes)?.groupValues?.get(1)
        val restoreSize = originalOverride ?: "reset"
        var simulateCoverDisplay = false
        try {
            setPosture(opened)
            val openWidth = device.displayWidth
            val openHeight = device.displayHeight
            val coverSize = "${openWidth / 2}x$openHeight"
            setPosture(closed)
            val automaticResizeDeadline = SystemClock.uptimeMillis() + 2_000
            while (device.displayWidth >= openWidth && SystemClock.uptimeMillis() < automaticResizeDeadline) {
                SystemClock.sleep(100)
            }
            // Some emulator images expose fold posture without changing reported display geometry.
            simulateCoverDisplay = device.displayWidth >= openWidth
            if (simulateCoverDisplay) {
                report("The emulator reports fold posture on one display. Simulating cover-display width.")
                device.executeShellCommand("wm size $coverSize")
            }
            waitUntil("The foldable did not switch to its narrower display") { device.displayWidth < openWidth }
            val narrowWidth = device.displayWidth
            val verify = openRotationChat(file)
            setPosture(opened)
            if (simulateCoverDisplay) device.executeShellCommand("wm size $restoreSize")
            waitUntil("The foldable did not reopen to its wider display") { device.displayWidth > narrowWidth }
            verify("Unfolding")
            setPosture(closed)
            if (simulateCoverDisplay) device.executeShellCommand("wm size $coverSize")
            waitUntil("The foldable did not return to its narrow display") { device.displayWidth == narrowWidth }
            verify("Folding")
        } finally {
            if (simulateCoverDisplay) device.executeShellCommand("wm size $restoreSize")
            device.executeShellCommand("cmd device_state state reset")
        }
    }

    private fun setPosture(id: Int) {
        device.executeShellCommand("cmd device_state state $id")
        waitUntil("The device did not commit fold posture $id") {
            device.executeShellCommand("cmd device_state state").contains("identifier=$id,")
        }
    }

    private fun verifyDesktopWindow(verify: (String) -> Unit) {
        val wmShell = "dumpsys activity service com.android.systemui/.SystemUIService WMShell"
        assertTrue("The device does not expose the desktop-mode test command",
            device.executeShellCommand("$wmShell help").contains("moveToDesktop <taskId>"))
        val (taskId, fullWidth) = withActivity { it.taskId to it.resources.configuration.screenWidthDp }
        device.executeShellCommand("$wmShell desktopmode moveToDesktop $taskId")
        waitUntil("The tablet did not move the same task into a narrower desktop window") {
            withActivity {
                it.taskId == taskId && it.isInMultiWindowMode &&
                    it.resources.configuration.screenWidthDp < fullWidth
            }
        }
        verify("Desktop multiwindow")
    }

    private fun openRotationChat(file: String): (String) -> Unit {
        connect()
        openRail()
        clickTarget(By.res("session-row:$rotationSession"))
        element(By.res("chat-title").text("Android rotation fixture"))
        val newest = By.textContains("Rotation transcript 20")
        element(newest)
        icon("Attach file")
        pickDownload(file)
        element(By.desc("Remove $file"))

        val oldest = By.textContains("Rotation transcript 01")
        scrollTo(oldest, By.res("chat-transcript"), Direction.UP)
        assertFalse(device.hasObject(newest))
        val draft = "Keep this unsent draft across layout changes"
        prompt.text = draft
        element(By.res("chat-prompt").text(draft))
        var before = visibleTranscriptRows()
        assertTrue("Expected the viewport to contain seeded transcript entries", before.isNotEmpty())

        return { transition ->
            element(By.res("chat-title").text("Android rotation fixture"))
            waitUntil("$transition did not restore the reading region $before") {
                !device.hasObject(newest) && visibleTranscriptRows().any { it in before }
            }
            assertEquals("$transition changed the unsent draft", draft, prompt.text)
            element(By.desc("Remove $file"))
            val after = visibleTranscriptRows()
            report("$transition kept the chat identity, unsent draft, and image attachment. Visible transcript: $before -> $after.")
            before = after
        }
    }

    private fun visibleTranscriptRows(): Set<String> =
        device.findObjects(By.textStartsWith("Rotation transcript "))
            .mapNotNull { if (it.visibleBounds.isEmpty) null else it.text?.lineSequence()?.firstOrNull() }
            .toSet()

    private fun waitForProcessForeground(expected: Boolean) = waitUntil("Unexpected app foreground state") {
        var started = false
        instrumentation.runOnMainSync {
            started = ProcessLifecycleOwner.get().lifecycle.currentState.isAtLeast(Lifecycle.State.STARTED)
        }
        started == expected
    }

    private fun waitForOutcome(sessionId: String, outcome: String) = waitUntil("The server did not report $outcome") {
        request("GET", "/api/session/$sessionId").getJSONObject("data").optString("outcome") == outcome
    }

    private fun isActive(sessionId: String) =
        request("GET", "/api/session/active").getJSONObject("data").has(sessionId)

    private fun waitUntil(message: String, condition: () -> Boolean) {
        val deadline = SystemClock.uptimeMillis() + 15_000
        do {
            if (condition()) return
            SystemClock.sleep(100)
        } while (SystemClock.uptimeMillis() < deadline)
        throw AssertionError(message)
    }

    private fun rows(path: String) = objects(request("GET", path).getJSONArray("data"))

    private fun objects(array: JSONArray): List<JSONObject> = List(array.length(), array::getJSONObject)
}
