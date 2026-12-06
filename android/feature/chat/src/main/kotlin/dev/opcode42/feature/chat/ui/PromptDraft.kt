package dev.opcode42.feature.chat.ui

import android.content.ContentResolver
import android.net.Uri
import android.provider.OpenableColumns
import android.util.Base64
import androidx.activity.compose.rememberLauncherForActivityResult
import androidx.activity.result.contract.ActivityResultContracts
import androidx.compose.runtime.Composable
import androidx.compose.runtime.getValue
import androidx.compose.runtime.mutableStateOf
import androidx.compose.runtime.setValue
import androidx.compose.ui.platform.LocalContext
import androidx.compose.ui.text.input.TextFieldValue
import dev.opcode42.core.model.FilePartInput
import dev.opcode42.feature.chat.ChatViewModel
import java.io.ByteArrayOutputStream
import java.io.IOException
import java.util.UUID

internal class PromptDraft {
    var field by mutableStateOf(TextFieldValue())
        private set
    var attachments by mutableStateOf<List<PendingAttachment>>(emptyList())
    private var scopedMentions by mutableStateOf<Pair<Any?, List<ServerMention>>?>(null)

    fun mentions(scope: Any?): List<ServerMention> = scopedMentions
        ?.takeIf { it.first == scope }?.second.orEmpty()

    fun bindWorkspace(scope: Any?) {
        if (scopedMentions?.first != scope) updateMentions(scope, emptyList())
    }

    fun updateMentions(scope: Any?, mentions: List<ServerMention>) {
        scopedMentions = scope to mentions
    }

    fun edit(updated: TextFieldValue, scope: Any?) {
        if (updated.text != field.text) {
            updateMentions(scope, updateServerMentions(field.text, updated.text, mentions(scope)))
        }
        field = updated
    }
}

internal data class PendingAttachment(val part: FilePartInput, val name: String, val id: UUID = UUID.randomUUID())

@Composable
fun rememberPromptAttachmentPicker(viewModel: ChatViewModel): () -> Unit {
    val resolver = LocalContext.current.applicationContext.contentResolver
    val picker = rememberLauncherForActivityResult(ActivityResultContracts.GetContent()) { uri ->
        if (uri != null) viewModel.attachFile(resolver, uri)
    }
    return { picker.launch("*/*") }
}

private const val MAX_FILE_BYTES = 10 * 1024 * 1024

internal fun readPromptAttachment(resolver: ContentResolver, uri: Uri): PendingAttachment {
    val mime = resolver.getType(uri) ?: "application/octet-stream"
    val stream = resolver.openInputStream(uri) ?: throw IOException("Could not open the attachment.")
    val output = ByteArrayOutputStream()
    stream.use { input ->
        val buffer = ByteArray(DEFAULT_BUFFER_SIZE)
        while (true) {
            val count = input.read(buffer, 0, minOf(buffer.size, MAX_FILE_BYTES - output.size() + 1))
            if (count < 0) break
            if (count + output.size() > MAX_FILE_BYTES) throw IOException("Attachments must be 10 MB or smaller.")
            output.write(buffer, 0, count)
        }
    }
    val data = Base64.encodeToString(output.toByteArray(), Base64.NO_WRAP)
    val name = resolver.query(uri, arrayOf(OpenableColumns.DISPLAY_NAME), null, null, null)
        ?.use { if (it.moveToFirst()) it.getString(0) else null } ?: uri.lastPathSegment ?: "file"
    return PendingAttachment(FilePartInput(mime = mime, url = "data:$mime;base64,$data", name = name), name)
}
