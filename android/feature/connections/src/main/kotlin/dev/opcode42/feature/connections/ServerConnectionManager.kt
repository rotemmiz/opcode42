package dev.opcode42.feature.connections

import android.content.Context
import android.content.SharedPreferences
import androidx.security.crypto.EncryptedSharedPreferences
import androidx.security.crypto.MasterKey
import dagger.Lazy
import dagger.hilt.android.qualifiers.ApplicationContext
import dev.opcode42.core.network.ActiveConnectionProvider
import dev.opcode42.core.network.HttpConfig
import dev.opcode42.core.network.ServerConnectionConfig
import dev.opcode42.core.sdk.BaseUrlProvider
import dev.opcode42.core.sdk.Opcode42Client
import dev.opcode42.core.sdk.ServerRequestTarget
import dev.opcode42.core.store.AppStore
import kotlinx.coroutines.CancellationException
import kotlinx.coroutines.CoroutineScope
import kotlinx.coroutines.Dispatchers
import kotlinx.coroutines.NonCancellable
import kotlinx.coroutines.SupervisorJob
import kotlinx.coroutines.flow.MutableStateFlow
import kotlinx.coroutines.flow.SharingStarted
import kotlinx.coroutines.flow.StateFlow
import kotlinx.coroutines.flow.asStateFlow
import kotlinx.coroutines.flow.map
import kotlinx.coroutines.flow.stateIn
import kotlinx.coroutines.launch
import kotlinx.coroutines.sync.Mutex
import kotlinx.coroutines.sync.withLock
import kotlinx.coroutines.withContext
import kotlinx.serialization.encodeToString
import kotlinx.serialization.json.Json
import javax.inject.Inject
import javax.inject.Singleton

private const val PREFS_FILE = "opcode42_server_connections"
private const val KEY_CONNECTIONS = "connections"
private const val KEY_ACTIVE = "active_key"

@Singleton
class ServerConnectionManager @Inject constructor(
    @ApplicationContext private val context: Context,
    private val client: Lazy<Opcode42Client>,
    private val store: AppStore,
) : ActiveConnectionProvider, BaseUrlProvider {

    private val prefs: SharedPreferences by lazy {
        val masterKey = MasterKey.Builder(context)
            .setKeyScheme(MasterKey.KeyScheme.AES256_GCM)
            .build()
        EncryptedSharedPreferences.create(
            context,
            PREFS_FILE,
            masterKey,
            EncryptedSharedPreferences.PrefKeyEncryptionScheme.AES256_SIV,
            EncryptedSharedPreferences.PrefValueEncryptionScheme.AES256_GCM,
        )
    }

    private val _connections = MutableStateFlow<List<ServerConnection.Http>>(emptyList())
    val connections: StateFlow<List<ServerConnection>> = _connections.asStateFlow()

    private class Activation(val connection: ServerConnection.Http, val generation: Any = Any()) {
        fun toConfig() = ServerConnectionConfig(
            url = connection.http.url,
            http = connection.http,
            directory = connection.directory,
            generation = generation,
            persistentPty = connection.persistentPty,
        )
    }

    private val _active = MutableStateFlow<Activation?>(null)
    private val _savedConnectionCheck = MutableStateFlow<SavedConnectionCheck>(SavedConnectionCheck.Idle)
    val savedConnectionCheck: StateFlow<SavedConnectionCheck> = _savedConnectionCheck.asStateFlow()
    private val changes = Mutex()
    private val scope = CoroutineScope(SupervisorJob() + Dispatchers.Main)

    // Persist snapshots in activation order even when the user changes servers quickly.
    @OptIn(kotlinx.coroutines.ExperimentalCoroutinesApi::class)
    private val disk = Dispatchers.IO.limitedParallelism(1)

    private var selectedKey = load()

    override val active: ServerConnectionConfig?
        get() = _active.value?.toConfig()

    override val activeFlow: StateFlow<ServerConnectionConfig?> = _active
        .map { it?.toConfig() }
        .stateIn(scope, SharingStarted.Eagerly, null)

    val activeServerConnectionFlow: StateFlow<ServerConnection?> = _active
        .map { it?.connection }
        .stateIn(scope, SharingStarted.Eagerly, null)

    override val baseUrl: String?
        get() = _active.value?.connection?.http?.url

    override val connectionIdentity: Any?
        get() = _active.value?.generation

    override fun requestTarget(): ServerRequestTarget? = _active.value?.let {
        ServerRequestTarget(it.connection.http.url, it.connection.http.password, it.generation)
    }

    init {
        selectedKey?.let { key ->
            _savedConnectionCheck.value = SavedConnectionCheck.Checking(key)
            scope.launch { setActive(key) }
        }
    }

    suspend fun add(
        rawUrl: String,
        password: String?,
        displayName: String?,
        directory: String?,
    ) = changes.withLock {
        val url = normalizeServerUrl(rawUrl)
        val previous = savedConnection(url)
        val candidate = ServerConnection.Http(
            http = HttpConfig(url, password = password),
            displayName = displayName?.trim()?.takeIf(String::isNotEmpty) ?: previous?.displayName,
            directory = directory?.trim()?.takeIf(String::isNotEmpty) ?: previous?.directory,
        )
        val verified = verify(candidate)
        withContext(NonCancellable) {
            save(verified)
            if (_active.value == null || _active.value?.connection?.key() == url) {
                activate(verified)
            }
            if ((_savedConnectionCheck.value as? SavedConnectionCheck.Failed)?.key == url) {
                _savedConnectionCheck.value = SavedConnectionCheck.Idle
            }
            persist()
        }
    }

    suspend fun remove(key: String, beforeRemoval: suspend (ServerConnection) -> Unit) = changes.withLock {
        val saved = savedConnection(key) ?: return@withLock false
        val wasActive = _active.value?.connection?.key() == key
        beforeRemoval(saved)
        val wasSelected = selectedKey == key
        val remaining = _connections.value.filter { it.key() != key }
        val replacement = if (wasSelected) remaining.firstOrNull() else null
        withContext(NonCancellable) {
            if (wasActive) activate(null)
            if (wasSelected) selectedKey = replacement?.key()
            _connections.value = remaining
            if ((_savedConnectionCheck.value as? SavedConnectionCheck.Failed)?.key == key) {
                _savedConnectionCheck.value = SavedConnectionCheck.Idle
            }
            persist()
        }
        replacement?.let { verifyAndActivate(it) }
        wasSelected || wasActive
    }

    suspend fun setActive(key: String): Boolean = changes.withLock {
        if (_active.value?.connection?.key() == key) return@withLock false
        val saved = savedConnection(key) ?: return@withLock false
        verifyAndActivate(saved)
    }

    private fun savedConnection(key: String) =
        _connections.value.firstOrNull { it.key() == key }

    private suspend fun verify(connection: ServerConnection.Http): ServerConnection.Http {
        val info = client.get().discover(normalizeServerUrl(connection.http.url), connection.http.password)
        return connection.copy(verifiedVersion = info.version, persistentPty = info.persistentPty)
    }

    private suspend fun verifyAndActivate(saved: ServerConnection.Http): Boolean {
        _savedConnectionCheck.value = SavedConnectionCheck.Checking(saved.key())
        val verified = try {
            verify(saved)
        } catch (e: CancellationException) {
            _savedConnectionCheck.value = SavedConnectionCheck.Idle
            throw e
        } catch (e: Exception) {
            val problem = e.toConnectionProblem()
            if (saved.verifiedVersion != null && problem in setOf(ConnectionProblem.Authentication, ConnectionProblem.Incompatible)) {
                save(saved.copy(verifiedVersion = null, persistentPty = null))
                persist()
            }
            _savedConnectionCheck.value = SavedConnectionCheck.Failed(saved.key(), problem)
            return false
        }
        withContext(NonCancellable) {
            save(verified)
            activate(verified)
            _savedConnectionCheck.value = SavedConnectionCheck.Idle
            persist()
        }
        return true
    }

    private fun save(connection: ServerConnection.Http) {
        val current = _connections.value
        _connections.value = if (current.any { it.key() == connection.key() }) {
            current.map { if (it.key() == connection.key()) connection else it }
        } else {
            current + connection
        }
    }

    private suspend fun activate(connection: ServerConnection.Http?) {
        val activation = connection?.let { Activation(it) }
        store.activateConnection(activation?.generation)
        selectedKey = connection?.key()
        _active.value = activation
    }

    // ─── Persistence ──────────────────────────────────────────────────────────

    private fun persist() {
        // Snapshot state on the caller's thread, then do the JSON encode + EncryptedSharedPreferences
        // AES write on IO — those are synchronous crypto/serialization that must not run on main
        // (persist() is invoked from ConnectionsViewModel's UI callbacks). The in-memory flows are
        // already updated, so the UI doesn't wait on the disk write.
        val list = _connections.value.map { it.toPersisted() }
        val activeKey = selectedKey
        scope.launch(disk) {
            prefs.edit()
                .putString(KEY_CONNECTIONS, Json.encodeToString(list))
                .putString(KEY_ACTIVE, activeKey)
                .apply()
        }
    }

    private fun load(): String? {
        val raw = prefs.getString(KEY_CONNECTIONS, null) ?: return null
        val activeKey = prefs.getString(KEY_ACTIVE, null)
        val list = try {
            Json.decodeFromString<List<PersistedConnection>>(raw).map { it.toServerConnection() }
        } catch (_: Exception) {
            emptyList()
        }
        _connections.value = list
        return (list.firstOrNull { it.key() == activeKey } ?: list.firstOrNull())?.key()
    }
}
