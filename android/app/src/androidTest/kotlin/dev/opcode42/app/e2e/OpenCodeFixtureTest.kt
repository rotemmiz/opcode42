package dev.opcode42.app.e2e

import android.Manifest
import android.content.ContentValues
import android.content.pm.PackageManager
import android.os.Build
import android.os.SystemClock
import android.provider.MediaStore
import android.view.accessibility.AccessibilityNodeInfo
import androidx.test.filters.SdkSuppress
import androidx.test.platform.app.InstrumentationRegistry
import androidx.test.uiautomator.By
import androidx.test.uiautomator.Until
import java.util.regex.Pattern
import org.junit.Assert.assertTrue
import org.junit.Assume.assumeTrue
import org.junit.Before
import org.junit.Test

class OpenCodeFixtureTest : AndroidJourney() {
    @Before
    fun openApp() = connect()

    @Test
    fun sendsFirstPromptThenStreamsAndStopsAnExistingTurn() {
        send("Streaming journey")
        see("Fixture reply: Streaming journey")
        send("hold fixture turn")
        see("Fixture reply: hold fixture turn")
        icon("Stop")
        element(By.desc("Send"))
        command("fixture", "from Android")
        see("Fixture command: from Android")
        send("fixture request failure")
        see("Server error (503)")
        send("Android recovery")
        see("Fixture reply: Android recovery")
    }

    @Test
    fun selectsModelAgentVariantAndCompletesAFileMention() {
        command("models")
        click("Fixture model", substring = true)
        command("agents")
        click("Plan")
        command("variant")
        click("high")
        send("verify picks")
        see("Fixture reply: fixture/fixture-model/high/plan")
        prompt.text = "look at @REA"
        clickTarget(By.res("chat-file-mention:README.md").clickable(true))
        assertTrue(prompt.text.contains("look at @README.md"))
        icon("Send")
        see("Fixture reply: look at @README.md")
    }

    @Test
    fun answersAndSkipsQuestionsAndAllowsOrDeniesPermissions() {
        send("Interaction journey")
        see("Fixture reply: Interaction journey")
        send("ask permission once")
        see("Read fixture file")
        answerPermission("Allow once")
        see("Permission response: once")
        send("ask permission always")
        answerPermission("Always")
        see("Permission response: always")
        send("ask permission deny")
        answerPermission("Deny")
        element(By.clazz("android.widget.EditText")).text = "Use a safer operation"
        answerPermission("Send")
        see("Permission response: reject")
        val railExpanded = device.hasObject(By.desc("Collapse navigation"))
        val question = By.res(if (railExpanded) "rail-session-interaction" else "chat-question")
        send("ask question choice")
        element(By.text("Choose a fixture colour").hasAncestor(question))
        clickTarget(By.textContains("Blue").hasAncestor(question))
        if (!railExpanded) clickTarget(By.text("Submit").hasAncestor(question))
        see("Question response: Blue")
        send("ask question skip")
        clickTarget(By.text("Skip").hasAncestor(question))
        see("Question skipped")
    }

    private fun answerPermission(label: String) {
        val automation = InstrumentationRegistry.getInstrumentation().uiAutomation
        element(By.text(label))
        val deadline = SystemClock.uptimeMillis() + 10_000
        while (SystemClock.uptimeMillis() < deadline) {
            val root = automation.rootInActiveWindow
            if (root != null && clickAccessibilityButton(root, label)) return
            SystemClock.sleep(100)
        }
        throw AssertionError("Could not activate permission sheet button $label")
    }

    private fun clickAccessibilityButton(node: AccessibilityNodeInfo, label: String): Boolean {
        if (node.text?.toString() == label) {
            val button = generateSequence(node) { it.parent }.firstOrNull { it.isClickable && it.isEnabled }
            return button?.performAction(AccessibilityNodeInfo.ACTION_CLICK) == true
        }
        return (0 until node.childCount).any { index ->
            node.getChild(index)?.let { clickAccessibilityButton(it, label) } == true
        }
    }

    @Test
    fun renamesSharesForksArchivesAndDeletesSessions() {
        send("Lifecycle journey")
        see("Fixture reply: Lifecycle journey")
        overflow("Rename session")
        element(By.clazz("android.widget.EditText")).text = "Renamed Android session"
        click("Save")
        see("Renamed Android session")
        overflow("Share session")
        click("Create link")
        see("https://fixture.invalid/s/", substring = true)
        click("Copy link")
        click("Unshare")
        overflow("Summarize context")
        see("Fixture context summary")
        overflow("Fork session")
        see("Renamed Android session (fork)")
        see("Fixture context summary")
        overflow("Archive session")
        click("Archive")
        see("New session")
        command("sessions")
        sessionSearch.text = "Renamed Android"
        click("Renamed Android session")
        overflow("Delete session")
        click("Delete")
        see("New session")
        openRail()
        see("No matching sessions")
    }

    @Test
    fun opensAndUsesTerminalAndReviewsSession() {
        send("Terminal journey")
        see("Fixture reply: Terminal journey")
        command("terminal")
        see("Fixture terminal ready")
        field("terminal-input").text = "printf android"
        icon("Send")
        see("Fixture echoed: printf android")
        icon("Back")
        see("Fixture reply: Terminal journey")
        command("info")
        see("USAGE")
        back()
        command("diff")
        click("README.md")
        see("after", substring = true)
        back()
        command("timeline")
        see("Timeline")
        click("Revert to here")
        click("Revert")
        command("timeline")
        see("No turns yet.")
        back()
        command("new")
        see("New session")
    }

    @Test
    fun stashesUnsentTextLoadsAndDeletesIt() {
        prompt.text = "An unsent Android draft"
        overflow("Stashed drafts")
        icon("Add current draft")
        click("Load")
        assertTrue(prompt.text.contains("An unsent Android draft"))
        command("stash")
        click("Delete")
        see("No stashed drafts yet.", substring = true)
    }

    @Test
    fun rendersMarkdownAndOpensTasksAndSubagentSession() {
        send("Review fixture tools")
        see("Fixture markdown heading")
        see("println(42)", substring = true)
        val railTasks = By.desc("Tasks")
        if (device.hasObject(railTasks)) {
            see("Review Android fixture")
            clickTarget(railTasks)
        } else {
            click("Todos", substring = true)
            click("Open tasks board")
        }
        see("Tasks")
        see("Review Android fixture")
        see("Write release notes")
        icon("Back")
        click("Open in new view")
        see("Fixture child transcript")
    }

    @Test
    fun configuresAppearanceAndManagesSavedServers() {
        settings()
        click("Theme")
        click("Dark")
        see("Dark")
        click("Dynamic color (Material You)")
        val serversSection = By.res("settings-section:Servers")
        if (device.hasObject(serversSection)) clickTarget(serversSection)
        click("Add Server")
        val secondUrl = url.replace("127.0.0.1", "localhost")
        field("server-url").text = secondUrl
        if (username.isNotEmpty()) field("server-username").text = username
        field("server-password").text = password
        field("server-name").text = "Second fixture"
        field("server-directory").text = "/fixture/project + 100%"
        clickTarget(By.res("add-server-submit"))
        see("Second fixture")
        clickTarget(By.res("server-menu:$secondUrl"))
        click("Set as active")
        clickTarget(By.res("server-menu:$secondUrl"))
        click("Remove")
        see(url.removePrefix("http://"), substring = true)
        clickTarget(By.res("server-menu:$url"))
        click("Remove")
        see("Connect to server")
        connect()
        assertTrue(element(By.desc("Navigation menu")).isEnabled)
    }

    @SdkSuppress(minSdkVersion = Build.VERSION_CODES.Q)
    @Test
    fun attachesTheSameFileTwiceRemovesOneAndSendsTheOther() {
        val instrumentation = InstrumentationRegistry.getInstrumentation()
        val resolver = instrumentation.targetContext.contentResolver
        val filename = "e2e-${System.nanoTime().toString().takeLast(5)}.txt"
        val uri = checkNotNull(resolver.insert(
            MediaStore.Downloads.EXTERNAL_CONTENT_URI,
            ContentValues().apply {
                put(MediaStore.MediaColumns.DISPLAY_NAME, filename)
                put(MediaStore.MediaColumns.MIME_TYPE, "text/plain")
            },
        ))
        try {
            checkNotNull(resolver.openOutputStream(uri)).use {
                it.write("Android E2E attachment\n".toByteArray())
            }
            val remove = By.desc("Remove $filename")
            val file = By.text(filename).pkg(Pattern.compile(".*\\.documentsui"))
            repeat(2) { index ->
                icon("Attach file")
                if (!device.wait(Until.hasObject(file), 3_000)) {
                    icon("Show roots")
                    click("Downloads")
                }
                element(file)
                val selectionDeadline = SystemClock.uptimeMillis() + 10_000
                var selected = false
                while (!selected && SystemClock.uptimeMillis() < selectionDeadline) {
                    val label = instrumentation.uiAutomation.rootInActiveWindow
                        ?.findAccessibilityNodeInfosByText(filename)
                        ?.firstOrNull { node ->
                            node.text?.toString() == filename &&
                                node.packageName?.toString()?.endsWith(".documentsui") == true
                        }
                    val row = generateSequence(label) { it.parent }.firstOrNull { it.isClickable && it.isEnabled }
                    selected = row?.performAction(AccessibilityNodeInfo.ACTION_CLICK) == true
                    if (!selected) SystemClock.sleep(100)
                }
                check(selected) { "DocumentsUI could not select $filename" }
                element(remove)
                val deadline = SystemClock.uptimeMillis() + 15_000
                while (device.findObjects(remove).size != index + 1 && SystemClock.uptimeMillis() < deadline) {
                    SystemClock.sleep(100)
                }
                check(device.findObjects(remove).size == index + 1) { "Expected ${index + 1} independently removable chips" }
            }
            clickTarget(remove)
            send("verify attachment")
            see("Fixture reply: received 1 fixture attachments")
        } finally {
            resolver.delete(uri, null, null)
        }
    }

    @Test
    fun canKeepTypingAfterDenyingMicrophoneAccess() {
        val dictate = By.desc("Dictate")
        assumeTrue("Speech recognition service is unavailable on this device", device.hasObject(dictate))
        clickTarget(dictate)
        val deny = By.res(Pattern.compile(".*:id/permission_deny_button"))
        val buttonId = element(deny).resourceName
        val instrumentation = InstrumentationRegistry.getInstrumentation()
        val button = instrumentation.uiAutomation.rootInActiveWindow
            ?.findAccessibilityNodeInfosByViewId(buttonId)?.firstOrNull()
        check(button?.performAction(AccessibilityNodeInfo.ACTION_CLICK) == true)
        check(device.wait(Until.gone(deny), 10_000)) { "The microphone permission dialog stayed open" }
        val context = instrumentation.targetContext
        check(context.checkSelfPermission(Manifest.permission.RECORD_AUDIO) == PackageManager.PERMISSION_DENIED)
        send("Typing after microphone denial")
        see("Fixture reply: Typing after microphone denial")
    }
}
