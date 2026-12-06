package dev.opcode42.feature.notifications

import java.io.File
import java.math.BigInteger
import java.security.AlgorithmParameters
import java.security.KeyFactory
import java.security.KeyPairGenerator
import java.security.spec.ECGenParameterSpec
import java.security.spec.ECParameterSpec
import java.security.spec.ECPrivateKeySpec
import java.util.Base64
import javax.crypto.Cipher
import javax.crypto.spec.GCMParameterSpec
import javax.crypto.spec.SecretKeySpec
import kotlinx.serialization.json.Json
import kotlinx.serialization.json.JsonObject
import kotlinx.serialization.json.jsonArray
import kotlinx.serialization.json.jsonObject
import kotlinx.serialization.json.jsonPrimitive
import org.junit.Assert.assertEquals
import org.junit.Assert.assertNotEquals
import org.junit.Assert.assertNull
import org.junit.Assert.assertThrows
import org.junit.Assert.assertTrue
import org.junit.Test

class V2PushCryptoTest {
    private val capture by lazy {
        val fixture = generateSequence(File(requireNotNull(System.getProperty("user.dir")))) { it.parentFile }
            .map { File(it, "conformance/rewrite/fixtures/android-push-v2.4.5.json") }
            .first { it.isFile }
        Json.parseToJsonElement(fixture.readText()).jsonObject
    }
    private val relay by lazy { capture.getValue("relay").jsonObject }
    private val id by lazy { relay.string("deviceID") }
    private val key by lazy {
        val algorithm = AlgorithmParameters.getInstance("EC").apply { init(ECGenParameterSpec("secp256r1")) }
        val scalar = BigInteger(relay.string("phoneTestPrivateScalar"))
        val phone = KeyFactory.getInstance("EC").generatePrivate(
            ECPrivateKeySpec(scalar, algorithm.getParameterSpec(ECParameterSpec::class.java)),
        )
        V2PushCrypto.deriveKey(phone, relay.string("serverPublicKey"), id)
    }

    @Test fun decryptsTheReleasedPermissionCallback() {
        val fixture = relay.getValue("notification").jsonObject
        val expected = fixture.getValue("decrypted").jsonObject
        val result = V2PushCrypto.decrypt(fixture.box(), id, key) as V2PushEnvelope.Notification

        assertEquals(expected.string("id"), result.id)
        assertEquals(expected.string("type"), result.type)
        assertEquals(expected.string("time").toLong(), result.time)
        assertEquals(expected.string("sessionID"), result.sessionId)
        assertEquals(expected.string("directory"), result.directory)
        assertEquals(expected.string("title"), result.title)
        assertEquals(expected.string("body"), result.body)
        assertEquals(expected.getValue("data").jsonObject, result.data)
        assertTrue(result.attention)
    }

    @Test fun decryptsTheReleasedSilentClearCallback() {
        val fixture = relay.getValue("clear").jsonObject
        val expected = fixture.getValue("decrypted").jsonObject
        assertTrue(fixture.getValue("body").jsonObject.string("silent").toBoolean())
        assertEquals(
            V2PushEnvelope.Clear(
                expected.getValue("ids").jsonArray.map { it.jsonPrimitive.content },
                expected.string("time").toLong(),
            ),
            V2PushCrypto.decrypt(fixture.box(), id, key),
        )
    }

    @Test fun rejectsWrongKeyWrongDeviceAndTamperedCiphertext() {
        val box = relay.getValue("notification").jsonObject.box()
        val wrongKey = key.copyOf().apply { this[0] = (this[0].toInt() xor 1).toByte() }
        val otherId = id.replaceFirst("1", "2")
        assertNotEquals(id, otherId)
        assertNull(V2PushCrypto.decrypt(box, id, wrongKey))
        assertNull(V2PushCrypto.decrypt(box, otherId, key))
        assertNull(V2PushCrypto.decrypt(box, "invalid-device-id", key))

        val raw = Base64.getDecoder().decode(box)
        // Cover nonce, ciphertext, and authentication tag modifications.
        for (position in listOf(0, 12, raw.lastIndex)) {
            val tampered = raw.copyOf().apply { this[position] = (this[position].toInt() xor 1).toByte() }
            assertNull(V2PushCrypto.decrypt(Base64.getEncoder().encodeToString(tampered), id, key))
        }
    }

    @Test fun rejectsOverlongMalformedAndUnsupportedEnvelopes() {
        val overlong = seal("""{"v":1,"type":"clear","time":0,"ids":["${"a".repeat(3500)}"]}""")
        assertTrue(overlong.length > V2PushCrypto.MAX_BOX_BASE64_LENGTH)
        assertNull(V2PushCrypto.decrypt(overlong, id, key))
        assertNull(V2PushCrypto.decrypt("not base64", id, key))
        assertNull(V2PushCrypto.decrypt("AA==", id, key))
        assertNull(V2PushCrypto.decrypt(seal("{}"), id, key))
        assertNull(V2PushCrypto.decrypt(seal("""{"v":2,"type":"clear","time":0,"ids":["id"]}"""), id, key))
        assertNull(V2PushCrypto.decrypt(seal("""{"v":1,"type":"clear","time":0,"ids":[123]}"""), id, key))
    }

    @Test fun supportsNotificationsWithoutATrimmedDirectory() {
        val encoded = seal(
            """{"v":1,"type":"turn","id":"ses_example","time":1,"sessionID":"ses_example",
                "title":"Example","body":"Finished","data":{"truncated":true}}""",
        )
        val decoded = V2PushCrypto.decrypt(encoded, id, key) as V2PushEnvelope.Notification
        assertEquals("ses_example", decoded.sessionId)
        assertNull(decoded.directory)
    }

    @Test fun encodesNativeSec1P256AndDerivesTheSameKeyOnBothSides() {
        val generator = KeyPairGenerator.getInstance("EC").apply { initialize(ECGenParameterSpec("secp256r1")) }
        val phone = generator.generateKeyPair()
        val server = generator.generateKeyPair()
        val supplied = V2PushCrypto.publicKeyBase64(phone.public)
        val sec1 = Base64.getDecoder().decode(supplied)
        assertEquals(65, sec1.size)
        assertEquals(4, sec1[0].toInt())
        val shared = V2PushCrypto.deriveKey(phone.private, V2PushCrypto.publicKeyBase64(server.public), id)
        assertEquals(32, shared.size)
        assertTrue(shared.contentEquals(V2PushCrypto.deriveKey(server.private, supplied, id)))
        assertThrows(IllegalArgumentException::class.java) {
            V2PushCrypto.deriveKey(server.private, "AA==", id)
        }
        val otherCurve = KeyPairGenerator.getInstance("EC").apply { initialize(ECGenParameterSpec("secp384r1")) }
        assertThrows(IllegalArgumentException::class.java) {
            V2PushCrypto.publicKeyBase64(otherCurve.generateKeyPair().public)
        }
    }

    private fun seal(plaintext: String): String {
        val nonce = ByteArray(12)
        val encrypted = Cipher.getInstance("AES/GCM/NoPadding").run {
            init(Cipher.ENCRYPT_MODE, SecretKeySpec(key, "AES"), GCMParameterSpec(128, nonce))
            updateAAD("OpenCode mobile notifications v2:$id".encodeToByteArray())
            doFinal(plaintext.encodeToByteArray())
        }
        return Base64.getEncoder().encodeToString(nonce + encrypted)
    }

    private fun JsonObject.box(): String = getValue("body").jsonObject.string("box")
    private fun JsonObject.string(key: String): String = getValue(key).jsonPrimitive.content
}
