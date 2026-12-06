package dev.opcode42.core.network

import dev.opcode42.core.model.Opcode42Json
import dev.opcode42.core.store.AppStore
import java.io.File
import kotlinx.coroutines.runBlocking
import kotlinx.serialization.json.jsonArray
import kotlinx.serialization.json.jsonObject
import kotlin.test.Test
import kotlin.test.assertEquals
import kotlin.test.assertNotNull
import kotlin.test.assertNull
import kotlin.test.assertTrue

class V2DecisionStreamTest {
    @Test
    fun ignoresLegacyDecisionEnvelopes() {
        assertNull(parseV2StreamFrame(
            """{"id":"evt_old","type":"question.asked","properties":{"id":"qst_old","sessionID":"ses_old"}}""",
        ))
        assertNull(parseV2StreamFrame(
            """{"payload":{"id":"evt_old","type":"permission.asked","properties":{"id":"per_old","sessionID":"ses_old"}}}""",
        ))
    }

    @Test
    fun releasedEventsOpenAndSettleDecisionsForTheirOwner() = runBlocking {
        val fixture = generateSequence(File(requireNotNull(System.getProperty("user.dir")))) { it.parentFile }
            .map { File(it, "conformance/rewrite/fixtures/android-interactions-v2.4.5.json") }
            .first { it.isFile }
        val input = Opcode42Json.parseToJsonElement(fixture.readText()).jsonObject.getValue("events").jsonArray
        val frames = input.map { assertNotNull(parseV2StreamFrame(it.toString())) }
        assertTrue(frames.first().connected)
        assertEquals(7, frames.size)

        val store = AppStore()
        val identity = Any()
        val session = "ses_android_interactions_owner"
        store.activateConnection(identity)
        val observed = frames.drop(1).map { frame ->
            store.dispatchForConnection(identity, assertNotNull(frame.event))
            val state = store.state.value
            state.forms[session].orEmpty().map { it.id } to state.permissions[session].orEmpty().map { it.id }
        }

        assertEquals(
            listOf(
                listOf("frm_android_conditional") to emptyList(),
                emptyList<String>() to emptyList(),
                listOf("frm_android_cancelled") to emptyList(),
                emptyList<String>() to emptyList(),
                emptyList<String>() to listOf("per_android_fixture_read"),
                emptyList<String>() to emptyList(),
            ),
            observed,
        )
    }
}
