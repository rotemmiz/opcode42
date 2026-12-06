package dev.opcode42.feature.chat.ui

import dev.opcode42.core.design.theme.*
import dev.opcode42.core.design.brand.AsteriskMark
import dev.opcode42.core.design.brand.Spinner

import android.os.SystemClock
import androidx.compose.animation.core.animateFloatAsState
import androidx.compose.animation.core.tween
import androidx.compose.foundation.background
import androidx.compose.foundation.border
import androidx.compose.foundation.clickable
import androidx.compose.foundation.layout.*
import androidx.compose.foundation.lazy.LazyColumn
import androidx.compose.foundation.lazy.items
import androidx.compose.foundation.lazy.rememberLazyListState
import androidx.compose.material.icons.Icons
import androidx.compose.material.icons.filled.Archive
import androidx.compose.material.icons.filled.Unarchive
import androidx.compose.material.icons.filled.BookmarkBorder
import androidx.compose.material.icons.filled.CallSplit
import androidx.compose.material.icons.filled.Compress
import androidx.compose.material.icons.filled.Delete
import androidx.compose.material.icons.filled.Edit
import androidx.compose.material.icons.filled.Info
import androidx.compose.material.icons.filled.Menu
import androidx.compose.material.icons.filled.MoreVert
import androidx.compose.material.icons.filled.Share
import androidx.compose.material.icons.filled.Terminal
import androidx.compose.material3.*
import androidx.compose.runtime.*
import androidx.compose.ui.Alignment
import androidx.compose.ui.Modifier
import androidx.compose.ui.draw.clip
import androidx.compose.ui.draw.drawBehind
import androidx.compose.ui.geometry.Offset
import androidx.compose.ui.geometry.Size
import androidx.compose.ui.graphics.graphicsLayer
import androidx.compose.ui.input.nestedscroll.NestedScrollConnection
import androidx.compose.ui.input.nestedscroll.NestedScrollSource
import androidx.compose.ui.input.nestedscroll.nestedScroll
import androidx.compose.ui.platform.LocalClipboardManager
import androidx.compose.ui.platform.LocalFocusManager
import androidx.compose.ui.platform.testTag
import androidx.compose.ui.text.AnnotatedString
import androidx.compose.ui.text.font.FontFamily
import androidx.compose.ui.text.font.FontWeight
import androidx.compose.ui.text.style.TextOverflow
import androidx.compose.ui.unit.dp
import androidx.compose.ui.draw.clipToBounds
import androidx.compose.ui.unit.IntOffset
import androidx.compose.ui.unit.sp
import androidx.hilt.navigation.compose.hiltViewModel
import androidx.lifecycle.compose.collectAsStateWithLifecycle
import dev.opcode42.core.model.Message
import dev.opcode42.core.model.ModelRef
import dev.opcode42.core.model.PromptDelivery
import dev.opcode42.core.model.ReasoningPart
import dev.opcode42.core.model.TextPart
import dev.opcode42.core.model.Part
import dev.opcode42.core.model.PatchPart
import dev.opcode42.core.model.SnapshotFileDiff
import dev.opcode42.core.store.OptimisticMessage
import dev.opcode42.feature.chat.ChatEvent
import dev.opcode42.feature.chat.ChatViewModel
import dev.opcode42.feature.chat.activeTurnStatuses
import dev.opcode42.feature.chat.commands.ChatCommandActions
import dev.opcode42.feature.chat.commands.PaletteEntry
import dev.opcode42.feature.chat.commands.buildPaletteEntries
import dev.opcode42.feature.chat.commands.builtinCommands
import kotlinx.coroutines.delay

@OptIn(ExperimentalMaterial3Api::class, ExperimentalLayoutApi::class)
@Composable
fun ChatScreen(
    sessionId: String,
    onRenameSession: (String) -> Unit,
    onForkSession: () -> Unit,
    onArchiveSession: () -> Unit,
    onRestoreSession: () -> Unit,
    onDeleteSession: () -> Unit,
    onOpenTerminal: (directory: String) -> Unit = {},
    onOpenPersistentTerminal: (() -> Unit)? = null,
    onNavigateToSession: (sessionId: String) -> Unit = {},
    onNewSession: () -> Unit = {},
    onOpenTasksBoard: () -> Unit = {},
    applySystemInsets: Boolean = true,
    isMultiPane: Boolean = false,
    onToggleNavRail: () -> Unit = {},
    onOpenSessions: () -> Unit = onToggleNavRail,
    attentionBadge: Boolean = false,
    showInfoToggle: Boolean = false,
    infoPanelOpen: Boolean = true,
    onToggleInfoPanel: () -> Unit = {},
    showTodoSheet: Boolean = true,
    /** True for the lazy "new session" draft — no server session exists yet. */
    isDraft: Boolean = false,
    draftDirectory: String? = null,
    draftLocationPending: Boolean = false,
    sessionMutationInProgress: Boolean = false,
    onExportTranscript: () -> Unit = {},
    infoPanelWidth: androidx.compose.ui.unit.Dp = 320.dp,
    /**
     * Multi-pane sidebar slot: when [infoContent] is non-null the chat hosts the context
     * sidebar inside its own Scaffold content, so the top bar spans the chat area (stream
     * + sidebar) and the composer lives under the stream column only. The sessions rail
     * stays OUTSIDE the chat (beside it), so the top bar does not extend over the rail.
     */
    infoContent: (@Composable () -> Unit)? = null,
    viewModel: ChatViewModel = hiltViewModel(),
) {
    // On a draft, the first prompt creates the real session; navigate to it (the nav graph pushes
    // the chat on top of the home draft, so Back returns to the home page).
    LaunchedEffect(viewModel) {
        viewModel.navigateToSession.collect { newId -> onNavigateToSession(newId) }
    }

    val uiState by viewModel.uiState.collectAsStateWithLifecycle()
    val workspaceConnection = uiState.decisionConnection
    val workspaceDirectory = if (isDraft) draftDirectory else uiState.session?.directory
    LaunchedEffect(workspaceConnection, workspaceDirectory, draftLocationPending) {
        if (isDraft && workspaceConnection != null && !draftLocationPending) {
            viewModel.loadDraftWorkspace(workspaceConnection, workspaceDirectory)
        }
    }
    val commands by viewModel.commands.collectAsStateWithLifecycle()
    val providers by viewModel.providers.collectAsStateWithLifecycle()
    val agents by viewModel.agents.collectAsStateWithLifecycle()
    val selectedModel by viewModel.selectedModel.collectAsStateWithLifecycle()
    val selectedAgent by viewModel.selectedAgent.collectAsStateWithLifecycle()
    val selectedVariant by viewModel.selectedVariant.collectAsStateWithLifecycle()
    val currentModelVariants by viewModel.currentModelVariants.collectAsStateWithLifecycle()
    val listState = rememberLazyListState()

    val animatedWidth by androidx.compose.animation.core.animateDpAsState(
        targetValue = if (infoContent != null && infoPanelOpen) infoPanelWidth else 0.dp,
        animationSpec = androidx.compose.animation.core.tween(durationMillis = 240, easing = androidx.compose.animation.core.FastOutSlowInEasing),
        label = "RightPanelWidth"
    )

    // Surface one-shot errors (a failed send/rename/share/…) as a snackbar.
    val snackbarHostState = remember { SnackbarHostState() }
    LaunchedEffect(Unit) {
        viewModel.events.collect { event ->
            when (event) {
                is ChatEvent.ShowError -> snackbarHostState.showSnackbar(event.message)
            }
        }
    }

    LaunchedEffect(uiState.turnError) {
        uiState.turnError?.let { snackbarHostState.showSnackbar(it) }
    }

    // ── Sticky-bottom auto-scroll ──────────────────────────────────────────────
    // The message list is reverseLayout: the newest message is index 0, anchored at the
    // bottom of the viewport. That gives requirements 1 and 2 almost for free:
    //  1. Entering a chat starts at index 0 — already at the bottom, no scroll.
    //  2. A streaming reply grows the bottom-anchored newest message upward, so the latest
    //     output stays pinned with no work; a *new* message is revealed by snapping back to
    //     index 0, but only while the user is still parked at the bottom.
    //  3. Scrolling up moves off index 0 and stops the snap; returning to the bottom resumes
    //     it. Only user drags/flings reach onPostScroll — our snap does not — so new content
    //     never overrides where the user scrolled to.
    val stickToBottom = remember(uiState.session?.id) { mutableStateOf(true) }
    val autoScrollConnection = remember(stickToBottom) {
        object : NestedScrollConnection {
            override fun onPostScroll(consumed: Offset, available: Offset, source: NestedScrollSource): Offset {
                stickToBottom.value =
                    listState.firstVisibleItemIndex == 0 && listState.firstVisibleItemScrollOffset == 0
                return Offset.Zero
            }
        }
    }
    // Key on stickToBottom (not listState): it is re-created — and reset to true — when the
    // session id changes (including the initial null → id transition), so the collector must
    // relaunch to read the live state object. Keying on the stable listState would freeze this
    // coroutine onto the first state instance, so scroll-up could never stop the snap.
    LaunchedEffect(stickToBottom) {
        snapshotFlow { uiState.messages.size + uiState.optimisticMessages.size }
            .collect { if (stickToBottom.value) listState.scrollToItem(0) }
    }

    // Show permission sheet if any are pending
    val decisions = uiState
    val decisionConnection = decisions.decisionConnection
    val pendingPermission = decisions.pendingPermissions.firstOrNull()
    val pendingQuestion = decisions.pendingQuestions.firstOrNull()
    val pendingForm = decisions.pendingForms.firstOrNull()
    val replyingForm by viewModel.replyingForm.collectAsStateWithLifecycle()
    val replyingPermission by viewModel.replyingPermission.collectAsStateWithLifecycle()

    LaunchedEffect(pendingForm?.id) {
        if (pendingForm != null) {
            stickToBottom.value = true
            listState.requestScrollToItem(0)
        }
    }

    // Optimistic history rows for resolved questions: the store clears the pending entry on
    // reply, so the card disappears from the list. These maps preserve the "Answered: …" /
    // "Skipped" row for a moment so the user sees what they answered. Keyed by request id.
    val resolvedQuestions = remember { mutableStateMapOf<String, List<List<String>>>() }
    val skippedQuestions = remember { mutableStateMapOf<String, Boolean>() }

    // PR 1.6 — Double-tap guard: the request id a reply is currently in-flight for, or null.
    // Set synchronously on tap (so a second tap before the network round-trip lands is a
    // no-op via `isReplying`), and cleared once the corresponding pending entry is gone from
    // the store — which happens on the reply's SSE confirmation, the optimistic clear, or
    // the 404-swallow path (PR 1.3) when the request was already resolved server-side.
    var replyingQuestion by remember { mutableStateOf<String?>(null) }
    LaunchedEffect(uiState.pendingQuestions) {
        if (replyingQuestion != null && uiState.pendingQuestions.none { it.id == replyingQuestion }) {
            replyingQuestion = null
        }
    }

    val sessionDirectory = uiState.session?.directory
    val archived = uiState.session?.time?.archived != null
    val canManageSession = uiState.session != null && !sessionMutationInProgress
    val archiveAvailable = canManageSession && !archived
    var showInfoSheet by remember { mutableStateOf(false) }
    var showOverflow by remember { mutableStateOf(false) }
    var pickerTarget by remember { mutableStateOf<PickerTarget?>(null) }
    var showRenameDialog by remember { mutableStateOf(false) }
    var showDeleteConfirm by remember { mutableStateOf(false) }
    var showArchiveConfirm by remember { mutableStateOf(false) }
    var showDiffViewer by remember { mutableStateOf(false) }
    var diffTurn by remember { mutableStateOf<String?>(null) }
    var showTimelineSheet by remember { mutableStateOf(false) }
    var showStashSheet by remember { mutableStateOf(false) }
    // Mirrored from PromptInput for StashSheet "Add current". Held WITHOUT `by`
    // so typing never invalidates ChatScreen — the provider is only read inside
    // the sheet's click handler (same pattern as AdaptiveChatScreen's railProgress).
    val composerDraft = remember { mutableStateOf("") }
    // Outbound channel: a draft loaded from the StashSheet flows back into the
    // composer. Cleared (→ null) by PromptInput once applied.
    var stashLoadDraft by remember { mutableStateOf<String?>(null) }
    val clipboard = LocalClipboardManager.current
    val focusManager = LocalFocusManager.current

    // Capability surface for the `/` palette's built-in actions. Recreated each
    // recomposition so it always closes over the current session state/callbacks.
    val commandActions = object : ChatCommandActions {
        override val hasDirectory: Boolean get() = sessionDirectory != null
        override val hasVariants: Boolean get() = currentModelVariants.isNotEmpty()
        override val canArchiveSession: Boolean get() = archiveAvailable
        override fun newSession() = onNewSession()
        override fun openSessions() = onOpenSessions()
        override fun openModelPicker() { pickerTarget = PickerTarget.MODEL }
        override fun openVariantPicker() { pickerTarget = PickerTarget.VARIANT }
        override fun openAgentPicker() { pickerTarget = PickerTarget.AGENT }
        override fun openStash() {
            focusManager.clearFocus()
            showStashSheet = true
        }
        override fun openTerminal() { sessionDirectory?.let { onOpenTerminal(it) } }
        override fun openInfo() { showInfoSheet = true }
        override fun openDiffViewer() {
            diffTurn = null
            showDiffViewer = true
        }
        override fun openTimeline() { showTimelineSheet = true }
        override fun renameSession() { if (canManageSession) showRenameDialog = true }
        override fun forkSession() { if (canManageSession) onForkSession() }
        override fun summarize() = viewModel.summarize()
        override fun shareSession() = onExportTranscript()
        override fun archiveSession() { if (archiveAvailable) showArchiveConfirm = true }
        override fun deleteSession() { if (canManageSession) showDeleteConfirm = true }
    }
    val paletteEntries = remember(commands, sessionDirectory, currentModelVariants.isNotEmpty(), archiveAvailable) {
        buildPaletteEntries(builtinCommands, commands, commandActions)
    }

    // The strip shows the user's explicit pick if any, else the last-run state from the stream.
    val catalogError by viewModel.catalogError.collectAsStateWithLifecycle()
    val defaultModel by viewModel.defaultModel.collectAsStateWithLifecycle()

    val agentId = selectedAgent ?: uiState.session?.agent ?: uiState.agentMode
    val displayAgent = agents.firstOrNull { it.id == agentId }?.name ?: agentId
    val displayModelRef = selectedModel ?: uiState.session?.model ?: run {
        val p = uiState.providerID
        val m = uiState.modelID
        if (p != null && m != null) ModelRef(providerID = p, modelID = m) else defaultModel
    }
    // Resolve human-readable labels (provider/model `.label` falls back to the raw id) so the
    // top bar and status strip show "Ollama Cloud" / "GLM-4" instead of raw ids.
    val displayProviderInfo = displayModelRef?.let { ref -> providers.find { it.id == ref.providerID } }
    val displayModelLabel = displayModelRef?.let { ref ->
        displayProviderInfo?.models?.get(ref.modelID)?.label ?: ref.modelID
    }
    val displayProviderLabel = displayProviderInfo?.label ?: displayModelRef?.providerID

    // The composer (phone status strip + prompt input). Hosted in the Scaffold bottom
    // bar single-pane; in multi-pane it lives under the stream column so the top bar can
    // span the chat area (stream + sidebar) and the composer never runs under the sidebar.
    val composerBar: @Composable () -> Unit = {
        Column(
            Modifier
                .background(Surface)
                .windowInsetsPadding(WindowInsets.ime.union(WindowInsets.navigationBars)),
        ) {
            // The status strip (mode/model/provider/tokens) shows above the input on phone.
            // Hide it on a fresh draft so the new-session screen is a clean splash + composer
            // (the model/agent pickers are reachable via /models /agents or the first-prompt
            // flow). On a real session it reflects the active session's model.
            if (!isMultiPane && !isDraft) {
                HorizontalDivider(color = Hairline)
                StatusStrip(
                    mode = displayAgent,
                    model = displayModelLabel,
                    provider = displayProviderLabel,
                    tokens = uiState.session?.tokens,
                    status = uiState.sessionStatus,
                    retryAttempt = uiState.retryAttempt,
                    onClick = if (providers.isNotEmpty() || catalogError) {
                        { pickerTarget = PickerTarget.MODEL }
                    } else null,
                    onModeClick = if (agents.isNotEmpty() || catalogError) {
                        { pickerTarget = PickerTarget.AGENT }
                    } else null,
                )
            }
            HorizontalDivider(color = Hairline)
            uiState.inbox.filter { it.type == "user" && it.delivery == PromptDelivery.Queue }.forEach { item ->
                Row(
                    modifier = Modifier.fillMaxWidth().padding(start = 14.dp, end = 6.dp),
                    verticalAlignment = Alignment.CenterVertically,
                ) {
                    Text(
                        item.text?.takeIf { it.isNotBlank() } ?: "Queued attachment",
                        modifier = Modifier.weight(1f),
                        maxLines = 1,
                        overflow = TextOverflow.Ellipsis,
                    )
                    TextButton(onClick = { viewModel.prioritizeInboxItem(item.id) }) { Text("Send next") }
                    TextButton(onClick = { viewModel.cancelInboxItem(item.id) }) { Text("Cancel") }
                }
            }
            PromptInput(
                onSend = { text, attachments, accepted ->
                    viewModel.sendPrompt(text, attachments, draftDirectory, onAccepted = accepted)
                },
                enabled = !uiState.isSending && pendingPermission == null && pendingQuestion == null && pendingForm == null &&
                    !(isDraft && draftLocationPending),
                busy = uiState.sessionStatus in activeTurnStatuses,
                onStop = { viewModel.abort() },
                paletteEntries = paletteEntries,
                onSearchFiles = { query -> viewModel.searchFiles(query, draftDirectory) },
                workspaceScope = workspaceConnection to workspaceDirectory,
                onPickEntry = { entry, args, attachments, accepted ->
                    when (entry) {
                        is PaletteEntry.Builtin -> {
                            entry.command.execute(commandActions)
                            accepted()
                        }
                        is PaletteEntry.Daemon -> viewModel.runCommand(
                            workspaceConnection, entry.name, args, attachments, draftDirectory, accepted,
                        )
                    }
                },
                externalDraft = stashLoadDraft,
                onExternalDraftConsumed = { stashLoadDraft = null },
                onDraftChanged = { composerDraft.value = it },
            )
        }
    }

    Scaffold(
        containerColor = Surface,
        snackbarHost = { SnackbarHost(snackbarHostState) },
        topBar = {
            // Custom 52dp dense bar (design §1) — M3 TopAppBar's 64dp is too tall.
            // Always apply statusBarsPadding now that the host draws behind the bars (immersive).
            Column(Modifier.background(Surface).statusBarsPadding()) {
                Row(
                    verticalAlignment = Alignment.CenterVertically,
                    modifier = Modifier
                        .fillMaxWidth()
                        .height(52.dp)
                        .padding(horizontal = 6.dp),
                ) {
                    // Leading icon opens the sessions menu on every form factor (overlay
                    // drawer on phones, inline rail on wider windows); system back returns
                    // to the home draft. A badge appears when a *background* session
                    // needs the user (pending permission/question).
                    IconButton(onClick = onToggleNavRail, modifier = Modifier.size(42.dp)) {
                        BadgedBox(
                            badge = { if (attentionBadge) Badge(containerColor = Secondary) },
                        ) {
                            Icon(
                                Icons.Default.Menu,
                                contentDescription = "Navigation menu",
                                tint = OnSurface,
                                modifier = Modifier.size(21.dp),
                            )
                        }
                    }
                    Column(modifier = Modifier.weight(1f).padding(horizontal = 4.dp)) {
                        Row(verticalAlignment = Alignment.CenterVertically) {
                            Text(
                                text = if (isDraft) "New session" else uiState.session?.title ?: "Session",
                                fontSize = 15.sp,
                                fontWeight = FontWeight.Medium,
                                color = OnSurface,
                                maxLines = 1,
                                overflow = TextOverflow.Ellipsis,
                                modifier = Modifier.weight(1f, fill = false).testTag("chat-title"),
                            )
                            Spinner(
                                visible = uiState.sessionStatus == "busy",
                                modifier = Modifier.padding(start = 8.dp),
                                color = Secondary,
                            )
                        }
                        (if (isDraft) draftDirectory else sessionDirectory)?.let { dir ->
                            HeaderSubtitle(directory = dir, branch = uiState.branch)
                        }
                    }
                    if (!isDraft && isMultiPane) {
                        // Mode badge + model — the multi-pane equivalent of the phone
                        // status strip. The mode chip opens the agent picker; the model
                        // name opens the model picker (matching the two split sheets).
                        val openAgent: (() -> Unit)? =
                            if (agents.isNotEmpty()) { { pickerTarget = PickerTarget.AGENT } } else null
                        val openModel: (() -> Unit)? =
                            if (providers.isNotEmpty()) { { pickerTarget = PickerTarget.MODEL } } else null
                        Row(
                            verticalAlignment = Alignment.CenterVertically,
                            modifier = Modifier.padding(horizontal = 2.dp),
                        ) {
                            Text(
                                text = (displayAgent ?: "build").replaceFirstChar { it.uppercase() },
                                fontFamily = Opcode42Mono,
                                fontSize = 11.sp,
                                fontWeight = FontWeight.Bold,
                                color = OnPrimary,
                                modifier = Modifier
                                    .clip(Opcode42Shapes.xs)
                                    .background(Primary)
                                    .then(
                                        if (openAgent != null) {
                                            Modifier.clickable(onClick = openAgent)
                                        } else {
                                            Modifier
                                        },
                                    )
                                    .padding(horizontal = 6.dp, vertical = 2.dp),
                            )
                            if (displayModelLabel != null) {
                                Spacer(Modifier.width(6.dp))
                                Text(
                                    text = displayModelLabel,
                                    fontFamily = Opcode42Mono,
                                    fontSize = 11.sp,
                                    color = OnSurfaceVariant,
                                    maxLines = 1,
                                    overflow = TextOverflow.Ellipsis,
                                    modifier = Modifier
                                        .then(
                                            if (openModel != null) {
                                                Modifier
                                                    .clip(Opcode42Shapes.xs)
                                                    .clickable(onClick = openModel)
                                            } else {
                                                Modifier
                                            },
                                        )
                                        .widthIn(max = 100.dp),
                                )
                            }
                        }
                        if (showInfoToggle) {
                            // Collapse/expand the right session-info panel (on by default).
                            IconButton(onClick = onToggleInfoPanel, modifier = Modifier.size(42.dp)) {
                                Icon(
                                    Icons.Default.Info,
                                    contentDescription = if (infoPanelOpen) "Hide session info" else "Show session info",
                                    tint = if (infoPanelOpen) Primary else OnSurfaceVariant,
                                    modifier = Modifier.size(20.dp),
                                )
                            }
                        } else {
                            Spacer(Modifier.width(2.dp))
                        }
                    } else if (!isDraft) {
                        IconButton(onClick = { showInfoSheet = true }, modifier = Modifier.size(42.dp)) {
                            Icon(Icons.Default.Info, contentDescription = "Session info", tint = OnSurfaceVariant, modifier = Modifier.size(20.dp))
                        }
                    }
                    Box {
                        IconButton(onClick = { showOverflow = true }, modifier = Modifier.size(42.dp)) {
                            Icon(Icons.Default.MoreVert, contentDescription = "More", tint = OnSurfaceVariant, modifier = Modifier.size(20.dp))
                        }
                        OverflowMenu(
                            expanded = showOverflow,
                            onDismiss = { showOverflow = false },
                            isDraft = isDraft,
                            isArchived = archived,
                            canManageSession = canManageSession,
                            onStash = {
                                showOverflow = false
                                commandActions.openStash()
                            },
                            onTerminal = sessionDirectory?.let { dir ->
                                { showOverflow = false; onOpenTerminal(dir) }
                            },
                            onPersistentTerminal = onOpenPersistentTerminal?.takeIf { uiState.session != null }?.let { open ->
                                { showOverflow = false; open() }
                            },
                            onRename = {
                                showOverflow = false
                                showRenameDialog = true
                            },
                            onFork = {
                                showOverflow = false
                                onForkSession()
                            },
                            onSummarize = {
                                showOverflow = false
                                viewModel.summarize()
                            },
                            onShare = {
                                showOverflow = false
                                onExportTranscript()
                            },
                            onArchiveOrRestore = {
                                showOverflow = false
                                if (archived) onRestoreSession() else showArchiveConfirm = true
                            },
                            onDelete = {
                                showOverflow = false
                                showDeleteConfirm = true
                            },
                        )
                    }
                }
                HorizontalDivider(color = Hairline, thickness = 1.dp)
            }
        },
        // Single-pane: the composer is the Scaffold bottom bar. Multi-pane: it lives under
        // the stream column (see content below) so it never runs under the sidebar — and,
        // keyed on isMultiPane (not infoContent), it never re-parents when the info panel
        // is toggled, which would otherwise drop the in-progress prompt.
        bottomBar = { if (!isMultiPane) composerBar() },
    ) { padding ->
        Row(
            modifier = Modifier
                .fillMaxSize()
                // On phones the bottom bar includes the composer and its IME padding.
                // In multi-pane mode the composer is inside the stream column and the
                // info pane handles its own bottom inset.
                .padding(
                    top = padding.calculateTopPadding(),
                    bottom = if (isMultiPane) 0.dp else padding.calculateBottomPadding(),
                ),
        ) {
            // Multi-pane: (stream + composer) · sidebar, UNDER a top bar that spans the
            // chat area only (the rail lives outside, beside the chat, so the bar stops at
            // the rail's edge). Single-pane: this Row holds just the stream column.
            Column(Modifier.weight(1f).fillMaxHeight()) {
                // Splash ⇄ content is an instant swap (no cross-fade). The splash is both the
                // draft/idle prompt and the loading spinner — one centered view, so the logo
                // never moves between them.
                //
                // When to raise it:
                //  • From the empty/idle page (splash already up) or the draft prompt → immediately;
                //    the logo just starts spinning, there's nothing on screen to flash over.
                //  • Between pages (a conversation already shown) → only if the load is STILL
                //    running after LOADER_DELAY_MS, so a fast/cached switch never flashes a loader.
                // Once the loader *newly* appears it stays for at least MIN_LOADER_MS, so a load that
                // finishes just past the show-threshold can't blink it in and straight back out.
                // (`splashShownAt` is only stamped on that appearance, so the empty-page splash —
                // already on screen — still hides the instant content is ready, no forced hold.)
                val wantSplash = !uiState.hasOlderMessages && uiState.messages.isEmpty() && uiState.optimisticMessages.isEmpty() &&
                    (isDraft || uiState.isLoading)
                // Start hidden for a real session (it remounts fresh on every switch, already
                // isLoading=true — seeding it visible would skip the debounce and flash). Only the
                // draft/idle prompt seeds visible, so its logo shows with no first-frame blank.
                var splashVisible by remember { mutableStateOf(isDraft) }
                var splashShownAt by remember { mutableLongStateOf(0L) }
                LaunchedEffect(wantSplash) {
                    if (wantSplash) {
                        if (!splashVisible) {
                            if (!isDraft) delay(LOADER_DELAY_MS)
                            splashShownAt = SystemClock.elapsedRealtime()
                            splashVisible = true
                        }
                    } else {
                        val shownFor = SystemClock.elapsedRealtime() - splashShownAt
                        if (splashVisible && shownFor < MIN_LOADER_MS) delay(MIN_LOADER_MS - shownFor)
                        splashVisible = false
                    }
                }
                // Loader ⇄ chat crossfade. On the fast path the loader never shows, so this stays
                // pinned at 0 and never animates → content is instant. When the loader *was* up it
                // rises to 1 and eases back to 0, giving a quick sleek fade between the two.
                val splashAlpha by animateFloatAsState(
                    targetValue = if (splashVisible) 1f else 0f,
                    animationSpec = tween(FADE_MS),
                    label = "splashAlpha",
                )

                Box(Modifier.weight(1f).fillMaxWidth()) {
                    LazyColumn(
                        state = listState,
                        reverseLayout = true, // newest at the bottom (index 0); see sticky-scroll note above
                        contentPadding = PaddingValues(top = 6.dp, bottom = 64.dp), // 6+8 ≈ 14dp top gutter; clear the sheet peek
                        modifier = Modifier
                            .fillMaxHeight()
                            .fillMaxWidth()
                            .widthIn(max = 720.dp) // tablet: cap + center the stream
                            .align(Alignment.TopCenter)
                            .graphicsLayer { alpha = 1f - splashAlpha } // crossfade under the loader
                            .nestedScroll(autoScrollConnection)
                            .testTag("chat-transcript"),
                        // NOTE: no imeNestedScroll() — on a reverseLayout list it applies an
                        // inverted IME offset for one frame on every scroll, so the stream visibly
                        // jumps and snaps back as you scroll. The composer's own
                        // windowInsetsPadding(WindowInsets.ime…) keeps it above the keyboard — it's
                        // the Scaffold bottom bar single-pane, an in-content sibling multi-pane —
                        // so the list just needs to scroll normally.
                    ) {
                        // reverseLayout: emit newest-first so the freshest content is index 0 (bottom).
                        // D3 — Non-modal in-stream QuestionCard: a pending question renders as a
                        // LazyColumn item (not a transient modal). Emitted FIRST so that in
                        // reverseLayout it sits at the bottom, next to the latest message (where
                        // the user is looking), not at the top of the transcript. Flips to a
                        // static "Answered: …" / "Skipped" row after resolution.
                        pendingForm?.let { form ->
                            item(key = "form:${form.id}") {
                                key(decisionConnection) {
                                    V2FormCard(
                                        form = form,
                                        onReply = { viewModel.replyForm(decisionConnection, form.id, it) },
                                        onCancel = { viewModel.cancelForm(decisionConnection, form.id) },
                                        isReplying = replyingForm == form.id,
                                        modifier = Modifier.padding(horizontal = 14.dp),
                                    )
                                }
                            }
                        }
                        if (pendingQuestion != null) {
                            item(
                                key = "question:${pendingQuestion!!.id}",
                                contentType = { "question" },
                            ) {
                                QuestionCard(
                                    question = pendingQuestion!!,
                                    resolvedAnswers = resolvedQuestions[pendingQuestion!!.id],
                                    resolvedSkipped = skippedQuestions.contains(pendingQuestion!!.id),
                                    onReply = { answers ->
                                        resolvedQuestions[pendingQuestion!!.id] = answers
                                        replyingQuestion = pendingQuestion!!.id
                                        viewModel.replyQuestion(pendingQuestion!!.id, answers)
                                    },
                                    onReject = {
                                        skippedQuestions[pendingQuestion!!.id] = true
                                        replyingQuestion = pendingQuestion!!.id
                                        viewModel.rejectQuestion(pendingQuestion!!.id)
                                    },
                                    isReplying = replyingQuestion == pendingQuestion!!.id,
                                    modifier = Modifier.testTag("chat-question"),
                                    pendingCount = uiState.pendingQuestions.size,
                                )
                            }
                        }
                        // Optimistic (just-sent, unconfirmed) messages are the newest, then the server
                        // messages newest→oldest above them.
                        items(
                            uiState.optimisticMessages.asReversed(),
                            key = { "opt:${it.id}" },
                            contentType = { "optimistic" },
                        ) { opt ->
                            OptimisticMessageBlock(opt)
                        }
                        items(
                            uiState.messages.asReversed(),
                            key = { it.id },
                            // Distinct content type per role so Compose reuses layouts within a
                            // role band instead of across the optimistic/user/assistant boundary.
                            contentType = { it.role },
                        ) { message ->
                            val liveParts = uiState.parts[message.id]
                            val effectiveParts: List<Part> = remember(liveParts, message.parts) {
                                if (liveParts == null) message.parts else {
                                    val liveById = liveParts.associateBy { it.id }
                                    val storedIds = message.parts.mapTo(mutableSetOf()) { it.id }
                                    message.parts.map { stored ->
                                        when (val live = liveById[stored.id]) {
                                            is PatchPart -> if (live.files.isEmpty()) stored else live
                                            is TextPart -> if (stored is TextPart && stored.text.startsWith(live.text)) stored else live
                                            is ReasoningPart -> if (stored is ReasoningPart && stored.text.startsWith(live.text)) stored else live
                                            null -> stored
                                            else -> live
                                        }
                                    } + liveParts.filterNot { it.id in storedIds }
                                }
                            }
                            MessageBlock(
                                message = message,
                                parts = effectiveParts,
                                diffs = uiState.diffs,
                                childMessages = uiState.childSessionMessages,
                                onLoadChildSession = viewModel::loadChildSession,
                                onNavigateToSession = onNavigateToSession,
                            )
                        }
                        if (uiState.hasOlderMessages) {
                            item(key = "load-older-messages") {
                                TextButton(
                                    onClick = viewModel::loadOlderMessages,
                                    enabled = !uiState.isLoading,
                                    modifier = Modifier.padding(horizontal = 14.dp),
                                ) {
                                    Text("Load older messages")
                                }
                            }
                        }
                    }

                    // Idle / loading splash: the brand mark over "What should we build?", as a
                    // single centered view for both the new-session idle state and while a
                    // session's history loads — one layout so the logo never jumps between the
                    // two. The mark spins while loading, then the whole splash alphas out as the
                    // conversation is revealed beneath it.
                    SessionSplash(
                        // Spin whenever it's up as a loader (incl. the min-hold after data lands),
                        // static for the draft prompt. Crossfaded via alpha over the stream.
                        spinning = splashVisible && !isDraft,
                        modifier = Modifier
                            .align(Alignment.Center)
                            .graphicsLayer { alpha = splashAlpha },
                    )

                    // Todos dock — only in single/medium pane; moves to info panel in expanded.
                    if (showTodoSheet) {
                        TodoSheet(
                            todos = uiState.todos,
                            onOpenTasksBoard = onOpenTasksBoard,
                        )
                    }
                }
                // Multi-pane → composer sits under the stream column (not the bottom bar)
                // so it never runs under the sidebar. Keyed on isMultiPane (not infoContent)
                // so toggling the info panel doesn't re-parent + reset the composer.
                if (isMultiPane) composerBar()
            }
            if (animatedWidth > 0.dp) {
                Box(
                    modifier = Modifier
                        .width(animatedWidth)
                        .fillMaxHeight()
                        .clipToBounds()
                ) {
                    Row(
                        modifier = Modifier
                            .fillMaxHeight()
                            .offset {
                                IntOffset((infoPanelWidth - animatedWidth).roundToPx(), 0)
                            }
                    ) {
                        Box(Modifier.width(1.dp).fillMaxHeight().background(Hairline))
                        infoContent?.invoke()
                    }
                }
            }
        }

        // A8 — Permission sheet (non-dismissible, 3-way: Deny / Allow once / Always)
        pendingPermission?.let { req ->
            key(decisionConnection) {
                PermissionSheet(
                    permission = req,
                    onReply = { reply, message ->
                        viewModel.replyPermission(decisionConnection, req.id, reply, message)
                    },
                    isReplying = replyingPermission == req.id,
                    pendingCount = uiState.pendingPermissions.size,
                )
            }
        }

        if (showInfoSheet) {
            uiState.session?.let { session ->
                SessionInfoSheet(session = session, onDismiss = { showInfoSheet = false })
            }
        }

        if (showRenameDialog) {
            RenameSessionDialog(
                current = uiState.session?.title,
                onConfirm = { title ->
                    onRenameSession(title)
                    showRenameDialog = false
                },
                onDismiss = { showRenameDialog = false },
            )
        }



        if (showArchiveConfirm) {
            ConfirmActionDialog(
                title = "Archive session",
                message = "Archive this session? It will be removed from the active list.",
                confirmLabel = "Archive",
                onConfirm = {
                    showArchiveConfirm = false
                    onArchiveSession()
                },
                onDismiss = { showArchiveConfirm = false },
            )
        }

        if (showDeleteConfirm) {
            ConfirmActionDialog(
                title = "Delete session",
                message = "Delete this session permanently? This can't be undone.",
                confirmLabel = "Delete",
                destructive = true,
                onConfirm = {
                    showDeleteConfirm = false
                    onDeleteSession()
                },
                onDismiss = { showDeleteConfirm = false },
            )
        }

        when (pickerTarget) {
            PickerTarget.MODEL -> ModelPickerSheet(
                providers = providers,
                selectedModel = displayModelRef,
                isCatalogUnavailable = catalogError,
                onRetry = viewModel::reloadCatalog,
                onSelectModel = { ref ->
                    viewModel.selectModel(ref)
                    pickerTarget = null
                },
                onDismiss = { pickerTarget = null },
            )
            PickerTarget.AGENT -> AgentPickerSheet(
                agents = agents,
                selectedAgent = agentId,
                isCatalogUnavailable = catalogError,
                onRetry = viewModel::reloadCatalog,
                onSelectAgent = { name ->
                    viewModel.selectAgent(name)
                    pickerTarget = null
                },
                onDismiss = { pickerTarget = null },
            )
            PickerTarget.VARIANT -> VariantPickerSheet(
                variants = currentModelVariants,
                selectedVariant = if (selectedVariant != null) selectedVariant?.id
                else displayModelRef?.variant?.takeIf { it in currentModelVariants },
                modelLabel = displayModelLabel,
                onSelectVariant = { variant ->
                    viewModel.selectVariant(variant)
                    pickerTarget = null
                },
                onDismiss = { pickerTarget = null },
            )
            null -> Unit
        }

        if (showDiffViewer) {
            val requestedTurn = diffTurn
            val diffs by androidx.compose.runtime.produceState<Result<List<SnapshotFileDiff>>?>(null, requestedTurn) {
                value = viewModel.reviewDiff(requestedTurn)
            }
            DiffListSheet(
                title = if (requestedTurn == null) "Working-tree changes" else "Turn changes",
                result = diffs,
                onDismiss = { showDiffViewer = false },
            )
        }

        if (showTimelineSheet) {
            LaunchedEffect(workspaceConnection) { viewModel.refreshTimeline() }
            val reverting by viewModel.isReverting.collectAsStateWithLifecycle()
            TimelineSheet(
                messages = uiState.messages,
                staged = uiState.session?.revert,
                reverting = reverting,
                onStageRevert = { messageId, files -> viewModel.stageRevert(workspaceConnection, messageId, files) },
                onClearRevert = { staged -> viewModel.clearRevert(workspaceConnection, staged) },
                onCommitRevert = { staged -> viewModel.commitRevert(workspaceConnection, staged) },
                onShowDiff = { messageId ->
                    diffTurn = messageId
                    showTimelineSheet = false
                    showDiffViewer = true
                },
                onDismiss = { showTimelineSheet = false },
            )
        }

        if (showStashSheet) {
            StashSheet(
                store = viewModel.stash,
                composerDraftProvider = { composerDraft.value },
                onLoad = { draft -> stashLoadDraft = draft },
                onDismiss = { showStashSheet = false },
            )
        }
    }
}

@Composable
private fun OverflowMenu(
    expanded: Boolean,
    onDismiss: () -> Unit,
    isDraft: Boolean,
    isArchived: Boolean,
    canManageSession: Boolean,
    onStash: () -> Unit,
    onTerminal: (() -> Unit)? = null,
    onPersistentTerminal: (() -> Unit)? = null,
    onRename: () -> Unit,
    onFork: () -> Unit,
    onSummarize: () -> Unit,
    onShare: () -> Unit,
    onArchiveOrRestore: () -> Unit,
    onDelete: () -> Unit,
) {
    DropdownMenu(
        expanded = expanded,
        onDismissRequest = onDismiss,
        containerColor = SurfaceContainerHigh,
        modifier = Modifier.border(androidx.compose.foundation.BorderStroke(1.dp, Hairline), MaterialTheme.shapes.extraSmall)
    ) {
        DropdownMenuItem(
            text = { Text("Stashed drafts", color = OnSurface, fontFamily = Opcode42Mono, fontSize = 13.sp) },
            leadingIcon = { Icon(Icons.Default.BookmarkBorder, contentDescription = null, tint = OnSurfaceVariant, modifier = Modifier.size(16.dp)) },
            onClick = onStash,
        )
        if (isDraft) return@DropdownMenu
        HorizontalDivider(color = Hairline)
        onTerminal?.let { open ->
            DropdownMenuItem(
                text = { Text("Open terminal", color = OnSurface, fontFamily = Opcode42Mono, fontSize = 13.sp) },
                leadingIcon = { Icon(Icons.Default.Terminal, contentDescription = null, tint = OnSurfaceVariant, modifier = Modifier.size(16.dp)) },
                onClick = open,
            )
        }
        onPersistentTerminal?.let { open ->
            DropdownMenuItem(
                text = { Text("Open persistent terminal", color = OnSurface, fontFamily = Opcode42Mono, fontSize = 13.sp) },
                leadingIcon = { Icon(Icons.Default.Terminal, contentDescription = null, tint = OnSurfaceVariant, modifier = Modifier.size(16.dp)) },
                onClick = open,
            )
        }
        if (onTerminal != null || onPersistentTerminal != null) HorizontalDivider(color = Hairline)
        DropdownMenuItem(
            text = { Text("Rename session", color = OnSurface, fontFamily = Opcode42Mono, fontSize = 13.sp) },
            leadingIcon = { Icon(Icons.Default.Edit, contentDescription = null, tint = OnSurfaceVariant, modifier = Modifier.size(16.dp)) },
            onClick = onRename,
            enabled = canManageSession,
        )
        DropdownMenuItem(
            text = { Text("Fork session", color = OnSurface, fontFamily = Opcode42Mono, fontSize = 13.sp) },
            leadingIcon = { Icon(Icons.Default.CallSplit, contentDescription = null, tint = OnSurfaceVariant, modifier = Modifier.size(16.dp)) },
            onClick = onFork,
            enabled = canManageSession,
        )
        DropdownMenuItem(
            text = { Text("Summarize context", color = OnSurface, fontFamily = Opcode42Mono, fontSize = 13.sp) },
            leadingIcon = { Icon(Icons.Default.Compress, contentDescription = null, tint = OnSurfaceVariant, modifier = Modifier.size(16.dp)) },
            onClick = onSummarize,
        )
        DropdownMenuItem(
            text = { Text("Export transcript", color = OnSurface, fontFamily = Opcode42Mono, fontSize = 13.sp) },
            leadingIcon = { Icon(Icons.Default.Share, contentDescription = null, tint = OnSurfaceVariant, modifier = Modifier.size(16.dp)) },
            onClick = onShare,
        )
        HorizontalDivider(color = Hairline)
        DropdownMenuItem(
            text = { Text(if (isArchived) "Restore session" else "Archive session", color = OnSurface, fontFamily = Opcode42Mono, fontSize = 13.sp) },
            leadingIcon = {
                Icon(
                    if (isArchived) Icons.Default.Unarchive else Icons.Default.Archive,
                    contentDescription = null,
                    tint = OnSurfaceVariant,
                    modifier = Modifier.size(16.dp),
                )
            },
            onClick = onArchiveOrRestore,
            enabled = canManageSession,
        )
        DropdownMenuItem(
            text = { Text("Delete session", color = Error, fontFamily = Opcode42Mono, fontSize = 13.sp) },
            leadingIcon = { Icon(Icons.Default.Delete, contentDescription = null, tint = Error, modifier = Modifier.size(16.dp)) },
            onClick = onDelete,
            enabled = canManageSession,
        )
    }
}

@Composable
private fun MessageBlock(
    message: Message,
    parts: List<Part>,
    diffs: Map<String, List<SnapshotFileDiff>> = emptyMap(),
    childMessages: Map<String, List<Message>> = emptyMap(),
    onLoadChildSession: (String) -> Unit = {},
    onNavigateToSession: (String) -> Unit = {},
) {
    Column(modifier = Modifier.fillMaxWidth().padding(vertical = 4.dp)) {
        if (message.role == "user") {
            UserMessageBlock(parts, diffs, childMessages, onLoadChildSession, onNavigateToSession)
        } else {
            if (message.isSummary) CompactionMarker()
            AssistantMessageBlock(parts, diffs, childMessages, onLoadChildSession, onNavigateToSession)
        }
    }
}

/** Labeled hairline marker shown above a context-compaction summary message. */
@Composable
private fun CompactionMarker() {
    Row(
        verticalAlignment = Alignment.CenterVertically,
        modifier = Modifier.fillMaxWidth().padding(horizontal = 14.dp, vertical = 6.dp),
    ) {
        HorizontalDivider(color = Hairline, modifier = Modifier.weight(1f))
        Text(
            text = "context summarized",
            fontFamily = Opcode42Mono,
            fontSize = 11.sp,
            color = HeaderPurple,
            modifier = Modifier.padding(horizontal = 10.dp),
        )
        HorizontalDivider(color = Hairline, modifier = Modifier.weight(1f))
    }
}

/** Renders a message's parts, grouping consecutive tool calls into one card. */
@Composable
private fun StreamParts(
    parts: List<Part>,
    diffs: Map<String, List<SnapshotFileDiff>>,
    childMessages: Map<String, List<Message>> = emptyMap(),
    onLoadChildSession: (String) -> Unit = {},
    onNavigateToSession: (String) -> Unit = {},
) {
    val items = remember(parts) { groupRenderItems(parts) }
    items.forEach { item ->
        when (item) {
            is RenderItem.Tools -> ToolRowGroup(item.parts)
            is RenderItem.Single -> PartRenderer(
                item.part,
                diffs = diffs,
                childMessages = childMessages,
                onLoadChildSession = onLoadChildSession,
                onNavigateToSession = onNavigateToSession,
            )
            is RenderItem.Patch -> PartRenderer(
                item.part,
                editParts = item.editParts,
                diffs = diffs,
                childMessages = childMessages,
                onLoadChildSession = onLoadChildSession,
                onNavigateToSession = onNavigateToSession,
            )
        }
    }
}

@Composable
private fun UserMessageBlock(
    parts: List<Part>,
    diffs: Map<String, List<SnapshotFileDiff>> = emptyMap(),
    childMessages: Map<String, List<Message>> = emptyMap(),
    onLoadChildSession: (String) -> Unit = {},
    onNavigateToSession: (String) -> Unit = {},
) {
    // Right-aligned M3 chat bubble: primaryContainer fill, large rounded shape with a
    // flattened bottom-end corner, max ~80% width. Replaces the old 2dp left rail.
    val container = MaterialTheme.colorScheme.primaryContainer
    val onContainer = MaterialTheme.colorScheme.onPrimaryContainer
    Box(
        modifier = Modifier.fillMaxWidth(),
        contentAlignment = Alignment.CenterEnd,
    ) {
        Column(
            modifier = Modifier
                .widthIn(max = 320.dp)
                .clip(
                    androidx.compose.foundation.shape.RoundedCornerShape(
                        topStart = 16.dp, topEnd = 16.dp, bottomStart = 16.dp, bottomEnd = 4.dp,
                    )
                )
                .background(container)
                .padding(horizontal = 14.dp, vertical = 10.dp),
        ) {
            StreamParts(parts, diffs, childMessages, onLoadChildSession, onNavigateToSession)
        }
    }
}

@Composable
private fun AssistantMessageBlock(
    parts: List<Part>,
    diffs: Map<String, List<SnapshotFileDiff>> = emptyMap(),
    childMessages: Map<String, List<Message>> = emptyMap(),
    onLoadChildSession: (String) -> Unit = {},
    onNavigateToSession: (String) -> Unit = {},
) {
    // Full-width, no bubble — the agent's prose flows inline. A subtle top spacing separates
    // turns; markdown/code/diff rendering stays as-is. Distinguished from user bubbles by
    // having no container.
    Column(modifier = Modifier.fillMaxWidth().padding(top = 6.dp)) {
        StreamParts(parts, diffs, childMessages, onLoadChildSession, onNavigateToSession)
    }
}

@Composable
private fun OptimisticMessageBlock(opt: OptimisticMessage) {
    // Same user-bubble shape but visibly pending: muted text + a 1dp progress under the text.
    val container = MaterialTheme.colorScheme.primaryContainer
    Box(
        modifier = Modifier.fillMaxWidth(),
        contentAlignment = Alignment.CenterEnd,
    ) {
        Column(
            modifier = Modifier
                .widthIn(max = 320.dp)
                .clip(
                    androidx.compose.foundation.shape.RoundedCornerShape(
                        topStart = 16.dp, topEnd = 16.dp, bottomStart = 16.dp, bottomEnd = 4.dp,
                    )
                )
                .background(container)
                .padding(horizontal = 14.dp, vertical = 10.dp),
        ) {
            Text(
                text = opt.text,
                style = MaterialTheme.typography.bodyMedium.copy(fontSize = 14.5.sp),
                color = OnSurface.copy(alpha = 0.6f),
            )
            LinearProgressIndicator(
                modifier = Modifier.fillMaxWidth().padding(top = 4.dp).height(1.dp),
                color = Primary,
                trackColor = Hairline,
            )
        }
    }
}

/** How long a *between-pages* session load must linger before the spinner appears — a fast/
 *  cached switch resolves first, so the loader never flashes for it. Loading from the empty
 *  page shows it immediately (the splash is already on screen). */
private const val LOADER_DELAY_MS = 250L

/** Once the loader has appeared, keep it up for at least this long, so a load finishing just
 *  past [LOADER_DELAY_MS] doesn't blink the spinner in and straight back out. */
private const val MIN_LOADER_MS = 450L

/** Loader ⇄ chat crossfade duration — quick and sleek. Only runs when the loader was shown
 *  (on the fast path the crossfade value never leaves 0, so content stays instant). */
private const val FADE_MS = 200

/**
 * The idle / loading splash — the brand mark over the "What should we build?" prompt, as one
 * centered view shared by the new-session idle state and the history-loading state, so the logo
 * sits in the exact same spot in both (no jump). The mark [spinning]s while a session loads.
 * Shown/hidden by the caller as a plain instant swap (no cross-fade).
 */
@Composable
private fun SessionSplash(spinning: Boolean, modifier: Modifier = Modifier) {
    Column(
        horizontalAlignment = Alignment.CenterHorizontally,
        modifier = modifier.padding(24.dp),
    ) {
        AsteriskMark(size = 132.dp, color = OnSurface, spin = spinning)
        Spacer(Modifier.height(22.dp))
        Text(
            text = "What should we build?",
            fontSize = 14.sp,
            color = OnSurfaceVariant,
        )
    }
}
