package dev.opcode42.core.data

import dev.opcode42.core.model.AppEvent
import dev.opcode42.core.model.PermissionRequest
import dev.opcode42.core.model.PermissionDecision
import dev.opcode42.core.model.toPermissionRequest
import dev.opcode42.core.model.Project
import dev.opcode42.core.model.QuestionRequest
import dev.opcode42.core.model.Session
import dev.opcode42.core.model.SessionRevert
import dev.opcode42.core.model.SessionBrowseFilter
import dev.opcode42.core.sdk.HttpException
import dev.opcode42.core.sdk.Opcode42Client
import dev.opcode42.core.sdk.ServerRequestTarget
import dev.opcode42.core.sdk.V2Location
import dev.opcode42.core.sdk.WorkspaceOption
import dev.opcode42.core.store.AppStore
import dev.opcode42.core.store.reduce
import dev.opcode42.core.store.withSelectionEvents
import dev.opcode42.core.store.ConnectionState
import kotlinx.coroutines.CancellationException
import kotlinx.coroutines.async
import kotlinx.coroutines.coroutineScope
import kotlinx.coroutines.flow.Flow
import kotlinx.coroutines.flow.distinctUntilChanged
import kotlinx.coroutines.flow.map
import kotlinx.serialization.json.JsonObject
import javax.inject.Inject
import javax.inject.Singleton

/** The slice of app state the session list reads. Mirrors AppState without leaking the store. */
data class SessionsSnapshot(
    val sessions: List<Session> = emptyList(),
    val status: Map<String, String> = emptyMap(),
    val permissions: Map<String, List<PermissionRequest>> = emptyMap(),
    val questions: Map<String, List<QuestionRequest>> = emptyMap(),
    val projects: List<Project> = emptyList(),
    val hasMore: Boolean = false,
    val connectionIdentity: Any? = null,
)

/**
 * Data-layer owner of sessions and session-scoped interactions. Wraps the REST client and the
 * [AppStore] so ViewModels never touch either directly. Writes apply optimistically to the store
 * (the SSE stream later echoes the same change) and return a [Result] the UI can surface.
 */
interface SessionRepository {
    /** Reactive session-list state (sessions + status + pending permissions/questions). */
    val snapshot: Flow<SessionsSnapshot>

    /** SSE connection state (connected/connecting/disconnected/failed). */
    val connectionState: Flow<ConnectionState>

    suspend fun refreshAll(filter: SessionBrowseFilter = SessionBrowseFilter(), append: Boolean = false): Result<Unit>
    suspend fun clearSessionList()
    suspend fun resolveLocation(directory: String): Result<V2Location>
    suspend fun workspaceOptions(project: Project): Result<List<WorkspaceOption>>

    suspend fun create(directory: String?, requestId: String? = null, identity: Any? = null): Result<Session>
    suspend fun fork(sessionId: String): Result<Session>
    suspend fun rename(sessionId: String, title: String, directory: String? = null): Result<Session>
    suspend fun archive(sessionId: String, directory: String? = null): Result<Session>
    suspend fun restore(sessionId: String, directory: String? = null): Result<Session>
    suspend fun delete(sessionId: String): Result<Set<String>>
    suspend fun exportTranscript(connectionIdentity: Any?, sessionId: String): Result<JsonObject>
    suspend fun importTranscript(connectionIdentity: Any?, transcript: JsonObject, directory: String?): Result<Session>
    suspend fun summarize(sessionId: String): Result<Unit>
    suspend fun abort(sessionId: String, directory: String? = null): Result<Unit>
    suspend fun stageRevert(identity: Any?, sessionId: String, messageId: String, files: Boolean): Result<Unit>
    suspend fun clearRevert(identity: Any?, sessionId: String, expected: SessionRevert): Result<Unit>
    suspend fun commitRevert(identity: Any?, sessionId: String, expected: SessionRevert): Result<Unit>

    suspend fun replyPermission(connectionIdentity: Any?, sessionId: String, requestId: String, reply: String, message: String? = null): Result<Unit>
    suspend fun replyForm(connectionIdentity: Any?, sessionId: String, formId: String, answer: JsonObject): Result<Unit>
    suspend fun cancelForm(connectionIdentity: Any?, sessionId: String, formId: String): Result<Unit>
    suspend fun replyQuestion(requestId: String, answers: List<List<String>>): Result<Unit>
    suspend fun rejectQuestion(requestId: String): Result<Unit>

    /** Reconcile the selected session without discarding a newer native decision event. */
    suspend fun reconcilePending(sessionId: String): Result<Unit>
    suspend fun reconcileRailPermissions(directory: String?): Result<Unit>

}

@Singleton
class DefaultSessionRepository @Inject constructor(
    private val client: Opcode42Client,
    private val store: AppStore,
) : SessionRepository {

    override val snapshot: Flow<SessionsSnapshot> = store.state.map {
        SessionsSnapshot(
            it.sessions.filter { session -> session.id in it.listedSessionIds },
            it.sessionStatus, it.permissions, it.questions, it.projects, it.sessionCursor != null, it.connectionIdentity,
        )
    }

    override val connectionState: Flow<ConnectionState> =
        store.state.map { it.connectionState }.distinctUntilChanged()

    override suspend fun refreshAll(filter: SessionBrowseFilter, append: Boolean): Result<Unit> = resultOf {
        val target = client.v2.target()
        if (!append) {
            store.updateForConnection(target.identity) { current ->
                if (current.sessionBrowseFilter == filter) current else current.copy(
                    sessionBrowseFilter = filter, listedSessionIds = emptySet(), sessionCursor = null,
                )
            }
        }
        val state = store.state.value
        if (state.connectionIdentity !== target.identity || state.sessionBrowseFilter != filter) return@resultOf
        val cursor = if (append) state.sessionCursor ?: return@resultOf else null
        val (projects, page) = coroutineScope {
            val projects = async {
                if (append || state.projects.isNotEmpty()) state.projects else client.v2.projects(target)
            }
            val page = client.v2.sessions(
                target, cursor, filter.projectId, filter.directory, filter.search, filter.archived,
            )
            projects.await() to page
        }
        store.updateForConnection(target.identity) { current ->
            if (current.sessionBrowseFilter != filter) return@updateForConnection current
            val previous = if (append) current.listedSessionIds else emptySet()
            val sessions = page.items.map {
                it.withSelectionEvents(state.sessionSelections[it.id], current.sessionSelections[it.id])
            }
            current.copy(
                projects = projects,
                sessions = (sessions + current.sessions).distinctBy { it.id }.sortedBy { it.id },
                listedSessionIds = previous + page.items.map { it.id },
                sessionCursor = page.next.takeUnless { it == cursor },
            )
        }
    }

    override suspend fun clearSessionList() {
        val target = client.v2.target()
        store.updateForConnection(target.identity) {
            it.copy(listedSessionIds = emptySet(), sessionBrowseFilter = null, sessionCursor = null)
        }
    }

    override suspend fun resolveLocation(directory: String): Result<V2Location> = resultOf {
        val target = client.v2.target()
        client.v2.location(target, directory)
    }

    override suspend fun workspaceOptions(project: Project): Result<List<WorkspaceOption>> = resultOf {
        val target = client.v2.target()
        val root = checkNotNull(project.worktree)
        coroutineScope {
            val worktrees = async { client.v2.worktrees(target, project.id) }
            val references = async { client.v2.references(target, root) }
            val sandboxes = project.sandboxes.map { WorkspaceOption(it, it.substringAfterLast('/')) }
            (worktrees.await() + references.await() + sandboxes).distinctBy { it.directory }
        }
    }

    override suspend fun create(directory: String?, requestId: String?, identity: Any?): Result<Session> = resultOf {
        val target = identity?.let { scopedTarget(it) }
        saveMutation(requestTarget = target) {
            client.v2.createSession(it, directory, id = requestId)
        }.getOrThrow()
    }

    override suspend fun fork(sessionId: String): Result<Session> = saveMutation { target ->
        client.v2.forkSession(target, sessionId)
    }

    override suspend fun rename(sessionId: String, title: String, directory: String?): Result<Session> =
        saveMutation { target -> client.v2.renameSession(target, sessionId, title) }

    override suspend fun archive(sessionId: String, directory: String?): Result<Session> =
        saveMutation { target -> client.v2.archiveSession(target, sessionId, archived = true) }

    override suspend fun restore(sessionId: String, directory: String?): Result<Session> =
        saveMutation { target -> client.v2.archiveSession(target, sessionId, archived = false) }

    override suspend fun delete(sessionId: String): Result<Set<String>> = resultOf {
        val target = client.v2.target()
        client.v2.deleteSession(target, sessionId)
        store.removeSessionTree(target.identity, sessionId)
            ?: throw CancellationException("The active server changed")
    }

    private suspend fun saveMutation(
        requestTarget: ServerRequestTarget? = null,
        fetch: suspend (ServerRequestTarget) -> Session,
    ): Result<Session> = resultOf {
        val target = requestTarget ?: client.v2.target()
        val before = store.state.value.sessionSelections
        val session = fetch(target)
        val applied = store.updateForConnection(target.identity) { current ->
            val updated = session.withSelectionEvents(before[session.id], current.sessionSelections[session.id])
            val ids = if (current.sessionBrowseFilter?.matches(session) == true) {
                current.listedSessionIds + session.id
            } else {
                current.listedSessionIds - session.id
            }
            reduce(current, AppEvent.SessionUpdated(updated)).copy(listedSessionIds = ids)
        }
        if (!applied) throw CancellationException("The active server changed")
        session
    }

    override suspend fun exportTranscript(connectionIdentity: Any?, sessionId: String): Result<JsonObject> = resultOf {
        val target = scopedTarget(connectionIdentity)
        val transcript = client.v2.exportSession(target, sessionId, sanitize = false)
        if (store.state.value.connectionIdentity !== target.identity) throw CancellationException("The active server changed")
        transcript
    }

    override suspend fun importTranscript(connectionIdentity: Any?, transcript: JsonObject, directory: String?): Result<Session> =
        resultOf {
            saveMutation(requestTarget = scopedTarget(connectionIdentity)) { target ->
                client.v2.importSession(target, transcript, directory)
            }.getOrThrow()
        }

    private fun scopedTarget(connectionIdentity: Any?): ServerRequestTarget = client.v2.target().also { target ->
        check(target.identity === connectionIdentity && store.state.value.connectionIdentity === connectionIdentity) {
            "The active server changed."
        }
    }

    override suspend fun summarize(sessionId: String): Result<Unit> = resultOf {
        val target = client.v2.target()
        client.v2.compact(target, sessionId)
    }

    override suspend fun abort(sessionId: String, directory: String?): Result<Unit> = resultOf {
        client.v2.interrupt(client.v2.target(), sessionId)
        Unit
    }

    override suspend fun stageRevert(identity: Any?, sessionId: String, messageId: String, files: Boolean): Result<Unit> =
        resultOf {
            val target = scopedTarget(identity)
            updateRevert(target, sessionId) {
                AppEvent.V2RevertChanged(sessionId, client.v2.stageRevert(target, sessionId, messageId, files))
            }
        }

    override suspend fun clearRevert(identity: Any?, sessionId: String, expected: SessionRevert): Result<Unit> =
        resultOf {
            val target = scopedTarget(identity)
            updateRevert(target, sessionId) {
                checkRevert(target, sessionId, expected)
                client.v2.clearRevert(target, sessionId)
                AppEvent.V2RevertChanged(sessionId)
            }
        }

    override suspend fun commitRevert(identity: Any?, sessionId: String, expected: SessionRevert): Result<Unit> =
        resultOf {
            val target = scopedTarget(identity)
            updateRevert(target, sessionId) {
                checkRevert(target, sessionId, expected)
                client.v2.commitRevert(target, sessionId)
                AppEvent.V2RevertChanged(sessionId, committed = true)
            }
        }

    private suspend fun checkRevert(target: ServerRequestTarget, sessionId: String, expected: SessionRevert) {
        val revision = store.state.value.revertRevisions[sessionId]
        val actual = client.v2.session(target, sessionId).revert
        val current = store.state.value
        check(current.connectionIdentity === target.identity) { "The server changed before the revert." }
        if (actual != expected || current.revertRevisions[sessionId] != revision) {
            store.updateForConnection(target.identity) { state ->
                if (state.revertRevisions[sessionId] == revision) reduce(state, AppEvent.V2RevertChanged(sessionId, actual))
                else state
            }
            throw RevertChangedException()
        }
    }

    private suspend fun updateRevert(
        target: ServerRequestTarget,
        sessionId: String,
        write: suspend () -> AppEvent.V2RevertChanged,
    ) {
        val revision = store.state.value.revertRevisions[sessionId]
        val event = write()
        store.updateForConnection(target.identity) { state ->
            if (state.revertRevisions[sessionId] == revision) reduce(state, event) else state
        }
    }

    override suspend fun replyPermission(connectionIdentity: Any?, sessionId: String, requestId: String, reply: String, message: String?): Result<Unit> =
        resultOf {
            val target = decisionTarget(connectionIdentity)
            val decision = PermissionDecision.entries.first { it.wire == reply }
            client.decisions.replyPermission(target, sessionId, requestId, decision, message)
            store.dispatchForConnection(target.identity, AppEvent.V2PermissionReplied(sessionId, requestId))
        }

    override suspend fun replyForm(connectionIdentity: Any?, sessionId: String, formId: String, answer: JsonObject): Result<Unit> = resultOf {
        val target = decisionTarget(connectionIdentity)
        client.decisions.replyForm(target, sessionId, formId, answer)
        store.dispatchForConnection(target.identity, AppEvent.V2FormSettled(sessionId, formId))
    }

    override suspend fun cancelForm(connectionIdentity: Any?, sessionId: String, formId: String): Result<Unit> = resultOf {
        val target = decisionTarget(connectionIdentity)
        client.decisions.cancelForm(target, sessionId, formId)
        store.dispatchForConnection(target.identity, AppEvent.V2FormSettled(sessionId, formId))
    }

    private fun decisionTarget(connectionIdentity: Any?): ServerRequestTarget = client.v2.target().also { target ->
        check(target.identity === connectionIdentity && store.state.value.connectionIdentity === connectionIdentity) {
            "The server changed before the reply."
        }
    }

    override suspend fun replyQuestion(requestId: String, answers: List<List<String>>): Result<Unit> = resultOf {
        client.replyQuestion(requestId, answers)
        store.dispatch(AppEvent.QuestionReplied(requestId))
    }

    override suspend fun rejectQuestion(requestId: String): Result<Unit> = resultOf {
        client.rejectQuestion(requestId)
        store.dispatch(AppEvent.QuestionRejected(requestId))
    }

    override suspend fun reconcileRailPermissions(directory: String?): Result<Unit> = resultOf {
        val target = client.v2.target()
        val current = store.state.value
        if (current.connectionIdentity !== target.identity) return@resultOf
        val directories = current.sessions.asSequence()
            .filter { it.id in current.listedSessionIds || current.permissions[it.id].orEmpty().isNotEmpty() }
            .mapNotNull { it.directory }
            .toMutableSet()
        directory?.let { directories.add(it) }
        for (root in directories) {
            resultOf {
                store.refreshPermissionLocation(root, target.identity) {
                    client.decisions.permissionsAt(target, root).map { it.toPermissionRequest() }
                }
            }
        }
        val unknown = current.permissions.keys - current.sessions.map { it.id }.toSet()
        for (sessionId in unknown) {
            resultOf {
                store.refreshPermissions(sessionId, target.identity) {
                    pendingPermissions(target, sessionId)
                }
            }
        }
    }

    private suspend fun pendingPermissions(target: ServerRequestTarget, sessionId: String): List<PermissionRequest> =
        emptyOnMissing { client.decisions.permissions(target, sessionId).map { it.toPermissionRequest() } }

    private suspend fun <T> emptyOnMissing(fetch: suspend () -> List<T>): List<T> =
        try {
            fetch()
        } catch (error: HttpException) {
            if (error.code == 404) emptyList() else throw error
        }

    override suspend fun reconcilePending(sessionId: String): Result<Unit> = resultOf {
        val target = client.v2.target()
        coroutineScope {
            val permissions = async {
                resultOf {
                    store.refreshPermissions(sessionId, target.identity) {
                        pendingPermissions(target, sessionId)
                    }
                }
            }
            val forms = resultOf {
                store.refreshForms(sessionId, target.identity) {
                    emptyOnMissing { client.decisions.forms(target, sessionId) }
                }
            }
            permissions.await().getOrThrow()
            forms.getOrThrow()
        }
    }

}

private fun SessionBrowseFilter.matches(session: Session): Boolean =
    (projectId == null || projectId == session.projectID) &&
        (directory == null || directory == session.directory) &&
        (archived == null || archived == (session.time?.archived != null)) &&
        search.let { it.isNullOrBlank() || session.title?.contains(it, ignoreCase = true) == true }
