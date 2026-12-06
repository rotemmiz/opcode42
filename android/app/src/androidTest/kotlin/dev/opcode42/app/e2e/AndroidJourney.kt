package dev.opcode42.app.e2e

import android.os.Build
import android.os.Bundle
import android.os.SystemClock
import android.util.Base64
import android.view.accessibility.AccessibilityNodeInfo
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
import java.net.HttpURLConnection
import java.net.SocketTimeoutException
import java.net.URL
import java.util.regex.Pattern
import org.json.JSONObject
import org.junit.After
import org.junit.Assume.assumeTrue
import org.junit.Before

abstract class AndroidJourney {
    private val instrumentation = InstrumentationRegistry.getInstrumentation()
    private val args = InstrumentationRegistry.getArguments()
    private var launchedActivity: AutoCloseable? = null
    protected var scenario: ActivityScenario<MainActivity>? = null
        private set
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
        launchedActivity = startMainActivity()
    }

    protected open fun startMainActivity(): AutoCloseable =
        ActivityScenario.launch(MainActivity::class.java).also { scenario = it }

    @After
    fun closeActivity() {
        val activity = launchedActivity ?: return
        try {
            activity.close()
        } finally {
            Configurator.getInstance().waitForIdleTimeout = originalIdleTimeout
        }
    }

    protected fun connect() {
        device.wait(Until.hasObject(By.pkg(instrumentation.targetContext.packageName)), 15_000)
        val navigation = By.desc("Navigation menu")
        if (!device.hasObject(navigation) && findFresh(By.res("server-url"), 5_000) != null) {
            field("server-url").text = url
            if (username.isNotEmpty() || password.isNotEmpty()) {
                click("Show advanced")
                if (username.isNotEmpty()) field("server-username").text = username
                if (password.isNotEmpty()) field("server-password").text = password
            }
            click("Connect")
        }
        element(navigation)
    }

    protected fun field(tag: String) = reveal(By.res(tag))

    private fun findFresh(selector: BySelector, timeout: Long): UiObject2? {
        if (Build.VERSION.SDK_INT < 34) return device.wait(Until.findObject(selector), timeout)
        // The platform cache can retain a Compose node's previous text or enabled state.
        val automation = instrumentation.uiAutomation
        val deadline = SystemClock.uptimeMillis() + timeout
        do {
            automation.clearCache()
            device.findObject(selector)?.let { return it }
            SystemClock.sleep(150)
        } while (SystemClock.uptimeMillis() < deadline)
        return null
    }

    protected fun element(selector: BySelector): UiObject2 =
        findFresh(selector, 15_000) ?: run {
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
            findFresh(selector, 750)?.let { return it }
            val scroll = device.findObject(By.scrollable(true)) ?: return element(selector)
            if (!scroll.scroll(Direction.DOWN, 0.7f)) return element(selector)
        }
        return element(selector)
    }

    protected fun scrollTo(selector: BySelector, scroller: BySelector, direction: Direction): UiObject2 {
        repeat(12) {
            findFresh(selector, 750)?.let { return it }
            // Compose can move the list without producing the scroll result UiAutomator expects.
            element(scroller).scroll(direction, 0.85f)
        }
        return element(selector)
    }

    protected fun command(name: String, arguments: String = "") {
        prompt.text = if (arguments.isEmpty()) "/$name" else "/$name $arguments"
        clickTarget(By.res("chat-command:$name").clickable(true))
    }

    protected fun send(text: String) {
        val editable = By.res("chat-prompt").enabled(true)
        val typed = By.res("chat-prompt").text(text).enabled(true)
        // The draft composer can be replaced by the session composer after a first send.
        for (attempt in 1..3) {
            try {
                element(editable).text = text
                if (findFresh(typed, 750) != null) break
            } catch (stale: StaleObjectException) {
                if (attempt == 3) throw stale
            }
        }
        element(typed)
        clickTarget(By.desc("Send").clickable(true).enabled(true))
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

    protected fun pauseAndResumeActivity(whileStopped: () -> Unit = {}) {
        val activity = checkNotNull(scenario)
        activity.moveToState(androidx.lifecycle.Lifecycle.State.CREATED)
        try {
            whileStopped()
        } finally {
            activity.moveToState(androidx.lifecycle.Lifecycle.State.RESUMED)
        }
    }

    protected fun back() {
        device.pressBack()
    }

    protected fun <T : Any> withActivity(action: (MainActivity) -> T): T {
        var result: T? = null
        checkNotNull(scenario).onActivity { result = action(it) }
        return checkNotNull(result)
    }

    protected fun pickDownload(filename: String) {
        val file = By.text(filename).pkg(Pattern.compile(".*\\.documentsui"))
        if (!device.wait(Until.hasObject(file), 3_000)) {
            icon("Show roots")
            clickDocumentsRow("Downloads")
        }
        clickDocumentsRow(filename)
        // Some DocumentsUI builds select the row first and return it only after confirmation.
        val confirm = By.res(Pattern.compile(".*\\.documentsui:id/action_menu_select")).enabled(true)
        if (device.wait(Until.hasObject(confirm), 2_000)) clickTarget(confirm)
    }

    private fun clickDocumentsRow(text: String) {
        element(By.text(text).pkg(Pattern.compile(".*\\.documentsui")))
        val deadline = SystemClock.uptimeMillis() + 10_000
        while (SystemClock.uptimeMillis() < deadline) {
            val label = instrumentation.uiAutomation.rootInActiveWindow
                ?.findAccessibilityNodeInfosByText(text)
                ?.firstOrNull { node ->
                    node.text?.toString() == text && node.packageName?.toString()?.endsWith(".documentsui") == true
                }
            val row = generateSequence(label) { it.parent }.firstOrNull { it.isClickable && it.isEnabled }
            if (row?.performAction(AccessibilityNodeInfo.ACTION_CLICK) == true) return
            SystemClock.sleep(100)
        }
        throw AssertionError("DocumentsUI could not select $text")
    }

    protected fun request(
        method: String,
        path: String,
        body: String? = null,
        accepted: Set<Int> = emptySet(),
        endpoint: String = url,
    ): JSONObject {
        val connection = URL("$endpoint$path").openConnection() as HttpURLConnection
        try {
            connection.requestMethod = method
            connection.connectTimeout = 5_000
            connection.readTimeout = 20_000
            if (password.isNotEmpty()) {
                val credentials = "${username.ifEmpty { "opencode" }}:$password"
                val token = Base64.encodeToString(credentials.toByteArray(), Base64.NO_WRAP)
                connection.setRequestProperty("Authorization", "Basic $token")
            }
            if (body != null) {
                connection.doOutput = true
                connection.setRequestProperty("Content-Type", "application/json")
                connection.outputStream.use { it.write(body.toByteArray()) }
            }
            val status = connection.responseCode
            if (accepted.isNotEmpty()) {
                check(status in accepted) { "$method $path returned HTTP $status, expected $accepted" }
                return JSONObject()
            }
            check(status in 200..299) { "$method $path returned HTTP $status" }
            return if (method == "DELETE") JSONObject()
            else connection.inputStream.bufferedReader().use { JSONObject(it.readText()) }
        } catch (error: SocketTimeoutException) {
            throw AssertionError("Timed out on $method $path", error)
        } finally {
            connection.disconnect()
        }
    }

    protected fun report(message: String) {
        instrumentation.sendStatus(0, Bundle().apply { putString("stream", "\n$message\n") })
    }

    protected fun withCleanup(cleanup: () -> Unit, run: () -> Unit) {
        var failure: Throwable? = null
        try {
            run()
        } catch (error: Throwable) {
            failure = error
            throw error
        } finally {
            try {
                cleanup()
            } catch (error: Throwable) {
                if (failure == null) throw error
                failure.addSuppressed(error)
            }
        }
    }
}
