package dev.opcode42.app.ui

import android.content.ClipData
import android.content.Context
import android.content.Intent
import android.net.Uri
import androidx.activity.compose.rememberLauncherForActivityResult
import androidx.activity.result.contract.ActivityResultContracts
import androidx.compose.runtime.Composable
import androidx.compose.runtime.getValue
import androidx.compose.runtime.mutableStateOf
import androidx.compose.runtime.remember
import androidx.compose.runtime.rememberCoroutineScope
import androidx.compose.runtime.rememberUpdatedState
import androidx.compose.runtime.setValue
import androidx.compose.ui.platform.LocalContext
import androidx.core.content.FileProvider
import dev.opcode42.core.model.Session
import java.io.ByteArrayOutputStream
import java.io.File
import java.io.IOException
import java.io.InputStream
import java.nio.charset.CharacterCodingException
import java.util.concurrent.TimeUnit
import kotlinx.coroutines.CancellationException
import kotlinx.coroutines.Dispatchers
import kotlinx.coroutines.launch
import kotlinx.coroutines.withContext
import kotlinx.serialization.SerializationException
import kotlinx.serialization.json.Json
import kotlinx.serialization.json.JsonObject

private const val TRANSCRIPT_MIME_TYPE = "application/json"
internal const val MAX_TRANSCRIPT_BYTES = 10 * 1024 * 1024
private const val EXPORT_DIRECTORY = "transcript-exports"
private val EXPORT_MAX_AGE_MS = TimeUnit.HOURS.toMillis(24)

internal class TranscriptTransferActions(
    val openImport: (directory: String?) -> Unit,
    val share: (sessionId: String) -> Unit,
    val busy: Boolean,
)

private data class PendingImport(val connection: Any, val directory: String?)

@Composable
internal fun rememberTranscriptTransfer(
    connectionIdentity: () -> Any?,
    exportTranscript: suspend (Any?, String) -> Result<JsonObject>,
    importTranscript: suspend (Any?, JsonObject, String?) -> Result<Session>,
    onImported: (Session) -> Unit,
    onError: suspend (String) -> Unit,
): TranscriptTransferActions {
    val context = LocalContext.current
    val scope = rememberCoroutineScope()
    val activeConnection by rememberUpdatedState(connectionIdentity)
    val exportFile by rememberUpdatedState(exportTranscript)
    val importFile by rememberUpdatedState(importTranscript)
    val finishImport by rememberUpdatedState(onImported)
    val reportError by rememberUpdatedState(onError)
    var pendingImport by remember { mutableStateOf<PendingImport?>(null) }
    var transferring by remember { mutableStateOf(false) }

    fun report(message: String) {
        scope.launch { reportError(message) }
    }

    fun runTransfer(errorMessage: String, transfer: suspend () -> Unit) {
        if (transferring) return
        transferring = true
        scope.launch {
            val error = try {
                transfer()
                null
            } catch (error: CancellationException) {
                throw error
            } catch (error: TranscriptFileException) {
                error.message
            } catch (_: Exception) {
                errorMessage
            } finally {
                transferring = false
            }
            error?.let { reportError(it) }
        }
    }

    fun requireSameServer(connection: Any, message: String) {
        if (activeConnection() !== connection) throw TranscriptFileException(message)
    }

    val picker = rememberLauncherForActivityResult(ActivityResultContracts.OpenDocument()) { uri ->
        val selection = pendingImport
        pendingImport = null
        if (uri == null) return@rememberLauncherForActivityResult
        if (selection == null) {
            report("Choose the transcript again to confirm the current server.")
            return@rememberLauncherForActivityResult
        }
        runTransfer("Couldn't import the transcript on this server.") {
            val changed = "The server changed. Choose the transcript again to import it."
            requireSameServer(selection.connection, changed)
            val document = withContext(Dispatchers.IO) { context.readTranscript(uri) }
            requireSameServer(selection.connection, changed)
            val session = importFile(selection.connection, document, selection.directory).getOrThrow()
            if (activeConnection() === selection.connection) finishImport(session)
        }
    }

    return TranscriptTransferActions(
        openImport = { directory ->
            if (!transferring && pendingImport == null) {
                val connection = activeConnection()
                if (connection == null) {
                    report("Connect to a server before importing a transcript.")
                } else {
                    pendingImport = PendingImport(connection, directory)
                    try {
                        picker.launch(arrayOf(TRANSCRIPT_MIME_TYPE, "application/octet-stream", "text/plain"))
                    } catch (_: Exception) {
                        pendingImport = null
                        report("Couldn't open the file picker.")
                    }
                }
            }
        },
        share = { sessionId ->
            if (pendingImport == null) {
                val connection = activeConnection()
                if (connection == null) {
                    report("Connect to a server before exporting a transcript.")
                } else {
                    runTransfer("Couldn't share the transcript.") {
                        val changed = "The server changed before the transcript could be shared."
                        requireSameServer(connection, changed)
                        val document = exportFile(connection, sessionId).getOrThrow()
                        requireSameServer(connection, changed)
                        val uri = withContext(Dispatchers.IO) { context.cacheTranscript(document) }
                        requireSameServer(connection, changed)
                        context.shareTranscript(uri)
                    }
                }
            }
        },
        busy = transferring || pendingImport != null,
    )
}

private class TranscriptFileException(override val message: String) : IOException(message)

private fun Context.readTranscript(uri: Uri): JsonObject = try {
    val file = contentResolver.openInputStream(uri)
        ?: throw TranscriptFileException("Couldn't open the selected transcript.")
    file.use { it.readTranscriptJson() }
} catch (error: TranscriptFileException) {
    throw error
} catch (_: IOException) {
    throw TranscriptFileException("Couldn't read the selected transcript.")
} catch (_: SecurityException) {
    throw TranscriptFileException("Couldn't read the selected transcript.")
}

internal fun InputStream.readTranscriptJson(): JsonObject {
    val output = ByteArrayOutputStream()
    val buffer = ByteArray(DEFAULT_BUFFER_SIZE)
    while (true) {
        val count = read(buffer, 0, minOf(buffer.size, MAX_TRANSCRIPT_BYTES - output.size() + 1))
        if (count < 0) break
        if (output.size() + count > MAX_TRANSCRIPT_BYTES) {
            throw TranscriptFileException("Transcript files must be 10 MiB or smaller.")
        }
        output.write(buffer, 0, count)
    }
    val document = try {
        val text = output.toByteArray().decodeToString(throwOnInvalidSequence = true).removePrefix("\uFEFF")
        Json.parseToJsonElement(text)
    } catch (_: SerializationException) {
        throw TranscriptFileException("Choose a valid JSON transcript.")
    } catch (_: CharacterCodingException) {
        throw TranscriptFileException("Choose a UTF-8 JSON transcript.")
    }
    return document as? JsonObject ?: throw TranscriptFileException("Choose a valid JSON transcript.")
}

private fun Context.cacheTranscript(document: JsonObject): Uri {
    val bytes = document.toString().encodeToByteArray()
    if (bytes.size > MAX_TRANSCRIPT_BYTES) throw TranscriptFileException("The transcript is larger than 10 MiB.")
    val directory = File(cacheDir, EXPORT_DIRECTORY)
    if (!directory.isDirectory && !directory.mkdirs()) throw IOException("Couldn't create transcript cache")
    val expiredBefore = System.currentTimeMillis() - EXPORT_MAX_AGE_MS
    directory.listFiles()?.filter { it.lastModified() < expiredBefore }?.forEach { it.delete() }
    val file = File.createTempFile("opcode42-transcript-", ".json", directory)
    return try {
        file.writeBytes(bytes)
        FileProvider.getUriForFile(this, "$packageName.transcripts", file)
    } catch (error: Exception) {
        file.delete()
        throw error
    }
}

private fun Context.shareTranscript(uri: Uri) {
    val intent = Intent(Intent.ACTION_SEND).apply {
        type = TRANSCRIPT_MIME_TYPE
        putExtra(Intent.EXTRA_STREAM, uri)
        clipData = ClipData.newUri(contentResolver, "Transcript", uri)
        addFlags(Intent.FLAG_GRANT_READ_URI_PERMISSION)
    }
    startActivity(Intent.createChooser(intent, "Share transcript"))
}
