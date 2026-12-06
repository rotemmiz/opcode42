package dev.opcode42.feature.chat.ui

import dev.opcode42.core.model.FileMention
import dev.opcode42.core.model.FilePartInput
import dev.opcode42.core.model.ServerFileSuggestion
import java.io.File

internal data class ServerMention(val file: ServerFileSuggestion, val range: IntRange) {
    val token: String get() = "@${file.path}"

    fun attachment(text: String, leadingWhitespace: Int): FilePartInput? {
        val end = range.last + 1
        if (range.first < leadingWhitespace || end > text.length || text.substring(range.first, end) != token) {
            return null
        }
        val fileName = file.path.substringAfterLast('/')
        return FilePartInput(
            mime = "text/plain",
            url = File(file.directory, file.path).toURI().toASCIIString(),
            name = fileName,
            mention = FileMention(range.first - leadingWhitespace, end - leadingWhitespace, token),
        )
    }
}

/** Keep selected file bindings through edits before or after the token. */
internal fun updateServerMentions(
    previous: String,
    updated: String,
    mentions: List<ServerMention>,
): List<ServerMention> {
    if (mentions.isEmpty() || previous == updated) return mentions
    val start = previous.commonPrefixWith(updated).length
    val tail = previous.substring(start).commonSuffixWith(updated.substring(start)).length
    val previousEnd = previous.length - tail
    val delta = updated.length - previous.length
    return mentions.mapNotNull { mention ->
        val range = mention.range
        when {
            range.last < start -> mention
            range.first >= previousEnd -> mention.copy(range = (range.first + delta)..(range.last + delta))
            else -> null
        }
    }
}
