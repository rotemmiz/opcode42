package dev.opcode42.core.sdk

import dev.opcode42.core.model.FilePartInput
import dev.opcode42.core.model.Opcode42Json
import dev.opcode42.core.model.PromptDelivery
import kotlinx.serialization.json.jsonArray
import kotlinx.serialization.json.jsonObject
import kotlinx.serialization.json.jsonPrimitive
import org.junit.Assert.assertEquals
import org.junit.Assert.assertFalse
import org.junit.Test
import java.io.File

class V2PromptWireTest {
    @Test fun decodesTheSameAdmissionIdAcrossTheCapturedQueueRetry() {
        val fixture = generateSequence(File(requireNotNull(System.getProperty("user.dir")))) { it.parentFile }
            .map { File(it, "conformance/rewrite/fixtures/android-stream-v2.4.5.json") }
            .first { it.isFile }
        val records = Opcode42Json.parseToJsonElement(fixture.readText()).jsonObject.getValue("http").jsonArray
        val queueReplies = records.map { it.jsonObject }.filter {
            it["name"]?.jsonPrimitive?.content in setOf("queue", "queue-retry")
        }.map { decodeV2InboxItem(it.getValue("body").jsonObject.getValue("data")) }

        assertEquals(2, queueReplies.size)
        assertEquals(queueReplies.first(), queueReplies.last())
        assertEquals(PromptDelivery.Queue, queueReplies.first().delivery)
        assertEquals("msg_android_queued", queueReplies.first().id)
    }

    @Test fun encodesV2AttachmentAsUriAndRetainsExplicitDelivery() {
        val uri = "data:text/plain;base64,T2t="
        val payload = encodeV2Prompt(
            "msg_example", "", listOf(FilePartInput("text/plain", uri)), PromptDelivery.Queue, false,
        )
        assertEquals("msg_example", payload.string("id"))
        assertEquals("", payload.string("text"))
        assertEquals("queue", payload.string("delivery"))
        assertEquals("false", payload.getValue("resume").jsonPrimitive.content)
        assertEquals(uri, payload.getValue("files").jsonArray.single().jsonObject.string("uri"))
        assertFalse("parts" in payload)
    }
}
