package dev.opcode42.app.e2e

import android.content.pm.ApplicationInfo
import android.os.Build
import android.os.Bundle
import android.os.SystemClock
import android.util.Base64
import androidx.test.platform.app.InstrumentationRegistry
import androidx.test.uiautomator.By
import androidx.test.uiautomator.BySelector
import androidx.test.uiautomator.Configurator
import androidx.test.uiautomator.Direction
import androidx.test.uiautomator.StaleObjectException
import androidx.test.uiautomator.UiDevice
import androidx.test.uiautomator.UiObject2
import androidx.test.uiautomator.Until
import java.io.File
import java.net.HttpURLConnection
import java.net.URI
import org.json.JSONArray
import org.json.JSONObject
import org.junit.After
import org.junit.Before
import org.junit.Test

class SignedReleaseV2Probe {
    private val inst = InstrumentationRegistry.getInstrumentation()
    private val device = UiDevice.getInstance(inst)
    private val args = InstrumentationRegistry.getArguments()
    private var idleTimeout = 0L

    @Before
    fun pollForUi() {
        val config = Configurator.getInstance()
        idleTimeout = config.waitForIdleTimeout
        config.waitForIdleTimeout = 0
    }

    @After
    fun restoreIdleTimeout() {
        Configurator.getInstance().waitForIdleTimeout = idleTimeout
    }

    private fun text(label: String): BySelector = By.pkg(RELEASE_PACKAGE).text(label)
    private fun description(label: String): BySelector = By.pkg(RELEASE_PACKAGE).desc(label)
    private fun resource(id: String): BySelector = By.pkg(RELEASE_PACKAGE).res(id)

    private fun findFresh(selector: BySelector, timeout: Long): UiObject2? {
        if (Build.VERSION.SDK_INT < 34) return device.wait(Until.findObject(selector), timeout)
        val deadline = SystemClock.uptimeMillis() + timeout
        do {
            // Compose keeps the drawer composed while it animates out of view.
            inst.uiAutomation.clearCache()
            device.findObject(selector)?.let { return it }
            SystemClock.sleep(150)
        } while (SystemClock.uptimeMillis() < deadline)
        return null
    }

    private fun find(selector: BySelector): UiObject2 =
        checkNotNull(findFresh(selector, 12_000)) { "Could not find $selector" }

    private fun click(selector: BySelector) {
        repeat(3) { attempt ->
            try {
                find(selector).click()
                return
            } catch (stale: StaleObjectException) {
                if (attempt == 2) throw stale
            }
        }
    }

    private fun click(label: String) = click(text(label))

    private fun revealWithTap(visible: BySelector, control: BySelector) {
        val deadline = SystemClock.uptimeMillis() + 12_000
        do {
            if (findFresh(visible, 0) != null) return
            val target = findFresh(control, 0) ?: continue
            try {
                target.click()
            } catch (_: StaleObjectException) {
                continue
            }
            // A tap can land during a layout transition. Wait for the opened control before retrying.
            if (findFresh(visible, 750) != null) return
        } while (SystemClock.uptimeMillis() < deadline)
        error("The signed release did not reveal $visible using $control")
    }

    private fun openRail() = revealWithTap(
        resource("session-archive-toggle").enabled(true),
        description("Navigation menu").enabled(true),
    )

    private fun reveal(selector: BySelector, list: String, heading: Direction): UiObject2 {
        repeat(12) {
            findFresh(selector, 750)?.let { return it }
            find(resource(list)).scroll(heading, 0.8f)
        }
        return find(selector)
    }

    @Test
    fun signedReleaseConnectsPagesAndPrompts() {
        val (url, password) = releaseCredentials()
        val native = NativeV2(url, password)
        connectRelease(url, password)
        verifyServerBuild(url)

        if (args.getString("verifyPushDisabled") == "true") {
            selectSettingsSection("Notifications")
            revealSettings(text("The notification relay and Firebase are unavailable."))
            check(native.devices().length() == 0) {
                "The optional Firebase build registered a native device."
            }
            report("Signed release verified unavailable Firebase notification settings")
        }

        click(description("Back"))
        find(resource("chat-title").text("New session"))
        openRail()
        click("All projects")
        click("primary-project")
        // Picking a project from the draft leaves the existing rail open.
        find(text("primary-project"))
        find(text("Primary V2 session 20"))
        reveal(text("Load more sessions"), "session-list", Direction.DOWN).click()
        val sessionId = "ses_android_v2_read"
        reveal(resource("session-row:$sessionId"), "session-list", Direction.DOWN).click()
        find(resource("chat-title").text("Primary V2 transcript"))
        find(text("Primary transcript line 22"))
        reveal(text("Load older messages"), "chat-transcript", Direction.UP).click()
        reveal(text("Primary transcript line 01"), "chat-transcript", Direction.UP)

        report("Signed release authenticated and paginated its V2 session and history")

        val prompt = "Signed release V2 prompt"
        val reply = "scripted turn complete"
        find(resource("chat-prompt").enabled(true)).text = prompt
        find(resource("chat-prompt").text(prompt))
        click(description("Send").clickable(true).enabled(true))
        val session = "/api/session/$sessionId"
        awaitEvidence("The signed release prompt did not complete.", 12_000) {
            native.get(session).getJSONObject("data").optString("outcome") == "succeeded"
        }
        val history = native.get("$session/message?limit=3&order=desc").getJSONArray("data")
        val messages = List(history.length(), history::getJSONObject)
        val user = messages.single { it.getString("type") == "user" }
        val content = messages.single { it.getString("type") == "assistant" }.getJSONArray("content")
        val response = List(content.length(), content::getJSONObject)
            .filter { it.getString("type") == "text" }.joinToString("") { it.getString("text") }
        check(user.getString("text") == prompt && response == reply) { "The signed release turn did not survive in history." }
        reveal(text(reply), "chat-transcript", Direction.DOWN)
        report("Signed release submitted a V2 prompt and verified the stored reply")

        device.executeShellCommand("am force-stop $RELEASE_PACKAGE")
        launchRelease()
        find(resource("chat-title").text("New session"))
        openRail()
        find(resource("session-search")).text = "Primary V2 transcript"
        revealWithTap(resource("chat-title").text("Primary V2 transcript"), resource("session-row:$sessionId").enabled(true))
        reveal(text(reply), "chat-transcript", Direction.DOWN)
        report("Signed release reopened the reply using the saved server after relaunch")
    }

    @Test
    fun signedReleaseVerifiesFirebaseDelivery() {
        val (url, password) = releaseCredentials()
        check(Build.HARDWARE !in setOf("ranchu", "goldfish")) { "Use a physical Android device for Firebase delivery." }
        val endpoint = URI(url)
        check(endpoint.host == "127.0.0.1") { "The Firebase lane requires the fixture's loopback reverse URL." }
        val sessionId = argument("firebaseSessionId")
        check(Regex("ses_[a-zA-Z0-9_-]+").matches(sessionId)) { "Invalid Firebase fixture session ID." }
        val sessionTitle = argument("firebaseSessionTitle")
        val native = NativeV2(url, password)
        check(native.devices().length() == 0) { "The Firebase fixture must start without a registered device." }
        val stored = native.get("/api/session/$sessionId").getJSONObject("data")
        check(stored.getString("id") == sessionId && stored.getString("title") == sessionTitle) {
            "The Firebase fixture session did not match the supplied ID and title."
        }
        val workspace = native.get("/api/location").getString("directory")
        val permissions = "/api/session/$sessionId/permission"
        val fixturePath = "${workspace.trimEnd('/')}/fcm-fixture.txt"

        connectRelease(url, password)
        verifyServerBuild(url)
        selectSettingsSection("Notifications")
        awaitEvidence("The signed release did not register an Android device.", PUSH_TIMEOUT_MS) {
            native.devices().length() != 0
        }
        val registered = requireAndroidRegistration(native)
        val registrationId = registered.getString("id")
        if (registered.getJSONObject("settings").getString("default") == "attention") {
            selectNotificationLevel("All activity")
            expectNotificationLevel(native, registrationId, "all")
        }
        selectNotificationLevel("Needs attention")
        expectNotificationLevel(native, registrationId, "attention")
        revealSettings(text("Needs attention"))
        click(description("Back"))

        openRail()
        click(resource("session-row:$sessionId"))
        find(resource("chat-title").text(sessionTitle))
        check(device.pressBack()) { "Could not return to the draft before testing the tap." }
        find(resource("chat-title").text("New session"))

        val notice = By.text(sessionTitle)
        val noticeBody = By.text("Needs permission: read")
        val tapId = "per_android_fcm_tap"
        backgroundRelease()
        native.askPermission(permissions, tapId, fixturePath)
        check(device.openNotification()) { "Could not open Android's notification shade." }
        awaitPermissionNotification(notice, noticeBody, tapId)
        click(notice)
        find(resource("chat-title").text(sessionTitle))
        native.settlePermission(permissions, tapId)

        val clearId = "per_android_fcm_clear"
        backgroundRelease()
        check(device.openNotification()) { "Could not reopen Android's notification shade." }
        awaitNotificationGone(notice, tapId)
        native.askPermission(permissions, clearId, fixturePath)
        awaitPermissionNotification(notice, noticeBody, clearId)
        native.settlePermission(permissions, clearId)
        awaitNotificationGone(notice, clearId)

        check(device.pressBack()) { "Could not close Android's notification shade." }
        launchRelease()
        openRail()
        click(description("Settings"))
        selectSettingsSection("Servers")
        revealSettings(resource("server-menu:$url"), Direction.UP).click()
        click("Remove")
        find(text("Connect to server"))
        awaitEvidence("Removing the endpoint did not revoke the Android registration.", 12_000) {
            native.devices().length() == 0
        }
        report("Signed release verified live Firebase registration, tap, silent clear, and revoke")
    }

    private fun releaseCredentials(): Pair<String, String> {
        val driver = inst.targetContext
        check(driver.packageName == DRIVER_PACKAGE &&
            (driver.applicationInfo.flags and ApplicationInfo.FLAG_DEBUGGABLE) != 0) {
            "The signed release probe requires the debuggable .e2e instrumentation target."
        }
        return argument("releaseUrl") to argument("releasePassword")
    }

    private fun argument(name: String): String =
        checkNotNull(args.getString(name)?.takeIf { it.isNotEmpty() }) { "$name is required." }

    private fun launchRelease() {
        device.executeShellCommand("am start -W -n $RELEASE_PACKAGE/$RELEASE_PACKAGE.MainActivity")
    }

    private fun connectRelease(url: String, password: String) {
        launchRelease()
        find(text("Connect to server"))
        find(resource("server-url")).text = url
        revealWithTap(resource("server-password"), text("Show advanced"))
        find(resource("server-password")).text = password
        click("Connect")
        find(resource("chat-title").text("New session"))
    }

    private fun verifyServerBuild(url: String) {
        openRail()
        click(description("Settings"))
        selectSettingsSection("Servers")
        val serverVersion = args.getString("serverVersion") ?: "2.4.5"
        find(text("V2 · $serverVersion"))
        saveBuildEvidence(url)
    }

    private fun selectSettingsSection(name: String) {
        val section = resource("settings-section:$name")
        if (findFresh(section, 750) != null) click(section)
    }

    private fun revealSettings(selector: BySelector, direction: Direction = Direction.DOWN): UiObject2 {
        repeat(12) {
            findFresh(selector, 750)?.let { return it }
            device.findObjects(By.pkg(RELEASE_PACKAGE).scrollable(true)).forEach { scroller ->
                try {
                    scroller.scroll(direction, 0.8f)
                } catch (_: StaleObjectException) {
                    // The settings list can update when registration and choices arrive.
                }
            }
        }
        return find(selector)
    }

    private fun requireAndroidRegistration(native: NativeV2): JSONObject {
        val devices = native.devices()
        check(devices.length() == 1) { "Expected exactly one native push device." }
        return devices.getJSONObject(0).also { device ->
            check(device.getString("platform") == "android" && !device.getBoolean("paused")) {
                "Expected an unpaused Android push registration."
            }
        }
    }

    private fun selectNotificationLevel(label: String) {
        revealSettings(text("Notification level")).click()
        click(label)
    }

    private fun expectNotificationLevel(native: NativeV2, registrationId: String, expected: String) {
        awaitEvidence("The Android push level did not update.", 12_000) {
            val device = requireAndroidRegistration(native)
            check(device.getString("id") == registrationId) { "The Android push registration changed." }
            device.getJSONObject("settings").getString("default") == expected
        }
    }

    private fun backgroundRelease() {
        check(device.pressHome()) { "Could not background the signed release." }
        awaitEvidence("The signed release is still foregrounded.", 12_000) {
            device.currentPackageName?.let { it != RELEASE_PACKAGE } == true
        }
        // Allow ProcessLifecycleOwner to stop the foreground event stream.
        SystemClock.sleep(1_000)
    }

    private fun awaitPermissionNotification(title: BySelector, body: BySelector, id: String) {
        check(findFresh(title, PUSH_TIMEOUT_MS) != null) { "The permission notification did not appear in the shade." }
        find(body)
        check(hasActivePermissionNotification(id)) { "Android did not report the expected active permission notification." }
        check(device.currentPackageName != RELEASE_PACKAGE) { "The signed release opened before the notification was tapped." }
    }

    private fun awaitNotificationGone(title: BySelector, id: String) {
        awaitEvidence("The background permission notification was not cleared.", PUSH_TIMEOUT_MS) {
            check(device.currentPackageName != RELEASE_PACKAGE) { "The signed release opened before the silent clear." }
            !hasActivePermissionNotification(id) && findFresh(title, 500) == null
        }
    }

    private fun hasActivePermissionNotification(id: String): Boolean {
        // Only inspect notification keys. They confirm removal even if the shade closes or locks.
        val status = "OPCODE42_NOTIFICATION_LIST_OK"
        val output = device.executeShellCommand("cmd notification list && printf '\\n$status\\n'")
        val rows = output.trimEnd().lineSequence().toList()
        check(rows.lastOrNull() == status) { "The device did not list active notification keys." }
        return rows.dropLast(1).any { key ->
            val fields = key.split('|')
            fields.size >= 5 && fields[1] == RELEASE_PACKAGE && fields[3].endsWith(":$id")
        }
    }

    private fun awaitEvidence(message: String, timeout: Long, observed: () -> Boolean) {
        val deadline = SystemClock.uptimeMillis() + timeout
        do {
            if (observed()) return
            SystemClock.sleep(250)
        } while (SystemClock.uptimeMillis() < deadline)
        error(message)
    }

    private fun report(message: String) {
        inst.sendStatus(0, Bundle().apply { putString("stream", "\n$message\n") })
    }

    private fun saveBuildEvidence(url: String) {
        val path = args.getString("releaseEvidencePath") ?: return
        val endpoint = runCatching { URI(url) }.getOrNull()
        check(endpoint != null && endpoint.host != null && endpoint.rawUserInfo == null &&
            endpoint.rawQuery == null && endpoint.rawFragment == null &&
            (endpoint.rawPath.isNullOrEmpty() || endpoint.rawPath == "/")) {
            "The build screenshot requires a credential-free server origin."
        }

        val requested = File(path)
        val destination = requested.canonicalFile
        val driverFiles = inst.targetContext.filesDir.canonicalFile
        check(requested.isAbsolute && destination.parentFile == driverFiles &&
            destination.name.endsWith(".png") && !destination.exists()) {
            "releaseEvidencePath must name a fresh PNG directly inside the driver's private files directory."
        }
        check(device.currentPackageName == RELEASE_PACKAGE && !device.hasObject(resource("server-password"))) {
            "The signed release Settings screen must be foregrounded with no password field visible."
        }
        check(device.takeScreenshot(destination)) { "Could not save the verified build screenshot." }
    }

    private class NativeV2(url: String, password: String) {
        private val origin = URI(url)
        private val credentials = Base64.encodeToString("opencode:$password".encodeToByteArray(), Base64.NO_WRAP)

        init {
            check(origin.scheme == "http" && origin.host in setOf("127.0.0.1", "10.0.2.2") &&
                origin.port in 1..65535 && origin.rawUserInfo == null && origin.rawQuery == null &&
                origin.rawFragment == null && origin.rawPath.isNullOrEmpty()) {
                "Native readbacks require the driver's local fixture origin."
            }
        }

        fun devices(): JSONArray = get("/api/experimental/push").getJSONObject("data").getJSONArray("devices")

        fun get(path: String): JSONObject = checkNotNull(request(path))

        fun askPermission(path: String, id: String, resource: String) {
            val body = JSONObject()
                .put("id", id)
                .put("action", "read")
                .put("resources", JSONArray().put(resource))
                .put("save", JSONArray().put(resource))
            val result = checkNotNull(request(path, body)).getJSONObject("data")
            check(result.getString("id") == id && result.getString("effect") == "ask") {
                "The native daemon did not queue the requested permission."
            }
        }

        fun settlePermission(path: String, id: String) {
            request("$path/$id/reply", JSONObject().put("decision", "once"), code = 204)
            val pending = get(path).getJSONArray("data")
            check((0 until pending.length()).none { pending.getJSONObject(it).getString("id") == id }) {
                "The permission remained pending after the native reply."
            }
        }

        private fun request(path: String, body: JSONObject? = null, code: Int = 200): JSONObject? {
            val connection = origin.resolve(path).toURL().openConnection() as HttpURLConnection
            try {
                connection.instanceFollowRedirects = false
                connection.connectTimeout = 5_000
                connection.readTimeout = 5_000
                connection.requestMethod = if (body == null) "GET" else "POST"
                connection.setRequestProperty("Authorization", "Basic $credentials")
                connection.setRequestProperty("Accept", "application/json")
                if (body != null) {
                    connection.doOutput = true
                    connection.setRequestProperty("Content-Type", "application/json")
                    connection.outputStream.use { it.write(body.toString().encodeToByteArray()) }
                }
                check(connection.responseCode == code) {
                    "The fixture returned HTTP ${connection.responseCode}, expected $code."
                }
                if (code == 204) return null
                return connection.inputStream.bufferedReader().use { JSONObject(it.readText()) }
            } finally {
                connection.disconnect()
            }
        }
    }

    private companion object {
        const val PUSH_TIMEOUT_MS = 60_000L
        const val DRIVER_PACKAGE = "dev.opcode42.app.e2e"
        const val RELEASE_PACKAGE = "dev.opcode42.app"
    }
}
