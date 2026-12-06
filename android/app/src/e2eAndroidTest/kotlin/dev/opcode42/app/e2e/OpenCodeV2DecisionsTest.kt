package dev.opcode42.app.e2e

import android.content.ClipboardManager
import android.os.SystemClock
import androidx.test.platform.app.InstrumentationRegistry
import androidx.test.uiautomator.By
import androidx.test.uiautomator.Direction
import androidx.test.uiautomator.Until
import org.junit.Assert.assertEquals
import org.junit.Assert.assertFalse
import org.junit.Assert.assertTrue
import org.junit.Test

class OpenCodeV2DecisionsTest : AndroidJourney() {
    private val owner = "ses_android_interactions_owner"
    private val other = "ses_android_interactions_other"
    private val conditional = "frm_android_conditional"
    private val switchForm = "frm_android_switch_pending"
    private val permissionOwner = "ses_android_interactions_permission"
    private val permission = "per_android_fixture_read"
    private val permissionPath = "/api/session/$permissionOwner/permission/$permission"
    private val savedPath = "/api/permission/saved"

    @Test
    fun settlesDecisionsOnTheCorrectEndpointAndHandlesAFormArrivingLive() {
        val secondUrl = checkNotNull(InstrumentationRegistry.getArguments().getString("secondUrl")) {
            "Run via scripts/android-e2e.sh v2-decisions to configure both endpoints"
        }
        connect()
        answerPrimaryForm()
        cancelPrimaryForm()
        assertEquals("pending", formState(owner, conditional, secondUrl).getString("status"))
        val primaryResource = approvePrimaryPermission()
        val secondaryResource = permissionResource(secondUrl)
        assertTrue(primaryResource.endsWith("/primary-review.txt"))
        assertTrue(secondaryResource.endsWith("/secondary-review.txt"))
        element(By.res("form-card:$switchForm"))
        see("Primary pending review")
        assertEquals("pending", formState(permissionOwner, switchForm, url).getString("status"))

        switchToSecondary(secondUrl)
        openSession(owner)
        element(By.res("form-card:$conditional"))
        see("Secondary review preferences")
        see("Choose the secondary review mode.")
        assertFalse(device.hasObject(By.text("Review preferences")))
        formControl("form-cancel").click()
        waitUntilGone("form-card:$conditional")
        assertEquals("cancelled", formState(owner, conditional, secondUrl).getString("status"))
        assertEquals("answered", formState(owner, conditional, url).getString("status"))

        denySecondaryPermission(secondUrl, secondaryResource)
        settleSecondarySwitchForm(secondUrl)
        assertSavedPermission(primaryResource, url)
        report("Switched between identical decision IDs and verified distinct outcomes on each server.")

        settleExternalFormArrivingLive(secondUrl)
    }

    private fun answerPrimaryForm() {
        openSession(owner)
        element(By.res("chat-title").text("Interaction owner"))
        element(By.res("form-card:$conditional"))
        see("Review preferences")
        element(By.res("form-option:mode:custom"))
        assertFalse(
            "The conditional field should be hidden before choosing Custom",
            device.hasObject(By.res("form-field:note")),
        )
        clickTarget(By.res("form-option:mode:custom"))
        formControl("form-field:note", Direction.UP).text = "Local review"
        formControl("form-field:count").text = "2"
        formControl("form-option:notify:false").click()
        formControl("form-option:surfaces:android").click()
        formControl("form-custom:surfaces").text = "desktop"
        formControl("form-submit").click()
        waitUntilGone("form-card:$conditional")

        val state = formState(owner, conditional, url)
        assertEquals("answered", state.getString("status"))
        val answer = state.getJSONObject("answer")
        assertEquals("custom", answer.get("mode"))
        assertEquals("Local review", answer.get("note"))
        assertEquals(2, answer.get("count"))
        assertEquals(false, answer.get("notify"))
        val surfaces = answer.getJSONArray("surfaces")
        assertEquals(listOf("android", "desktop"), List(surfaces.length(), surfaces::getString))
        assertEquals(0, request("GET", "/api/session/$owner/form").getJSONArray("data").length())
        report("Opened the pending form and verified the typed answer on the server.")
    }

    private fun cancelPrimaryForm() {
        val cancellation = "frm_android_cancelled"
        openSession(other)
        element(By.res("chat-title").text("Other session"))
        element(By.res("form-card:$cancellation"))
        clickTarget(By.res("form-cancel").enabled(true))
        waitUntilGone("form-card:$cancellation")
        val cancelled = formState(other, cancellation, url)
        assertEquals("cancelled", cancelled.getString("status"))
        assertEquals(0, request("GET", "/api/session/$other/form").getJSONArray("data").length())
        report("Cancelled the second form through the APK and verified its terminal state.")
    }

    private fun approvePrimaryPermission(): String {
        request("GET", "/api/session/$other/permission/$permission", accepted = setOf(404))
        request(
            "POST", "/api/session/$other/permission/$permission/reply", """{"decision":"always"}""",
            accepted = setOf(404),
        )
        val resource = permissionResource(url)
        assertEquals(0, request("GET", savedPath).getJSONArray("data").length())

        openSession(permissionOwner)
        see(resource)
        clickTarget(By.clickable(true).enabled(true).hasChild(By.text("Always")))
        waitForPermissionSettlement(resource, url)
        assertSavedPermission(resource, url)
        report("The wrong-session reply was rejected and the owning session saved the approval.")
        return resource
    }

    private fun denySecondaryPermission(endpoint: String, resource: String) {
        assertEquals(0, request("GET", savedPath, endpoint = endpoint).getJSONArray("data").length())
        openSession(permissionOwner)
        see(resource)
        assertFalse(device.hasObject(By.textContains("primary-review.txt")))
        clickTarget(By.clickable(true).enabled(true).hasChild(By.text("Deny")))
        see("Send feedback with deny")
        val feedback = "Keep the secondary resource denied."
        element(By.clazz("android.widget.EditText")).text = feedback
        see(feedback)
        clickTarget(By.clickable(true).enabled(true).hasChild(By.text("Send")))
        waitForPermissionSettlement(resource, endpoint)
        assertEquals(0, request("GET", savedPath, endpoint = endpoint).getJSONArray("data").length())
    }

    private fun waitForPermissionSettlement(resource: String, endpoint: String) {
        val deadline = SystemClock.uptimeMillis() + 10_000
        val path = "/api/session/$permissionOwner/permission"
        do {
            val pending = request("GET", path, endpoint = endpoint).getJSONArray("data")
            if ((0 until pending.length()).none { pending.getJSONObject(it).getString("id") == permission }) {
                request("GET", permissionPath, accepted = setOf(404), endpoint = endpoint)
                assertTrue("Permission sheet remained visible", device.wait(Until.gone(By.text(resource)), 10_000))
                return
            }
            SystemClock.sleep(100)
        } while (SystemClock.uptimeMillis() < deadline)
        throw AssertionError("The permission remained pending on the server for $resource")
    }

    private fun permissionResource(endpoint: String): String {
        val pending = request("GET", permissionPath, endpoint = endpoint).getJSONObject("data")
        assertEquals(permission, pending.getString("id"))
        assertEquals(permissionOwner, pending.getString("sessionID"))
        return pending.getJSONArray("resources").getString(0)
    }

    private fun settleSecondarySwitchForm(endpoint: String) {
        element(By.res("form-card:$switchForm"))
        see("Secondary pending review")
        assertFalse(device.hasObject(By.text("Primary pending review")))
        formControl("form-cancel").click()
        waitUntilGone("form-card:$switchForm")
        assertEquals("cancelled", formState(permissionOwner, switchForm, endpoint).getString("status"))
        assertEquals("pending", formState(permissionOwner, switchForm, url).getString("status"))
    }

    private fun assertSavedPermission(resource: String, endpoint: String) {
        val saved = request("GET", savedPath, endpoint = endpoint).getJSONArray("data")
        assertEquals(1, saved.length())
        val approval = saved.getJSONObject(0)
        assertEquals("read", approval.getString("action"))
        assertEquals(resource, approval.getString("resource"))
    }

    private fun switchToSecondary(endpoint: String) {
        settings()
        val section = By.res("settings-section:Servers")
        if (device.hasObject(section)) clickTarget(section)
        click("Add Server")
        field("server-url").text = endpoint
        field("server-password").text = password
        field("server-name").text = "Secondary decisions endpoint"
        clickTarget(By.res("add-server-submit"))
        see("Secondary decisions endpoint")
        clickTarget(By.res("server-menu:$endpoint"))
        click("Set as active")
        element(By.res("chat-title").text("New session"))
    }

    private fun settleExternalFormArrivingLive(endpoint: String) {
        val id = "frm_android_live_external"
        val link = "https://forms.example.invalid/android-review"
        element(By.res("chat-title").text("Permission owner (secondary)"))
        assertFalse(device.hasObject(By.res("form-card:$id")))
        val created = request(
            "POST", "/api/session/$permissionOwner/form",
            """{
                "id":"$id", "title":"Live external review",
                "fields":[{"key":"review", "type":"external", "title":"Review link", "url":"$link"}]
            }""".trimIndent(),
            endpoint = endpoint,
        ).getJSONObject("data")
        assertEquals(id, created.getString("id"))
        element(By.res("form-card:$id"))
        see("Live external review")
        element(By.res("form-option:review:true").enabled(false))
        formControl("form-copy:review").click()
        formControl("form-option:review:true").click()
        val context = InstrumentationRegistry.getInstrumentation().targetContext
        val clipboard = context.getSystemService(ClipboardManager::class.java)
        assertEquals(link, clipboard?.primaryClip?.getItemAt(0)?.text?.toString())
        formControl("form-submit").click()
        waitUntilGone("form-card:$id")
        val state = formState(permissionOwner, id, endpoint)
        assertEquals("answered", state.getString("status"))
        assertEquals(true, state.getJSONObject("answer").get("review"))
        report("Received a new form on the live event stream and verified the copied link and saved acknowledgment.")
    }

    private fun formState(session: String, id: String, endpoint: String) =
        request("GET", "/api/session/$session/form/$id", endpoint = endpoint)
            .getJSONObject("data").getJSONObject("state")

    private fun openSession(id: String) {
        openRail()
        clickTarget(By.res("session-row:$id"))
    }

    private fun formControl(tag: String, direction: Direction = Direction.DOWN) =
        scrollTo(By.res(tag).enabled(true), By.res("chat-transcript"), direction)

    private fun waitUntilGone(tag: String) {
        assertTrue("$tag remained visible after the decision", device.wait(Until.gone(By.res(tag)), 10_000))
    }
}
