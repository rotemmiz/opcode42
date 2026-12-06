package dev.opcode42.app.ui

import androidx.activity.ComponentActivity
import androidx.activity.compose.LocalActivity
import androidx.compose.animation.core.FastOutSlowInEasing
import androidx.compose.animation.core.animateFloatAsState
import androidx.compose.animation.core.tween
import androidx.compose.foundation.BorderStroke
import androidx.compose.foundation.background
import androidx.compose.foundation.border
import androidx.compose.foundation.clickable
import androidx.compose.foundation.gestures.detectHorizontalDragGestures
import androidx.compose.foundation.layout.*
import androidx.compose.foundation.lazy.rememberLazyListState
import androidx.compose.foundation.rememberScrollState
import androidx.compose.foundation.shape.CircleShape
import androidx.compose.foundation.shape.RoundedCornerShape
import androidx.compose.foundation.verticalScroll
import androidx.compose.material.icons.Icons
import androidx.compose.material.icons.automirrored.filled.FormatListBulleted
import androidx.compose.material.icons.automirrored.filled.KeyboardArrowLeft
import androidx.compose.material.icons.filled.Add
import androidx.compose.material.icons.filled.Check
import androidx.compose.material.icons.filled.Checklist
import androidx.compose.material.icons.filled.LightMode
import androidx.compose.material.icons.filled.Settings
import androidx.compose.material.icons.automirrored.outlined.InsertDriveFile
import androidx.compose.material.icons.outlined.ChatBubbleOutline
import androidx.compose.material.icons.outlined.Difference
import androidx.compose.material.icons.outlined.FileOpen
import androidx.compose.material3.*
import androidx.compose.material3.adaptive.ExperimentalMaterial3AdaptiveApi
import androidx.compose.material3.adaptive.currentWindowAdaptiveInfo
import androidx.compose.runtime.*
import androidx.compose.runtime.saveable.rememberSaveable
import androidx.compose.ui.Alignment
import androidx.compose.ui.Modifier
import androidx.compose.ui.draw.clip
import androidx.compose.ui.draw.drawBehind
import androidx.compose.ui.geometry.Size
import androidx.compose.ui.graphics.graphicsLayer
import androidx.compose.ui.input.pointer.pointerInput
import androidx.compose.ui.layout.layout
import androidx.compose.ui.text.TextStyle
import androidx.compose.ui.text.font.FontWeight
import androidx.compose.ui.text.style.TextOverflow
import androidx.compose.ui.unit.IntOffset
import androidx.compose.ui.unit.dp
import androidx.compose.ui.unit.lerp
import androidx.compose.ui.unit.sp
import androidx.hilt.navigation.compose.hiltViewModel
import androidx.lifecycle.compose.collectAsStateWithLifecycle
import androidx.window.core.layout.WindowHeightSizeClass
import androidx.window.core.layout.WindowWidthSizeClass
import dev.opcode42.core.model.CommandInfo
import dev.opcode42.core.model.Session
import dev.opcode42.core.model.SnapshotFileDiff
import dev.opcode42.core.model.TokenUsage
import dev.opcode42.core.design.brand.Spinner
import dev.opcode42.core.design.format.formatCompactCount
import dev.opcode42.core.design.rail.*
import dev.opcode42.core.design.text.StartEllipsisText
import dev.opcode42.core.design.theme.*
import dev.opcode42.feature.chat.ChatViewModel
import dev.opcode42.feature.chat.DRAFT_SESSION_ID
import dev.opcode42.feature.chat.TodoItem
import dev.opcode42.feature.chat.ui.*
import dev.opcode42.feature.sessions.SessionFilter
import dev.opcode42.feature.sessions.relativeTime
import dev.opcode42.feature.sessions.SessionListEvent
import dev.opcode42.feature.sessions.SessionListUiState
import dev.opcode42.feature.sessions.SessionListViewModel
import dev.opcode42.core.model.Project
import dev.opcode42.core.sdk.WorkspaceOption
import dev.opcode42.feature.sessions.ui.SessionBrowser
import kotlin.math.roundToInt
import kotlinx.coroutines.launch

/** How the collapsible left sessions menu is presented. Closed by default in both modes. */
enum class LeftRailMode { Overlay, InlinePush }

/** Resolved chat layout for the current window — see [chatLayoutFor]. */
data class ChatLayout(
    /** Chat fills the whole window (no persistent right panel). */
    val singlePane: Boolean,
    /** The right session-info panel is shown persistently ("always available"). */
    val showRightPanel: Boolean,
    /** Presentation of the collapsible left sessions menu. */
    val leftRailMode: LeftRailMode,
    /** Expanded width: the rail is open by default (the full triptych), not closed. */
    val railPersistent: Boolean,
    /** The width tier this layout was resolved for — drives adaptive sizing (A3). */
    val tier: ChatPaneTier,
)

/** The three standard width tiers — Material `WindowWidthSizeClass` breakpoints (600/840dp). */
enum class ChatPaneTier { Compact, Medium, Expanded }

internal fun chatPaneTier(width: WindowWidthSizeClass): ChatPaneTier = when (width) {
    WindowWidthSizeClass.COMPACT -> ChatPaneTier.Compact
    WindowWidthSizeClass.MEDIUM -> ChatPaneTier.Medium
    else -> ChatPaneTier.Expanded
}

/** A3 — Adaptive right info-panel width: 280dp on compact, 320dp on medium, 360dp on expanded. */
internal fun infoPanelWidth(layout: ChatLayout): androidx.compose.ui.unit.Dp = when (layout.tier) {
    ChatPaneTier.Compact -> 280.dp
    ChatPaneTier.Medium -> 320.dp
    ChatPaneTier.Expanded -> 360.dp
}

/**
 * Derive the chat layout from the window's **width size class** — the standard Material
 * `WindowWidthSizeClass` (canonical 600/840dp breakpoints), so split-screen, freeform,
 * DeX and desktop windows all re-evaluate the same rule.
 *
 * Three tiers:
 *  - **Compact** (<600dp — phone portrait, folded cover, narrow split): single pane,
 *    **overlay** sessions drawer, no right panel.
 *  - **Medium** (600–839dp — foldable, tablet portrait, large-phone landscape): chat +
 *    persistent right info panel, with an **inline-push** rail closed by default.
 *  - **Expanded** (≥840dp — tablet landscape, unfolded foldable, desktop): the full
 *    **triptych** — rail open by default and persistent, alongside chat + right panel —
 *    except on a short (Compact-height) window (large phone in landscape), where the
 *    rail stays closed so three panes don't crowd a shallow viewport.
 */
internal fun chatLayoutFor(
    width: WindowWidthSizeClass,
    height: WindowHeightSizeClass,
): ChatLayout {
    val tier = chatPaneTier(width)
    return when (tier) {
        ChatPaneTier.Compact -> ChatLayout(
            singlePane = true,
            showRightPanel = false,
            leftRailMode = LeftRailMode.Overlay,
            railPersistent = false,
            tier = tier,
        )
        ChatPaneTier.Medium -> ChatLayout(
            singlePane = false,
            showRightPanel = true,
            leftRailMode = LeftRailMode.InlinePush,
            railPersistent = false,
            tier = tier,
        )
        ChatPaneTier.Expanded -> ChatLayout(
            singlePane = false,
            showRightPanel = true,
            leftRailMode = LeftRailMode.InlinePush,
            // Persistent triptych only when there's vertical room; a short Expanded-width
            // window (large phone in landscape) keeps the rail closed by default.
            railPersistent = height != WindowHeightSizeClass.COMPACT,
            tier = tier,
        )
    }
}

/**
 * Adaptive layout host for the chat experience. Layout is inferred by [chatLayoutFor]
 * from the window's width + height size class.
 *
 * The left sessions menu is **closed by default** on every form factor — an overlay
 * drawer on compact width, an inline-push rail on wider windows — and surfaces a
 * per-session spinner plus inline permission/question actions so a background session
 * can be answered from the menu itself. The right info panel is persistent on every
 * window wider than compact. System-bar insets are consumed once here; inner panes opt
 * out via applySystemInsets=false. TODOs move from the chat dock to the info panel
 * whenever the panel is visible.
 */
@OptIn(ExperimentalMaterial3AdaptiveApi::class)
@Composable
fun AdaptiveChatScreen(
    sessionId: String,
    onSessionsDeleted: (Set<String>) -> Unit,
    onOpenTerminal: (String) -> Unit,
    onNavigateToSession: (String) -> Unit,
    onOpenPersistentTerminal: (() -> Unit)? = null,
    onNewSession: () -> Unit = {},
    onOpenTasksBoard: () -> Unit = {},
    onOpenSettings: () -> Unit = {},
    onCycleTheme: () -> Unit = {},
    chatViewModel: ChatViewModel = hiltViewModel(),
    // The sessions rail is shared across chat destinations: scope its ViewModel to the
    // Activity (not the per-session nav entry) so switching sessions doesn't tear down and
    // reload the rail — otherwise the menu blanks out and repopulates on every switch.
    sessionListViewModel: SessionListViewModel =
        hiltViewModel(checkNotNull(LocalActivity.current) as ComponentActivity),
) {
    val sessionListState by sessionListViewModel.uiState.collectAsStateWithLifecycle()
    val chatUiState by chatViewModel.uiState.collectAsStateWithLifecycle()
    val chatCommands by chatViewModel.commands.collectAsStateWithLifecycle()
    // Both rail layouts host the same transcript at different composition locations.
    val transcriptState = rememberLazyListState()
    val stickToBottom = rememberSaveable(sessionId) { mutableStateOf(true) }
    val pickAttachment = rememberPromptAttachmentPicker(chatViewModel)

    // A tapped CHANGES row opens the diff viewer for that file; null = closed.
    var openDiff by remember { mutableStateOf<SnapshotFileDiff?>(null) }

    // Session-list action errors (rename/archive/delete/reply/… from the rail) surface here — the
    // rail is the app's only session-list surface, so without this collector those events would
    // have no consumer. (Chat-side errors are handled by ChatScreen.)
    val sessionSnackbar = remember { SnackbarHostState() }
    LaunchedEffect(Unit) {
        sessionListViewModel.events.collect { event ->
            when (event) {
                is SessionListEvent.ShowError -> sessionSnackbar.showSnackbar(event.message)
            }
        }
    }
    // There is no full-screen session-list error surface anymore (the rail is the only session
    // list), so a catastrophic load failure is surfaced here as a snackbar instead.
    LaunchedEffect(sessionListState.error) {
        sessionListState.error?.let { sessionSnackbar.showSnackbar(it) }
    }
    val transcriptTransfer = rememberTranscriptTransfer(
        connectionIdentity = sessionListViewModel::transcriptConnectionIdentity,
        exportTranscript = sessionListViewModel::exportTranscript,
        importTranscript = sessionListViewModel::importTranscript,
        onImported = { session ->
            sessionListViewModel.loadSessions()
            onNavigateToSession(session.id)
        },
        onError = { sessionSnackbar.showSnackbar(it) },
    )

    val windowSize = currentWindowAdaptiveInfo().windowSizeClass
    val layout = remember(windowSize.windowWidthSizeClass, windowSize.windowHeightSizeClass) {
        chatLayoutFor(windowSize.windowWidthSizeClass, windowSize.windowHeightSizeClass)
    }

    val scope = rememberCoroutineScope()
    val drawerState = rememberDrawerState(DrawerValue.Closed)
    // Inline-push rail visibility. Open by default at Expanded width (the persistent
    // triptych), closed otherwise; re-keyed on layout so a change (e.g. fold/unfold or a
    // rotation across a breakpoint) resets to the tier's default rather than reopening
    // with stale state. The effect closes the overlay drawer on the same change so it
    // never lingers when the layout switches out of overlay mode.
    var railOpen by remember(layout) { mutableStateOf(layout.railPersistent) }
    LaunchedEffect(layout) {
        if (drawerState.isOpen) drawerState.close()
    }
    // The rail's open⇄collapsed morph progress (1f = open 220dp, 0f = collapsed 60dp). Declared
    // WITHOUT `by` so the host never recomposes per frame; the provider is read only inside the
    // draw/layout lambdas of the rail's children (see Modifier.railWidth, NavRailPane, SessionRow).
    val railProgress = animateFloatAsState(
        targetValue = if (railOpen) 1f else 0f,
        animationSpec = tween(durationMillis = 240, easing = FastOutSlowInEasing),
        label = "railProgress",
    )
    val railProgressProvider: () -> Float = { railProgress.value }

    // Right info panel: collapsible, ON by default. Re-keyed on layout so it returns to open
    // when the layout changes. The draft/empty-content auto-collapse is computed after
    // aggregatedDiffs is available (below). Only meaningful when the layout has a right panel.
    var infoPanelOpen by remember(layout) { mutableStateOf(true) }
    val rightPanelVisible = layout.showRightPanel && infoPanelOpen

    // Badge the menu button when a session *other than the current one* needs the user,
    // so a background permission/question is noticeable while the menu is collapsed.
    val needsAttentionElsewhere = remember(
        sessionListState.pendingPermissions,
        sessionListState.pendingQuestions,
        sessionId,
    ) {
        (sessionListState.pendingPermissions.keys + sessionListState.pendingQuestions.keys)
            .any { it != sessionId }
    }

    val toggleMenu: () -> Unit = {
        when (layout.leftRailMode) {
            LeftRailMode.Overlay -> scope.launch {
                if (drawerState.isOpen) drawerState.close() else drawerState.open()
            }
            LeftRailMode.InlinePush -> railOpen = !railOpen
        }
    }
    val showMenu: () -> Unit = {
        when (layout.leftRailMode) {
            LeftRailMode.Overlay -> scope.launch { drawerState.open() }
            LeftRailMode.InlinePush -> railOpen = true
        }
    }

    val archiveSession: (String) -> Unit = { id ->
        sessionListViewModel.archiveSession(id) { if (id == sessionId) onNewSession() }
    }
    val deleteSession: (String) -> Unit = { id ->
        sessionListViewModel.deleteSession(id, onSessionsDeleted)
    }
    val forkSession: (String) -> Unit = { id ->
        sessionListViewModel.forkSession(id) { onNavigateToSession(it.id) }
    }

    // onSelect runs when a session/new-session is chosen (it may keep a persistent rail
    // open); onCollapse runs only for the explicit collapse chevron (it always closes);
    // onExpand re-opens from the collapsed band; progress drives the open⇄collapsed morph.
    val railPane: @Composable (Modifier, () -> Unit, () -> Unit, () -> Unit, () -> Float, Boolean) -> Unit =
        { mod, onSelect, onCollapse, onExpand, progress, railVisible ->
            NavRailPane(
                uiState = sessionListState,
                activeSessionId = sessionId,
                onSelectSession = { id -> onSelect(); onNavigateToSession(id) },
                onNewSession = {
                    onSelect()
                    onNewSession()
                },
                onOpenTasksBoard = onOpenTasksBoard,
                onQueryChange = sessionListViewModel::setQuery,
                onFilterChange = sessionListViewModel::setFilter,
                onSelectLocation = { project, workspace ->
                    sessionListViewModel.selectLocation(project, workspace)
                    if (sessionId != DRAFT_SESSION_ID) onNewSession()
                },
                onLoadMore = sessionListViewModel::loadMoreSessions,
                onRetrySessions = sessionListViewModel::loadSessions,
                onRename = sessionListViewModel::renameSession,
                onArchive = archiveSession,
                onRestore = sessionListViewModel::restoreSession,
                onShowArchived = sessionListViewModel::setShowArchived,
                onFork = forkSession,
                onDelete = deleteSession,
                onReplyPermission = { connection, sessionId, requestId, reply ->
                    sessionListViewModel.replyPermission(connection, sessionId, requestId, reply)
                },
                onReplyQuestion = { id, answers ->
                    sessionListViewModel.replyQuestion(id, answers)
                },
                onSkipQuestion = sessionListViewModel::rejectQuestion,
                onImportTranscript = {
                    val location = sessionListState.location
                    transcriptTransfer.openImport(location.resolvedDirectory ?: location.directoryToResolve)
                },
                transcriptTransferBusy = transcriptTransfer.busy,
                onCollapse = onCollapse,
                onExpand = onExpand,
                // Dismiss the menu first (closes the overlay drawer / collapses a non-persistent
                // rail) like onSelectSession/onNewSession, so Back from Settings doesn't reopen it.
                onOpenSettings = { onSelect(); onOpenSettings() },
                onCycleTheme = onCycleTheme,
                showChevron = layout.leftRailMode == LeftRailMode.InlinePush,
                progress = progress,
                railVisible = railVisible,
                modifier = mod,
            )
        }

    val aggregatedDiffs = remember(chatUiState.changedFiles, chatUiState.session?.directory) {
        val dir = chatUiState.session?.directory
        // The daemon's `git status` (/vcs/status): the *net* changed files for the working
        // tree — one entry per file, repo-relative — not the per-message snapshot churn.
        // relativeToDir is a safety no-op for already-relative paths; sort biggest-first so
        // the focal (amber) row is the largest change.
        chatUiState.changedFiles
            .map { it.copy(file = relativeToDir(it.file, dir)) }
            .sortedByDescending { it.additions + it.deletions }
    }

    // Auto-collapse the right info panel on a draft when it would be empty (no
    // session/todos/diffs/tokens), and auto-re-open when the first turn produces content.
    // Re-keyed on layout + draft + content presence so both transitions are animated.
    val isDraftSession = sessionId == DRAFT_SESSION_ID
    val infoPanelHasContent = chatUiState.session != null ||
        chatUiState.todos.isNotEmpty() || aggregatedDiffs.isNotEmpty() ||
        chatUiState.contextTokens != null
    LaunchedEffect(layout, isDraftSession, infoPanelHasContent) {
        if (isDraftSession && !infoPanelHasContent) infoPanelOpen = false
        // C2 — Auto-open the panel when the first turn produces data (was closed on draft).
        if (isDraftSession && infoPanelHasContent && !infoPanelOpen) infoPanelOpen = true
    }

    // The right context sidebar. Rendered as a slot inside ChatScreen in multi-pane.
    // Mounted whenever layout.showRightPanel is true, so ChatScreen can run smooth
    // enter/exit open/close slide animations.
    val infoSlot: (@Composable () -> Unit)? = if (layout.showRightPanel) {
        {
            SessionInfoPanel(
                session = chatUiState.session,
                agentMode = chatUiState.agentMode,
                modelID = chatUiState.modelID,
                providerID = chatUiState.providerID,
                tokens = chatUiState.contextTokens,
                contextLimit = chatUiState.contextLimit,
                todos = chatUiState.todos,
                diffs = aggregatedDiffs,
                commands = chatCommands,
                messageCount = chatUiState.messages.size,
                onDiffClick = { openDiff = it },
                modifier = Modifier.width(infoPanelWidth(layout)).fillMaxHeight(),
            )
        }
    } else {
        null
    }

    // The chat surface. In multi-pane it hosts the [infoContent] sidebar so the top bar
    // spans the chat area (stream + sidebar); the rail stays outside (see InlinePush).
    val chat: @Composable (infoContent: (@Composable () -> Unit)?) -> Unit = { infoContent ->
        ChatScreen(
            sessionId = sessionId,
            listState = transcriptState,
            onPickAttachment = pickAttachment,
            stickToBottom = stickToBottom,
            onOpenTerminal = onOpenTerminal,
            onOpenPersistentTerminal = onOpenPersistentTerminal,
            onNavigateToSession = { id ->
                if (isDraftSession) sessionListViewModel.loadSessions()
                onNavigateToSession(id)
            },
            onRenameSession = { sessionListViewModel.renameSession(sessionId, it) },
            onForkSession = { forkSession(sessionId) },
            onArchiveSession = { archiveSession(sessionId) },
            onRestoreSession = { sessionListViewModel.restoreSession(sessionId) },
            onDeleteSession = { deleteSession(sessionId) },
            onExportTranscript = { transcriptTransfer.share(sessionId) },
            sessionMutationInProgress = sessionId in sessionListState.mutatingSessions,
            draftDirectory = sessionListState.location.resolvedDirectory,
            draftLocationPending = sessionListState.location.needsResolution,
            onNewSession = onNewSession,
            onOpenTasksBoard = onOpenTasksBoard,
            applySystemInsets = false,
            isMultiPane = !layout.singlePane,
            onToggleNavRail = toggleMenu,
            onOpenSessions = showMenu,
            attentionBadge = needsAttentionElsewhere,
            showInfoToggle = layout.showRightPanel,
            infoPanelOpen = infoPanelOpen,
            onToggleInfoPanel = { infoPanelOpen = !infoPanelOpen },
            showTodoSheet = !rightPanelVisible,
            isDraft = sessionId == DRAFT_SESSION_ID,
            infoContent = infoContent,
            infoPanelWidth = infoPanelWidth(layout),
            viewModel = chatViewModel,
        )
    }

    // Moving the chat between rail layouts retains the editor and its focus target.
    val currentChat by rememberUpdatedState(chat)
    val movableChat = remember {
        movableContentOf<(@Composable () -> Unit)?> { info -> currentChat(info) }
    }

    // The inline rail: a single pane that MORPHS between the open 220dp rail and the
    // collapsed 60dp icon band, width-driven by railProgress (no hard swap). Selecting a
    // session keeps a persistent (Expanded) rail open; only a manually-opened Medium rail
    // collapses. The collapse chevron closes; the expand chevron / collapsed search re-opens.
    val railSlot: @Composable () -> Unit = {
        // InlinePush rail is always on-screen (composed beside the chat), so spinners animate.
        // The collapsed band still shows a busy spinner — it's visible.
        railPane(
            Modifier.railWidth(railProgressProvider).fillMaxHeight(),
            { if (!layout.railPersistent) railOpen = false },
            { railOpen = false },
            { railOpen = true },
            railProgressProvider,
            true,
        )
    }

    // Back-handler priority: close the overlay drawer / collapse the inline rail before
    // letting the system back pop the nav stack. (Sheets inside ChatScreen handle their own
    // back via ModalBottomSheet's onDismissRequest.)
    androidx.activity.compose.BackHandler(
        enabled = (layout.leftRailMode == LeftRailMode.Overlay && drawerState.isOpen) ||
            (layout.leftRailMode == LeftRailMode.InlinePush && railOpen && !layout.railPersistent),
    ) {
        when (layout.leftRailMode) {
            LeftRailMode.Overlay -> scope.launch { drawerState.close() }
            LeftRailMode.InlinePush -> railOpen = false
        }
    }

    Box(
        Modifier
            .fillMaxSize()
            .background(Surface),
            // No systemBarsPadding here — content draws behind the bars (true edge-to-edge /
            // immersive). Each pane applies its own insets: ChatScreen's top bar uses
            // statusBarsPadding, the composer uses ime+navBars padding. The rail extends to
            // the top/bottom edge under the bars for a full-bleed look.
    ) {
        when (layout.leftRailMode) {
            // Compact width: single pane — the sessions menu floats over the chat as a
            // scrim drawer; the chat hosts no sidebar (rail = drawer). A left-edge swipe
            // opens the drawer (the native Android nav-drawer gesture).
            LeftRailMode.Overlay -> ModalNavigationDrawer(
                drawerState = drawerState,
                drawerContent = {
                    ModalDrawerSheet(
                        Modifier.width(300.dp),
                        drawerContainerColor = Surface,
                        drawerShape = RoundedCornerShape(0.dp),
                    ) {
                        val closeDrawer = { scope.launch { drawerState.close() }; Unit }
                        // The overlay drawer always shows the full rail (no morph): progress = 1f.
                        // Suppress spinner animations when the drawer is closed — the drawer's
                        // content is composed even when hidden, so without this the busy-session
                        // spinners would drive 60fps redraws off-screen (the phone idle case).
                        railPane(Modifier.fillMaxSize(), closeDrawer, closeDrawer, {}, { 1f }, drawerState.isOpen)
                    }
                },
            ) {
                Box(
                    Modifier
                        .fillMaxSize()
                        .pointerInput(Unit) {
                            // B2 — Edge-swipe to open the drawer on phones: detect a rightward
                            // drag starting from the left ~24dp edge. Matches DrawerLayout's
                            // default nav-drawer gesture.
                            val edgeWidthPx = 24.dp.toPx()
                            detectHorizontalDragGestures(
                                onDragStart = { offset ->
                                    if (!drawerState.isOpen && offset.x <= edgeWidthPx) {
                                        scope.launch { drawerState.open() }
                                    }
                                },
                                onHorizontalDrag = { _, _ -> },
                                onDragEnd = {},
                                onDragCancel = {},
                            )
                        },
                ) {
                    movableChat(null)
                }
            }
            // Wider windows: the sessions rail sits BESIDE the chat (outside it), so the
            // chat's top bar spans only the chat area (stream + sidebar) and stops at the
            // rail's edge — it does not extend left over the rail. Open = the full 220dp
            // rail; collapsed = the 60dp icon band.
            LeftRailMode.InlinePush -> Row(Modifier.fillMaxSize()) {
                railSlot()
                Box(Modifier.width(1.dp).fillMaxHeight().background(Hairline))
                // Crossfade the chat content on session switch so a collapsed-rail tap produces
                // a visible motion (the NavHost chat↔chat transition is suppressed for in-place
                // swaps; this restores a smooth content change without a full-screen slide).
                @Suppress("UnusedCrossfadeTargetStateParameter")
                androidx.compose.animation.Crossfade(
                    targetState = sessionId,
                    animationSpec = tween(durationMillis = 200, easing = FastOutSlowInEasing),
                    label = "chatSwap",
                    modifier = Modifier.weight(1f).fillMaxHeight(),
                ) { _ ->
                    movableChat(infoSlot)
                }
            }
        }

        SnackbarHost(sessionSnackbar, Modifier.align(Alignment.BottomCenter))

        // A tapped CHANGES row → the diff viewer for that file, in the chat's diff style.
        openDiff?.let { diff ->
            DiffViewerDialog(
                summary = diff,
                loadDiff = chatViewModel::fileDiff,
                onDismiss = { openDiff = null },
            )
        }
    }
}

// ─── Rail width morph ──────────────────────────────────────────────────────────

/**
 * Constrains the rail to `lerp(RailCollapsedWidth, RailOpenWidth, progress())`, read in the layout
 * phase so the per-frame morph never recomposes. The chat pane (a `weight(1f)` sibling) reflows smoothly.
 */
private fun Modifier.railWidth(progress: () -> Float): Modifier = layout { measurable, constraints ->
    val w = lerp(RailCollapsedWidth, RailOpenWidth, progress().coerceIn(0f, 1f)).roundToPx()
    val placeable = measurable.measure(constraints.copy(minWidth = w, maxWidth = w))
    layout(w, placeable.height) { placeable.place(0, 0) }
}

// ─── Left nav rail pane ────────────────────────────────────────────────────────

@Composable
internal fun NavRailPane(
    uiState: SessionListUiState,
    activeSessionId: String,
    onSelectSession: (String) -> Unit,
    onNewSession: () -> Unit,
    onOpenTasksBoard: () -> Unit,
    onQueryChange: (String) -> Unit,
    onFilterChange: (SessionFilter) -> Unit,
    onSelectLocation: (Project?, WorkspaceOption?) -> Unit,
    onLoadMore: () -> Unit,
    onRetrySessions: () -> Unit,
    onRename: (String, String) -> Unit,
    onArchive: (String) -> Unit,
    onRestore: (String) -> Unit,
    onShowArchived: (Boolean) -> Unit,
    onFork: (String) -> Unit,
    onDelete: (String) -> Unit,
    onReplyPermission: (Any?, String, String, String) -> Unit,
    onReplyQuestion: (String, List<List<String>>) -> Unit,
    onSkipQuestion: (String) -> Unit,
    onImportTranscript: () -> Unit,
    transcriptTransferBusy: Boolean,
    onCollapse: () -> Unit,
    onExpand: () -> Unit,
    onOpenSettings: () -> Unit,
    onCycleTheme: () -> Unit = {},
    showChevron: Boolean = true,
    progress: () -> Float,
    // When false the rail is not visible (closed drawer). Suppresses busy-spinner animations
    // so off-screen sessions don't drive 60fps redraws.
    railVisible: Boolean = true,
    modifier: Modifier = Modifier,
) {
    // Flip the header's interactivity once at the midpoint (alpha=0 still hit-tests).
    val open by remember { derivedStateOf { progress() > 0.5f } }
    Column(modifier.fillMaxSize().background(SurfaceContainerLow).statusBarsPadding().navigationBarsPadding()) {
        // Header: the wordmark + New fade out as the rail collapses, leaving a single chevron that
        // rotates 180° (collapse "‹" ⇄ expand "›") and slides from the open right edge to the
        // collapsed center.
        Box(Modifier.fillMaxWidth().height(52.dp)) {
            Row(
                verticalAlignment = Alignment.CenterVertically,
                modifier = Modifier
                    // Center the wordmark + New vertically in the 52dp header band so they sit on
                    // the chevron's baseline (which is center-aligned) rather than hugging the top.
                    .align(Alignment.CenterStart)
                    .fillMaxWidth()
                    // Front-load the fade (gone by progress≈0.4) so the wordmark + New never
                    // visibly squeeze as the rail narrows. End padding leaves room for the chevron.
                    .graphicsLayer { alpha = ((progress() - 0.4f) / 0.4f).coerceIn(0f, 1f) }
                    .padding(start = 14.dp, end = 50.dp),
            ) {
                Text(
                    text = "opcode42",
                    fontFamily = Opcode42Mono,
                    fontWeight = FontWeight.Bold,
                    fontSize = 16.sp,
                    letterSpacing = 1.sp,
                    color = OnSurface,
                    maxLines = 1,
                    modifier = Modifier.weight(1f),
                )
                // Subtle bordered "New" (design): surface-container-high fill, hairline border,
                // blue plus. Interactive only when the rail is open (+New is open-only).
                Row(
                    verticalAlignment = Alignment.CenterVertically,
                    modifier = Modifier
                        .clip(MaterialTheme.shapes.small)
                        .background(SurfaceContainerHigh)
                        .border(BorderStroke(1.dp, Hairline), MaterialTheme.shapes.small)
                        .then(if (open) Modifier.clickable(onClick = onNewSession) else Modifier)
                        .padding(horizontal = 9.dp, vertical = 6.dp),
                ) {
                    Icon(Icons.Default.Add, contentDescription = null, tint = Primary, modifier = Modifier.size(14.dp))
                    Spacer(Modifier.width(4.dp))
                    Text("New", fontSize = 12.5.sp, color = OnSurface)
                }
            }
            // One chevron, always present + interactive. Slides open-right (166dp) → collapsed-center
            // (16dp, so the 48dp box centers in the 80dp band) and rotates 180° so "‹" becomes "›".
            // Hidden on the phone overlay drawer (system back closes it — no chevron needed).
            if (showChevron) {
                Box(
                    Modifier
                        .align(Alignment.CenterStart)
                        .offset {
                            IntOffset(androidx.compose.ui.util.lerp(16.dp.toPx(), 166.dp.toPx(), progress()).roundToInt(), 0)
                        }
                        .size(48.dp)
                        .clickable { if (progress() > 0.5f) onCollapse() else onExpand() }
                        .graphicsLayer { rotationZ = (1f - progress()) * 180f },
                    contentAlignment = Alignment.Center,
                ) {
                    Icon(
                        Icons.AutoMirrored.Filled.KeyboardArrowLeft,
                        contentDescription = if (open) "Collapse navigation" else "Expand navigation",
                        tint = OnSurfaceVariant,
                        modifier = Modifier.size(20.dp),
                    )
                }
            }
        }
        HorizontalDivider(color = Hairline, thickness = 1.dp)

        // Conversation / Tasks nav segment — Conversation is the current view (active);
        // Tasks opens the tasks board. Labels fade + icons glide to center as the rail collapses.
        // No horizontal padding here: NavRow spans the full band so the icon centers in 60dp.
        Column(
            modifier = Modifier.padding(vertical = 6.dp),
            verticalArrangement = Arrangement.spacedBy(2.dp),
        ) {
            NavRow(Icons.Outlined.ChatBubbleOutline, "Conversation", active = true, progress = progress, onClick = {})
            NavRow(Icons.AutoMirrored.Filled.FormatListBulleted, "Tasks", active = false, progress = progress, onClick = onOpenTasksBoard)
            NavRow(
                Icons.Outlined.FileOpen, "Import transcript", active = false, progress = progress,
                enabled = !transcriptTransferBusy, onClick = onImportTranscript,
            )
        }
        HorizontalDivider(color = Hairline, thickness = 1.dp, modifier = Modifier.padding(horizontal = 10.dp))

        SessionBrowser(
            uiState = uiState,
            activeSessionId = activeSessionId,
            onOpen = { session -> onSelectSession(session.id) },
            onQueryChange = onQueryChange,
            onFilterChange = onFilterChange,
            onSelectLocation = onSelectLocation,
            onLoadMore = onLoadMore,
            onRetry = onRetrySessions,
            onRename = onRename,
            onArchive = onArchive,
            onRestore = onRestore,
            onShowArchived = onShowArchived,
            onFork = onFork,
            onDelete = onDelete,
            onReplyPermission = onReplyPermission,
            onReplyQuestion = onReplyQuestion,
            onSkipQuestion = onSkipQuestion,
            compact = true,
            containerColor = SurfaceContainerLow,
            progress = progress,
            onExpand = onExpand,
            railVisible = railVisible,
            modifier = Modifier.weight(1f),
        )

        // Persistent footer: a connection-status dot + the active server (host:port). The
        // dot color reflects the real SSE connection state: green (connected), amber
        // (connecting), grey (no server), red (server configured but unreachable). Falls
        // back to "No server" when unset.
        HorizontalDivider(color = Hairline, thickness = 1.dp)
        Row(
            verticalAlignment = Alignment.CenterVertically,
            modifier = Modifier
                .fillMaxWidth()
                .padding(horizontal = 10.dp, vertical = 8.dp),
        ) {
            val hasServer = uiState.serverLabel.orEmpty().isNotEmpty() && uiState.serverLabel != "No server"
            val dotColor = when (uiState.connectionState) {
                is dev.opcode42.core.store.ConnectionState.Connected -> Tertiary
                is dev.opcode42.core.store.ConnectionState.Connecting -> Secondary
                is dev.opcode42.core.store.ConnectionState.Failed -> Error
                is dev.opcode42.core.store.ConnectionState.Disconnected -> if (hasServer) Error else OnSurfaceFaint
            }
            Box(
                Modifier
                    // Open (progress 1): flush left (offset 0) so the path follows it. Collapsed
                    // (progress 0): offset 27dp → dot left edge ≈37, center 40 = the 80dp band's center.
                    .offset { IntOffset(androidx.compose.ui.util.lerp(27.dp.toPx(), 0f, progress()).roundToInt(), 0) }
                    .size(6.dp)
                    .clip(CircleShape)
                    .background(dotColor),
            )
            Spacer(Modifier.width(6.dp))
            // Active server host:port; start-ellipsized so the port survives a narrow rail
            // (…example.com:4096). Fades out as the rail collapses.
            StartEllipsisText(
                // orEmpty+ifEmpty: also fall back when a degenerate URL (e.g. "http://") derives a blank label.
                text = uiState.serverLabel.orEmpty().ifEmpty { "No server" },
                style = TextStyle(fontFamily = Opcode42Mono, fontSize = 11.sp, color = OnSurfaceFaint),
                modifier = Modifier
                    .weight(1f)
                    .graphicsLayer { alpha = progress() },
            )
            // Theme toggle (sun/moon/auto). Cycles Dark → Light → System. Always tappable
            // (even collapsed the icon stays in the 80dp band); fades with the rail.
            IconButton(
                onClick = onCycleTheme,
                enabled = open,
                modifier = Modifier
                    .graphicsLayer { alpha = progress() }
                    .size(36.dp)
            ) {
                Icon(
                    Icons.Default.LightMode,
                    contentDescription = "Toggle theme",
                    tint = OnSurfaceVariant,
                    modifier = Modifier.size(18.dp),
                )
            }
            Spacer(Modifier.width(2.dp))
            // Settings is reached from here: the rail is the app's home surface (there's no
            // standalone session-list screen), so this gear is the path to Settings / Add-Server.
            // Fades with the rail and is tappable only when open (like the +New button).
            IconButton(
                onClick = onOpenSettings,
                enabled = open,
                modifier = Modifier
                    .graphicsLayer { alpha = progress() }
                    .size(36.dp)
            ) {
                Icon(
                    Icons.Default.Settings,
                    contentDescription = "Settings",
                    tint = OnSurfaceVariant,
                    modifier = Modifier.size(18.dp),
                )
            }
        }
    }
}

/** A full-width Conversation / Tasks nav row. The icon is STATIC at the band-center inset (so it's
 *  already centered when the rail collapses to 60dp); only the label fades as [progress] 1f→0f. */
@Composable
private fun NavRow(
    icon: androidx.compose.ui.graphics.vector.ImageVector,
    label: String,
    active: Boolean,
    progress: () -> Float,
    enabled: Boolean = true,
    onClick: () -> Unit,
) {
    val accent = Secondary
    val container = SecondaryContainer // hoisted: a @Composable token can't be read in a draw lambda
    Box(
        Modifier
            .fillMaxWidth()
            .height(40.dp)
            .clickable(enabled = enabled, onClick = onClick)
            // Active highlight — ONE shape that resizes from a full-width pill (open) into the
            // centered square (collapsed); see railActiveHighlight. No cross-fade of two boxes.
            .railActiveHighlight(active = active, progress = progress, container = container, accent = accent),
    ) {
        // Static at inset 22: a 16dp icon there spans 22–38, centered (30) in the 60dp band, so it
        // never moves as the rail retracts — only the label collapses away.
        Icon(
            icon,
            contentDescription = label,
            tint = if (active) accent else OnSurfaceVariant,
            modifier = Modifier
                .align(Alignment.CenterStart)
                .offset {
                    IntOffset(androidx.compose.ui.util.lerp(32.dp.toPx(), 22.dp.toPx(), progress()).roundToInt(), 0)
                }
                .size(16.dp),
        )
        Text(
            text = label,
            fontSize = 13.5.sp,
            color = if (active) OnSurface else OnSurfaceVariant,
            fontWeight = if (active) FontWeight.Medium else FontWeight.Normal,
            maxLines = 1,
            softWrap = false,
            modifier = Modifier
                .align(Alignment.CenterStart)
                .padding(start = 44.dp)
                .graphicsLayer { alpha = progress() },
        )
    }
}

// ─── Right extra pane — session info panel ─────────────────────────────────────

@Composable
internal fun SessionInfoPanel(
    session: Session?,
    agentMode: String?,
    modelID: String?,
    providerID: String?,
    tokens: TokenUsage?,
    contextLimit: Int? = null,
    todos: List<TodoItem>,
    diffs: List<SnapshotFileDiff> = emptyList(),
    commands: List<CommandInfo> = emptyList(),
    messageCount: Int = 0,
    onDiffClick: (SnapshotFileDiff) -> Unit = {},
    modifier: Modifier = Modifier,
) {
    Column(
        modifier
            .fillMaxSize()
            .background(Surface)
            .verticalScroll(rememberScrollState()),
    ) {
        // The model + agent-mode are also shown in the chat top bar; the panel repeats them
        // here (the design's MODEL block) and starts straight at SESSION — no panel header.
        if (session != null) {
            SbSection("SESSION") {
                KV("title", session.title ?: "Untitled", mono = false)
                KV("id", session.id.take(8))
                val created = session.time?.created ?: 0L
                if (created > 0L) {
                    KV("started", startedLabel(created, messageCount))
                }
            }
        }

        if (modelID != null || providerID != null) {
            SbSection("MODEL") {
                Row(
                    verticalAlignment = Alignment.CenterVertically,
                    modifier = Modifier.fillMaxWidth().heightIn(min = 28.dp),
                ) {
                    ModeChip(agentMode ?: "build")
                    if (modelID != null) {
                        Spacer(Modifier.width(8.dp))
                        Text(
                            text = modelID,
                            fontSize = 13.sp,
                            fontWeight = FontWeight.Medium,
                            color = OnSurface,
                            maxLines = 1,
                            overflow = TextOverflow.Ellipsis,
                        )
                    }
                }
                providerID?.let { KV("provider", it.replaceFirstChar { c -> c.uppercase() }) }
            }
        }

        if (tokens != null) {
            val used = tokens.contextFootprint
            // Divide by the model's real context window (opencode prompt/index.tsx:267).
            // The ratio is left uncapped so the % label can read e.g. 105% right before the
            // daemon compacts — opencode shows the same; only the bar fill is clamped. A null
            // limit (model absent from the models.dev catalog) → no denominator and no
            // percentage, matching opencode's `pct = undefined` path (prompt/index.tsx:268).
            // contextLimit is already null-or-positive (resolved in the ViewModel).
            val limit = contextLimit
            val ratio = limit?.let { used.toFloat() / it }
            val barFill = ratio?.coerceIn(0f, 1f)
            SbSection("CONTEXT") {
                Row(Modifier.fillMaxWidth(), verticalAlignment = Alignment.CenterVertically) {
                    Row(Modifier.weight(1f)) {
                        Text(formatCompactCount(used), fontFamily = Opcode42Mono, fontSize = 12.5.sp, color = OnSurface)
                        if (limit != null) {
                            Text(" / ${formatCompactCount(limit.toLong())}", fontFamily = Opcode42Mono, fontSize = 12.5.sp, color = OnSurfaceFaint)
                        }
                    }
                    if (ratio != null) {
                        Text(
                            text = "${(ratio * 100).roundToInt()}%",
                            fontFamily = Opcode42Mono,
                            fontSize = 12.5.sp,
                            color = Primary,
                        )
                    }
                }
                if (barFill != null) {
                    Box(
                        Modifier
                            .fillMaxWidth()
                            .padding(top = 8.dp)
                            .height(6.dp)
                            .clip(RoundedCornerShape(3.dp))
                            .background(SurfaceContainerHighest),
                    ) {
                        Box(Modifier.fillMaxHeight().fillMaxWidth(barFill).background(Primary))
                    }
                } else if (limit == null && used > 0) {
                    // Indeterminate: tokens exist but the model's context limit isn't resolved
                    // yet (providers still loading). Show a shimmer bar instead of blanking.
                    Box(
                        Modifier
                            .fillMaxWidth()
                            .padding(top = 8.dp)
                            .height(6.dp)
                            .clip(RoundedCornerShape(3.dp))
                            .background(SurfaceContainerHighest),
                    ) {
                        Box(Modifier.fillMaxHeight().fillMaxWidth(0.3f).background(OnSurfaceFaint.copy(alpha = 0.4f)))
                    }
                }
                val cost = session?.cost
                if (cost != null && cost > 0.0) {
                    Row(
                        verticalAlignment = Alignment.CenterVertically,
                        modifier = Modifier.padding(top = 9.dp),
                    ) {
                        Text("$", fontFamily = Opcode42Mono, fontSize = 12.sp, color = OnSurfaceFaint)
                        Spacer(Modifier.width(5.dp))
                        Text("%.2f".format(cost), fontFamily = Opcode42Mono, fontSize = 12.sp, color = OnSurfaceVariant)
                        Spacer(Modifier.width(5.dp))
                        Text("this session", fontFamily = Opcode42Mono, fontSize = 12.sp, color = OnSurfaceFaint)
                    }
                }
            }
        }

        if (diffs.isNotEmpty()) {
            SbSection(
                title = "CHANGES",
                count = "${diffs.size} ${if (diffs.size == 1) "file" else "files"}",
                action = {
                    Icon(Icons.Outlined.Difference, contentDescription = null, tint = LinkCyan, modifier = Modifier.size(14.dp))
                },
            ) {
            // Hoist the amber accent out of the per-row draw scope (it's a @Composable token).
            diffs.forEachIndexed { index, diff ->
                // Accent the most-changed file (first — diffs are churn-sorted) with the
                // amber active-row treatment shared with the sessions rail. Only when it
                // stands out: skip a lone row, and a 0/0 (status-only) top row.
                val active = index == 0 && diffs.size > 1 && (diff.additions + diff.deletions) > 0
                Row(
                    verticalAlignment = Alignment.CenterVertically,
                    modifier = Modifier
                        .fillMaxWidth()
                        .clip(RoundedCornerShape(4.dp))
                        .clickable { onDiffClick(diff) }
                        .focalRow(active = active)
                        .padding(vertical = 2.dp),
                ) {
                        Icon(
                            Icons.AutoMirrored.Outlined.InsertDriveFile,
                            contentDescription = null,
                            tint = if (active) Secondary else OnSurfaceFaint,
                            modifier = Modifier.size(13.dp),
                        )
                        Spacer(Modifier.width(6.dp))
                        // Start-ellipsize so the filename + extension (the useful tail) always
                        // survives — a deep path drops its leading dirs, not "…/foo.k…".
                        StartEllipsisText(
                            text = diff.file?.takeIf { it.isNotBlank() } ?: "unknown",
                            style = TextStyle(
                                fontFamily = Opcode42Mono,
                                fontSize = 12.5.sp,
                                color = if (active) Secondary else Tertiary,
                            ),
                            modifier = Modifier.weight(1f),
                        )
                        Spacer(Modifier.width(6.dp))
                        // Always show both counts; a zero stays dim rather than vanishing,
                        // so the +adds / −dels columns line up down the list.
                        Text(
                            text = "+${diff.additions}",
                            fontFamily = Opcode42Mono,
                            fontSize = 12.5.sp,
                            color = if (diff.additions > 0) Tertiary else OnSurfaceFaint,
                        )
                        Spacer(Modifier.width(4.dp))
                        Text(
                            text = "−${diff.deletions}",
                            fontFamily = Opcode42Mono,
                            fontSize = 12.5.sp,
                            color = if (diff.deletions > 0) Error else OnSurfaceFaint,
                        )
                    }
                }
            }
        }

        if (todos.isNotEmpty()) {
            val activeCount = todos.count { it.status == "in_progress" }
            SbSection(
                title = "TODOS",
                count = if (activeCount > 0) "$activeCount active" else null,
                action = {
                    Icon(Icons.Filled.Checklist, contentDescription = null, tint = LinkCyan, modifier = Modifier.size(14.dp))
                },
            ) {
                todos.forEach { todo -> TodoRow(todo) }
            }
        }

        // COMMANDS section removed — it was a read-only listing redundant with the
        // /-palette in the composer (the actionable surface). The palette merges
        // built-in + daemon commands, so no information is lost.

        Spacer(Modifier.height(8.dp))
        // Clear the system gesture bar so the last row isn't hidden behind it. The
        // background (Surface) fills edge-to-edge; only the content is inset.
        Spacer(Modifier.windowInsetsPadding(WindowInsets.navigationBars))
    }
}

/**
 * A bordered section block — the design's `SbSection`: an M3 `labelMedium` kicker in
 * `onSurfaceVariant` (A3 — was a custom purple 11sp bold), an optional mono count, an
 * optional trailing action glyph, then content, closed by a full-bleed hairline divider.
 */
@Composable
private fun SbSection(
    title: String,
    count: String? = null,
    action: (@Composable () -> Unit)? = null,
    content: @Composable ColumnScope.() -> Unit,
) {
    Column {
        Column(Modifier.fillMaxWidth().padding(horizontal = 16.dp, vertical = 14.dp)) {
            Row(
                verticalAlignment = Alignment.CenterVertically,
                modifier = Modifier.fillMaxWidth().padding(bottom = 10.dp),
            ) {
                Text(
                    text = title,
                    style = MaterialTheme.typography.labelMedium,
                    color = MaterialTheme.colorScheme.onSurfaceVariant,
                )
                if (count != null) {
                    Text(
                        text = count,
                        fontFamily = Opcode42Mono,
                        fontSize = 10.5.sp,
                        color = OnSurfaceFaint,
                        modifier = Modifier.padding(start = 7.dp),
                    )
                }
                if (action != null) {
                    Spacer(Modifier.weight(1f))
                    action()
                }
            }
            content()
        }
        HorizontalDivider(color = Hairline, thickness = 1.dp)
    }
}

/** Key→value row (design `KV`): sans key in a fixed gutter, mono-by-default value. */
@Composable
private fun KV(key: String, value: String, mono: Boolean = true) {
    Row(
        modifier = Modifier.fillMaxWidth().heightIn(min = 24.dp),
        verticalAlignment = Alignment.CenterVertically,
    ) {
        Text(text = key, fontSize = 12.sp, color = OnSurfaceFaint, modifier = Modifier.width(64.dp))
        Text(
            text = value,
            fontFamily = if (mono) Opcode42Mono else null,
            fontSize = 13.sp,
            color = OnSurface,
            maxLines = 2,
            overflow = TextOverflow.Ellipsis,
            modifier = Modifier.weight(1f),
        )
    }
}

/** The agent-mode pill ("Build") — the same chip the chat top bar uses. */
@Composable
private fun ModeChip(mode: String) {
    Text(
        text = mode.replaceFirstChar { it.uppercase() },
        fontFamily = Opcode42Mono,
        fontSize = 11.sp,
        fontWeight = FontWeight.Bold,
        color = OnPrimary,
        modifier = Modifier
            .clip(Opcode42Shapes.xs)
            .background(Primary)
            .padding(horizontal = 6.dp, vertical = 2.dp),
    )
}

/** A todo row (design `TodoRow`): status marker, text, and the chase loader while in progress. */
@Composable
private fun TodoRow(todo: TodoItem) {
    Row(
        verticalAlignment = Alignment.CenterVertically,
        modifier = Modifier.fillMaxWidth().heightIn(min = 30.dp),
    ) {
        TodoMarker(todo.status)
        Spacer(Modifier.width(10.dp))
        Text(
            text = todo.content,
            style = Opcode42Typography.bodySmall.copy(
                fontWeight = if (todo.status == "in_progress") FontWeight.SemiBold else FontWeight.Normal,
            ),
            color = when (todo.status) {
                "in_progress" -> Secondary
                "completed" -> OnSurfaceVariant
                else -> OnSurface
            },
            modifier = Modifier.weight(1f),
        )
        // The brand chase loader, top-aligned; fades in/out with the in-progress state.
        Spinner(
            visible = todo.status == "in_progress",
            modifier = Modifier.align(Alignment.Top).padding(start = 8.dp),
            color = Secondary,
        )
    }
}

@Composable
private fun TodoMarker(status: String) {
    when (status) {
        "completed" -> Box(
            Modifier.size(16.dp).clip(CircleShape).background(Tertiary),
            contentAlignment = Alignment.Center,
        ) {
            Icon(Icons.Filled.Check, contentDescription = null, tint = OnPrimary, modifier = Modifier.size(11.dp))
        }
        "in_progress" -> Box(
            Modifier.size(16.dp).clip(CircleShape).border(2.dp, Secondary, CircleShape),
            contentAlignment = Alignment.Center,
        ) {
            Box(Modifier.size(6.dp).clip(CircleShape).background(Secondary))
        }
        else -> Box(
            Modifier
                .size(16.dp)
                .clip(RoundedCornerShape(4.dp))
                .border(2.dp, OnSurfaceGhost, RoundedCornerShape(4.dp)),
        )
    }
}

/** "9 min ago · 14 msgs" — the session's start age (reusing [relativeTime] past a week). */
private fun startedLabel(createdMs: Long, msgs: Int): String {
    val ago = verboseAgo(createdMs)
    val msgPart = if (msgs > 0) "$msgs ${if (msgs == 1) "msg" else "msgs"}" else ""
    return listOf(ago, msgPart).filter { it.isNotEmpty() }.joinToString(" · ")
}

private fun verboseAgo(epochMs: Long, now: Long = System.currentTimeMillis()): String {
    if (epochMs <= 0L) return ""
    val diff = now - epochMs
    val mins = diff / 60_000
    val hours = diff / 3_600_000
    val days = diff / 86_400_000
    return when {
        diff < 60_000 -> "just now"
        mins < 60 -> "$mins min ago"
        hours < 24 -> "$hours ${if (hours == 1L) "hour" else "hours"} ago"
        days < 7 -> "$days ${if (days == 1L) "day" else "days"} ago"
        else -> relativeTime(epochMs)
    }
}

/** Collapse a diff path to be relative to the session's working dir (a no-op if it
 *  already is, or if the dir is unknown), so the filename — not a long absolute prefix —
 *  is what survives in the narrow CHANGES list. */
private fun relativeToDir(file: String?, dir: String?): String? {
    if (file == null || dir.isNullOrEmpty()) return file
    // Match on the path boundary so a sibling sharing a prefix (dir `/a/project`,
    // file `/a/projectX/y`) isn't mistaken for a child.
    val base = dir.removeSuffix("/")
    return if (file.startsWith("$base/")) file.removePrefix("$base/") else file
}

