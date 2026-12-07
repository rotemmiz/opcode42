package dev.opcode42.app.e2e

import android.content.pm.ApplicationInfo
import android.os.Build
import android.os.Bundle
import android.os.SystemClock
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
import java.net.URI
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

    private fun openRail() {
        val open = resource("session-archive-toggle").enabled(true)
        val menu = description("Navigation menu").enabled(true)
        val deadline = SystemClock.uptimeMillis() + 12_000
        // An in-flight drawer animation can hide both controls until it settles.
        do {
            if (findFresh(open, 0) != null) return
            val opener = findFresh(menu, 0) ?: continue
            try {
                opener.click()
            } catch (_: StaleObjectException) {
                continue
            }
            find(open)
            return
        } while (SystemClock.uptimeMillis() < deadline)
        error("The signed release did not show the sessions rail or its navigation control")
    }

    private fun reveal(selector: BySelector, list: String, heading: Direction): UiObject2 {
        repeat(12) {
            findFresh(selector, 750)?.let { return it }
            find(resource(list)).scroll(heading, 0.8f)
        }
        return find(selector)
    }

    @Test
    fun signedReleaseConnectsAndPagesHistory() {
        val driver = inst.targetContext
        check(driver.packageName == DRIVER_PACKAGE &&
            (driver.applicationInfo.flags and ApplicationInfo.FLAG_DEBUGGABLE) != 0) {
            "The signed release probe requires the debuggable .e2e instrumentation target."
        }
        val url = checkNotNull(args.getString("releaseUrl")) { "releaseUrl is required." }
        val password = checkNotNull(args.getString("releasePassword")?.takeIf { it.isNotEmpty() }) {
            "releasePassword is required."
        }
        device.executeShellCommand("am start -W -n $RELEASE_PACKAGE/$RELEASE_PACKAGE.MainActivity")
        find(text("Connect to server"))
        find(resource("server-url")).text = url
        click("Show advanced")
        find(resource("server-password")).text = password
        click("Connect")
        find(resource("chat-title").text("New session"))

        openRail()
        click(description("Settings"))
        val servers = resource("settings-section:Servers")
        if (findFresh(servers, 750) != null) click(servers)
        find(text("V2 · 2.4.5"))
        saveBuildEvidence(url)
        click(description("Back"))
        find(resource("chat-title").text("New session"))

        openRail()
        click("All projects")
        click("primary-project")
        // Picking a project from the draft leaves the existing rail open.
        find(text("primary-project"))
        find(text("Primary V2 session 20"))
        reveal(text("Load more sessions"), "session-list", Direction.DOWN).click()
        reveal(resource("session-row:ses_android_v2_read"), "session-list", Direction.DOWN).click()
        find(resource("chat-title").text("Primary V2 transcript"))
        find(text("Primary transcript line 22"))
        reveal(text("Load older messages"), "chat-transcript", Direction.UP).click()
        reveal(text("Primary transcript line 01"), "chat-transcript", Direction.UP)

        inst.sendStatus(0, Bundle().apply {
            putString(
                "stream",
                "\nSigned release authenticated and paginated its V2 session and history\n",
            )
        })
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

    private companion object {
        const val DRIVER_PACKAGE = "dev.opcode42.app.e2e"
        const val RELEASE_PACKAGE = "dev.opcode42.app"
    }
}
