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

    fun setThemeMode(mode: ThemeMode) {
        viewModelScope.launch { appPreferences.setThemeMode(mode) }
    }

    fun setDynamicColor(enabled: Boolean) {
        viewModelScope.launch { appPreferences.setDynamicColor(enabled) }
    }

    fun removeServer(key: String) {
        viewModelScope.launch {
            if (connectionManager.remove(key, pushController::logoutAndAwait)) {
                pushController.start()
                _activeServerChanged.trySend(Unit)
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
