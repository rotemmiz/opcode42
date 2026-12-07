package dev.opcode42.app.e2e

import androidx.test.platform.app.InstrumentationRegistry
import androidx.test.uiautomator.By
import androidx.test.uiautomator.Direction
import androidx.test.uiautomator.Until
import org.junit.Assert.assertTrue
import org.junit.Test

class OpenCodeV2SmokeTest : AndroidJourney() {
    private val serverBadge =
        "V2 · " + (InstrumentationRegistry.getArguments().getString("serverVersion") ?: "2.4.5")

    @Test
    fun opensPagedHistoryAndSwitchesBetweenSavedV2Servers() {
        val secondUrl = checkNotNull(InstrumentationRegistry.getArguments().getString("secondUrl")) {
            "Run via scripts/android-e2e.sh v2 to start both OpenCode servers"
        }
        val session = By.res("session-row:ses_android_v2_read")
        see("Connect to server")
        field("server-url").text = url
        click("Show advanced")
        field("server-password").text = "incorrect-fixture-password"
        click("Connect")
        see("Check the server password and try again.")
        field("server-password").text = password
        click("Connect")
        element(By.desc("Navigation menu"))

        openRail()
        selectProject("alternate-project")
        assertTrue("Primary sessions leaked into the alternate project", device.wait(
            Until.gone(By.text("Primary V2 session 20")),
            3_000,
        ))
        click("Alternate V2 session")
        element(By.res("chat-title").text("Alternate V2 session"))

        openRail()
        selectProject("primary-project", current = "alternate-project", opensDraft = true)
        see("Primary V2 session 20")
        val sessions = By.res("session-list")
        val moreSessions = By.text("Load more sessions")
        scrollTo(moreSessions, sessions, Direction.DOWN).click()
        scrollTo(session, sessions, Direction.DOWN).click()
        element(By.res("chat-title").text("Primary V2 transcript"))
        see("Primary transcript line 22")

        val history = By.res("chat-transcript")
        scrollTo(By.text("Load older messages"), history, Direction.UP).click()
        scrollTo(By.text("Primary transcript line 01"), history, Direction.UP)

        serverSettings()
        see(serverBadge)
        click("Add Server")
        field("server-url").text = secondUrl
        field("server-password").text = password
        field("server-name").text = "Secondary V2 endpoint"
        clickTarget(By.res("add-server-submit"))
        see("Secondary V2 endpoint")
        activateServer(secondUrl)

        openRail()
        selectProject("secondary-project")
        clickTarget(session)
        element(By.res("chat-title").text("Secondary V2 transcript"))
        see("Secondary transcript line 01")
        assertTrue("Primary history leaked into the second endpoint", device.wait(
            Until.gone(By.textStartsWith("Primary transcript line")),
            3_000,
        ))

        serverSettings()
        see(serverBadge)
        activateServer(url)
        openRail()
        selectProject("primary-project")
        see("Primary V2 session 20")
        assertTrue("Secondary sessions leaked into the first endpoint", device.wait(
            Until.gone(By.text("Secondary V2 transcript")),
            3_000,
        ))
    }

    private fun selectProject(name: String, current: String = "All projects", opensDraft: Boolean = false) {
        if (!device.hasObject(By.text(name))) {
            click(current)
            click(name)
        }
        if (opensDraft) {
            element(By.res("chat-title").text("New session"))
            openRail()
        }
        see(name)
    }

    private fun serverSettings() {
        settings()
        val section = By.res("settings-section:Servers")
        if (device.hasObject(section)) clickTarget(section)
    }

    private fun activateServer(endpoint: String) {
        clickTarget(By.res("server-menu:$endpoint"))
        click("Set as active")
        element(By.res("chat-title").text("New session"))
    }
}

class OpenCodeV2SavedConnectionTest : AndroidJourney() {
    @Test
    fun reopensSavedEndpointInAFreshAppProcess() {
        element(By.res("chat-title").text("New session"))
        openRail()
        see("Primary V2 session 20")
        assertTrue("The previous endpoint was restored instead of the active endpoint", device.wait(
            Until.gone(By.text("Secondary V2 transcript")),
            3_000,
        ))
    }
}
