package dev.opcode42.app.e2e

import androidx.test.core.app.ActivityScenario
import androidx.test.platform.app.InstrumentationRegistry
import androidx.test.uiautomator.By
import androidx.test.uiautomator.BySelector
import androidx.test.uiautomator.Configurator
import androidx.test.uiautomator.Direction
import androidx.test.uiautomator.StaleObjectException
import androidx.test.uiautomator.UiDevice
import androidx.test.uiautomator.UiObject2
import androidx.test.uiautomator.Until
import dev.opcode42.app.MainActivity
import java.io.ByteArrayOutputStream
import org.junit.After
import org.junit.Assume.assumeTrue
import org.junit.Before

abstract class AndroidJourney {
    private val instrumentation = InstrumentationRegistry.getInstrumentation()
    private val args = InstrumentationRegistry.getArguments()
    private lateinit var scenario: ActivityScenario<MainActivity>
    private var originalIdleTimeout = 0L

    protected val device: UiDevice = UiDevice.getInstance(instrumentation)
    protected val url = args.getString("url").orEmpty()
    protected val username = args.getString("username").orEmpty()
    protected val password = args.getString("password").orEmpty()
    protected val prompt get() = element(By.res("chat-prompt"))
    protected val sessionSearch get() = element(By.res("session-search"))

    @Before
    fun launchActivity() {
        assumeTrue("Run via scripts/android-e2e.sh to configure a backend", url.isNotEmpty())
        // Poll for the expected UI while normal animations and network streams continue.
        val configuration = Configurator.getInstance()
        originalIdleTimeout = configuration.waitForIdleTimeout
        configuration.waitForIdleTimeout = 0
        scenario = ActivityScenario.launch(MainActivity::class.java)
    }

    @After
    fun closeActivity() {
        if (::scenario.isInitialized) {
            scenario.close()
            Configurator.getInstance().waitForIdleTimeout = originalIdleTimeout
        }
    }

    protected fun connect() {
        device.wait(Until.hasObject(By.pkg(instrumentation.targetContext.packageName)), 15_000)
        if (device.hasObject(By.text("Connect to server"))) {
            field("server-url").text = url
            if (username.isNotEmpty() || password.isNotEmpty()) {
                click("Show advanced")
                if (username.isNotEmpty()) field("server-username").text = username
                if (password.isNotEmpty()) field("server-password").text = password
            }
            click("Connect")
        }
        element(By.desc("Navigation menu"))
    }

    protected fun field(tag: String) = reveal(By.res(tag))

    protected fun element(selector: BySelector): UiObject2 =
        device.wait(Until.findObject(selector), 15_000) ?: run {
            val tree = ByteArrayOutputStream().also { device.dumpWindowHierarchy(it) }
            throw AssertionError("Timed out waiting for $selector\n$tree")
        }

    protected fun see(text: String, substring: Boolean = false) =
        element(if (substring) By.textContains(text) else By.text(text))

    protected fun click(text: String, substring: Boolean = false) =
        clickTarget(if (substring) By.textContains(text) else By.text(text))

    protected fun icon(label: String) = clickTarget(By.desc(label))

    protected fun clickTarget(selector: BySelector) {
        repeat(3) { attempt ->
            try {
                reveal(selector).click()
                return
            } catch (stale: StaleObjectException) {
                if (attempt == 2) throw stale
            }
        }
    }

    private fun reveal(selector: BySelector): UiObject2 {
        repeat(4) {
            device.wait(Until.findObject(selector), 750)?.let { return it }
            val scroll = device.findObject(By.scrollable(true)) ?: return element(selector)
            if (!scroll.scroll(Direction.DOWN, 0.7f)) return element(selector)
        }
        return element(selector)
    }

    protected fun command(name: String, arguments: String = "") {
        prompt.text = if (arguments.isEmpty()) "/$name" else "/$name $arguments"
        clickTarget(By.res("chat-command:$name").clickable(true))
    }

    protected fun send(text: String) {
        prompt.text = text
        icon("Send")
    }

    protected fun overflow(action: String) {
        icon("More")
        click(action)
    }

    protected fun settings() {
        openRail()
        icon("Settings")
    }

    protected fun openRail() {
        if (!device.hasObject(By.desc("Settings"))) icon("Navigation menu")
    }

    protected fun back() {
        device.pressBack()
    }
}
