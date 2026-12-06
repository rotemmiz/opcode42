package dev.opcode42.feature.connections

import androidx.lifecycle.ViewModel
import androidx.lifecycle.viewModelScope
import dagger.hilt.android.lifecycle.HiltViewModel
import kotlinx.coroutines.CancellationException
import kotlinx.coroutines.channels.Channel
import kotlinx.coroutines.flow.MutableStateFlow
import kotlinx.coroutines.flow.StateFlow
import kotlinx.coroutines.flow.asStateFlow
import kotlinx.coroutines.flow.receiveAsFlow
import kotlinx.coroutines.launch
import javax.inject.Inject

data class ConnectionFormState(
    val checking: Boolean = false,
    val problem: ConnectionProblem? = null,
)

@HiltViewModel
class ConnectionsViewModel @Inject constructor(
    private val manager: ServerConnectionManager,
    val mdnsDiscovery: MdnsDiscovery,
) : ViewModel() {
    val connections: StateFlow<List<ServerConnection>> = manager.connections
    val active: StateFlow<ServerConnection?> = manager.activeServerConnectionFlow
    val savedConnectionCheck: StateFlow<SavedConnectionCheck> = manager.savedConnectionCheck
    val discoveredServers: StateFlow<List<DiscoveredServer>> = mdnsDiscovery.servers

    private val _formState = MutableStateFlow(ConnectionFormState())
    val formState = _formState.asStateFlow()
    private val _verified = Channel<Unit>(Channel.CONFLATED)
    val verified = _verified.receiveAsFlow()

    fun addServer(rawUrl: String, password: String?, displayName: String? = null, directory: String? = null) {
        if (_formState.value.checking) return
        _formState.value = ConnectionFormState(checking = true)
        viewModelScope.launch {
            try {
                manager.add(rawUrl, password, displayName, directory)
                _formState.value = ConnectionFormState()
                _verified.trySend(Unit)
            } catch (e: CancellationException) {
                throw e
            } catch (e: Exception) {
                _formState.value = ConnectionFormState(problem = e.toConnectionProblem())
            }
        }
    }
}
