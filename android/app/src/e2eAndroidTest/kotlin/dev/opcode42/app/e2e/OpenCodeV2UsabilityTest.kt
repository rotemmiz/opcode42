package dev.opcode42.app.e2e

import android.Manifest
import android.accessibilityservice.AccessibilityServiceInfo
import android.app.UiAutomation
import android.content.pm.PackageManager
import android.graphics.Rect
import android.os.Build
import android.os.ParcelFileDescriptor
import android.os.SystemClock
import android.view.KeyEvent
import android.view.WindowInsets
import android.view.accessibility.AccessibilityManager
import android.view.accessibility.AccessibilityNodeInfo
import androidx.test.filters.SdkSuppress
import androidx.test.platform.app.InstrumentationRegistry
import androidx.test.uiautomator.By
import java.io.File
import org.json.JSONObject
import org.junit.Assert.assertEquals
import org.junit.Assert.assertTrue
import org.junit.Assume.assumeTrue
import org.junit.Test

@SdkSuppress(minSdkVersion = 30)
class OpenCodeV2UsabilityTest : AndroidJourney() {
    private val instrumentation = InstrumentationRegistry.getInstrumentation()
    private val composerId = "chat-prompt"
    private val font = "system font_scale"
    private val hardwareIme = "secure show_ime_with_hard_keyboard"

    @Test
    fun editsUsingKeysDismissesImeAndSendsAtLargeFont() {
        connect()
        withLargeFont {
            val automation = instrumentation.uiAutomation
            requireEmptyDraft(automation)
            for (label in listOf("Navigation menu", "Attach file")) {
                val node = element(By.desc(label))
                assertTrue("$label must be on an actionable accessibility node",
                    generateSequence(node) { it.parent }.any { it.isClickable && it.isEnabled })
            }

            clickTarget(By.res(composerId))
            waitUntil("The software keyboard did not open") { imeVisible() }
            automation.command("input text Large%sfont%stexx")
            element(By.res(composerId).text("Large font texx"))
            assertTrue(device.pressKeyCode(KeyEvent.KEYCODE_DEL))
            assertTrue(device.pressKeyCode(KeyEvent.KEYCODE_T))
            element(By.res(composerId).text("Large font text"))
            repeat(4) { assertTrue(device.pressKeyCode(KeyEvent.KEYCODE_DPAD_LEFT)) }
            automation.command("input text edited%s")
            val edited = "Large font edited text"
            element(By.res(composerId).text(edited))
            assertTrue("The software keyboard must still be open before Back", imeVisible())
            assertTrue(device.pressBack())
            waitUntil("Back did not dismiss the software keyboard") { !imeVisible() }
            element(By.res("chat-title").text("New session"))
            element(By.res(composerId).text(edited))

            val composer = checkNotNull(automation.composer()) { "The chat composer is missing" }
            assertTrue("The composer should expose editable text semantics", composer.isEditable)
            val actions = composer.actionList.map { it.id }
            assertTrue(actions.contains(AccessibilityNodeInfo.ACTION_SET_TEXT))
            assertTrue(actions.contains(AccessibilityNodeInfo.ACTION_SET_SELECTION))
            report("At 160% font, key input, deletion and insertion edited the draft with the software IME visible. Back dismissed only the IME.")

            if (InstrumentationRegistry.getArguments().getString("talkback") == "true") {
                sendWithTalkBack()
            } else {
                assertTrue(automation.sendButton().performAction(AccessibilityNodeInfo.ACTION_CLICK))
            }
            see("scripted turn complete")
            val sessions = request("GET", "/api/session").getJSONArray("data")
            assertEquals("The submission must create exactly one session", 1, sessions.length())
            val session = sessions.getJSONObject(0).getString("id")
            val messages = request("GET", "/api/session/$session/message?order=asc").getJSONArray("data")
            val rows = List(messages.length(), messages::getJSONObject)
            assertEquals(listOf(edited), rows.filter { it.getString("type") == "user" }.map { it.getString("text") })
            report("The edited draft appeared exactly once in released-server history.")
        }
    }

    @Test
    fun dictatesThroughKeyboardAndAppAndSendsWithTalkBack() {
        assumeTrue(
            "Run via scripts/android-e2e.sh v2-dictation on a dedicated handset",
            InstrumentationRegistry.getArguments().getString("physicalDictation") == "true",
        )
        check(Build.HARDWARE !in setOf("ranchu", "goldfish")) { "The dictation test requires a physical handset." }
        connect()
        withLargeFont {
            val automation = instrumentation.uiAutomation
            requireEmptyDraft(automation)
            assertTrue("Expected an empty native session list", sessionIds().isEmpty())
            clickTarget(By.res(composerId))
            waitUntil("The software keyboard did not open") { imeVisible() }
            report("E2E request keyboard dictation")
            val keyboardPhrase = "the blue kite crossed the garden"
            awaitDictatedPhrase(automation, keyboardPhrase)
            if (imeVisible()) {
                assertTrue(device.pressBack())
                waitUntil("Back did not dismiss the software keyboard") { !imeVisible() }
            }
            val keyboardText = awaitDictatedPhrase(automation, keyboardPhrase)
            clickTarget(By.desc("Send").clickable(true).enabled(true))
            val first = verifyDictatedTurn(keyboardText, emptySet())
            report("Keyboard dictation appeared once with the completed reply in native history.")

            assertTrue(device.pressBack())
            requireEmptyDraft(automation)
            val context = instrumentation.targetContext
            if (context.checkSelfPermission(Manifest.permission.RECORD_AUDIO) != PackageManager.PERMISSION_GRANTED) {
                report("E2E request microphone permission")
            }
            icon("Dictate")
            waitUntil("The app microphone did not start", 45_000) {
                device.hasObject(By.desc("Stop dictation"))
            }
            report("E2E request app dictation")
            val appPhrase = "a green boat crossed the river"
            awaitDictatedPhrase(automation, appPhrase)
            icon("Stop dictation")
            element(By.desc("Dictate"))
            val appText = awaitDictatedPhrase(automation, appPhrase)
            sendWithTalkBack(setOf(first), verifySpoken = true)
            val second = verifyDictatedTurn(appText, setOf(first))
            assertEquals(setOf(first, second), sessionIds())
            verifyHistory(first, keyboardText)
            report("E2E verified physical dictation and spoken TalkBack")
        }
    }

    private fun withLargeFont(run: () -> Unit) {
        val automation = instrumentation.uiAutomation
        val originalFont = automation.command("settings get $font")
        val originalIme = automation.command("settings get $hardwareIme")
        try {
            automation.command("settings put $font 1.6")
            automation.command("settings put $hardwareIme 1")
            waitUntil("The app did not apply the larger system font") {
                withActivity { it.resources.configuration.fontScale } >= 1.6f
            }
            run()
        } finally {
            val cleanup = instrumentation.uiAutomation
            cleanup.restoreSetting(font, originalFont)
            cleanup.restoreSetting(hardwareIme, originalIme)
        }
    }

    private fun requireEmptyDraft(automation: UiAutomation) {
        element(By.res("chat-title").text("New session"))
        if (Build.VERSION.SDK_INT >= 34) automation.clearCache()
        val composer = checkNotNull(automation.composer()) { "The draft composer is missing" }
        assertEquals("The composer should start empty", "", composer.text?.toString().orEmpty())
    }

    private fun awaitDictatedPhrase(automation: UiAutomation, expected: String): String {
        var recognized = ""
        var lastChanged = SystemClock.uptimeMillis()
        waitUntil("The composer did not retain the requested dictated phrase", 75_000) {
            if (Build.VERSION.SDK_INT >= 34) automation.clearCache()
            val current = automation.composer()?.text?.toString()?.trim().orEmpty()
            if (current != recognized) {
                recognized = current
                lastChanged = SystemClock.uptimeMillis()
            }
            current.trimEnd('.', '!', '?').replace(Regex("\\s+"), " ").lowercase() == expected &&
                SystemClock.uptimeMillis() - lastChanged >= 600
        }
        return recognized
    }

    private fun rows(path: String): List<JSONObject> = request("GET", path).getJSONArray("data").let { data ->
        List(data.length(), data::getJSONObject)
    }

    private fun sessionIds() = rows("/api/session").map { it.getString("id") }.toSet()

    private fun verifyDictatedTurn(expected: String, before: Set<String>): String {
        see(SCRIPTED_REPLY)
        val ids = sessionIds()
        assertTrue("The previous sessions must survive", ids.containsAll(before))
        val id = (ids - before).single()
        waitUntil("The dictated turn did not complete on the native server") {
            request("GET", "/api/session/$id").getJSONObject("data").optString("outcome") == "succeeded"
        }
        verifyHistory(id, expected)
        return id
    }

    private fun verifyHistory(id: String, expected: String) {
        val history = rows("/api/session/$id/message?order=asc")
        assertEquals(listOf(expected), history.filter { it.getString("type") == "user" }.map { it.getString("text") })
        val content = history.single { it.getString("type") == "assistant" }.getJSONArray("content")
        val reply = List(content.length(), content::getJSONObject).filter { it.getString("type") == "text" }
            .joinToString("") { it.getString("text") }
        assertEquals(SCRIPTED_REPLY, reply)
    }

    private fun sendWithTalkBack(before: Set<String> = emptySet(), verifySpoken: Boolean = false) {
        val automation = instrumentation.getUiAutomation(UiAutomation.FLAG_DONT_SUPPRESS_ACCESSIBILITY_SERVICES)
        val services = "secure enabled_accessibility_services"
        val enabled = "secure accessibility_enabled"
        val originalServices = automation.command("settings get $services")
        val originalEnabled = automation.command("settings get $enabled")
        val talkBack = "com.google.android.marvin.talkback/com.google.android.marvin.talkback.TalkBackService"
        try {
            val joined = (originalServices.split(':').filter { it.isNotBlank() && it != "null" } + talkBack)
                .distinct().joinToString(":")
            automation.command("settings put $services $joined")
            automation.command("settings put $enabled 1")
            val manager = instrumentation.targetContext.getSystemService(AccessibilityManager::class.java)
            waitUntil("Android did not activate the installed TalkBack service with touch exploration") {
                manager.isTouchExplorationEnabled &&
                    manager.getEnabledAccessibilityServiceList(AccessibilityServiceInfo.FEEDBACK_ALL_MASK)
                        .any { it.resolveInfo.serviceInfo.packageName == "com.google.android.marvin.talkback" }
            }
            var chatFocusSince = SystemClock.uptimeMillis()
            waitUntil("The chat did not regain focus after the TalkBack first-run prompt") {
                if (Build.VERSION.SDK_INT >= 34) automation.clearCache()
                val activePackage = automation.rootInActiveWindow?.packageName?.toString()
                when (activePackage) {
                    "com.android.permissioncontroller", "com.google.android.permissioncontroller",
                    "com.google.android.marvin.talkback" -> {
                        // Back dismisses the service's first-run UI without granting notifications.
                        automation.command("input keyevent KEYCODE_BACK")
                    }
                }
                val chatHasFocus = activePackage == instrumentation.targetContext.packageName &&
                    withActivity { it.hasWindowFocus() }
                if (!chatHasFocus) chatFocusSince = SystemClock.uptimeMillis()
                // TalkBack can launch the permission dialog just after it reports that it is active.
                chatHasFocus && SystemClock.uptimeMillis() - chatFocusSince >= 1_200
            }
            val window = Rect().also { checkNotNull(automation.rootInActiveWindow).getBoundsInScreen(it) }
            val send = automation.sendButton()
            val sendBounds = Rect().also(send::getBoundsInScreen)
            val startX = window.left + window.width() / 4
            val endX = window.right - window.width() / 4
            val y = window.centerY()
            val tapX = window.centerX()
            assertTrue("The double tap must land away from Send", !sendBounds.contains(tapX, y))

            var focus = automation.chatAccessibilityFocus()
            var composerFocused = false
            if (verifySpoken) {
                report("E2E request TalkBack attach focus")
                waitUntil("TalkBack did not focus Attach file", 60_000) {
                    focus = automation.chatAccessibilityFocus()
                    focus?.contentDescription == "Attach file"
                }
            }
            for (step in 1..12) {
                if (focus == send) break
                focus = swipeFocus(automation, "right", startX, endX, y, focus)
                if (focus?.viewIdResourceName == composerId) composerFocused = true
            }
            assertEquals("Right swipes did not reach the labelled Send button", send, focus)
            val previous = swipeFocus(automation, "left", endX, startX, y, focus)
            focus = swipeFocus(automation, "right", startX, endX, y, previous)
            assertEquals("Reversing direction did not return TalkBack focus to Send", send, focus)

            assertEquals("Only the double tap should create a session", before, sessionIds())
            report("TalkBack right and left swipes moved accessibility focus to Send, back, and onto Send again.")
            if (verifySpoken) {
                assertTrue("The composer must receive TalkBack focus before Send", composerFocused)
                val confirmation = File(instrumentation.targetContext.filesDir, "talkback-spoken.ok")
                check(!confirmation.exists()) { "Spoken TalkBack confirmation was present before the observation." }
                report("E2E request spoken TalkBack confirmation")
                waitUntil("The observer did not confirm spoken TalkBack", 70_000) { confirmation.isFile }
                assertEquals("Send must retain TalkBack focus before the double tap", send, automation.chatAccessibilityFocus())
            }
            report("E2E request TalkBack double-tap $tapX $tapX $y")
            waitUntil("TalkBack's double tap did not clear the sent draft") {
                automation.composer()?.let { it.text.isNullOrEmpty() } == true
            }
            report("TalkBack activated the focused Send button from a double tap away from the button.")
        } finally {
            automation.restoreSetting(services, originalServices)
            automation.restoreSetting(enabled, originalEnabled)
        }
    }

    private fun UiAutomation.chatAccessibilityFocus(): AccessibilityNodeInfo? {
        if (Build.VERSION.SDK_INT >= 34) clearCache()
        return findFocus(AccessibilityNodeInfo.FOCUS_ACCESSIBILITY)
            ?.takeIf { it.packageName == instrumentation.targetContext.packageName }
    }

    private fun swipeFocus(
        automation: UiAutomation,
        direction: String,
        startX: Int,
        endX: Int,
        y: Int,
        previous: AccessibilityNodeInfo?,
    ): AccessibilityNodeInfo {
        report("E2E request TalkBack $direction $startX $endX $y")
        var focus: AccessibilityNodeInfo? = null
        waitUntil("TalkBack focus did not move after swiping $direction from ${previous?.focusLabel()}") {
            focus = automation.chatAccessibilityFocus()
            focus != null && focus != previous
        }
        return checkNotNull(focus).also { report("TalkBack focus after swiping $direction is ${it.focusLabel()}.") }
    }

    private fun AccessibilityNodeInfo.focusLabel() = contentDescription ?: viewIdResourceName ?: text ?: className

    private fun UiAutomation.composer() = rootInActiveWindow
        ?.descendants()?.singleOrNull { it.viewIdResourceName == composerId }

    private fun UiAutomation.sendButton() = checkNotNull(rootInActiveWindow)
        .descendants().single {
            it.contentDescription == "Send" && it.isEnabled && it.isClickable
        }

    private fun AccessibilityNodeInfo.descendants(): Sequence<AccessibilityNodeInfo> = sequence {
        yield(this@descendants)
        for (index in 0 until childCount) getChild(index)?.let { yieldAll(it.descendants()) }
    }

    private fun imeVisible(): Boolean = withActivity {
        it.window.decorView.rootWindowInsets?.isVisible(WindowInsets.Type.ime()) == true
    }

    private fun UiAutomation.command(command: String): String =
        ParcelFileDescriptor.AutoCloseInputStream(executeShellCommand(command)).bufferedReader().use {
            it.readText().trim()
        }

    private fun UiAutomation.restoreSetting(setting: String, value: String) {
        // UiAutomation passes arguments to Runtime.exec without shell quote processing.
        if (value == "null") command("settings delete $setting") else command("settings put $setting $value")
    }

    private fun waitUntil(message: String, timeout: Long = 12_000, condition: () -> Boolean) {
        val deadline = SystemClock.uptimeMillis() + timeout
        while (SystemClock.uptimeMillis() < deadline) {
            if (condition()) return
            SystemClock.sleep(150)
        }
        throw AssertionError(message)
    }

    private companion object {
        const val SCRIPTED_REPLY = "scripted turn complete"
    }
}
