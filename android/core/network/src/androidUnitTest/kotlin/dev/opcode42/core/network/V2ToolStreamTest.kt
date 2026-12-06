package dev.opcode42.core.network

import dev.opcode42.core.model.Opcode42Json
import dev.opcode42.core.model.ToolPart
import dev.opcode42.core.model.ToolStateCompleted
import dev.opcode42.core.model.ToolStatePending
import dev.opcode42.core.model.ToolStateRunning
import dev.opcode42.core.store.AppStore
import java.io.File
import kotlinx.coroutines.runBlocking
import kotlinx.serialization.json.jsonArray
import kotlinx.serialization.json.jsonObject
import kotlinx.serialization.json.jsonPrimitive
import kotlin.test.Test
import kotlin.test.assertEquals
import kotlin.test.assertIs
import kotlin.test.assertNotNull
import kotlin.test.assertNull

class V2ToolStreamTest {
    @Test
    fun releasedShellEventsKeepOnePartThroughSuccessAndProgressReplay() = runBlocking {
        val fixture = generateSequence(File(requireNotNull(System.getProperty("user.dir")))) { it.parentFile }
            .map { File(it, "conformance/rewrite/fixtures/android-native-tool-v2.4.5.json") }
            .first { it.isFile }
        val payloads = Opcode42Json.parseToJsonElement(fixture.readText()).jsonObject.getValue("events").jsonArray
        val frames = payloads.map { assertNotNull(parseV2StreamFrame(it.toString())) }
        val (started, inputEnded, called, progress, succeeded) = frames
        val store = AppStore()
        val connection = Any()
        store.activateConnection(connection)

        fun shellPart(): ToolPart = assertIs<ToolPart>(
            store.state.value.parts.getValue("msg_android_native_tool_assistant").single(),
        ).also { part ->
            assertEquals("shell", part.tool)
            assertEquals("call_event_shell_fixture", part.callID)
        }

        store.dispatchForConnection(connection, assertNotNull(started.event))
        assertIs<ToolStatePending>(shellPart().state)
        assertNull(inputEnded.event)

        store.dispatchForConnection(connection, assertNotNull(called.event))
        val running = assertIs<ToolStateRunning>(shellPart().state)
        val command = "sleep 8; printf 'event fixture tool output\\n'"
        assertEquals(command, running.input?.get("command")?.jsonPrimitive?.content)

        store.dispatchForConnection(connection, assertNotNull(progress.event))
        val progressing = assertIs<ToolStateRunning>(shellPart().state)
        assertEquals("sh_android_native_tool", progressing.metadata?.get("shellID")?.jsonPrimitive?.content)

        store.dispatchForConnection(connection, assertNotNull(succeeded.event))
        val completed = assertIs<ToolStateCompleted>(shellPart().state)
        assertEquals(command, completed.input?.get("command")?.jsonPrimitive?.content)
        assertEquals("event fixture tool output\n", completed.output)
        assertEquals("0", completed.metadata?.get("exit")?.jsonPrimitive?.content)

        store.dispatchForConnection(connection, assertNotNull(progress.event))
        store.dispatchForConnection(connection, assertNotNull(succeeded.event))
        assertEquals(completed, shellPart().state)
    }
}
