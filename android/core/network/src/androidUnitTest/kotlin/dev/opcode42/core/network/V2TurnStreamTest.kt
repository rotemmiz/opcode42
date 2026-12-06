package dev.opcode42.core.network

import dev.opcode42.core.model.AppEvent
import dev.opcode42.core.model.Opcode42Json
import dev.opcode42.core.model.TextPart
import dev.opcode42.core.store.AppStore
import kotlinx.coroutines.runBlocking
import kotlinx.serialization.json.jsonArray
import kotlinx.serialization.json.jsonObject
import java.io.File
import kotlin.test.Test
import kotlin.test.assertEquals
import kotlin.test.assertNotNull
import kotlin.test.assertTrue

class V2TurnStreamTest {
    @Test
    fun capturedNativeStreamRendersDeltasAndFinishesTheSession() = runBlocking {
        val fixture = generateSequence(File(requireNotNull(System.getProperty("user.dir")))) { it.parentFile }
            .map { File(it, "conformance/rewrite/fixtures/android-stream-v2.4.5.json") }
            .first { it.isFile }
        val input = Opcode42Json.parseToJsonElement(fixture.readText()).jsonObject.getValue("events").jsonArray
        val frames = input.map { assertNotNull(parseV2StreamFrame(it.toString())) }
        assertTrue(frames.first().connected)

        val store = AppStore()
        val generation = Any()
        store.activateConnection(generation)
        val session = "ses_android_stream"
        val assistant = "msg_android_assistant"
        val rendered = mutableListOf<String>()

        frames.mapNotNull { it.event }.forEach { event ->
            store.dispatchForConnection(generation, event)
            when (event) {
                is AppEvent.SessionStatus -> assertEquals("running", store.state.value.sessionStatus[session])
                is AppEvent.V2TranscriptText -> if (event.append) {
                    val text = store.state.value.parts.getValue(assistant).single() as TextPart
                    rendered.add(text.text)
                }
                else -> Unit
            }
        }

        assertEquals(listOf("scripted ", "scripted turn ", "scripted turn complete"), rendered)
        assertEquals("scripted turn complete", (store.state.value.parts.getValue(assistant).single() as TextPart).text)
        val messages = store.state.value.messages.getValue(session)
        assertEquals("fixture", messages.single { it.role == "assistant" }.providerID)
        assertEquals(listOf("msg_android_prompt", assistant), messages.map { it.id })
        assertTrue(store.state.value.inbox[session].isNullOrEmpty())
        assertEquals("idle", store.state.value.sessionStatus[session])
        assertEquals(1L, store.state.value.completedTurns[session])
    }
}
