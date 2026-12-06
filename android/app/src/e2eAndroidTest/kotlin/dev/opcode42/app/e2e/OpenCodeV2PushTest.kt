package dev.opcode42.app.e2e

import android.Manifest
import android.app.Notification
import android.app.NotificationManager
import android.content.ComponentName
import android.content.Context
import android.content.Intent
import android.os.Build
import android.os.Bundle
import android.os.SystemClock
import androidx.test.platform.app.InstrumentationRegistry
import androidx.test.runner.lifecycle.ActivityLifecycleMonitorRegistry
import androidx.test.runner.lifecycle.Stage
import androidx.test.uiautomator.By
import dev.opcode42.app.MainActivity
import dev.opcode42.feature.notifications.PushIdentityStore
import dev.opcode42.feature.notifications.PushLocalDevice
import dev.opcode42.feature.notifications.PushRegistrationRecord
import dev.opcode42.feature.notifications.V2PushCrypto
import dev.opcode42.feature.notifications.V2PushDelivery
import java.math.BigInteger
import java.security.AlgorithmParameters
import java.security.KeyFactory
import java.security.KeyPair
import java.security.SecureRandom
import java.security.spec.ECGenParameterSpec
import java.security.spec.ECParameterSpec
import java.security.spec.ECPoint
import java.security.spec.ECPrivateKeySpec
import java.security.spec.ECPublicKeySpec
import java.util.Base64
import javax.crypto.Cipher
import javax.crypto.spec.GCMParameterSpec
import javax.crypto.spec.SecretKeySpec
import kotlinx.coroutines.runBlocking
import org.json.JSONObject
import org.junit.Assert.assertEquals
import org.junit.Assert.assertFalse
import org.junit.Assert.assertTrue
import org.junit.Test

class OpenCodeV2PushTest : AndroidJourney() {
    override fun startMainActivity(): AutoCloseable {
        // ActivityScenario tracks the launcher Intent. A real notification replaces that Intent.
        val instrumentation = InstrumentationRegistry.getInstrumentation()
        val launch = Intent.makeMainActivity(ComponentName(instrumentation.targetContext, MainActivity::class.java))
            .addFlags(Intent.FLAG_ACTIVITY_NEW_TASK)
        val activity = instrumentation.startActivitySync(launch)
        return AutoCloseable {
            instrumentation.runOnMainSync {
                if (!activity.isFinishing && !activity.isDestroyed) activity.finish()
            }
            instrumentation.waitForIdleSync()
        }
    }

    @Test
    fun routesTheCapturedNotificationResetsHistoryAndSuppressesClearedReplays() {
        val instrumentation = InstrumentationRegistry.getInstrumentation()
        val args = InstrumentationRegistry.getArguments()
        val secondaryUrl = checkNotNull(args.getString("secondUrl"))
        val fixture = JSONObject(
            String(Base64.getDecoder().decode(checkNotNull(args.getString("pushFixture"))), Charsets.UTF_8),
        )
        val incoming = fixture.getJSONObject("notification")
        val clear = fixture.getJSONObject("clear")
        val message = incoming.getJSONObject("decrypted")
        val sessionId = message.getString("sessionID")
        val notificationId = message.getString("id")
        val deviceId = fixture.getString("deviceID")
        val context = instrumentation.targetContext.applicationContext

        connect()
        saveAndActivateSecondary(secondaryUrl)
        openRail()
        clickTarget(By.res("session-row:$sessionId"))
        element(By.res("chat-title").text("Secondary V2 push transcript"))
        see("Secondary push transcript content")

        if (Build.VERSION.SDK_INT >= 33) {
            instrumentation.uiAutomation.grantRuntimePermission(context.packageName, Manifest.permission.POST_NOTIFICATIONS)
        }
        val local = PushLocalDevice(url, deviceId, fixture.phoneKeyPair())
        val record = PushRegistrationRecord(
            local, fixture.getString("serverPublicKey"), System.currentTimeMillis() + 3_600_000, "0".repeat(64),
        )
        val identities = CapturedPushIdentity(record)
        val delivery = V2PushDelivery(context, identities)

        // Replace only the resumed test activity's registration source. PendingIntent onNewIntent
        // still enters MainActivity's production verifier and navigation.
        instrumentation.runOnMainSync {
            ActivityLifecycleMonitorRegistry.getInstance().getActivitiesInStage(Stage.RESUMED)
                .filterIsInstance<MainActivity>().single().pushDelivery = delivery
        }
        val notifications = context.getSystemService(Context.NOTIFICATION_SERVICE) as NotificationManager
        val tag = "$deviceId:$notificationId"
        val box = incoming.getJSONObject("body").getString("box")
        val clearBox = clear.getJSONObject("body").getString("box")
        try {
            runBlocking { delivery.receive(deviceId, box) }
            val posted = awaitNotification(notifications, tag, present = true)!!
            assertEquals(message.getString("title"), posted.extras.getCharSequence(Notification.EXTRA_TITLE)?.toString())
            assertEquals(message.getString("body"), posted.extras.getCharSequence(Notification.EXTRA_TEXT)?.toString())

            // Deliver the platform notification's actual intent through the system shade.
            device.pressHome()
            assertTrue("Couldn't open Android's notification shade", device.openNotification())
            clickTarget(By.text(message.getString("title")))
            element(By.res("chat-title").text("Primary V2 push transcript"))
            see("Primary push transcript content")
            assertFalse(device.hasObject(By.text("Secondary push transcript content")))

            back()
            element(By.res("chat-title").text("New session"))
            assertFalse(device.hasObject(By.text("Secondary push transcript content")))
            instrumentation.runOnMainSync {
                val activity = ActivityLifecycleMonitorRegistry.getInstance().getActivitiesInStage(Stage.RESUMED)
                    .filterIsInstance<MainActivity>().single()
                assertEquals(url, activity.serverConnections.active?.url)
            }

            // A tap auto-cancels the item. The exact duplicate must leave the shade clear.
            awaitNotification(notifications, tag, present = false)
            runBlocking { delivery.receive(deviceId, box) }
            assertStaysCleared(notifications, tag)

            // Show a newer update for the same native notification before applying the real clear.
            val updated = message.getLong("time") + 1
            check(updated < clear.getJSONObject("decrypted").getLong("time"))
            val newerBox = sealTestUpdate(record, JSONObject(message.toString()).put("time", updated))
            runBlocking { delivery.receive(deviceId, newerBox) }
            awaitNotification(notifications, tag, present = true)
            runBlocking { delivery.receive(deviceId, clearBox) }
            awaitNotification(notifications, tag, present = false)

            val recreated = V2PushDelivery(context, identities)
            for (replay in listOf(box, newerBox, clearBox)) {
                runBlocking { recreated.receive(deviceId, replay) }
                assertStaysCleared(notifications, tag)
            }
            instrumentation.sendStatus(0, Bundle().apply {
                putString("stream", "\nCaptured callback posted, routed across servers, reset Back, and cleared without replay.\n")
            })
        } finally {
            notifications.cancelAll()
        }
    }

    private fun saveAndActivateSecondary(endpoint: String) {
        settings()
        val serverSection = By.res("settings-section:Servers")
        if (device.hasObject(serverSection)) clickTarget(serverSection)
        click("Add Server")
        field("server-url").text = endpoint
        field("server-password").text = password
        field("server-name").text = "Secondary push endpoint"
        clickTarget(By.res("add-server-submit"))
        see("Secondary push endpoint")
        clickTarget(By.res("server-menu:$endpoint"))
        click("Set as active")
        element(By.res("chat-title").text("New session"))
    }

    private fun awaitNotification(manager: NotificationManager, tag: String, present: Boolean): Notification? {
        val deadline = SystemClock.uptimeMillis() + 5_000
        do {
            val active = manager.activeNotifications.firstOrNull { it.tag == tag }?.notification
            if (present == (active != null)) return active
            SystemClock.sleep(100)
        } while (SystemClock.uptimeMillis() < deadline)
        throw AssertionError("Expected $tag to be ${if (present) "posted" else "cleared"}")
    }

    private fun assertStaysCleared(manager: NotificationManager, tag: String) {
        val deadline = SystemClock.uptimeMillis() + 1_000
        do {
            assertFalse("A replay reposted the cleared notification", manager.activeNotifications.any { it.tag == tag })
            SystemClock.sleep(100)
        } while (SystemClock.uptimeMillis() < deadline)
    }

    private fun sealTestUpdate(record: PushRegistrationRecord, payload: JSONObject): String {
        val secret = V2PushCrypto.deriveKey(record.keyPair.private, record.serverPublicKey, record.deviceId)
        try {
            val nonce = ByteArray(12).also(SecureRandom()::nextBytes)
            val ciphertext = Cipher.getInstance("AES/GCM/NoPadding").run {
                init(Cipher.ENCRYPT_MODE, SecretKeySpec(secret, "AES"), GCMParameterSpec(128, nonce))
                updateAAD("OpenCode mobile notifications v2:${record.deviceId}".toByteArray())
                doFinal(payload.toString().toByteArray())
            }
            return Base64.getEncoder().encodeToString(nonce + ciphertext)
        } finally {
            secret.fill(0)
        }
    }

    private fun JSONObject.phoneKeyPair(): KeyPair {
        val parameters = AlgorithmParameters.getInstance("EC").run {
            init(ECGenParameterSpec("secp256r1"))
            getParameterSpec(ECParameterSpec::class.java)
        }
        val factory = KeyFactory.getInstance("EC")
        val point = Base64.getDecoder().decode(getString("phonePublicKey"))
        val x = BigInteger(1, point.copyOfRange(1, 33))
        val y = BigInteger(1, point.copyOfRange(33, 65))
        val public = factory.generatePublic(ECPublicKeySpec(ECPoint(x, y), parameters))
        val private = factory.generatePrivate(ECPrivateKeySpec(BigInteger(getString("phoneTestPrivateScalar")), parameters))
        return KeyPair(public, private)
    }

    private class CapturedPushIdentity(private val record: PushRegistrationRecord) : PushIdentityStore {
        override suspend fun getOrCreate(serverKey: String): PushLocalDevice =
            checkNotNull(registered(serverKey)).device

        override suspend fun registered(serverKey: String): PushRegistrationRecord? =
            record.takeIf { it.serverKey == serverKey }

        override suspend fun registeredDevice(deviceId: String): PushRegistrationRecord? =
            record.takeIf { it.deviceId == deviceId }

        override suspend fun setRegistration(serverKey: String, serverPublicKey: String, expiresAt: Long, tokenDigest: String) =
            error("The captured notification must not need a new registration.")

        override suspend fun clearRegistration(serverKey: String) =
            error("The captured notification must not remove its registration.")
    }
}
