package dev.opcode42.feature.sessions.ui

import androidx.compose.foundation.ExperimentalFoundationApi
import androidx.compose.foundation.background
import androidx.compose.foundation.border
import androidx.compose.foundation.clickable
import androidx.compose.foundation.combinedClickable
import androidx.compose.foundation.interaction.MutableInteractionSource
import androidx.compose.foundation.layout.Box
import androidx.compose.foundation.layout.Column
import androidx.compose.foundation.layout.Row
import androidx.compose.foundation.layout.Spacer
import androidx.compose.foundation.layout.fillMaxSize
import androidx.compose.foundation.layout.fillMaxWidth
import androidx.compose.foundation.layout.heightIn
import androidx.compose.foundation.layout.offset
import androidx.compose.foundation.layout.padding
import androidx.compose.foundation.layout.size
import androidx.compose.foundation.layout.width
import androidx.compose.foundation.shape.CircleShape
import androidx.compose.material.icons.Icons
import androidx.compose.material.icons.automirrored.filled.CallSplit
import androidx.compose.material.icons.filled.Archive
import androidx.compose.material.icons.filled.Unarchive
import androidx.compose.material.icons.filled.Delete
import androidx.compose.material.icons.filled.Edit
import androidx.compose.material.icons.filled.ExpandLess
import androidx.compose.material.icons.filled.ExpandMore
import androidx.compose.material3.DropdownMenu
import androidx.compose.material3.DropdownMenuItem
import androidx.compose.material3.Icon
import androidx.compose.material3.MaterialTheme
import androidx.compose.material3.Text
import androidx.compose.runtime.Composable
import androidx.compose.runtime.LaunchedEffect
import androidx.compose.runtime.derivedStateOf
import androidx.compose.runtime.getValue
import androidx.compose.runtime.mutableStateOf
import androidx.compose.runtime.remember
import androidx.compose.runtime.setValue
import androidx.compose.ui.Alignment
import androidx.compose.ui.Modifier
import androidx.compose.ui.platform.testTag
import androidx.compose.ui.draw.clip
import androidx.compose.ui.draw.clipToBounds
import androidx.compose.ui.graphics.Color
import androidx.compose.ui.graphics.graphicsLayer
import androidx.compose.ui.layout.layout
import androidx.compose.ui.text.font.FontWeight
import androidx.compose.ui.text.style.TextOverflow
import androidx.compose.ui.unit.IntOffset
import androidx.compose.ui.unit.dp
import androidx.compose.ui.unit.sp
import androidx.compose.ui.util.lerp
import dev.opcode42.core.design.brand.Spinner
import dev.opcode42.core.design.rail.RailAvatarSize
import dev.opcode42.core.design.rail.RailLeftInset
import dev.opcode42.core.design.rail.RailOpenWidth
import dev.opcode42.core.design.rail.railActiveHighlight
import dev.opcode42.core.design.theme.Error
import dev.opcode42.core.design.theme.Hairline
import dev.opcode42.core.design.theme.OnSurface
import dev.opcode42.core.design.theme.OnSurfaceFaint
import dev.opcode42.core.design.theme.OnSurfaceGhost
import dev.opcode42.core.design.theme.OnSurfaceVariant
import dev.opcode42.core.design.theme.Opcode42Mono
import dev.opcode42.core.design.theme.Primary
import dev.opcode42.core.design.theme.Secondary
import dev.opcode42.core.design.theme.SecondaryContainer
import dev.opcode42.core.design.theme.SurfaceContainerLow
import dev.opcode42.core.design.theme.focalRow
import dev.opcode42.core.model.PermissionRequest
import dev.opcode42.core.model.QuestionRequest
import dev.opcode42.core.model.Session
import dev.opcode42.feature.sessions.relativeTime
import kotlin.math.roundToInt

// ─── Rail-morph geometry (compact) ─────────────────────────────────────────────
// The shared rail dimensions (RailOpenWidth / RailCollapsedWidth / RailAvatarSize / RailLeftInset)
// live in :core:design so the host's Modifier.railWidth and this file agree on the morph endpoints.
private val RailRowBand = 46.dp // constant row height across the open⇄collapsed morph
private val SpinnerBaseDp = 18.dp // open loader size — matches the shared Spinner size
private val SpinnerBadge = 18.dp // the collapsed loader's bordered backing disc
// Busy-loader center, in row-start-relative dp, lerped by progress (1=open … 0=collapsed):
private val SpinX1 = 200.dp // open: trailing-right of the 220dp row
private val SpinX0 = 55.dp // collapsed: the avatar's top-right edge
private val SpinY1 = 23.dp // open: vertically centered (band/2)
private val SpinY0 = 8.dp // collapsed: up at the avatar's top-right edge
private const val SpinScale1 = 1.0f
private const val SpinScale0 = 0.8f

// Collapse hand-off windows (progress 1=open … 0=collapsed). The collapsed letter/badge fade IN
// below [MorphGlyphIn] over [MorphRamp]. The open session name fades on its OWN, steeper+higher
// window ([TitleGone]/[TitleRamp]) and clears well above the letter's window, so the two are never
// visible at once — a resize hand-off, not a cross-fade.
private const val MorphGlyphIn = 0.2f
private const val MorphRamp = 0.2f

// Session-name (open title + meta) fade. Gated into the NEAR-OPEN band so it's a pure in-place
// fade, never a horizontal wipe: the name is held at the open width (railContentWidth) and the row
// clips off its right edge as the rail narrows, so if it were still visible past ~full width that
// clip would read as a left-translate. Fading it fully out within the top sliver of progress means
// the rail is still essentially full-width the whole time the name is visible, so the clip never
// reaches the text — it just dissolves. Same window both directions gives the asks for free: on
// collapse it leaves the instant the rail leaves near-open ("disappears before"); on expand it
// stays hidden until the rail is nearly open again (a "delay") then fades in.
private const val TitleGone = 0.8f // alpha 0 at/below this progress (rail already near-open)
private const val TitleRamp = 0.15f // fade width ⇒ fully visible at progress ≥ 0.95

/**
 * Lay the open row content out at `max(available, RailOpenWidth)` and let the parent's
 * `clipToBounds` cut the overflow. In the inline rail this keeps the title at its open size so it
 * clips off the right edge as the rail narrows (a resize, not a squeeze); in the wider overlay
 * drawer (≥ open width) it simply fills the available width as before — no artificial 220dp cap.
 * Falls back to the open width when the incoming width is unbounded (defensive — the rail is always
 * width-bounded today).
 */
private fun Modifier.railContentWidth(): Modifier = layout { measurable, constraints ->
    val w = if (constraints.hasBoundedWidth) maxOf(constraints.maxWidth, RailOpenWidth.roundToPx()) else RailOpenWidth.roundToPx()
    val placeable = measurable.measure(constraints.copy(minWidth = w, maxWidth = w))
    layout(w, placeable.height) { placeable.place(0, 0) }
}

/**
 * One rich session row shared by the full-screen list and the in-chat left rail.
 *
 * The full list (`compact=false`) leads with a status dot and a `dir · time` meta line and is
 * unaffected by [progress]. The narrow [compact] rail MORPHS between open (220dp) and collapsed
 * (60dp) driven by [progress] (`1f`=open … `0f`=collapsed): the title + status/`time · workdir`
 * meta clip off the right edge and fade out, then — after a dead-band so the two never overlap — a
 * single-letter avatar fades in centered; the active amber highlight resizes from a full-row pill
 * into the centered square, and the busy loader translates up + scales onto the avatar.
 *
 * [progress] is a provider read ONLY inside draw/layout lambdas, so the per-frame float never
 * recomposes the row. Both layouts keep the long-press menu (Rename/Fork/Archive/Delete) and the
 * inline permission/question affordances ([SessionPendingActions]).
 */
@OptIn(ExperimentalFoundationApi::class)
@Composable
internal fun SessionRow(
    session: Session,
    isActive: Boolean,
    status: String?,
    pendingPermission: PermissionRequest?,
    pendingQuestion: QuestionRequest?,
    showArchived: Boolean,
    mutationInProgress: Boolean,
    onClick: () -> Unit,
    onRename: () -> Unit,
    onArchive: () -> Unit,
    onRestore: () -> Unit,
    onFork: () -> Unit,
    onDelete: () -> Unit,
    onApprove: () -> Unit,
    onDeny: () -> Unit,
    onReply: (List<List<String>>) -> Unit,
    onSkip: () -> Unit,
    modifier: Modifier = Modifier,
    compact: Boolean = false,
    progress: () -> Float = { 1f },
    // When false the rail is not visible (closed drawer). Suppresses the chase animation on
    // the busy spinner so off-screen rows don't drive 60fps redraws.
    railVisible: Boolean = true,
    /** Sub-agent children of this session (parentID == session.id); empty means no subtree. */
    children: List<Session> = emptyList(),
    /** Open a child session — tapped on an indented child row in the expanded subtree. */
    onOpenChild: (Session) -> Unit = {},
    /** sessionID → active, for highlighting the child row that is currently open. */
    activeChildId: String? = null,
    /** sessionID → status string, for the subtree children's busy spinner. */
    childStatuses: Map<String, String> = emptyMap(),
) {
    var showMenu by remember { mutableStateOf(false) }
    var expanded by remember(session.id) { mutableStateOf(false) }
    val needsInput = pendingPermission != null || pendingQuestion != null
    val busy = isSessionBusy(status)
    val accent = Secondary // hoisted: a @Composable token can't be read inside a draw/offset lambda
    val hasChildren = children.isNotEmpty()

    // PR 1.6 — Double-tap guard: the request id a reply is currently in-flight for, or null.
    // Set synchronously on tap (so a second tap before the network round-trip is a no-op via
    // `isReplying`), and cleared once the pending entry leaves — which happens on the reply's
    // SSE confirmation, the optimistic clear, or the 404-swallow path (PR 1.3) when the request
    // was already resolved server-side. Tracked per-row inside the LazyColumn so each session
    // owns its own in-flight id without a shared hoisted state object.
    var replyingPermissionId by remember { mutableStateOf<String?>(null) }
    var replyingQuestionId by remember { mutableStateOf<String?>(null) }
    LaunchedEffect(pendingPermission) {
        if (replyingPermissionId != null && pendingPermission?.id != replyingPermissionId) {
            replyingPermissionId = null
        }
    }
    LaunchedEffect(pendingQuestion) {
        if (replyingQuestionId != null && pendingQuestion?.id != replyingQuestionId) {
            replyingQuestionId = null
        }
    }
    val guardedOnApprove = {
        pendingPermission?.let { replyingPermissionId = it.id }
        onApprove()
    }
    val guardedOnDeny = {
        pendingPermission?.let { replyingPermissionId = it.id }
        onDeny()
    }
    val guardedOnReply = { answers: List<List<String>> ->
        pendingQuestion?.let { replyingQuestionId = it.id }
        onReply(answers)
    }
    val guardedOnSkip = {
        pendingQuestion?.let { replyingQuestionId = it.id }
        onSkip()
    }
    val isReplying = replyingPermissionId != null || replyingQuestionId != null

    val open by remember { derivedStateOf { progress() > 0.5f } }
    // Only create the dismiss state when the row is actually swipeable: the full list (not the
    // rail/drawer) and only when open. SwipeToDismissBox's AnchoredDraggableState posts a frame
    // callback every vsync for offset settling — creating one per row in a LazyColumn pins the
    // RenderThread to 60fps even when the UI is otherwise idle. The rail/drawer offers
    // long-press → Rename/Archive/Delete instead; the full screen list keeps swipe-to-dismiss.
    val dismissState = if (!compact && open && !mutationInProgress) {
        androidx.compose.material3.rememberSwipeToDismissBoxState(
            confirmValueChange = { value ->
                when (value) {
                    androidx.compose.material3.SwipeToDismissBoxValue.StartToEnd -> {
                        if (!showArchived) {
                            onArchive()
                        }
                        false
                    }
                    androidx.compose.material3.SwipeToDismissBoxValue.EndToStart -> {
                        onDelete()
                        false
                    }
                    else -> false
                }
            }
        )
    } else {
        null
    }

    // The row is a vertical stack: the swipe-dismissable parent row, then (when expanded) the
    // subagent subtree as a sibling. Wrapping both in one Column keeps them stacked inside the
    // single LazyColumn item slot, and keeps the subtree OUTSIDE SwipeToDismissBox so a child
    // swipe never triggers the parent's archive/delete.
    Column(modifier.fillMaxWidth()) {
        // The row content is the same whether or not swipe-to-dismiss is mounted; wrap it in
        // SwipeToDismissBox only when the dismiss state exists (open full list), otherwise a
        // plain Box. This avoids SwipeToDismissBox's per-frame AnchoredDraggableState callback
        // when the row isn't swipeable.
        val rowContent: @Composable () -> Unit = {
            Box(Modifier.fillMaxWidth()) {
                if (compact) {
                    CompactRailRow(
                        session = session,
                        isActive = isActive,
                        busy = busy,
                        needsInput = needsInput,
                        accent = accent,
                        progress = progress,
                        railVisible = railVisible,
                        onClick = onClick,
                        onLongPress = { showMenu = true },
                        hasChildren = hasChildren,
                        expanded = expanded,
                        onToggleExpand = { expanded = !expanded },
                        pendingPermission = pendingPermission,
                        pendingQuestion = pendingQuestion,
                        onApprove = guardedOnApprove,
                        onDeny = guardedOnDeny,
                        onReply = guardedOnReply,
                        onSkip = guardedOnSkip,
                        isReplying = isReplying,
                    )
                } else {
                    FullListRow(
                        session = session,
                        isActive = isActive,
                        busy = busy,
                        needsInput = needsInput,
                        onClick = onClick,
                        onLongPress = { showMenu = true },
                        hasChildren = hasChildren,
                        expanded = expanded,
                        onToggleExpand = { expanded = !expanded },
                        pendingPermission = pendingPermission,
                        pendingQuestion = pendingQuestion,
                        onApprove = guardedOnApprove,
                        onDeny = guardedOnDeny,
                        onReply = guardedOnReply,
                        onSkip = guardedOnSkip,
                        isReplying = isReplying,
                    )
                }
                DropdownMenu(
                    expanded = showMenu,
                    onDismissRequest = { showMenu = false },
                    modifier = Modifier.border(androidx.compose.foundation.BorderStroke(1.dp, Hairline), MaterialTheme.shapes.extraSmall)
                ) {
                    DropdownMenuItem(
                        text = { Text("Rename session", fontFamily = Opcode42Mono, fontSize = 13.sp) },
                        leadingIcon = { Icon(Icons.Default.Edit, contentDescription = null, modifier = Modifier.size(16.dp)) },
                        onClick = { showMenu = false; onRename() },
                        enabled = !mutationInProgress,
                    )
                    DropdownMenuItem(
                        text = { Text("Fork session", fontFamily = Opcode42Mono, fontSize = 13.sp) },
                        leadingIcon = { Icon(Icons.AutoMirrored.Filled.CallSplit, contentDescription = null, modifier = Modifier.size(16.dp)) },
                        onClick = { showMenu = false; onFork() },
                        enabled = !mutationInProgress,
                    )
                    DropdownMenuItem(
                        text = { Text(if (showArchived) "Restore session" else "Archive session", fontFamily = Opcode42Mono, fontSize = 13.sp) },
                        leadingIcon = {
                            Icon(
                                if (showArchived) Icons.Default.Unarchive else Icons.Default.Archive,
                                contentDescription = null,
                                modifier = Modifier.size(16.dp),
                            )
                        },
                        onClick = {
                            showMenu = false
                            if (showArchived) onRestore() else onArchive()
                        },
                        enabled = !mutationInProgress,
                    )
                    DropdownMenuItem(
                        text = { Text("Delete session", fontFamily = Opcode42Mono, fontSize = 13.sp, color = MaterialTheme.colorScheme.error) },
                        leadingIcon = { Icon(Icons.Default.Delete, contentDescription = null, tint = MaterialTheme.colorScheme.error, modifier = Modifier.size(16.dp)) },
                        onClick = { showMenu = false; onDelete() },
                        enabled = !mutationInProgress,
                    )
                }
            }
        }
        val state = dismissState
        if (state != null) {
            androidx.compose.material3.SwipeToDismissBox(
                state = state,
                enableDismissFromStartToEnd = !showArchived,
                enableDismissFromEndToStart = true,
                backgroundContent = {
                    val direction = state.dismissDirection
                    val color = when (direction) {
                        androidx.compose.material3.SwipeToDismissBoxValue.StartToEnd -> MaterialTheme.colorScheme.secondaryContainer
                        androidx.compose.material3.SwipeToDismissBoxValue.EndToStart -> MaterialTheme.colorScheme.errorContainer
                        else -> Color.Transparent
                    }
                    Box(
                        modifier = Modifier
                            .fillMaxSize()
                            .background(color)
                            .padding(horizontal = 20.dp),
                        contentAlignment = if (direction == androidx.compose.material3.SwipeToDismissBoxValue.StartToEnd) {
                            Alignment.CenterStart
                        } else {
                            Alignment.CenterEnd
                        }
                    ) {
                        if (direction == androidx.compose.material3.SwipeToDismissBoxValue.StartToEnd) {
                            Icon(
                                Icons.Default.Archive,
                                contentDescription = "Archive",
                                tint = MaterialTheme.colorScheme.onSecondaryContainer
                            )
                        } else if (direction == androidx.compose.material3.SwipeToDismissBoxValue.EndToStart) {
                            Icon(
                                Icons.Default.Delete,
                                contentDescription = "Delete",
                                tint = MaterialTheme.colorScheme.onErrorContainer
                            )
                        }
                    }
                },
                modifier = Modifier.fillMaxWidth(),
                content = { rowContent() },
            )
        } else {
            Box(Modifier.fillMaxWidth()) { rowContent() }
        }
        // Expandable subagent subtree — rendered as a sibling BELOW the SwipeToDismissBox so the
        // parent's swipe-to-dismiss gesture never fires from a child row. The rail fades the
        // subtree with [progress] so it retracts with the rail; once collapsed the chevron is
        // hidden (the rail is a 60dp band) and the subtree is not shown. The full list shows it
        // unconditionally.
        if (hasChildren && expanded && (!compact || open)) {
            SubAgentChildren(
                children = children,
                statuses = childStatuses,
                onOpen = onOpenChild,
                activeChildId = activeChildId,
                compact = compact,
                progress = progress,
                railVisible = railVisible,
                modifier = Modifier.fillMaxWidth(),
            )
        }
    }
}

// ─── Compact rail row (the open⇄collapsed morph) ───────────────────────────────

@OptIn(ExperimentalFoundationApi::class)
@Composable
private fun CompactRailRow(
    session: Session,
    isActive: Boolean,
    busy: Boolean,
    needsInput: Boolean,
    accent: Color,
    progress: () -> Float,
    railVisible: Boolean,
    onClick: () -> Unit,
    onLongPress: () -> Unit,
    hasChildren: Boolean,
    expanded: Boolean,
    onToggleExpand: () -> Unit,
    pendingPermission: PermissionRequest?,
    pendingQuestion: QuestionRequest?,
    onApprove: () -> Unit,
    onDeny: () -> Unit,
    onReply: (List<List<String>>) -> Unit,
    onSkip: () -> Unit,
    isReplying: Boolean,
) {
    // Flip the structural bits (drop the inline actions) once, at the midpoint — not per frame.
    val open by remember { derivedStateOf { progress() > 0.5f } }
    val container = SecondaryContainer // hoisted: a @Composable token can't be read in a draw lambda

    Column(Modifier.fillMaxWidth()) {
        Box(
            Modifier
                .fillMaxWidth()
                .heightIn(min = RailRowBand)
                .testTag("session-row:${session.id}")
                // Clip the open content (laid out at the full open width) to the live rail width, so
                // the title resizes off the right edge as the rail narrows instead of overflowing.
                .clipToBounds()
                .combinedClickable(
                    interactionSource = remember { MutableInteractionSource() },
                    indication = null,
                    onClick = onClick,
                    onLongClick = onLongPress,
                )
                // Active highlight (drawn as the row background) — ONE shape that resizes from a
                // full-row amber pill (open) into the centered square (collapsed); see
                // railActiveHighlight. No cross-fade of two boxes.
                .railActiveHighlight(active = isActive, progress = progress, container = container, accent = accent),
        ) {
            // (1) Letter — the COLLAPSED glyph. The expanded view shows only the title (no leading
            //     avatar to waste space); the letter is sequenced to fade IN only below [MorphGlyphIn],
            //     AFTER the title has cleared — so the two never overlap (no mid-collapse double-image).
            //     It lands centered in the 60dp band atop the contracted active square.
            Box(
                Modifier
                    .align(Alignment.CenterStart)
                    .padding(start = RailLeftInset)
                    .size(RailAvatarSize)
                    .graphicsLayer { alpha = ((MorphGlyphIn - progress()) / MorphRamp).coerceIn(0f, 1f) },
                contentAlignment = Alignment.Center,
            ) {
                Text(
                    text = sessionInitial(session.title),
                    fontFamily = Opcode42Mono,
                    fontSize = 13.sp,
                    fontWeight = FontWeight.Bold,
                    color = if (isActive) OnSurface else OnSurfaceVariant,
                )
            }
            // (2) Open content — title + status/`time · workdir` meta, using the full width from the
            //     left (no avatar indent). Held at the open width (railContentWidth) so it clips off
            //     the right edge as the rail narrows (a resize, not a squeeze). Its alpha rides the
            //     high, steep [TitleGone]/[TitleRamp] window so the name only shows while the rail is
            //     near-open and always clears before the collapsed letter fades in (no overlap).
            Column(
                Modifier
                    .align(Alignment.CenterStart)
                    .railContentWidth()
                    .padding(start = 16.dp, end = if (busy) 30.dp else 12.dp)
                    .graphicsLayer { alpha = ((progress() - TitleGone) / TitleRamp).coerceIn(0f, 1f) },
            ) {
                Text(
                    text = session.title?.takeIf { it.isNotBlank() } ?: "New session",
                    fontSize = 13.5.sp,
                    fontWeight = if (isActive) FontWeight.Medium else FontWeight.Normal,
                    color = if (isActive) OnSurface else OnSurfaceVariant,
                    maxLines = 1,
                    overflow = TextOverflow.Ellipsis,
                    // Optical nudge: title 1dp down, meta 1dp up — tightens the pair on the row.
                    modifier = Modifier.offset(y = 1.dp),
                )
                val dir = session.directory?.substringAfterLast('/')?.takeIf { it.isNotBlank() }
                val rel = relativeTime(session.time?.updated ?: session.time?.created ?: 0L)
                    .takeIf { it.isNotEmpty() }
                // Meta = live status (amber) when busy / needs-input, else the relative time
                // (faint); the workdir basename trails the time with a middle dot.
                val meta = when {
                    needsInput -> "needs input"
                    busy && isActive -> listOfNotNull("running", dir).joinToString(" · ")
                    busy -> listOfNotNull("background", dir).joinToString(" · ")
                    else -> listOfNotNull(rel, dir).joinToString(" · ").takeIf { it.isNotEmpty() }
                }
                val metaColor = when {
                    needsInput -> Error
                    busy -> Secondary
                    else -> OnSurfaceFaint
                }
                if (meta != null) {
                    Text(
                        text = meta,
                        fontSize = 12.sp,
                        color = metaColor,
                        maxLines = 1,
                        overflow = TextOverflow.Ellipsis,
                        modifier = Modifier.offset(y = (-1).dp),
                    )
                }
            }
            // (3) Busy loader — a single spinner that translates up + scales from the open
            //     trailing-right onto the collapsed avatar, seating into a bordered badge.
            if (busy) {
                Box(
                    Modifier
                        .offset {
                            val p = progress()
                            val s = SpinnerBadge.toPx()
                            IntOffset(
                                (lerp(SpinX0.toPx(), SpinX1.toPx(), p) - s / 2f).roundToInt(),
                                (lerp(SpinY0.toPx(), SpinY1.toPx(), p) - s / 2f).roundToInt(),
                            )
                        }
                        .size(SpinnerBadge)
                        // Seat the backing disc in only at the collapse tail (matches the letter), so
                        // it doesn't ghost behind the spinner through the middle of the morph.
                        .graphicsLayer { alpha = ((MorphGlyphIn - progress()) / MorphRamp).coerceIn(0f, 1f) }
                        .clip(CircleShape)
                        .background(SurfaceContainerLow)
                        .border(1.dp, Hairline, CircleShape),
                )
                Box(
                    Modifier
                        .offset {
                            val p = progress()
                            val s = SpinnerBaseDp.toPx()
                            IntOffset(
                                (lerp(SpinX0.toPx(), SpinX1.toPx(), p) - s / 2f).roundToInt(),
                                (lerp(SpinY0.toPx(), SpinY1.toPx(), p) - s / 2f).roundToInt(),
                            )
                        }
                        .graphicsLayer {
                            val sc = lerp(SpinScale0, SpinScale1, progress())
                            scaleX = sc
                            scaleY = sc
                        },
                ) {
                    Spinner(size = SpinnerBaseDp, color = accent, spin = railVisible)
                }
            }
            // (4) Subagent expand chevron — trailing-right of the open row, held at the open
            //     width so the row's clipToBounds cuts it off the right edge as the rail narrows
            //     (same resize-clip as the title). Its alpha rides the [TitleGone]/[TitleRamp]
            //     window so it only shows while near-open, clearing before the collapsed letter
            //     fades in. Tapping it (not the row) toggles the subtree. Hidden when no children.
            //     Seated just left of the busy spinner's open X (or at the trailing edge when idle)
            //     so the two never collide.
            if (hasChildren) {
                val chevronOpenX = if (busy) SpinX1 - 22.dp else RailOpenWidth - 18.dp
                Box(
                    Modifier
                        .align(Alignment.CenterStart)
                        .offset {
                            val s = 24.dp.toPx()
                            IntOffset(
                                (chevronOpenX.toPx() - s / 2f).roundToInt(),
                                ((RailRowBand.toPx() - s) / 2f).roundToInt(),
                            )
                        }
                        .size(24.dp)
                        .graphicsLayer { alpha = ((progress() - TitleGone) / TitleRamp).coerceIn(0f, 1f) }
                        .clip(CircleShape)
                        .clickable(onClick = onToggleExpand),
                    contentAlignment = Alignment.Center,
                ) {
                    Icon(
                        if (expanded) Icons.Default.ExpandLess else Icons.Default.ExpandMore,
                        contentDescription = if (expanded) "Collapse subagents" else "Expand subagents",
                        tint = OnSurfaceVariant,
                        modifier = Modifier.size(16.dp),
                    )
                }
            }
        }
        // Inline permission/question actions: fade with the rail, then drop once collapsed.
        if (needsInput && open) {
            SessionPendingActions(
                permission = pendingPermission,
                question = pendingQuestion,
                onApprove = onApprove,
                onDeny = onDeny,
                onReply = onReply,
                onSkip = onSkip,
                modifier = Modifier
                    .testTag("rail-session-interaction")
                    .graphicsLayer { alpha = progress() }
                    .padding(start = 12.dp, end = 12.dp, bottom = 10.dp),
                isReplying = isReplying,
            )
        }
    }
}

// ─── Full-screen list row (status dot + dir · time; unaffected by the rail morph) ──

@OptIn(ExperimentalFoundationApi::class)
@Composable
private fun FullListRow(
    session: Session,
    isActive: Boolean,
    busy: Boolean,
    needsInput: Boolean,
    onClick: () -> Unit,
    onLongPress: () -> Unit,
    hasChildren: Boolean,
    expanded: Boolean,
    onToggleExpand: () -> Unit,
    pendingPermission: PermissionRequest?,
    pendingQuestion: QuestionRequest?,
    onApprove: () -> Unit,
    onDeny: () -> Unit,
    onReply: (List<List<String>>) -> Unit,
    onSkip: () -> Unit,
    isReplying: Boolean,
) {
    Column(
        Modifier
            .fillMaxWidth()
            // Active row: amber selection tint + a 2.5dp amber accent rail down the left
            // (the shared focal-row style, also used by the composer sheets).
            .focalRow(active = isActive),
    ) {
        Row(
            verticalAlignment = Alignment.CenterVertically,
            modifier = Modifier
                .fillMaxWidth()
                .combinedClickable(
                    interactionSource = remember { MutableInteractionSource() },
                    indication = null,
                    onClick = onClick,
                    onLongClick = onLongPress,
                )
                .padding(horizontal = 16.dp, vertical = 10.dp),
        ) {
            StatusLeading(busy = busy, needsInput = needsInput, isActive = isActive)
            Spacer(Modifier.width(10.dp))
            Column(Modifier.weight(1f)) {
                Text(
                    text = session.title?.takeIf { it.isNotBlank() } ?: "New session",
                    fontSize = 15.sp,
                    fontWeight = if (isActive) FontWeight.Medium else FontWeight.Normal,
                    color = OnSurface,
                    maxLines = 1,
                    overflow = TextOverflow.Ellipsis,
                )
                val dir = session.directory?.substringAfterLast('/')?.takeIf { it.isNotBlank() }
                val rel = relativeTime(session.time?.updated ?: session.time?.created ?: 0L)
                    .takeIf { it.isNotEmpty() }
                val meta = listOfNotNull(dir, rel).joinToString("  ·  ").takeIf { it.isNotEmpty() }
                if (meta != null) {
                    Text(
                        text = meta,
                        fontSize = 12.sp,
                        color = OnSurfaceVariant,
                        maxLines = 1,
                        overflow = TextOverflow.Ellipsis,
                    )
                }
            }
            // Subagent expand chevron — trailing-right of the row. Tapping it (not the row)
            // toggles the indented subtree below. Hidden when the parent has no children.
            if (hasChildren) {
                Box(
                    Modifier
                        .size(28.dp)
                        .clip(CircleShape)
                        .clickable(onClick = onToggleExpand),
                    contentAlignment = Alignment.Center,
                ) {
                    Icon(
                        if (expanded) Icons.Default.ExpandLess else Icons.Default.ExpandMore,
                        contentDescription = if (expanded) "Collapse subagents" else "Expand subagents",
                        tint = OnSurfaceVariant,
                        modifier = Modifier.size(18.dp),
                    )
                }
            }
        }
        if (needsInput) {
            SessionPendingActions(
                permission = pendingPermission,
                question = pendingQuestion,
                onApprove = onApprove,
                onDeny = onDeny,
                onReply = onReply,
                onSkip = onSkip,
                modifier = Modifier.padding(start = 16.dp, end = 16.dp, bottom = 10.dp),
                isReplying = isReplying,
            )
        }
    }
}

/** First letter of a session title, for the collapsed-rail avatar. */
private fun sessionInitial(title: String?): String =
    title?.trim()?.firstOrNull()?.uppercaseChar()?.toString() ?: "?"

/** Leading status indicator (full list): spinner while busy, else a dot (needs-input / active / idle). */
@Composable
private fun StatusLeading(busy: Boolean, needsInput: Boolean, isActive: Boolean) {
    if (busy) {
        SessionStatusSpinner("busy", Modifier)
        return
    }
    val color = when {
        needsInput -> Error
        isActive -> Primary
        else -> OnSurfaceGhost
    }
    Box(Modifier.size(12.dp), contentAlignment = Alignment.Center) {
        Box(Modifier.size(7.dp).clip(CircleShape).background(color))
    }
}

/**
 * The indented subagent subtree rendered under an expanded parent row in the rail and the full
 * list. Each child is a single tappable line: a leading status glyph (spinner when busy, dot
 * otherwise), the child title, and a faint relative-time/workdir meta. The indentation visually
 * nests the child under its parent; tapping the row navigates to the child session.
 *
 * In the rail the subtree fades with [progress] (it retracts with the rail) and indents less than
 * in the full list to fit the narrow 220dp band.
 */
@OptIn(ExperimentalFoundationApi::class)
@Composable
private fun SubAgentChildren(
    children: List<Session>,
    statuses: Map<String, String>,
    onOpen: (Session) -> Unit,
    activeChildId: String?,
    compact: Boolean,
    progress: () -> Float = { 1f },
    railVisible: Boolean = true,
    modifier: Modifier = Modifier,
) {
    val indent = if (compact) 20.dp else 32.dp
    Column(
        modifier
            .fillMaxWidth()
            .then(if (compact) Modifier.graphicsLayer { alpha = progress() } else Modifier),
    ) {
        children.forEach { child ->
            val busy = isSessionBusy(statuses[child.id])
            val isActive = child.id == activeChildId
            Row(
                verticalAlignment = Alignment.CenterVertically,
                modifier = Modifier
                    .fillMaxWidth()
                    .combinedClickable(
                        interactionSource = remember { MutableInteractionSource() },
                        indication = null,
                        onClick = { onOpen(child) },
                    )
                    .padding(start = indent, end = if (compact) 12.dp else 16.dp, top = 6.dp, bottom = 6.dp),
            ) {
                if (busy) {
                    SessionStatusSpinner("busy", Modifier.size(12.dp), spin = railVisible)
                } else {
                    Box(Modifier.size(12.dp), contentAlignment = Alignment.Center) {
                        Box(
                            Modifier
                                .size(6.dp)
                                .clip(CircleShape)
                                .background(if (isActive) Primary else OnSurfaceGhost)
                        )
                    }
                }
                Spacer(Modifier.width(8.dp))
                Column(Modifier.weight(1f)) {
                    Text(
                        text = child.title?.takeIf { it.isNotBlank() } ?: "Subagent",
                        fontSize = if (compact) 12.5.sp else 13.5.sp,
                        fontWeight = if (isActive) FontWeight.Medium else FontWeight.Normal,
                        color = if (isActive) OnSurface else OnSurfaceVariant,
                        maxLines = 1,
                        overflow = TextOverflow.Ellipsis,
                    )
                    val dir = child.directory?.substringAfterLast('/')?.takeIf { it.isNotBlank() }
                    val rel = relativeTime(child.time?.updated ?: child.time?.created ?: 0L)
                        .takeIf { it.isNotEmpty() }
                    val meta = listOfNotNull(rel, dir).joinToString(" · ").takeIf { it.isNotEmpty() }
                    if (meta != null) {
                        Text(
                            text = meta,
                            fontSize = 11.sp,
                            color = OnSurfaceFaint,
                            maxLines = 1,
                            overflow = TextOverflow.Ellipsis,
                        )
                    }
                }
            }
        }
    }
}
