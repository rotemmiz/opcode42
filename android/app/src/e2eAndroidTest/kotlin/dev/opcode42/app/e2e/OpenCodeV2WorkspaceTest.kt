package dev.opcode42.app.e2e

import android.content.ContentValues
import android.content.Intent
import android.net.Uri
import android.os.SystemClock
import android.provider.MediaStore
import android.util.Base64
import androidx.test.platform.app.InstrumentationRegistry
import androidx.test.uiautomator.By
import androidx.test.uiautomator.Until
import java.io.File
import java.net.URLEncoder
import java.util.regex.Pattern
import kotlinx.serialization.json.Json
import org.json.JSONArray
import org.json.JSONObject
import org.junit.Assert.assertEquals
import org.junit.Assert.assertFalse
import org.junit.Assert.assertTrue
import org.junit.Test

class OpenCodeV2WorkspaceTest : AndroidJourney() {
    private val sessionId = "ses_android_v2_workspace"
    private val title = "Android V2 workspace review"
    private val sessionPath = "/api/session/$sessionId"
    private val historyPath = "$sessionPath/message?order=asc"
    private val dirtyFile = "outside.txt"
    private val generatedFile = "review-generated.txt"
    private val reply = "workspace review complete"

    @Test
    fun reviewsWorkspaceRevertsToolEditsAndTransfersTheMentionTurn() {
        val transferUrl = checkNotNull(InstrumentationRegistry.getArguments().getString("secondUrl"))
        connect()
        openRail()
        clickTarget(By.res("session-row:$sessionId"))
        element(By.res("chat-title").text(title))
        see("fixture-review")
        val directory = session().getJSONObject("location").getString("directory")
        assertTrue(directory.endsWith("/review worktree λ"))
        assertWorkingFiles(directory, generated = false)

        command("diff")
        see("Working-tree changes")
        see("1 file")
        see(dirtyFile)
        click(dirtyFile)
        see("outside fixture changed", substring = true)
        back()
        assertTrue(device.wait(Until.gone(By.text("Working-tree changes")), 10_000))

        command("review-fixture")
        see(reply)
        val turn = assertTurn(url, "Write the workspace review fixture file.")
        assertWorkingFiles(directory, generated = true)
        report("The worktree branch, unrelated edit and command-generated file were verified.")

        command("timeline")
        see("Timeline")
        clickButton("Changes")
        see("Turn changes")
        see("1 file")
        see(generatedFile)
        assertFalse(device.hasObject(By.text(dirtyFile)))
        val diff = rows("$sessionPath/diff?from=${turn.getString("id")}")
        assertEquals(listOf(generatedFile), diff.map { it.getString("file") })
        back()
        assertTrue(device.wait(Until.gone(By.text("Turn changes")), 10_000))

        command("timeline")
        stage(turn, directory)
        clickButton("Clear revert")
        assertTrue(device.wait(Until.gone(By.text("Revert staged")), 10_000))
        assertTrue(session().isNull("revert"))
        assertWorkingFiles(directory, generated = true)
        stage(turn, directory)
        clickButton("Commit revert")
        see("Commit staged revert")
        clickButton("Commit")
        see("No turns yet.")
        assertTrue(session().isNull("revert"))
        assertTrue(rows(historyPath).isEmpty())
        assertWorkingFiles(directory, generated = false)
        report("Staged, cleared, restaged and committed the revert while preserving the unrelated edit.")
        back()
        assertTrue(device.wait(Until.gone(By.text("Timeline")), 10_000))

        prompt.text = "Review @out"
        clickTarget(By.res("chat-file-mention:$dirtyFile").clickable(true))
        assertTrue(prompt.text.contains("@$dirtyFile"))
        val mentionPrompt = prompt.text.trim()
        clickTarget(By.desc("Send").clickable(true).enabled(true))
        see(reply)
        val mention = assertTurn(url, mentionPrompt)
        val attachment = mention.getJSONArray("files").getJSONObject(0)
        assertEquals(1, mention.getJSONArray("files").length())
        assertEquals("uri", attachment.getJSONObject("source").getString("type"))
        val attachedUri = Uri.parse(attachment.getJSONObject("source").getString("uri"))
        assertEquals("file", attachedUri.scheme)
        assertEquals("$directory/$dirtyFile", attachedUri.path)
        assertEquals("outside fixture changed\n", Base64.decode(attachment.getString("data"), Base64.DEFAULT).decodeToString())
        report("The selected file mention reached the released server as the worktree file attachment.")

        transferThroughAndroid(transferUrl, mentionPrompt)
    }

    private fun stage(turn: JSONObject, directory: String) {
        clickButton("Revert to here")
        see("Restore files changed by these turns")
        assertTrue(element(By.clazz("android.widget.CheckBox")).isChecked)
        clickButton("Stage")
        see("Revert staged")
        assertEquals(turn.getString("id"), session().getJSONObject("revert").getString("messageID"))
        assertWorkingFiles(directory, generated = false)
    }

    private fun transferThroughAndroid(endpoint: String, expectedPrompt: String) {
        val context = InstrumentationRegistry.getInstrumentation().targetContext
        val cache = File(context.cacheDir, "transcript-exports")
        val before = cache.list().orEmpty().toSet()
        overflow("Export transcript")
        val export = awaitNewExport(cache, before)
        val exported = JSONObject(export.readText())
        val exportedMessages = exported.getJSONArray("messages")
        assertEquals(sessionId, exported.getJSONObject("info").getString("id"))
        assertEquals(expectedPrompt, objects(exportedMessages).single { it.getString("type") == "user" }.getString("text"))
        val chooser = Intent.createChooser(Intent(Intent.ACTION_SEND).setType("application/json"), "Share transcript")
        val chooserPackage = checkNotNull(chooser.resolveActivity(context.packageManager)).packageName
        element(By.pkg(chooserPackage))
        back()
        element(By.res("chat-title").text(title))

        val resolver = context.contentResolver
        val filename = "workspace-review-${System.nanoTime()}.json"
        val uri = checkNotNull(resolver.insert(MediaStore.Downloads.EXTERNAL_CONTENT_URI, ContentValues().apply {
            put(MediaStore.MediaColumns.DISPLAY_NAME, filename)
            put(MediaStore.MediaColumns.MIME_TYPE, "application/json")
        }))
        try {
            checkNotNull(resolver.openOutputStream(uri)).use { export.inputStream().use { file -> file.copyTo(it) } }
            switchToTransfer(endpoint)
            assertTrue(rows("/api/session", endpoint).isEmpty())
            openRail()
            icon("Import transcript")
            val document = By.text(filename).pkg(Pattern.compile(".*\\.documentsui"))
            if (!device.wait(Until.hasObject(document), 3_000)) {
                icon("Show roots")
                click("Downloads")
            }
            clickTarget(document)
            element(By.res("chat-title").text(title))
            see(reply)
            assertTurn(endpoint, expectedPrompt)
            val importedMessages = request("GET", historyPath, endpoint = endpoint).getJSONArray("data")
            assertEquals(Json.parseToJsonElement(exportedMessages.toString()), Json.parseToJsonElement(importedMessages.toString()))
            val imported = session(endpoint).getJSONObject("location").getString("directory")
            assertTrue(imported.endsWith("/transfer-project"))
            report("Exported through Android share and imported the same JSON through DocumentsUI on the second server.")
        } finally {
            resolver.delete(uri, null, null)
        }
    }

    private fun switchToTransfer(endpoint: String) {
        settings()
        val section = By.res("settings-section:Servers")
        if (device.hasObject(section)) clickTarget(section)
        click("Add Server")
        field("server-url").text = endpoint
        field("server-password").text = password
        field("server-name").text = "Workspace transfer"
        clickTarget(By.res("add-server-submit"))
        see("Workspace transfer")
        clickTarget(By.res("server-menu:$endpoint"))
        click("Set as active")
        element(By.res("chat-title").text("New session"))
    }

    private fun awaitNewExport(cache: File, before: Set<String>): File {
        val deadline = SystemClock.uptimeMillis() + 10_000
        do {
            cache.listFiles()?.firstOrNull { it.name !in before && it.length() > 0 }?.let { return it }
            SystemClock.sleep(100)
        } while (SystemClock.uptimeMillis() < deadline)
        throw AssertionError("The APK did not create an export document")
    }

    private fun assertWorkingFiles(directory: String, generated: Boolean) {
        val directoryQuery = URLEncoder.encode(directory, Charsets.UTF_8.name())
        val diffs = rows("/api/vcs/diff?mode=working&untracked=files&location%5Bdirectory%5D=$directoryQuery")
            .associateBy { it.getString("file") }
        assertEquals(if (generated) setOf(dirtyFile, generatedFile) else setOf(dirtyFile), diffs.keys)
        assertTrue(diffs.getValue(dirtyFile).getString("patch").contains("+outside fixture changed"))
        if (generated) assertTrue(diffs.getValue(generatedFile).getString("patch").contains("+scripted workspace edit"))
    }

    private fun assertTurn(endpoint: String, prompt: String): JSONObject {
        val deadline = SystemClock.uptimeMillis() + 10_000
        do {
            val turns = rows(historyPath, endpoint)
            val assistants = turns.filter { it.getString("type") == "assistant" }
            val parts = assistants.flatMap { objects(it.getJSONArray("content")) }
            if (parts.any { it.optString("text") == reply }) {
                val user = turns.single { it.getString("type") == "user" }
                assertEquals(prompt, user.getString("text"))
                return user
            }
            SystemClock.sleep(100)
        } while (SystemClock.uptimeMillis() < deadline)
        throw AssertionError("The scripted reply did not appear in persisted history")
    }

    private fun clickButton(label: String) = clickTarget(By.clickable(true).enabled(true).hasChild(By.text(label)))

    private fun session(endpoint: String = url) = request("GET", sessionPath, endpoint = endpoint).getJSONObject("data")

    private fun rows(path: String, endpoint: String = url) =
        objects(request("GET", path, endpoint = endpoint).getJSONArray("data"))

    private fun objects(array: JSONArray) = List(array.length(), array::getJSONObject)
}
