package dev.opcode42.app.e2e

import android.accessibilityservice.AccessibilityServiceInfo
import android.app.UiAutomation
import android.os.ParcelFileDescriptor
import android.os.SystemClock
import android.view.KeyEvent
import android.view.WindowInsets
import android.view.accessibility.AccessibilityManager
import android.view.accessibility.AccessibilityNodeInfo
import androidx.test.filters.SdkSuppress
import androidx.test.platform.app.InstrumentationRegistry
import androidx.test.uiautomator.By
import org.junit.Assert.assertEquals
import org.junit.Assert.assertTrue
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
        val automation = instrumentation.uiAutomation
        val originalFont = automation.command("settings get $font")
        val originalIme = automation.command("settings get $hardwareIme")
        try {
            automation.command("settings put $font 1.6")
            automation.command("settings put $hardwareIme 1")
            waitUntil("The app did not apply the larger system font") {
                withActivity { it.resources.configuration.fontScale } >= 1.6f
            }
            element(By.res("chat-title").text("New session"))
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

            val composer = automation.composer()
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
            val session = request("GET", "/api/session").getJSONArray("data").getJSONObject(0).getString("id")
            val messages = request("GET", "/api/session/$session/message?order=asc").getJSONArray("data")
            val rows = List(messages.length(), messages::getJSONObject)
            assertEquals(listOf(edited), rows.filter { it.getString("type") == "user" }.map { it.getString("text") })
            report("The labelled Send action submitted the edited draft once, verified in released-server history.")
        } finally {
            val cleanup = instrumentation.uiAutomation
            cleanup.restoreSetting(font, originalFont)
            cleanup.restoreSetting(hardwareIme, originalIme)
        }
    }

    private fun sendWithTalkBack() {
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
            waitUntil("The chat did not regain focus after the TalkBack first-run prompt") {
                when (automation.rootInActiveWindow?.packageName?.toString()) {
                    "com.android.permissioncontroller", "com.google.android.permissioncontroller",
                    "com.google.android.marvin.talkback" -> {
                        // Back dismisses the service's first-run UI without granting notifications.
                        automation.command("input keyevent KEYCODE_BACK")
                        false
                    }
                    instrumentation.targetContext.packageName -> true
                    else -> false
                }
            }
            val send = automation.sendButton()
            assertTrue("The labelled Send button did not accept accessibility focus",
                send.isAccessibilityFocused || send.performAction(AccessibilityNodeInfo.ACTION_ACCESSIBILITY_FOCUS))
            waitUntil("The Send button did not hold Android accessibility focus") {
                automation.findFocus(AccessibilityNodeInfo.FOCUS_ACCESSIBILITY)?.contentDescription == "Send"
            }
            assertTrue("The focused Send button did not accept its accessibility click",
                automation.findFocus(AccessibilityNodeInfo.FOCUS_ACCESSIBILITY)
                    ?.performAction(AccessibilityNodeInfo.ACTION_CLICK) == true)
            report("TalkBack was bound while Android accessibility focus moved to labelled Send and its accessibility click submitted the draft.")
        } finally {
            automation.restoreSetting(services, originalServices)
            automation.restoreSetting(enabled, originalEnabled)
        }
    }

    private fun UiAutomation.composer() = checkNotNull(rootInActiveWindow)
        .descendants().single { it.viewIdResourceName == composerId }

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
        val quotedValue = "'${value.replace("'", "'\\''")}'"
        if (value == "null") command("settings delete $setting") else command("settings put $setting $quotedValue")
    }

    private fun waitUntil(message: String, condition: () -> Boolean) {
        val deadline = SystemClock.uptimeMillis() + 12_000
        while (SystemClock.uptimeMillis() < deadline) {
            if (condition()) return
            SystemClock.sleep(150)
        }
        throw AssertionError(message)
    }
}
