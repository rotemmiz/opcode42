package dev.opcode42.feature.sessions

import androidx.lifecycle.ViewModel
import androidx.lifecycle.viewModelScope
import dagger.hilt.android.lifecycle.HiltViewModel
import dev.opcode42.core.data.SessionRepository
import dev.opcode42.core.model.Project
import dev.opcode42.core.model.SessionBrowseFilter
import dev.opcode42.core.sdk.WorkspaceOption
import dev.opcode42.core.data.isNotFound
import dev.opcode42.core.data.toUserMessage
import dev.opcode42.core.model.PermissionRequest
import dev.opcode42.core.model.QuestionRequest
import dev.opcode42.core.model.Session
import dev.opcode42.core.network.ActiveConnectionProvider
import dev.opcode42.core.store.ConnectionState
import dev.opcode42.feature.sessions.ui.isSessionBusy
import kotlinx.coroutines.Dispatchers
import kotlinx.coroutines.Job
import kotlinx.coroutines.delay
import kotlinx.coroutines.channels.Channel
import kotlinx.coroutines.flow.MutableStateFlow
import kotlinx.coroutines.flow.SharingStarted
import kotlinx.coroutines.flow.StateFlow
import kotlinx.coroutines.flow.combine
import kotlinx.coroutines.flow.distinctUntilChanged
import kotlinx.coroutines.flow.flowOn
import kotlinx.coroutines.flow.map
import kotlinx.coroutines.flow.receiveAsFlow
import kotlinx.coroutines.flow.stateIn
import kotlinx.coroutines.launch
import javax.inject.Inject

/** True when the session has been archived (opencode sets `time.archived` to a number). */
val Session.isArchived: Boolean
    get() = time?.archived != null

/** Status-filter tab (Claude Code style): everything, in-flight, or needs-the-user. */
enum class SessionFilter { All, Working, NeedsInput }

/** A date-bucketed run of sessions (e.g. header "Today" + its rows), recency-ordered. */
data class SessionGroup(val header: String, val sessions: List<Session>)

data class SessionLocationChoice(
    val project: Project? = null,
    val workspace: WorkspaceOption? = null,
    val resolvedDirectory: String? = null,
    val workspaces: List<WorkspaceOption> = emptyList(),
) {
    val directoryToResolve: String? get() = workspace?.directory ?: project?.worktree
    val needsResolution: Boolean get() = directoryToResolve != null && resolvedDirectory == null
}

internal fun Project.displayName(): String =
    name?.takeIf { it.isNotBlank() }
        ?: worktree?.trimEnd('/')?.substringAfterLast('/')?.takeIf { it.isNotEmpty() }
        ?: "Local directories"

data class SessionListUiState(
    /** Sessions to display, filtered + searched + grouped under date headers. */
    val groups: List<SessionGroup> = emptyList(),
    /** Tab counts over the active (non-archived, top-level) set — independent of the active tab. */
    val allCount: Int = 0,
    val workingCount: Int = 0,
    val needsInputCount: Int = 0,
    /** Active status-filter tab. */
    val filter: SessionFilter = SessionFilter.All,
    /** Current search query (title/directory substring). */
    val query: String = "",
    /** Count of archived sessions, for the "Archived (n)" affordance. */
    val archivedCount: Int = 0,
    /** When true the list shows archived sessions instead of active ones. */
    val showArchived: Boolean = false,
    /** sessionID → status string ("busy" while a turn is in flight, else "idle"). */
    val statuses: Map<String, String> = emptyMap(),
    /** sessionID → first pending permission request, for inline Approve/Deny in the menu. */
    val pendingPermissions: Map<String, PermissionRequest> = emptyMap(),
    val decisionConnection: Any? = null,
    /** sessionID → first pending question, for an inline reply field in the menu. */
    val pendingQuestions: Map<String, QuestionRequest> = emptyMap(),
    /**
     * parentID → *active* child sessions (the sub-agent `task` spawn of a parent turn). Children
     * are always excluded from the top-level list (they carry `parentID`); this map surfaces the
     * currently-running ones so a parent row in the rail can render an expandable subtree of its
     * subagents. A subagent is active when its status is non-terminal (`busy` or `retry` —
     * anything `isSessionBusy` accepts); finished/idle subagents are filtered out so the dropdown
     * only lists in-flight work and collapses entirely when none remain. Recency-ordered within
     * each parent; an entry exists only for parents that have at least one active child.
     */
    val childrenByParent: Map<String, List<Session>> = emptyMap(),
    val isLoading: Boolean = false,
    val error: String? = null,
    val projects: List<Project> = emptyList(),
    val hasMore: Boolean = false,
    val location: SessionLocationChoice = SessionLocationChoice(),
    val mutatingSessions: Set<String> = emptySet(),
    /** Active server host:port (scheme stripped) for the rail footer, e.g. "10.0.2.2:4096". */
    val serverLabel: String? = null,
    /** SSE connection state for the rail-footer status dot (grey/red/green). */
    val connectionState: dev.opcode42.core.store.ConnectionState = dev.opcode42.core.store.ConnectionState.Disconnected,
)

/** Host:port label for the rail footer — the active server URL minus its scheme and trailing
 *  slash (e.g. "http://10.0.2.2:4096" → "10.0.2.2:4096"). */
internal fun serverLabelFrom(url: String): String = url.substringAfter("://").trimEnd('/')

/** Transient refresh status merged into [SessionListUiState] (kept off the store-derived path). */
private data class ListStatus(val isLoading: Boolean = false, val error: String? = null)

/** One-shot UI events consumed once by the screen (e.g. a transient error snackbar). */
sealed interface SessionListEvent {
    data class ShowError(val message: String) : SessionListEvent
}

/** The slice of [AppState] the session list reads — gates re-projection and is the projection input. */
internal data class SessionInputs(
    val sessions: List<Session>,
    val sessionStatus: Map<String, String>,
    val permissions: Map<String, List<PermissionRequest>>,
    val questions: Map<String, List<QuestionRequest>>,
)

/**
 * Pure projection of a parent session's *active* subagent children — the list rendered in the
 * per-session subagent dropdown. A subagent is a child session (`parentID != null`); it is
 * **active** when its status is non-terminal, i.e. `isSessionBusy(status)` is true (`busy` or
 * `retry` — the two non-`idle` values of the opencode `SessionStatus.type` enum, see
 * `SessionStatus.kt:64-66`). A subagent waiting on a permission/question still reports a
 * non-idle status and is correctly treated as active.
 *
 * Returns a `parentID → active children` map, recency-ordered within each parent. A parent with
 * only finished/idle subagents has no entry, so the dropdown collapses entirely (no "0
 * subagents" empty state). Kept side-effect-free and top-level so it unit-tests without a
 * ViewModel; [projectSessionList] delegates to it.
 */
internal fun projectActiveSubagents(
    sessions: List<Session>,
    statuses: Map<String, String>,
): Map<String, List<Session>> = sessions
    .filter { it.parentID != null && isSessionBusy(statuses[it.id]) }
    .groupBy { it.parentID!! }
    .mapValues { (_, kids) ->
        kids.sortedByDescending { it.time?.updated ?: it.time?.created ?: 0L }
    }

/**
 * Pure projection from the store slice to the list UI state. Kept side-effect-free and
 * top-level so the child-hiding, tab counts, search/filter, recency ordering, and date
 * grouping can be unit-tested without a ViewModel or coroutines. Takes [SessionInputs]
 * (not the whole [AppState]) so its data dependencies are explicit and match the
 * `distinctUntilChanged` gate exactly. `now` is injectable so date buckets are deterministic.
 */
internal fun projectSessionList(
    inputs: SessionInputs,
    showArchived: Boolean,
    query: String,
    filter: SessionFilter,
    now: Long = System.currentTimeMillis(),
): SessionListUiState {
    // Hide sub-agent (`task`) child sessions — they carry a parentID and are an
    // implementation detail of the parent turn, not user-initiated sessions.
    val topLevel = inputs.sessions.filter { it.parentID == null }
    val (archived, active) = topLevel.partition { it.isArchived }

    // Sub-agent children keyed by their parent, recency-ordered, for the rail's expandable
    // subtree. Children are never top-level (filtered above); only *active* children are kept so
    // the per-session subagent dropdown lists in-flight subagents only and collapses when none
    // remain. A subagent is active when its status is non-terminal (`busy`/`retry` — anything
    // `isSessionBusy` accepts); a subagent with a pending permission/question is still active.
    val childrenByParent: Map<String, List<Session>> = projectActiveSubagents(
        inputs.sessions, inputs.sessionStatus,
    )

    val statuses = inputs.sessionStatus
    // First pending request per session — the menu shows one actionable affordance per row.
    val pendingPermissions = inputs.permissions
        .mapNotNull { (id, list) -> list.firstOrNull()?.let { id to it } }
        .toMap()
    val pendingQuestions = inputs.questions
        .mapNotNull { (id, list) -> list.firstOrNull()?.let { id to it } }
        .toMap()

    fun working(s: Session) = isSessionBusy(statuses[s.id])
    fun needsInput(s: Session) = pendingPermissions.containsKey(s.id) || pendingQuestions.containsKey(s.id)

    // Tab counts always reflect the full active set, so the badges don't change with the tab.
    val allCount = active.size
    val workingCount = active.count { working(it) }
    val needsInputCount = active.count { needsInput(it) }

    val base = if (showArchived) archived else active
    // Filter tabs apply to the active list only; archived is its own mode.
    val afterFilter = if (showArchived) base else when (filter) {
        SessionFilter.All -> base
        SessionFilter.Working -> base.filter { working(it) }
        SessionFilter.NeedsInput -> base.filter { needsInput(it) }
    }
    val q = query.trim()
    val afterSearch = if (q.isEmpty()) afterFilter else afterFilter.filter { s ->
        s.title?.contains(q, ignoreCase = true) == true ||
            s.directory?.contains(q, ignoreCase = true) == true
    }
    // Most-recently-active first; group by date bucket. groupBy preserves encounter order,
    // so the descending sort makes "Today" the first group, then "Yesterday", etc.
    val groups = afterSearch
        .sortedByDescending { it.time?.updated ?: it.time?.created ?: 0L }
        .groupBy { dateBucket(it.time?.updated ?: it.time?.created ?: 0L, now) }
        .map { (header, sessions) -> SessionGroup(header, sessions) }

    return SessionListUiState(
        groups = groups,
        allCount = allCount,
        workingCount = workingCount,
        needsInputCount = needsInputCount,
        filter = filter,
        query = query,
        archivedCount = archived.size,
        showArchived = showArchived,
        statuses = statuses,
        pendingPermissions = pendingPermissions,
        pendingQuestions = pendingQuestions,
        childrenByParent = childrenByParent,
    )
}

@HiltViewModel
class SessionListViewModel @Inject constructor(
    private val sessionRepo: SessionRepository,
    private val connectionProvider: ActiveConnectionProvider,
) : ViewModel() {

    private val _showArchived = MutableStateFlow(false)
    private val _mutatingSessions = MutableStateFlow(emptySet<String>())
    private val _query = MutableStateFlow("")
    private val _filter = MutableStateFlow(SessionFilter.All)

    /** Transient list status (refresh spinner + a load error), merged into uiState below. */
    private val _status = MutableStateFlow(ListStatus())
    private val location = MutableStateFlow(SessionLocationChoice())
    private var loadJob: Job? = null
    private var workspaceJob: Job? = null

    /** One-shot events (snackbars). BUFFERED + trySend so emitting never suspends or blocks. */
    private val _events = Channel<SessionListEvent>(Channel.BUFFERED)
    val events = _events.receiveAsFlow()

    val uiState: StateFlow<SessionListUiState> =
        combine(
            // Only re-project when a field the list actually reads changes — not on every
            // message/part streaming delta, which would otherwise re-sort + re-group + do
            // per-session LocalDate math over the whole global list on the main thread.
            sessionRepo.snapshot
                .distinctUntilChanged(),
            _showArchived,
            _query,
            _filter,
        ) { inputs, showArchived, query, filter ->
            projectSessionList(
                SessionInputs(inputs.sessions, inputs.status, inputs.permissions, inputs.questions),
                showArchived, query, filter,
            ).copy(
                projects = inputs.projects,
                hasMore = inputs.hasMore,
                decisionConnection = inputs.connectionIdentity,
            )
        }.combine(location) { projected, selection ->
            projected.copy(location = selection)
        }.combine(_status) { projected, status ->
            projected.copy(isLoading = status.isLoading, error = status.error)
        }.combine(connectionProvider.activeFlow) { projected, active ->
            projected.copy(serverLabel = active?.url?.let(::serverLabelFrom))
        }.combine(_mutatingSessions) { projected, mutating ->
            projected.copy(mutatingSessions = mutating)
        }.combine(sessionRepo.connectionState) { projected, conn ->
            projected.copy(connectionState = conn)
        }.flowOn(Dispatchers.Default)
            .stateIn(viewModelScope, SharingStarted.WhileSubscribed(5_000), SessionListUiState())

    private fun emitError(action: String, cause: Throwable) {
        android.util.Log.w("SessionListVM", "$action failed", cause)
        _events.trySend(SessionListEvent.ShowError(cause.toUserMessage()))
    }

    init {
        viewModelScope.launch {
            connectionProvider.activeFlow.collect { active ->
                workspaceJob?.cancel()
                loadJob?.cancel()
                permissionsJob?.cancel()
                _status.value = ListStatus()
                _query.value = ""
                _filter.value = SessionFilter.All
                _showArchived.value = false
                _mutatingSessions.value = emptySet()
                location.value = SessionLocationChoice(
                    workspace = active?.directory?.let { WorkspaceOption(it, it.substringAfterLast('/')) },
                )
                if (active != null) loadSessions()
            }
        }
        viewModelScope.launch {
            var connectedGeneration: Any? = null
            sessionRepo.connectionState.collect { state ->
                if (state != ConnectionState.Connected) return@collect
                val generation = connectionProvider.active?.generation ?: return@collect
                val reconnect = connectedGeneration === generation
                connectedGeneration = generation
                if (reconnect || _status.value.error != null) {
                    loadSessions()
                } else {
                    refreshRailPermissions()
                }
            }
        }
    }

    fun setQuery(query: String) {
        _query.value = query
        loadSessions(debounce = true, changeScope = true)
    }

    fun setFilter(filter: SessionFilter) {
        _filter.value = filter
    }

    fun setShowArchived(show: Boolean) {
        if (_showArchived.value == show) return
        _showArchived.value = show
        loadSessions(changeScope = true)
    }

    fun selectLocation(project: Project?, workspace: WorkspaceOption? = null) {
        workspaceJob?.cancel()
        val workspaces = if (location.value.project?.id == project?.id) location.value.workspaces else emptyList()
        location.value = SessionLocationChoice(project, workspace, workspaces = workspaces)
        loadSessions(changeScope = true)
        if (project?.worktree != null && workspaces.isEmpty()) {
            workspaceJob = viewModelScope.launch {
                sessionRepo.workspaceOptions(project).onSuccess { options ->
                    // Location lookups run independently of session paging.
                    if (location.value.project?.id == project.id) {
                        location.value = location.value.copy(workspaces = options.filter { it.directory != project.worktree })
                    }
                }.onFailure { emitError("Workspaces", it) }
            }
        }
    }

    fun loadMoreSessions() {
        if (loadJob?.isActive != true) loadSessions(append = true)
    }

    fun loadSessions() = loadSessions(append = false, debounce = false)

    private fun loadSessions(
        append: Boolean = false,
        debounce: Boolean = false,
        changeScope: Boolean = false,
    ) {
        if (connectionProvider.active == null) return
        loadJob?.cancel()
        _status.value = ListStatus(isLoading = true)
        loadJob = viewModelScope.launch {
            if (changeScope) sessionRepo.clearSessionList()
            if (debounce) delay(250)
            val selection = location.value
            val directory = selection.directoryToResolve
            val result = if (!append && directory != null && selection.resolvedDirectory == null) {
                val resolved = sessionRepo.resolveLocation(directory)
                if (resolved.isFailure) {
                    _status.value = ListStatus(error = resolved.exceptionOrNull()?.toUserMessage())
                    return@launch
                }
                location.value = location.value.copy(resolvedDirectory = resolved.getOrThrow().directory)
                fetchSessions(append)
            } else {
                fetchSessions(append)
            }
            _status.value = ListStatus(error = result.exceptionOrNull()?.toUserMessage())
            if (result.isSuccess) refreshRailPermissions()
        }
    }

    private var permissionsJob: Job? = null

    private fun refreshRailPermissions() {
        permissionsJob?.cancel()
        permissionsJob = viewModelScope.launch {
            sessionRepo.reconcileRailPermissions(location.value.resolvedDirectory)
        }
    }

    private suspend fun fetchSessions(append: Boolean): Result<Unit> {
        val selection = location.value
        return sessionRepo.refreshAll(
            SessionBrowseFilter(
                projectId = selection.project?.id,
                directory = selection.resolvedDirectory.takeIf { selection.workspace != null },
                search = _query.value.trim(),
                archived = _showArchived.value,
            ),
            append = append,
        )
    }

    fun transcriptConnectionIdentity(): Any? = connectionProvider.active?.generation

    suspend fun exportTranscript(connectionIdentity: Any?, sessionId: String) =
        sessionRepo.exportTranscript(connectionIdentity, sessionId)

    suspend fun importTranscript(connectionIdentity: Any?, transcript: kotlinx.serialization.json.JsonObject, directory: String?) =
        sessionRepo.importTranscript(connectionIdentity, transcript, directory)

    fun forkSession(sessionId: String, onForked: (Session) -> Unit) =
        mutateSession(sessionId, "Fork session", { sessionRepo.fork(sessionId) }, onSuccess = onForked)

    fun renameSession(sessionId: String, title: String) {
        val trimmed = title.trim()
        if (trimmed.isNotEmpty()) {
            mutateSession(sessionId, "Rename session", { sessionRepo.rename(sessionId, trimmed) })
        }
    }

    fun archiveSession(sessionId: String, onArchived: () -> Unit) =
        mutateSession(sessionId, "Archive session", { sessionRepo.archive(sessionId) }) { onArchived() }

    fun restoreSession(sessionId: String) =
        mutateSession(sessionId, "Restore session", { sessionRepo.restore(sessionId) })

    fun deleteSession(sessionId: String, onDeleted: (Set<String>) -> Unit) =
        mutateSession(
            sessionId, "Delete session", { sessionRepo.delete(sessionId) },
            requireSameLocation = false, onSuccess = onDeleted,
        )

    private fun <T> mutateSession(
        sessionId: String,
        action: String,
        request: suspend () -> Result<T>,
        requireSameLocation: Boolean = true,
        onSuccess: (T) -> Unit = {},
    ) {
        val generation = connectionProvider.active?.generation ?: return
        if (sessionId in _mutatingSessions.value) return
        val selection = location.value
        _mutatingSessions.value += sessionId
        viewModelScope.launch {
            try {
                val result = request()
                if (connectionProvider.active?.generation !== generation) return@launch
                loadSessions()
                val current = location.value
                result.onSuccess {
                    val sameLocation = current.project?.id == selection.project?.id &&
                        current.workspace?.directory == selection.workspace?.directory
                    if (!requireSameLocation || sameLocation) onSuccess(it)
                }.onFailure { emitError(action, it) }
            } finally {
                if (connectionProvider.active?.generation === generation) {
                    _mutatingSessions.value -= sessionId
                }
            }
        }
    }

    // ── In-menu pending-action replies ────────────────────────────────────────
    // Mirrors ChatViewModel.replyPermission/replyQuestion/rejectQuestion so a session
    // that needs the user can be answered straight from the sessions menu, without
    // opening it. The store maps drop the request on the *Replied/*Rejected event.

    /** Approve or deny a session's pending permission from the menu. */
    fun replyPermission(connectionIdentity: Any?, sessionId: String, requestId: String, reply: String) {
        viewModelScope.launch {
            sessionRepo.replyPermission(connectionIdentity, sessionId, requestId, reply)
                .onFailure {
                    if (it.isNotFound()) sessionRepo.reconcilePending(sessionId)
                    else emitError("reply", it)
                }
        }
    }

    /** Answer a session's pending question from the menu. */
    fun replyQuestion(requestId: String, answers: List<List<String>>) {
        viewModelScope.launch {
            sessionRepo.replyQuestion(requestId, answers)
                .onFailure { if (!it.isNotFound()) emitError("reply", it) }
        }
    }

    /** Skip a session's pending question from the menu. */
    fun rejectQuestion(requestId: String) {
        viewModelScope.launch {
            sessionRepo.rejectQuestion(requestId)
                .onFailure { if (!it.isNotFound()) emitError("reject", it) }
        }
    }
}
