package dev.opcode42.feature.sessions.ui

import androidx.compose.foundation.layout.Arrangement
import androidx.compose.foundation.layout.Column
import androidx.compose.foundation.layout.PaddingValues
import androidx.compose.foundation.layout.Row
import androidx.compose.foundation.layout.Spacer
import androidx.compose.foundation.layout.fillMaxWidth
import androidx.compose.foundation.layout.height
import androidx.compose.foundation.layout.heightIn
import androidx.compose.foundation.layout.size
import androidx.compose.material3.Button
import androidx.compose.material3.ButtonDefaults
import androidx.compose.material3.CircularProgressIndicator
import androidx.compose.material3.MaterialTheme
import androidx.compose.material3.OutlinedButton
import androidx.compose.material3.Text
import androidx.compose.runtime.Composable
import androidx.compose.ui.Modifier
import androidx.compose.ui.text.style.TextOverflow
import androidx.compose.ui.unit.dp
import androidx.compose.ui.unit.sp
import dev.opcode42.core.design.brand.Spinner
import dev.opcode42.core.design.theme.Secondary
import dev.opcode42.core.model.PermissionRequest

/** Any non-idle execution status keeps the session active. */
fun isSessionBusy(status: String?): Boolean = status != null && status != "idle"

/**
 * 12dp spinner shown beside a session's title while a turn is in flight — the
 * per-session activity indicator surfaced in the sessions menu. Renders nothing
 * when the session is idle.
 *
 * [spin] controls whether the chase animation actually runs. When false the mark
 * renders statically — use it for sessions in a closed drawer or collapsed rail
 * so off-screen spinners don't drive 60fps redraws. The fade in/out (driven by
 * the status) still works; only the animation is suppressed.
 */
@Composable
fun SessionStatusSpinner(
    status: String?,
    modifier: Modifier = Modifier,
    spin: Boolean = true,
) {
    // Always composed so it fades out (1→0) when the session goes idle, not just in.
    Spinner(visible = isSessionBusy(status), modifier = modifier, color = Secondary, spin = spin)
}

/** Inline approval and denial controls for the session rail. */
@Composable
fun SessionPendingActions(
    permission: PermissionRequest?,
    onApprove: () -> Unit,
    onDeny: () -> Unit,
    modifier: Modifier = Modifier,
    isReplying: Boolean = false,
) {
    if (permission == null) return
    val buttonPadding = PaddingValues(horizontal = 8.dp, vertical = 0.dp)
    Column(modifier.fillMaxWidth()) {
        Text(
            text = permission.title ?: "Permission requested",
            style = MaterialTheme.typography.labelMedium,
            color = MaterialTheme.colorScheme.onSurface,
            maxLines = 2,
            overflow = TextOverflow.Ellipsis,
        )
        permission.description?.let { desc ->
            Text(
                text = desc,
                style = MaterialTheme.typography.labelSmall,
                color = MaterialTheme.colorScheme.onSurfaceVariant,
                maxLines = 2,
                overflow = TextOverflow.Ellipsis,
            )
        }
        Spacer(Modifier.height(6.dp))
        Row(horizontalArrangement = Arrangement.spacedBy(8.dp)) {
            OutlinedButton(
                onClick = onDeny,
                modifier = Modifier.weight(1f).heightIn(min = 34.dp),
                contentPadding = buttonPadding,
                enabled = !isReplying,
                colors = ButtonDefaults.outlinedButtonColors(
                    contentColor = MaterialTheme.colorScheme.error,
                ),
            ) {
                if (isReplying) {
                    CircularProgressIndicator(
                        modifier = Modifier.size(14.dp),
                        strokeWidth = 2.dp,
                        color = MaterialTheme.colorScheme.error,
                    )
                } else {
                    Text("Deny", fontSize = 13.sp)
                }
            }
            Button(
                onClick = onApprove,
                modifier = Modifier.weight(1f).heightIn(min = 34.dp),
                contentPadding = buttonPadding,
                enabled = !isReplying,
            ) {
                if (isReplying) {
                    CircularProgressIndicator(
                        modifier = Modifier.size(14.dp),
                        strokeWidth = 2.dp,
                        color = MaterialTheme.colorScheme.onPrimary,
                    )
                } else {
                    Text("Approve", fontSize = 13.sp)
                }
            }
        }
    }
}
