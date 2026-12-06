package dev.opcode42.feature.chat.ui

import dev.opcode42.core.design.theme.*

import androidx.compose.foundation.clickable
import androidx.compose.foundation.layout.Arrangement
import androidx.compose.foundation.layout.Column
import androidx.compose.foundation.layout.Row
import androidx.compose.foundation.layout.Spacer
import androidx.compose.foundation.layout.fillMaxWidth
import androidx.compose.foundation.layout.heightIn
import androidx.compose.foundation.layout.padding
import androidx.compose.foundation.layout.size
import androidx.compose.foundation.lazy.LazyColumn
import androidx.compose.foundation.lazy.items
import androidx.compose.foundation.shape.RoundedCornerShape
import androidx.compose.material3.AlertDialog
import androidx.compose.material3.Checkbox
import androidx.compose.material3.ExperimentalMaterial3Api
import androidx.compose.material3.HorizontalDivider
import androidx.compose.material3.ModalBottomSheet
import androidx.compose.material3.Text
import androidx.compose.material3.TextButton
import androidx.compose.material3.rememberModalBottomSheetState
import androidx.compose.runtime.Composable
import androidx.compose.runtime.getValue
import androidx.compose.runtime.mutableStateOf
import androidx.compose.runtime.remember
import androidx.compose.runtime.setValue
import androidx.compose.ui.Alignment
import androidx.compose.ui.Modifier
import androidx.compose.ui.draw.clip
import androidx.compose.ui.text.SpanStyle
import androidx.compose.ui.text.buildAnnotatedString
import androidx.compose.ui.text.font.FontWeight
import androidx.compose.ui.text.style.TextOverflow
import androidx.compose.ui.text.withStyle
import androidx.compose.ui.unit.dp
import androidx.compose.ui.unit.sp
import dev.opcode42.core.model.Message
import dev.opcode42.core.model.SessionRevert
import dev.opcode42.core.model.Part
import dev.opcode42.core.model.TextPart

/** Review one turn's changes or stage a revert at a user message boundary. */
@OptIn(ExperimentalMaterial3Api::class)
@Composable
fun TimelineSheet(
    messages: List<Message>,
    staged: SessionRevert?,
    reverting: Boolean,
    onStageRevert: (messageId: String, files: Boolean) -> Unit,
    onClearRevert: (SessionRevert) -> Unit,
    onCommitRevert: (SessionRevert) -> Unit,
    onShowDiff: (messageId: String) -> Unit,
    onDismiss: () -> Unit,
) {
    val sheetState = rememberModalBottomSheetState(skipPartiallyExpanded = true)
    val rows = remember(messages) {
        messages
            .filter { it.role == "user" }
            .sortedBy { it.time.created }
    }
    var pendingRevert by remember { mutableStateOf<Message?>(null) }
    var includeFiles by remember { mutableStateOf(true) }
    var confirmingCommit by remember { mutableStateOf<SessionRevert?>(null) }
    ModalBottomSheet(
        onDismissRequest = onDismiss,
        sheetState = sheetState,
        containerColor = SurfaceContainerHigh,
    ) {
        Column(
            modifier = Modifier
                .fillMaxWidth()
                .padding(bottom = 24.dp),
        ) {
            Text(
                text = "Timeline",
                fontSize = 15.sp,
                fontWeight = FontWeight.SemiBold,
                color = OnSurface,
                modifier = Modifier.padding(start = 16.dp, end = 16.dp, top = 4.dp, bottom = 4.dp),
            )
            Text(
                text = if (rows.isEmpty()) "No turns yet." else "${rows.size} ${if (rows.size == 1) "turn" else "turns"}",
                fontFamily = Opcode42Mono,
                fontSize = 11.5.sp,
                color = OnSurfaceFaint,
                modifier = Modifier.padding(start = 16.dp, end = 16.dp, bottom = 10.dp),
            )
            if (staged != null) {
                Text(
                    text = "Revert staged",
                    color = OnSurface,
                    modifier = Modifier.padding(horizontal = 16.dp),
                )
                Row(Modifier.padding(horizontal = 8.dp)) {
                    TextButton(onClick = { onClearRevert(staged) }, enabled = !reverting) { Text("Clear revert") }
                    TextButton(onClick = { confirmingCommit = staged }, enabled = !reverting) { Text("Commit revert") }
                }
            }
            LazyColumn(
                modifier = Modifier
                    .fillMaxWidth()
                    .heightIn(max = 520.dp)
                    .padding(horizontal = 8.dp),
            ) {
                items(rows, key = { it.id }) { msg ->
                    TimelineRow(
                        message = msg,
                        canStage = staged == null && !reverting,
                        onRevert = {
                            includeFiles = true
                            pendingRevert = msg
                        },
                        onShowDiff = { onShowDiff(msg.id) },
                    )
                    HorizontalDivider(color = Hairline)
                }
            }
        }
    }

    pendingRevert?.let { target ->
        AlertDialog(
            onDismissRequest = { pendingRevert = null },
            containerColor = SurfaceContainerHigh,
            title = { Text("Stage revert", color = OnSurface, fontWeight = FontWeight.SemiBold) },
            text = {
                Column {
                    Text("Review or clear the staged revert before committing it.")
                    Row(verticalAlignment = Alignment.CenterVertically) {
                        Checkbox(checked = includeFiles, onCheckedChange = { includeFiles = it })
                        Text("Restore files changed by these turns")
                    }
                }
            },
            confirmButton = {
                TextButton(
                    onClick = {
                        pendingRevert = null
                        onStageRevert(target.id, includeFiles)
                    },
                ) { Text("Stage", color = Error) }
            },
            dismissButton = {
                TextButton(onClick = { pendingRevert = null }) { Text("Cancel", color = OnSurfaceVariant) }
            },
        )
    }
    confirmingCommit?.let { confirmed ->
        AlertDialog(
            onDismissRequest = { confirmingCommit = null },
            title = { Text("Commit staged revert") },
            text = { Text("Remove the selected turn and all later turns from this session?") },
            confirmButton = {
                TextButton(onClick = {
                    confirmingCommit = null
                    onCommitRevert(confirmed)
                }) { Text("Commit", color = Error) }
            },
            dismissButton = {
                TextButton(onClick = { confirmingCommit = null }) { Text("Cancel") }
            },
        )
    }

}

@Composable
private fun TimelineRow(
    message: Message,
    canStage: Boolean,
    onRevert: () -> Unit,
    onShowDiff: () -> Unit,
) {
    val preview = remember(message.parts) { previewText(message.parts) }
    val isUser = message.role == "user"
    Row(
        verticalAlignment = Alignment.Top,
        horizontalArrangement = Arrangement.spacedBy(10.dp),
        modifier = Modifier
            .fillMaxWidth()
            .heightIn(min = 52.dp)
            .padding(horizontal = 10.dp, vertical = 8.dp),
    ) {
        Column(
            modifier = Modifier
                .weight(1f)
                .heightIn(min = 36.dp),
        ) {
            Text(
                text = buildAnnotatedString {
                    withStyle(
                        SpanStyle(
                            color = if (isUser) Secondary else HeaderPurple,
                            fontWeight = FontWeight.Bold,
                        ),
                    ) { append(if (isUser) "YOU" else "AGENT") }
                },
                fontFamily = Opcode42Mono,
                fontSize = 11.sp,
            )
            Spacer(Modifier.size(2.dp))
            if (preview.isNotBlank()) {
                Text(
                    text = preview,
                    fontFamily = Opcode42Mono,
                    fontSize = 13.sp,
                    color = OnSurface,
                    maxLines = 2,
                    overflow = TextOverflow.Ellipsis,
                    modifier = Modifier.fillMaxWidth(),
                )
            } else {
                Text(
                    text = "(no text)",
                    fontFamily = Opcode42Mono,
                    fontSize = 13.sp,
                    color = OnSurfaceFaint,
                    maxLines = 1,
                    overflow = TextOverflow.Ellipsis,
                )
            }
        }
        Column {
            TextButton(onClick = onShowDiff) { Text("Changes") }
            TextButton(onClick = onRevert, enabled = canStage) { Text("Revert to here") }
        }
    }
}

private fun previewText(parts: List<Part>): String =
    parts.filterIsInstance<TextPart>().joinToString(" ") { it.text }.trim()