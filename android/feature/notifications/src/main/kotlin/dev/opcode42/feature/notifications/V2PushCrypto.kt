package dev.opcode42.feature.notifications

import java.math.BigInteger
import java.nio.charset.CharacterCodingException
import java.security.AlgorithmParameters
import java.security.GeneralSecurityException
import java.security.KeyFactory
import java.security.PrivateKey
import java.security.PublicKey
import java.security.interfaces.ECPublicKey
import java.security.spec.ECGenParameterSpec
import java.security.spec.ECParameterSpec
import java.security.spec.ECPoint
import java.security.spec.ECPublicKeySpec
import java.util.Base64
import javax.crypto.Cipher
import javax.crypto.KeyAgreement
import javax.crypto.Mac
import javax.crypto.spec.GCMParameterSpec
import javax.crypto.spec.SecretKeySpec
import kotlinx.serialization.json.Json
import kotlinx.serialization.json.JsonArray
import kotlinx.serialization.json.JsonElement
import kotlinx.serialization.json.JsonObject
import kotlinx.serialization.json.JsonPrimitive
import kotlinx.serialization.json.booleanOrNull
import kotlinx.serialization.json.longOrNull

sealed interface V2PushEnvelope {
    data class Notification(
        val id: String,
        val type: String,
        val time: Long,
        val sessionId: String,
        val directory: String?,
        val title: String,
        val body: String,
        val attention: Boolean,
        val data: JsonObject?,
    ) : V2PushEnvelope

    data class Clear(val ids: List<String>, val time: Long) : V2PushEnvelope
}

/** Key binding and authenticated callback decoding for the released OpenCode V2 push protocol. */
object V2PushCrypto {
    const val MAX_BOX_BASE64_LENGTH = 4096

    private const val context = "OpenCode mobile notifications v2"
    private const val coordinateBytes = 32
    private const val pointBytes = 1 + 2 * coordinateBytes
    private const val nonceBytes = 12
    private const val tagBytes = 16
    private const val tagBits = tagBytes * 8
    private const val keyBytes = 32
    private val uuidPattern = Regex("[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}")
    private val p256: ECParameterSpec by lazy {
        AlgorithmParameters.getInstance("EC").run {
            init(ECGenParameterSpec("secp256r1"))
            getParameterSpec(ECParameterSpec::class.java)
        }
    }

    fun publicKeyBase64(publicKey: PublicKey): String {
        val ec = publicKey as? ECPublicKey ?: throw IllegalArgumentException("Expected a P-256 public key.")
        val params = ec.params
        require(
            params.curve == p256.curve && params.generator == p256.generator &&
                params.order == p256.order && params.cofactor == p256.cofactor,
        ) { "Expected a P-256 public key." }
        val x = ec.w.affineX.toCoordinate()
        val y = ec.w.affineY.toCoordinate()
        return Base64.getEncoder().encodeToString(byteArrayOf(4) + x + y)
    }

    fun deriveKey(privateKey: PrivateKey, serverPublicKey: String, deviceId: String): ByteArray {
        require(uuidPattern.matches(deviceId)) { "Expected a lowercase canonical device UUID." }
        val remoteKey = decodePublicKey(serverPublicKey)
        val shared = KeyAgreement.getInstance("ECDH").run {
            init(privateKey)
            doPhase(remoteKey, true)
            generateSecret()
        }
        try {
            val prk = hmacSha256(deviceId.encodeToByteArray(), shared)
            try {
                // HKDF needs one expand block for a 32-byte SHA-256 key.
                return hmacSha256(prk, context.encodeToByteArray() + byteArrayOf(1))
            } finally {
                prk.fill(0)
            }
        } finally {
            shared.fill(0)
        }
    }

    fun decrypt(boxBase64: String, deviceId: String, key: ByteArray): V2PushEnvelope? {
        if (boxBase64.length !in 1..MAX_BOX_BASE64_LENGTH || key.size != keyBytes || !uuidPattern.matches(deviceId)) {
            return null
        }
        return try {
            val box = Base64.getDecoder().decode(boxBase64)
            if (box.size <= nonceBytes + tagBytes) return null
            val plaintext = Cipher.getInstance("AES/GCM/NoPadding").run {
                init(Cipher.DECRYPT_MODE, SecretKeySpec(key, "AES"), GCMParameterSpec(tagBits, box, 0, nonceBytes))
                updateAAD("$context:$deviceId".encodeToByteArray())
                doFinal(box, nonceBytes, box.size - nonceBytes)
            }
            try {
                val json = Json.parseToJsonElement(plaintext.decodeToString(throwOnInvalidSequence = true))
                (json as? JsonObject)?.toEnvelope()
            } finally {
                plaintext.fill(0)
            }
        } catch (_: GeneralSecurityException) {
            null
        } catch (_: IllegalArgumentException) {
            null
        } catch (_: CharacterCodingException) {
            null
        }
    }

    private fun decodePublicKey(encoded: String): PublicKey {
        require(encoded.length == 88) { "Expected a base64 uncompressed P-256 public key." }
        val point = Base64.getDecoder().decode(encoded)
        require(
            point.size == pointBytes && point.first().toInt() == 4 &&
                Base64.getEncoder().encodeToString(point) == encoded,
        ) { "Expected a base64 uncompressed P-256 public key." }
        val x = BigInteger(1, point.copyOfRange(1, 1 + coordinateBytes))
        val y = BigInteger(1, point.copyOfRange(1 + coordinateBytes, pointBytes))
        return KeyFactory.getInstance("EC").generatePublic(ECPublicKeySpec(ECPoint(x, y), p256))
    }

    private fun BigInteger.toCoordinate(): ByteArray {
        require(signum() >= 0 && bitLength() <= coordinateBytes * 8) { "Invalid P-256 public key coordinate." }
        val bytes = toByteArray()
        val start = (bytes.size - coordinateBytes).coerceAtLeast(0)
        val significant = bytes.size - start
        return ByteArray(coordinateBytes).also { bytes.copyInto(it, coordinateBytes - significant, start) }
    }

    private fun hmacSha256(key: ByteArray, bytes: ByteArray): ByteArray =
        Mac.getInstance("HmacSHA256").run {
            init(SecretKeySpec(key, algorithm))
            doFinal(bytes)
        }

    private fun JsonObject.toEnvelope(): V2PushEnvelope? {
        if (this["v"].numberOrNull() != 1L) return null
        val type = this["type"].stringOrNull()?.takeIf(String::isNotBlank) ?: return null
        val time = this["time"].numberOrNull()?.takeIf { it >= 0 } ?: return null
        if (type == "clear") {
            val entries = this["ids"] as? JsonArray ?: return null
            val ids = entries.map { it.stringOrNull()?.takeIf(String::isNotBlank) ?: return null }
            return V2PushEnvelope.Clear(ids, time)
        }
        return V2PushEnvelope.Notification(
            id = this["id"].stringOrNull()?.takeIf(String::isNotBlank) ?: return null,
            type = type,
            time = time,
            sessionId = this["sessionID"].stringOrNull()?.takeIf { it.startsWith("ses") } ?: return null,
            directory = this["directory"].stringOrNull(),
            title = this["title"].stringOrNull() ?: return null,
            body = this["body"].stringOrNull() ?: return null,
            attention = (this["attention"] as? JsonPrimitive)?.takeUnless { it.isString }?.booleanOrNull == true,
            data = this["data"] as? JsonObject,
        )
    }

    private fun JsonElement?.stringOrNull(): String? =
        (this as? JsonPrimitive)?.takeIf { it.isString }?.content

    private fun JsonElement?.numberOrNull(): Long? =
        (this as? JsonPrimitive)?.takeUnless { it.isString }?.longOrNull
}
