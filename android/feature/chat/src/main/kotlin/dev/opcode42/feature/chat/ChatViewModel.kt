package dev.opcode42.feature.chat

import androidx.lifecycle.SavedStateHandle
import androidx.lifecycle.ViewModel
import androidx.lifecycle.viewModelScope
import dagger.hilt.android.lifecycle.HiltViewModel
import dev.opcode42.core.data.ChatRepository
import dev.opcode42.core.data.SessionRepository
import dev.opcode42.core.data.isNotFound
import dev.opcode42.core.data.toUserMessage
import dev.opcode42.core.model.*
import dev.opcode42.core.sdk.HttpException
import dev.opcode42.core.store.ConnectionState
import dev.opcode42.core.store.OptimisticMessage
import dev.opcode42.feature.chat.data.StashStore
import kotlinx.coroutines.Dispatchers
import kotlinx.coroutines.delay
import kotlinx.coroutines.Job
import kotlinx.coroutines.channels.Channel
import kotlinx.coroutines.flow.*
import kotlinx.coroutines.launch
import kotlinx.coroutines.sync.Mutex
import kotlinx.coroutines.sync.withLock
import kotlinx.serialization.json.JsonArray
import kotlinx.serialization.json.JsonObject
import kotlinx.serialization.json.contentOrNull
import kotlinx.serialization.json.jsonObject
import kotlinx.serialization.json.jsonPrimitive
import java.util.UUID
import javax.inject.Inject

/** One todo as emitted by the `todowrite` tool (status: pending|in_progress|completed|cancelled). */
data class TodoItem(
    val content: String,
    val status: String,
    val priority: String? = null,
)

/** One-shot UI events consumed once by the screen (e.g. a transient error snackbar). */
sealed interface ChatEvent {
    data class ShowError(val message: String) : ChatEvent
}

internal val activeTurnStatuses = setOf("busy", "running", "retry")

data class ChatUiState(
    val session: Session? = null,
    val messages: List<Message> = emptyList(),
    val parts: Map<String, List<Part>> = emptyMap(),
    val diffs: Map<String, List<SnapshotFileDiff>> = emptyMap(),
    /** Working-tree changes (the daemon's `git status`) for the session's directory — the
     *  net changed-files the CHANGES pane shows, refreshed when the session goes idle. */
    val changedFiles: List<SnapshotFileDiff> = emptyList(),
    val optimisticMessages: List<OptimisticMessage> = emptyList(),
    val pendingPermissions: List<PermissionRequest> = emptyList(),
    val pendingForms: List<FormInfo> = emptyList(),
    val decisionConnection: Any? = null,
    val pendingQuestions: List<QuestionRequest> = emptyList(),
    /** D1 — Child session transcripts keyed by child session id, loaded on demand when a
     *  subagent card is expanded. Lets the SubAgentBlock show the child's message stream
     *  inline without navigating away from the parent chat. */
    val childSessionMessages: Map<String, List<Message>> = emptyMap(),
    val sessionStatus: String = "idle",
    val retryAttempt: Int? = null,
    val todos: List<TodoItem> = emptyList(),
    /** Agent name driving the status-strip mode chip (e.g. "build", "plan"). */
    val agentMode: String? = null,
    val modelID: String? = null,
    val providerID: String? = null,
    /** Current VCS branch of the session's directory, for the header subtitle; null = unknown/not a repo. */
    val branch: String? = null,
    /** Live context-window occupancy: the most recent assistant turn's token usage
     *  (NOT the session's cumulative total, which grows unbounded across turns). */
    val contextTokens: TokenUsage? = null,
    /** Real context-window size of the model that produced [contextTokens], from the
     *  models.dev catalog via GET /provider (opencode `Model.limit.context`). null when
     *  unknown — the gauge then shows the token count without a denominator/percentage. */
    val contextLimit: Int? = null,
    val isLoading: Boolean = false,
    val hasOlderMessages: Boolean = false,
    val turnError: String? = null,
    val inbox: List<SessionInboxItem> = emptyList(),
    val isSending: Boolean = false,
)

/**
 * Sentinel session id for the lazy "new session" draft. A draft holds no server session:
 * we defer creating it until the user actually sends the first prompt, so abandoned
 * drafts never leave empty "New session" rows in the list. On first send the session is
 * created, the prompt is posted to it, and navigation swaps the draft route for the real
 * session (see [ChatViewModel.sendPrompt] and the nav graph's NewChat route).
 */
const val DRAFT_SESSION_ID = "new"

@HiltViewModel
class ChatViewModel @Inject constructor(
    savedStateHandle: SavedStateHandle,
    private val chatRepo: ChatRepository,
    private val sessionRepo: SessionRepository,
    stashStore: StashStore,
) : ViewModel() {

    /** Local-only stash store, exposed for the `/stash` sheet to read/write drafts. */
    val stash: StashStore = stashStore

    private val sessionId: String = checkNotNull(savedStateHandle["sessionId"])

    /** True for the lazy "new session" draft — no server session exists yet. */
    private val isDraft: Boolean = sessionId == DRAFT_SESSION_ID
    private val draftCreateIds = mutableMapOf<String?, String>()

    // Transient UI flags not derived from the store — combined into uiState below.
    private val _isSending = MutableStateFlow(false)
    private val _isLoading = MutableStateFlow(false)
    private var historyJob: Job? = null

    /** Current git branch of the session directory; fetched once when the directory is known. */
    private val _branch = MutableStateFlow<String?>(null)

    /** Providers + their models for the picker (loaded once); also feeds the context
     *  gauge's real window size. Declared above [uiState] because the combine reads it. */
    private val _providers = MutableStateFlow<List<ProviderInfo>>(emptyList())
    val providers: StateFlow<List<ProviderInfo>> = _providers.asStateFlow()
    private val _catalogError = MutableStateFlow(false)
    val catalogError: StateFlow<Boolean> = _catalogError.asStateFlow()
    private val _defaultModel = MutableStateFlow<ModelRef?>(null)
    val defaultModel: StateFlow<ModelRef?> = _defaultModel.asStateFlow()
    private var pickerLoad: Job? = null
    private var pickerDirectory: String? = null
    private var draftWorkspace: Pair<Boolean, String?> = false to null

    /** Working-tree changes (`git status`) for the session directory; refreshed on idle. */
    private val _changedFiles = MutableStateFlow<List<SnapshotFileDiff>>(emptyList())

    /** D1 — Child session transcripts keyed by child session id, loaded on demand when a
     *  subagent card is expanded. One fetch per child id; cached for the session's lifetime. */
    private val _childSessionMessages = MutableStateFlow<Map<String, List<Message>>>(emptyMap())

    // Sticky context gauge: preserves the last known token usage + limit across transient
    // empty-message states (session reload, message list clearing) so the gauge doesn't
    // flash to 0/null between loads. Updated inside the uiState combine below.
    private var lastContextTokens: TokenUsage? = null
    private var lastContextLimit: Int? = null

    // Cached todo list keyed by a cheap signature of the todowrite tool inputs, so the
    // O(messages × parts) scan in [extractTodos] doesn't re-run on every SSE text delta
    // (it fires ~60×/s during streaming, but the todo set only changes when a todowrite
    // tool call is added or its state updates — not on every token of prose).
    private var todosCache: List<TodoItem> = emptyList()
    private var todosSignature: String = ""

    /** Lazily-fetched `/vcs/diff` patches (the heavier sibling of [_changedFiles]) for the diff
     *  viewer: fetched once on the first tapped row, reused for later taps, and invalidated on each
     *  idle refresh so a finished turn re-fetches. Guarded by [vcsDiffLock] for the read-or-fetch. */
    private var vcsDiffCache: List<SnapshotFileDiff>? = null
    private val vcsDiffLock = Mutex()

    /** One-shot events (snackbars). BUFFERED + trySend so emitting never suspends or blocks. */
    private val _events = Channel<ChatEvent>(Channel.BUFFERED)
    val events = _events.receiveAsFlow()

    val uiState: StateFlow<ChatUiState> =
        // Six inputs, but `combine` is only typed up to five — pair the last groups into one.
        combine(
            chatRepo.observe(sessionId), _isSending, _isLoading, _branch,
            combine(_providers, _changedFiles, _childSessionMessages) { providers, changedFiles, childMsgs ->
                Triple(providers, changedFiles, childMsgs)
            },
        ) { snap, sending, loading, branch, (providers, changedFiles, childMessages) ->
            val messages = snap.messages
            // Status-strip context comes from the most recent assistant turn that
            // carries a model/agent (the live "what's running" state).
            val lastModelled = messages.lastOrNull { it.role == "assistant" && it.modelID != null }
            // Context = the latest assistant turn that has produced output, matching
            // opencode's gauge-selection predicate (sidebar/context.tsx:20,
            // Context gauge: the last assistant message with token usage. Relaxed from
            // `output > 0` to `tokens != null` so the gauge populates immediately on session
            // switch from the session's history (the last turn's footprint) instead of
            // blanking until a new turn produces output. On a draft (no messages) the gauge
            // stays null — the UI shows 0/limit using the default model's limit.
            val contextMsg = messages.lastOrNull {
                it.role == "assistant" && it.tokens != null
            }
            // Sticky context: hold the last known tokens/limit so the gauge doesn't flash
            // to 0 during transient empty-message states (reload, session switch). When a
            // new value arrives it replaces the sticky one; when it goes null (messages
            // briefly empty) the previous value persists until the new load completes.
            val stickyTokens = contextMsg?.tokens ?: lastContextTokens
            val stickyLimit = contextMsg?.let { m ->
                providers.find { it.id == m.providerID }?.models?.get(m.modelID)?.limit?.context
            }?.takeIf { it > 0.0 }?.toInt() ?: lastContextLimit
            lastContextTokens = stickyTokens
            lastContextLimit = stickyLimit
            ChatUiState(
                session = snap.session,
                messages = messages,
                parts = snap.parts,
                diffs = snap.diffs,
                changedFiles = changedFiles,
                optimisticMessages = snap.optimistic,
                pendingPermissions = snap.permissions,
                pendingForms = snap.forms,
                decisionConnection = snap.connectionIdentity,
                pendingQuestions = snap.questions,
                childSessionMessages = childMessages,
                sessionStatus = snap.status,
                retryAttempt = snap.retryAttempt,
                todos = memoizedTodos(messages, snap.parts),
                agentMode = lastModelled?.mode ?: lastModelled?.agent
                    ?: messages.lastOrNull { it.mode != null }?.mode
                    ?: messages.lastOrNull { it.agent != null }?.agent,
                modelID = lastModelled?.modelID,
                providerID = lastModelled?.providerID,
                branch = branch,
                contextTokens = stickyTokens,
                contextLimit = stickyLimit,
                isLoading = loading,
                hasOlderMessages = snap.hasOlderMessages,
                turnError = snap.turnError,
                inbox = snap.inbox,
                isSending = sending,
            )
        }
            // Run the combine transform (esp. extractTodos' O(messages·parts) JSON scan) off the
            // main thread — it fires on every SSE delta while a turn streams.
            .flowOn(Dispatchers.Default)
            .stateIn(viewModelScope, SharingStarted.WhileSubscribed(5_000), ChatUiState())

    private val directory: String? get() = uiState.value.session?.directory

    /** Slash commands available for this session's directory (loaded once). */
    private val _commands = MutableStateFlow<List<CommandInfo>>(emptyList())
    val commands: StateFlow<List<CommandInfo>> = _commands.asStateFlow()

    /** Selectable agents (primary/all modes) for the picker (loaded once). */
    private val _agents = MutableStateFlow<List<AgentInfo>>(emptyList())
    val agents: StateFlow<List<AgentInfo>> = _agents.asStateFlow()

    /** User's explicit model pick for upcoming prompts; null = use the server default. */
    private val _selectedModel = MutableStateFlow<ModelRef?>(null)
    val selectedModel: StateFlow<ModelRef?> = _selectedModel.asStateFlow()

    /** User's explicit agent pick for upcoming prompts; null = use the server default. */
    private val _selectedAgent = MutableStateFlow<String?>(null)
    val selectedAgent: StateFlow<String?> = _selectedAgent.asStateFlow()

    /** User's explicit variant pick for upcoming prompts; null = the model's default. */
    data class VariantOverride(val id: String?)

    private val _selectedVariant = MutableStateFlow<VariantOverride?>(null)
    val selectedVariant: StateFlow<VariantOverride?> = _selectedVariant.asStateFlow()

    fun selectModel(model: ModelRef) {
        _selectedModel.value = model
        // A new model may not expose the previously picked variant; reset to default.
        _selectedVariant.value = null
    }

    fun selectAgent(id: String) { _selectedAgent.value = id }

    /** Sets the variant for upcoming prompts; `null` clears to the model default. */
    fun selectVariant(variant: String?) { _selectedVariant.value = VariantOverride(variant) }

    /** The effective model's label + variants, for the variant picker and the `/variant` gate. */
    val currentModelVariants: StateFlow<List<String>> =
        combine(_selectedModel, _providers, uiState, _defaultModel) { selected, providers, state, defaultModel ->
            val ref = selected ?: state.session?.model ?: run {
                val p = state.providerID
                val m = state.modelID
                if (p != null && m != null) ModelRef(providerID = p, modelID = m) else defaultModel
            } ?: return@combine emptyList()
            providers.find { it.id == ref.providerID }?.models?.get(ref.modelID)?.variantIds ?: emptyList()
        }.stateIn(viewModelScope, SharingStarted.WhileSubscribed(5_000), emptyList())

    /**
     * Emits the real session id once a draft's first prompt has created the session, so the
     * UI navigates from the draft route to the real session (pushing the chat on top of the
     * home draft). A Channel gives true one-shot delivery (mirrors [events]).
     */
    private val _navigateToSession = Channel<String>(Channel.BUFFERED)
    val navigateToSession = _navigateToSession.receiveAsFlow()

    init {
        viewModelScope.launch {
            chatRepo.catalogRevision.drop(1).collectLatest { revision ->
                delay(250)
                chatRepo.invalidateCatalog(revision).onSuccess { loadPickers(pickerDirectory) }
            }
        }
        if (!isDraft) {
            loadMessages()
            // The daemon can scope provider configuration to the session's directory.
            viewModelScope.launch {
                val session = chatRepo.observe(sessionId).first { it.session != null }.session
                loadPickers(session?.directory)
            }
            // Fetch the directory's VCS branch for the header subtitle (once dir is known).
            // Best-effort: backends without /vcs (the Go daemon currently 501s) or non-repo
            // directories leave the branch unshown.
            viewModelScope.launch {
                val dir = uiState.first { it.session?.directory != null }.session?.directory ?: return@launch
                chatRepo.vcsInfo(dir).onSuccess { info ->
                    _branch.value = info.branch?.takeIf { it.isNotBlank() }
                }
            }
            // Working-tree changes for the CHANGES pane: fetch once the directory is known,
            // then refresh whenever the session settles to idle (a finished turn may have
            // edited files). Best-effort — a backend without /vcs leaves the list empty.
            viewModelScope.launch {
                val dir = uiState.first { it.session?.directory != null }.session?.directory ?: return@launch
                suspend fun refresh() {
                    // Drop any cached patches so the next diff-viewer tap re-fetches this turn's edits.
                    vcsDiffLock.withLock { vcsDiffCache = null }
                    chatRepo.vcsStatus(dir).onSuccess { _changedFiles.value = it }
                }
                refresh()
                chatRepo.observe(sessionId)
                    .map { it.status }
                    .distinctUntilChanged()
                    .filter { it == "idle" }
                    .collect {
                        refresh()
                        sessionRepo.reconcilePending(sessionId)
                    }
            }
            // Recover events from the gap before the stream opened or while it was offline.
            viewModelScope.launch {
                chatRepo.connectionState
                    .distinctUntilChanged()
                    .drop(1) // skip initial state; init already called loadMessages()
                    .filter { it is ConnectionState.Connected }
                    .collect {
                        loadMessages()
                        sessionRepo.reconcilePending(sessionId)
                    }
            }
            viewModelScope.launch {
                chatRepo.observe(sessionId)
                    .map { it.completedTurns }
                    .distinctUntilChanged()
                    .drop(1)
                    .collect { loadMessages() }
            }
            // C4 — Watch for new PatchParts and load diff content for each one not yet fetched.
            // Parts are keyed by messageID (live SSE parts supersede REST-loaded parts). The repo's
            // loadDiff is idempotent and fire-and-forget; we still pre-filter already-loaded diffs
            // (from the snapshot) to avoid spawning no-op coroutines on every streaming delta.
            //
            // Performance: this collector fires on EVERY SSE delta (≈60/s during a turn). The
            // original implementation iterated all messages × parts and launched a coroutine per
            // unfilled PatchPart on every delta — burning a CPU core + hitting the diffInFlight
            // sync lock hundreds of times a second while streaming. The auto-load only needs to
            // run when the part set actually changes (in practice: when the session settles to
            // idle), so we gate on the session status AND dedupe consecutive snapshots by a
            // stable signature of the pending PatchPart messageID set.
            viewModelScope.launch {
                var lastSignature: String? = null
                chatRepo.observe(sessionId).collect { snap ->
                    // Skip during active streaming — the part set is in flux, the diff fetcher
                    // would race the stream, and launching coroutines per delta is the CPU
                    // burn this whole guard exists to prevent. "idle"/unknown/initial load all
                    // fall through; "busy"/"running"/"retry" are the streaming states.
                    if (snap.status in activeTurnStatuses) return@collect
                    val dir = snap.session?.directory ?: return@collect
                    // Build the set of PatchPart messageIDs that still need a diff fetch.
                    val pending = snap.messages.flatMap { msg ->
                        val parts = snap.parts[msg.id] ?: msg.parts
                        parts.filterIsInstance<PatchPart>()
                            .filter { it.messageID !in snap.diffs }
                            .map { it.messageID }
                    }.distinct()
                    val signature = pending.joinToString(",")
                    if (signature == lastSignature) return@collect // same parts; nothing new
                    lastSignature = signature
                    pending.forEach { messageId ->
                        viewModelScope.launch { chatRepo.loadDiff(sessionId, messageId, dir) }
                    }
                }
            }
        }
    }

    fun loadDraftWorkspace(directory: String?) {
        if (!isDraft || draftWorkspace == (true to directory)) return
        draftWorkspace = true to directory
        _providers.value = emptyList()
        _agents.value = emptyList()
        _defaultModel.value = null
        _selectedModel.value = null
        _selectedVariant.value = null
        _selectedAgent.value = null
        loadPickers(directory)
    }

    fun reloadCatalog() = loadPickers(pickerDirectory)

    private fun loadPickers(directory: String?) {
        pickerDirectory = directory
        pickerLoad?.cancel()
        pickerLoad = viewModelScope.launch {
            _catalogError.value = false
            launch {
                chatRepo.listCommands(directory)
                    .onSuccess { _commands.value = it }
                    .onFailure { android.util.Log.w("ChatVM", "listCommands failed", it) }
            }
            launch {
                chatRepo.listAgents(directory)
                    .onSuccess { agents -> _agents.value = agents }
                    .onFailure {
                        _catalogError.value = true
                        android.util.Log.w("ChatVM", "listAgents failed", it)
                    }
            }
            launch {
                chatRepo.listProviders(directory)
                    .onSuccess { response ->
                        _providers.value = response.all
                        _defaultModel.value = response.default.entries.firstOrNull()?.let {
                            ModelRef(providerID = it.key, modelID = it.value)
                        }
                    }
                    .onFailure {
                        _catalogError.value = true
                        android.util.Log.w("ChatVM", "listProviders failed", it)
                    }
            }
        }
    }

    fun loadOlderMessages() {
        if (historyJob?.isActive != true) loadMessages(older = true)
    }

    private fun loadMessages(older: Boolean = false) {
        historyJob?.cancel()
        historyJob = viewModelScope.launch {
            _isLoading.value = true
            try {
                chatRepo.loadMessages(sessionId, directory, older)
                    .onFailure { emitError("Load history", it) }
            } finally {
                _isLoading.value = false
            }
            if (!older) {
                chatRepo.refreshSessionStatus(sessionId, directory)
                chatRepo.refreshInbox(sessionId)
            }
        }
    }

    /** Log a failed user action and surface it as a one-shot snackbar event. */
    private fun emitError(action: String, cause: Throwable) {
        android.util.Log.w("ChatVM", "$action failed", cause)
        _events.trySend(ChatEvent.ShowError(cause.toUserMessage()))
    }

    private data class PromptAttempt(
        val sessionId: String,
        val text: String,
        val attachments: List<FilePartInput>,
        val model: ModelRef?,
        val agent: String?,
        val delivery: PromptDelivery,
    )

    private var pendingAttempt: Pair<PromptAttempt, String>? = null

    /**
     * Open a server session on the first draft prompt. Keep the create and prompt IDs
     * stable so resubmitting an ambiguous failure does not create a second turn.
     */
    fun sendPrompt(
        text: String,
        attachments: List<FilePartInput> = emptyList(),
        draftDirectory: String? = null,
        onAccepted: () -> Unit = {},
    ) {
        viewModelScope.launch {
            if (_isSending.value) return@launch
            _isSending.value = true
            try {
                val targetSession = if (isDraft) {
                    val createId = draftCreateIds.getOrPut(draftDirectory) {
                        "ses_${UUID.randomUUID().toString().replace("-", "")}"
                    }
                    sessionRepo.create(directory = draftDirectory, requestId = createId).getOrElse {
                        emitError("create session", it)
                        return@launch
                    }
                } else {
                    null
                }
                val targetId = targetSession?.id ?: sessionId
                val delivery = if (!isDraft && uiState.value.sessionStatus in activeTurnStatuses) {
                    PromptDelivery.Queue
                } else {
                    PromptDelivery.Steer
                }
                val chosenModel = _selectedModel.value
                val chosenVariant = _selectedVariant.value
                val chosenAgent = _selectedAgent.value
                val explicitModel = if (chosenModel != null || chosenVariant != null) {
                    effectiveModelForSend()
                } else {
                    null
                }
                val candidate = PromptAttempt(
                    targetId, text, attachments, explicitModel, chosenAgent, delivery,
                )
                val previous = pendingAttempt?.takeIf { it.first.copy(delivery = delivery) == candidate }
                val attempt = previous?.first ?: candidate
                val requestId = previous?.second ?: "msg_${UUID.randomUUID().toString().replace("-", "")}"
                pendingAttempt = attempt to requestId
                val result = chatRepo.send(
                    targetId, text, targetSession?.directory ?: directory, attachments, attempt.model,
                    attempt.agent, requestId = requestId, delivery = attempt.delivery,
                )
                result.onSuccess {
                    pendingAttempt = null
                    if (_selectedModel.value == chosenModel) _selectedModel.value = null
                    if (_selectedVariant.value == chosenVariant) _selectedVariant.value = null
                    if (_selectedAgent.value == chosenAgent) _selectedAgent.value = null
                    onAccepted()
                    if (targetSession != null) {
                        draftCreateIds.remove(draftDirectory)
                        _navigateToSession.trySend(targetSession.id)
                    }
                }.onFailure { emitError("send", it) }
            } finally {
                _isSending.value = false
            }
        }
    }

    fun prioritizeInboxItem(inboxId: String) {
        viewModelScope.launch {
            chatRepo.updateInboxDelivery(sessionId, inboxId, PromptDelivery.Steer)
                .onFailure { emitError("Prioritize prompt", it) }
        }
    }

    fun cancelInboxItem(inboxId: String) {
        viewModelScope.launch {
            chatRepo.cancelInboxItem(sessionId, inboxId).onFailure { emitError("Cancel prompt", it) }
        }
    }

    /** @-mention picker — fuzzy file search in the session directory. */
    suspend fun searchFiles(query: String): List<String> =
        chatRepo.searchFiles(query, directory)
            .onFailure { android.util.Log.w("ChatVM", "findFiles failed", it) }
            .getOrDefault(emptyList())

    /**
     * The patch for one CHANGES file, for the diff viewer. Fetches `/vcs/diff` for the session
     * directory once (under [vcsDiffLock]) and caches the result, returning the entry whose `file`
     * matches; later taps reuse the cache until an idle refresh clears it. Best-effort: a backend
     * without `/vcs` yields an empty list, so the caller sees null and shows "Empty diff."
     */
    suspend fun fileDiff(file: String): SnapshotFileDiff? {
        val dir = directory ?: return null
        val diffs = vcsDiffLock.withLock {
            vcsDiffCache ?: chatRepo.vcsDiff(dir).getOrDefault(emptyList()).also { vcsDiffCache = it }
        }
        // The CHANGES row's [file] was relativized to [dir] for display; /vcs/diff paths carry no
        // relativity guarantee, so relativize each candidate the same way before matching (a no-op
        // for opencode, which already returns repo-relative paths — kept for a divergent backend).
        val base = dir.removeSuffix("/")
        fun relToDir(p: String?): String? =
            if (p != null && p.startsWith("$base/")) p.removePrefix("$base/") else p
        return diffs.firstOrNull { relToDir(it.file) == file }
    }

    /** Slash palette — run a command by name with the trailing arguments. */
    fun runCommand(name: String, arguments: String) {
        viewModelScope.launch {
            chatRepo.runCommand(sessionId, name, arguments, directory)
                .onFailure { emitError("command", it) }
        }
    }

    /** Effective model for ops that require one (summarize): explicit pick, else the last-run model. */
    private fun effectiveModel(): ModelRef? =
        _selectedModel.value ?: uiState.value.session?.model ?: run {
            val p = uiState.value.providerID
            val m = uiState.value.modelID
            if (p != null && m != null) ModelRef(providerID = p, modelID = m) else _defaultModel.value
        }

    /** The model ref to send: the effective model with the user's variant selection applied.
     *  The variant is only attached when the picked model actually exposes it, so a stale
     *  selection from a prior model never leaks into a request for one without variants. */
    private fun effectiveModelForSend(): ModelRef? {
        val ref = effectiveModel() ?: return null
        val variantOverride = _selectedVariant.value ?: return ref
        val variant = variantOverride.id ?: return ref.copy(variant = null)
        val model = _providers.value
            .find { it.id == ref.providerID }?.models?.get(ref.modelID) ?: return ref
        if (model.variantIds.isEmpty() || variant !in model.variantIds) return ref
        return ref.copy(variant = variant)
    }

    /** Overflow → Summarize: compact the context. No-op (logged) if no model is known yet. */
    fun summarize() {
        val model = effectiveModel() ?: run {
            android.util.Log.w("ChatVM", "summarize skipped: no model selected or running")
            return
        }
        viewModelScope.launch {
            sessionRepo.summarize(sessionId, model, directory)
                .onFailure { emitError("summarize", it) }
        }
    }

    /**
     * `/timeline` → Revert to a turn: `POST /session/{id}/revert` undoes the message's
     * effects and restores the prior state. The returned [Session] is applied to the store
     * by the repository; we then reload this session's messages so the stream reflects the
     * truncated transcript rather than the pre-revert history.
     */
    fun revertToMessage(messageId: String) {
        if (isDraft) return
        viewModelScope.launch {
            sessionRepo.revert(sessionId, messageId, directory = directory)
                .onSuccess { loadMessages() }
                .onFailure { emitError("revert", it) }
        }
    }

    /** Overflow → Share: publish a link; the returned session (with share.url) updates the store. */
    fun shareSession() {
        viewModelScope.launch {
            sessionRepo.share(sessionId, directory)
                .onFailure { emitError("share", it) }
        }
    }

    /** Revoke the shared link; the returned session updates the store. */
    fun unshareSession() {
        viewModelScope.launch {
            sessionRepo.unshare(sessionId, directory)
                .onFailure { emitError("unshare", it) }
        }
    }

    /** Stop a running agent turn (composer stop button, shown while the session is busy). */
    fun abort() {
        // A draft has no server session to abort; the Stop button can briefly show while the
        // first prompt is creating the session, so ignore it rather than POST abort("new").
        if (isDraft) return
        viewModelScope.launch {
            sessionRepo.abort(sessionId, directory)
                .onSuccess { loadMessages() }
                .onFailure { emitError("abort", it) }
        }
    }

    private val _replyingForm = MutableStateFlow<String?>(null)
    val replyingForm: StateFlow<String?> = _replyingForm.asStateFlow()
    private val _replyingPermission = MutableStateFlow<String?>(null)
    val replyingPermission: StateFlow<String?> = _replyingPermission.asStateFlow()

    fun replyForm(connectionIdentity: Any?, formId: String, answer: JsonObject) = settleForm(formId) {
        sessionRepo.replyForm(connectionIdentity, sessionId, formId, answer)
    }

    fun cancelForm(connectionIdentity: Any?, formId: String) = settleForm(formId) {
        sessionRepo.cancelForm(connectionIdentity, sessionId, formId)
    }

    private fun settleForm(formId: String, request: suspend () -> Result<Unit>) {
        viewModelScope.launch {
            if (_replyingForm.value != null) return@launch
            _replyingForm.value = formId
            try {
                request().onFailure { error ->
                    val status = (error as? HttpException)?.code
                    if (status == 409 || status == 404) sessionRepo.reconcilePending(sessionId)
                    val feedback = if (status == 400) {
                        runCatching {
                            Opcode42Json.parseToJsonElement((error as HttpException).body.orEmpty())
                                .jsonObject["message"]?.jsonPrimitive?.contentOrNull
                        }.getOrNull()
                    } else null
                    if (feedback == null) emitError("Form", error) else _events.trySend(ChatEvent.ShowError(feedback))
                }
            } finally {
                _replyingForm.value = null
            }
        }
    }

    fun replyPermission(connectionIdentity: Any?, requestId: String, reply: String, message: String? = null) {
        viewModelScope.launch {
            if (_replyingPermission.value != null) return@launch
            _replyingPermission.value = requestId
            try {
                sessionRepo.replyPermission(connectionIdentity, sessionId, requestId, reply, message).onFailure {
                    if (it.isNotFound()) sessionRepo.reconcilePending(sessionId)
                    else emitError("Permission", it)
                }
            } finally {
                _replyingPermission.value = null
            }
        }
    }

    /** D3 — Question reply: sends `{ answers: string[][] }` per the wire contract. */
    fun replyQuestion(requestId: String, answers: List<List<String>>) {
        viewModelScope.launch {
            sessionRepo.replyQuestion(requestId, answers)
                .onFailure { if (!it.isNotFound()) emitError("reply", it) }
        }
    }

    fun rejectQuestion(requestId: String) {
        viewModelScope.launch {
            sessionRepo.rejectQuestion(requestId)
                .onFailure { if (!it.isNotFound()) emitError("reject", it) }
        }
    }

    /** D1 — Load a subagent (child) session's message transcript for inline display.
     *  Fetches `GET /session/{childId}/message` once and caches it in [childSessionMessages];
     *  subsequent expansions of the same card reuse the cached transcript. */
    fun loadChildSession(childId: String) {
        if (_childSessionMessages.value.containsKey(childId)) return
        viewModelScope.launch {
            runCatching { chatRepo.loadChildMessages(childId) }
                .onSuccess { msgs ->
                    _childSessionMessages.update { it + (childId to msgs) }
                }
                .onFailure { emitError("subagent", it) }
        }
    }

    /**
     * Memoized [extractTodos] — recomputes only when the relevant input changes, not on every
     * SSE text delta. The signature is built from the IDs + status of `todowrite` tool parts
     * (the only fields that affect the parsed todo list); pure-prose deltas produce the same
     * signature and skip the O(messages × parts) scan + JSON allocation. Reads/writes
     * [todosCache]/[todosSignature]; safe because the uiState combine runs on a single
     * dispatcher (Dispatchers.Default) and is serialized by the StateFlow consumer.
     */
    private fun memoizedTodos(messages: List<Message>, parts: Map<String, List<Part>>): List<TodoItem> {
        val sig = todosSignatureFor(messages, parts)
        if (sig == todosSignature) return todosCache
        val computed = extractTodos(messages, parts)
        todosSignature = sig
        todosCache = computed
        return computed
    }
}

/**
 * Returns the todo list from the most recent `todowrite` tool call in the
 * session. Live SSE parts (keyed by messageID) supersede REST-loaded parts.
 * Messages are already ID-sorted, so the last match wins.
 */
private fun extractTodos(messages: List<Message>, parts: Map<String, List<Part>>): List<TodoItem> {
    var latest: List<TodoItem> = emptyList()
    for (msg in messages) {
        val msgParts = parts[msg.id] ?: msg.parts
        for (part in msgParts) {
            if (part !is ToolPart || part.tool != "todowrite") continue
            val input = when (val s = part.state) {
                is ToolStatePending -> s.input
                is ToolStateRunning -> s.input
                is ToolStateCompleted -> s.input
                is ToolStateError -> s.input
            } ?: continue
            val arr = input["todos"] as? JsonArray ?: continue
            val items = arr.mapNotNull { el ->
                val obj = el.jsonObject
                val content = obj["content"]?.jsonPrimitive?.content ?: return@mapNotNull null
                TodoItem(
                    content = content,
                    status = obj["status"]?.jsonPrimitive?.content ?: "pending",
                    priority = obj["priority"]?.jsonPrimitive?.content,
                )
            }
            if (items.isNotEmpty()) latest = items
        }
    }
    return latest
}

/** Cheap signature of the inputs that [extractTodos] actually reads — the `todowrite`
 *  ToolParts' (messageID, partID, status) tuples. A streaming prose delta changes none
 *  of these, so the signature stays stable across deltas and the memoized caller skips. */
private fun todosSignatureFor(messages: List<Message>, parts: Map<String, List<Part>>): String =
    buildString {
        for (msg in messages) {
            val msgParts = parts[msg.id] ?: msg.parts
            for (part in msgParts) {
                if (part !is ToolPart || part.tool != "todowrite") continue
                append(part.messageID).append(':').append(part.id).append(':')
                    .append(part.state.status).append('|')
            }
        }
    }
