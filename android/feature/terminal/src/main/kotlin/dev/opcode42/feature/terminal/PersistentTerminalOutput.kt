package dev.opcode42.feature.terminal

import dev.opcode42.core.sdk.TerminalEmulator
import dev.opcode42.core.sdk.V2PersistentPtyReplay
import java.nio.ByteBuffer
import java.nio.CharBuffer
import java.nio.charset.CodingErrorAction

/** Keeps incomplete UTF-8 sequences while applied byte offsets advance with each frame. */
internal class PersistentTerminalOutput {
    private val emulator = TerminalEmulator()
    private val utf8 = Charsets.UTF_8.newDecoder()
        .onMalformedInput(CodingErrorAction.REPLACE)
        .onUnmappableCharacter(CodingErrorAction.REPLACE)
    private var pending = ByteArray(0)

    var nextOffset: Long? = null
        private set

    fun lines(): List<String> = emulator.render()

    fun beginReplay(replay: V2PersistentPtyReplay) {
        // When an older prefix has been reclaimed, resuming on the old screen would
        // combine output from either side of a gap and break terminal control sequences.
        val beginning = maxOf(replay.requestedOffset, replay.availableOffset)
        if (beginning != (nextOffset ?: 0L)) reset()
        nextOffset = beginning
    }

    fun append(bytes: ByteArray) {
        val offset = checkNotNull(nextOffset)
        val input = ByteBuffer.wrap(if (pending.isEmpty()) bytes else pending + bytes)
        val text = CharBuffer.allocate(input.remaining())
        utf8.decode(input, text, false)
        pending = ByteArray(input.remaining()).also { input.get(it) }
        text.flip()
        if (text.hasRemaining()) emulator.feed(text.toString())
        nextOffset = offset + bytes.size
    }

    fun reset() {
        emulator.clear()
        utf8.reset()
        pending = ByteArray(0)
        nextOffset = null
    }
}
