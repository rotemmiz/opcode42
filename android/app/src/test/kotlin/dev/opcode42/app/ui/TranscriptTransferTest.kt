package dev.opcode42.app.ui

import java.io.IOException
import kotlinx.serialization.json.JsonPrimitive
import org.junit.Assert.assertEquals
import org.junit.Assert.assertThrows
import org.junit.Test

class TranscriptTransferTest {
    @Test
    fun readsUtf8JsonWithoutDroppingUnknownFields() {
        val source = "\uFEFF{\"future\":\"λ\"}".byteInputStream()

        assertEquals(JsonPrimitive("λ"), source.readTranscriptJson()["future"])
    }

    @Test
    fun rejectsMalformedOrNonObjectDocuments() {
        for (source in listOf("{", "[]")) {
            val error = assertThrows(IOException::class.java) { source.byteInputStream().readTranscriptJson() }
            assertEquals("Choose a valid JSON transcript.", error.message)
        }
    }

    @Test
    fun rejectsOversizedStreamsBeforeParsing() {
        val source = ByteArray(MAX_TRANSCRIPT_BYTES + 1).inputStream()

        val error = assertThrows(IOException::class.java) { source.readTranscriptJson() }
        assertEquals("Transcript files must be 10 MiB or smaller.", error.message)
        assertEquals(0, source.available())
    }
}
