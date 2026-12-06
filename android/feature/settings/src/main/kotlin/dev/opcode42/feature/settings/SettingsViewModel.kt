package dev.opcode42.feature.settings

import androidx.lifecycle.ViewModel
import androidx.lifecycle.viewModelScope
import dagger.hilt.android.lifecycle.HiltViewModel
import dev.opcode42.core.data.SessionRepository
import dev.opcode42.core.store.ConnectionState
import dev.opcode42.feature.connections.SavedConnectionCheck
import dev.opcode42.feature.connections.ServerConnection
import dev.opcode42.feature.connections.ServerConnectionManager
import dev.opcode42.feature.notifications.PushController
import dev.opcode42.feature.notifications.PushDeliveryLevel
import dev.opcode42.feature.notifications.PushDeviceOptions
import dev.opcode42.feature.notifications.PushRevocationException
import kotlinx.coroutines.channels.Channel
import kotlinx.coroutines.flow.*
import kotlinx.coroutines.launch
import javax.inject.Inject

data class SettingsUiState(
    val connections: List<ServerConnection> = emptyList(),
    val activeKey: String? = null,
    val themeMode: ThemeMode = ThemeMode.System,
    /** Dynamic color (Material You) opt-in — drives the Material You color scheme on API 31+. */
    val dynamicColor: Boolean = false,
    /** SSE connection state for the active server — drives the server-row status dot (G1). */
    val activeConnectionState: ConnectionState = ConnectionState.Disconnected,
    val activeProtocol: String? = null,
    val savedConnectionCheck: SavedConnectionCheck = SavedConnectionCheck.Idle,
)

data class NotificationSettingsState(
    val available: Boolean = false,
    val identity: Any? = null,
    val options: PushDeviceOptions? = null,
    val status: String? = null,
)

@HiltViewModel
class SettingsViewModel @Inject constructor(
    private val connectionManager: ServerConnectionManager,
    private val pushController: PushController,
    private val appPreferences: AppPreferences,
    private val sessionRepo: SessionRepository,
) : ViewModel() {

    private val _activeServerChanged = Channel<Unit>(Channel.CONFLATED)
    val activeServerChanged = _activeServerChanged.receiveAsFlow()

    val uiState: StateFlow<SettingsUiState> = combine(
        connectionManager.connections,
        connectionManager.activeServerConnectionFlow,
        appPreferences.themeMode,
        appPreferences.dynamicColor,
        sessionRepo.connectionState,
    ) { connections, active, themeMode, dynamicColor, connState ->
        SettingsUiState(
            connections = connections,
            activeKey = active?.key(),
            themeMode = themeMode,
            dynamicColor = dynamicColor,
            activeConnectionState = connState,
            activeProtocol = active?.protocolLabel,
        )
    }.combine(connectionManager.savedConnectionCheck) { state, check ->
        state.copy(savedConnectionCheck = check)
    }.stateIn(viewModelScope, SharingStarted.WhileSubscribed(5_000), SettingsUiState())

    private val _notificationState = MutableStateFlow(NotificationSettingsState())
    val notificationState = _notificationState.asStateFlow()

    init {
        viewModelScope.launch {
            combine(connectionManager.activeFlow, pushController.registrationRevision) { active, _ -> active }
                .collectLatest { active ->
                val available = pushController.isPushAvailable
                val identity = active?.generation
                _notificationState.value = NotificationSettingsState(available, identity)
                if (!available || identity == null) return@collectLatest
                val result = pushController.device(identity)
                if (connectionManager.active?.generation === identity) {
                    _notificationState.value = NotificationSettingsState(
                        available,
                        identity,
                        result.getOrNull(),
                        if (result.isFailure) "Couldn’t load notification settings." else null,
                    )
                }
            }
        }
    }

    fun setNotificationOptions(identity: Any?, paused: Boolean? = null, level: PushDeliveryLevel? = null) {
        if (identity == null || connectionManager.active?.generation !== identity) return
        viewModelScope.launch {
            val result = pushController.setDevice(identity, paused, level)
            if (connectionManager.active?.generation !== identity) return@launch
            _notificationState.update { current ->
                if (current.identity !== identity) current
                else current.copy(
                    options = result.getOrNull() ?: current.options,
                    status = if (result.isFailure) "Couldn’t update notification settings." else null,
                )
            }
        }
    }

    fun setThemeMode(mode: ThemeMode) {
        viewModelScope.launch { appPreferences.setThemeMode(mode) }
    }

    fun setDynamicColor(enabled: Boolean) {
        viewModelScope.launch { appPreferences.setDynamicColor(enabled) }
    }

    private val _failedRemoval = MutableStateFlow<String?>(null)
    val failedRemoval = _failedRemoval.asStateFlow()

    fun dismissRemovalError() {
        _failedRemoval.value = null
    }

    fun removeServer(key: String, localOnly: Boolean = false) {
        _failedRemoval.value = null
        viewModelScope.launch {
            try {
                if (connectionManager.remove(key) { connection ->
                        if (localOnly) pushController.forgetServerLocally(connection.http.url)
                        else pushController.revokeServer(connection.http.url, connection.http.password)
                    }
                ) {
                    pushController.start()
                    _activeServerChanged.trySend(Unit)
                }
            } catch (_: PushRevocationException) {
                _failedRemoval.value = key
            }
        }
    }

    fun setActiveServer(key: String) {
        viewModelScope.launch {
            if (connectionManager.setActive(key)) {
                pushController.start()
                _activeServerChanged.trySend(Unit)
            }
        }
    }
}
