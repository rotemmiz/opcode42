package dev.opcode42.feature.chat.ui

import dev.opcode42.core.design.theme.*

import androidx.compose.foundation.layout.*
import androidx.compose.material.icons.Icons
import androidx.compose.material.icons.filled.Security
import androidx.compose.material3.*
import androidx.compose.runtime.Composable
import androidx.compose.runtime.getValue
import androidx.compose.runtime.mutableStateOf
import androidx.compose.runtime.remember
import androidx.compose.runtime.setValue
import androidx.compose.ui.Alignment
import androidx.compose.ui.Modifier
import androidx.compose.ui.unit.dp
import dev.opcode42.core.model.PermissionRequest

/**
 * A8 — Non-dismissible modal sheet for permission.asked events.
 * Three-way reply: Deny / Allow once / Always (the last only when [PermissionRequest.always]
 * is non-empty — older daemons without the `always` field get a two-button row).
 *
 * I3 — Deny-with-feedback: the Deny button reveals a collapsible `OutlinedTextField`
 * ("Send feedback with deny") + a "Send" confirmation. The feedback text is passed as the
 * `message` param of [onReply] (the wire body's optional `message` field, openapi.json:4952).
 * Allow once / Always send `message = null` (approvals carry no feedback).
 */
@OptIn(ExperimentalMaterial3Api::class)
@Composable
fun PermissionSheet(
    permission: PermissionRequest,
    onReply: (reply: String, message: String?) -> Unit,
    isReplying: Boolean,
    pendingCount: Int = 1,
) {
    ModalBottomSheet(
        onDismissRequest = { /* non-dismissible — user must tap a reply */ },
        sheetState = rememberModalBottomSheetState(skipPartiallyExpanded = true),
        containerColor = SurfaceContainerHigh,
        tonalElevation = 0.dp,
    ) {
        PermissionSheetContent(
            permission = permission,
            onReply = onReply,
            isReplying = isReplying,
            pendingCount = pendingCount,
        )
    }
}

/**
 * The sheet body (icon + title + patterns + 3-way button row + collapsible feedback field),
 * extracted so it can be tested directly without the [ModalBottomSheet] wrapper — Robolectric
 * does not wire click targets through the sheet's Popup, so unit tests exercise
 * [PermissionSheetContent] and the production sheet wraps it unchanged.
 */
@Composable
fun PermissionSheetContent(
    permission: PermissionRequest,
    onReply: (reply: String, message: String?) -> Unit,
    isReplying: Boolean,
    pendingCount: Int = 1,
) {
    val showAlways = permission.always.isNotEmpty()
    var feedbackExpanded by remember { mutableStateOf(false) }
    var feedbackText by remember { mutableStateOf("") }
    Column(
        modifier = Modifier
            .fillMaxWidth()
            .padding(horizontal = 24.dp)
            .padding(bottom = 32.dp),
        horizontalAlignment = Alignment.CenterHorizontally,
    ) {
        Icon(
            Icons.Default.Security,
            contentDescription = null,
            tint = Secondary,
            modifier = Modifier.size(40.dp),
        )
        Spacer(Modifier.height(12.dp))
        Text(
            text = permission.permission.takeIf { it.isNotBlank() } ?: "Permission required",
            style = MaterialTheme.typography.titleMedium,
            color = OnSurface,
        )
        if (permission.patterns.isNotEmpty()) {
            Spacer(Modifier.height(8.dp))
            Text(
                text = permission.patterns.joinToString(", "),
                style = MaterialTheme.typography.bodyMedium,
                color = OnSurfaceVariant,
            )
        }
        if (pendingCount > 1) {
            Spacer(Modifier.height(6.dp))
            Text(
                text = "1 of $pendingCount",
                style = MaterialTheme.typography.labelMedium,
                color = OnSurfaceVariant,
            )
        }
        Spacer(Modifier.height(24.dp))
        Row(
            horizontalArrangement = Arrangement.spacedBy(12.dp),
            modifier = Modifier.fillMaxWidth(),
        ) {
            OutlinedButton(
                onClick = {
                    if (feedbackExpanded) {
                        onReply("reject", feedbackText.takeIf { it.isNotBlank() })
                    } else {
                        feedbackExpanded = true
                    }
                },
                modifier = Modifier.weight(1f),
                enabled = !isReplying,
                colors = ButtonDefaults.outlinedButtonColors(contentColor = Error),
            ) {
                if (isReplying) {
                    CircularProgressIndicator(
                        modifier = Modifier.size(16.dp),
                        strokeWidth = 2.dp,
                        color = Error,
                    )
                } else {
                    Text("Deny")
                }
            }
            Button(
                onClick = { onReply("once", null) },
                modifier = Modifier.weight(1f),
                enabled = !isReplying,
            ) {
                if (isReplying) {
                    CircularProgressIndicator(
                        modifier = Modifier.size(16.dp),
                        strokeWidth = 2.dp,
                        color = OnPrimary,
                    )
                } else {
                    Text("Allow once")
                }
            }
            if (showAlways) {
                Button(
                    onClick = { onReply("always", null) },
                    modifier = Modifier.weight(1f),
                    enabled = !isReplying,
                ) { Text("Always") }
            }
        }
        if (feedbackExpanded) {
            Spacer(Modifier.height(16.dp))
            OutlinedTextField(
                value = feedbackText,
                onValueChange = { feedbackText = it },
                label = { Text("Send feedback with deny") },
                modifier = Modifier.fillMaxWidth(),
                minLines = 1,
                maxLines = 4,
                enabled = !isReplying,
            )
            Spacer(Modifier.height(12.dp))
            Button(
                onClick = { onReply("reject", feedbackText.takeIf { it.isNotBlank() }) },
                modifier = Modifier.fillMaxWidth(),
                enabled = !isReplying,
                colors = ButtonDefaults.buttonColors(contentColor = Error),
            ) {
                if (isReplying) {
                    CircularProgressIndicator(
                        modifier = Modifier.size(16.dp),
                        strokeWidth = 2.dp,
                        color = OnPrimary,
                    )
                } else {
                    Text("Send")
                }
            }
        }
    }
}
