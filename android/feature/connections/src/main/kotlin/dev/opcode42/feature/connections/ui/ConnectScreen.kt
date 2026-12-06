package dev.opcode42.feature.connections.ui

import androidx.compose.foundation.clickable
import androidx.compose.foundation.layout.*
import androidx.compose.foundation.rememberScrollState
import androidx.compose.foundation.text.KeyboardOptions
import androidx.compose.foundation.verticalScroll
import androidx.compose.material.icons.Icons
import androidx.compose.material.icons.automirrored.filled.KeyboardArrowRight
import androidx.compose.material.icons.filled.Dns
import androidx.compose.material.icons.filled.ExpandLess
import androidx.compose.material.icons.filled.ExpandMore
import androidx.compose.material.icons.filled.Lan
import androidx.compose.material3.*
import androidx.compose.runtime.*
import androidx.compose.runtime.saveable.rememberSaveable
import androidx.compose.ui.Alignment
import androidx.compose.ui.Modifier
import androidx.compose.ui.platform.testTag
import androidx.compose.ui.text.font.FontWeight
import androidx.compose.ui.text.input.KeyboardType
import androidx.compose.ui.text.input.PasswordVisualTransformation
import androidx.compose.ui.unit.dp
import androidx.hilt.navigation.compose.hiltViewModel
import androidx.lifecycle.compose.collectAsStateWithLifecycle
import dev.opcode42.feature.connections.ConnectionProblem
import dev.opcode42.feature.connections.ConnectionsViewModel

/**
 * First-run connect screen — a native M3 surface (Scaffold + TopAppBar, scrollable form)
 * shown when no server is configured. URL field, optional credentials behind an "Advanced"
 * toggle, "Nearby servers" as M3 ListItems (mDNS), and a "How to run a server" expandable.
 * Capped at 480dp and centered within the Scaffold content on tablet/foldable. On success,
 * the caller navigates to the chat home and replaces the graph start so back doesn't return here.
 */
@OptIn(ExperimentalMaterial3Api::class)
@Composable
fun ConnectScreen(
    onConnected: () -> Unit,
    viewModel: ConnectionsViewModel = hiltViewModel(),
) {
    var url by rememberSaveable { mutableStateOf("") }
    var password by remember { mutableStateOf("") }
    var showAdvanced by rememberSaveable { mutableStateOf(false) }
    var showHelp by rememberSaveable { mutableStateOf(false) }
    val formState by viewModel.formState.collectAsStateWithLifecycle()
    val onVerified by rememberUpdatedState(onConnected)
    LaunchedEffect(viewModel) {
        viewModel.verified.collect { onVerified() }
    }
    LaunchedEffect(formState.problem) {
        if (formState.problem == ConnectionProblem.Authentication) showAdvanced = true
    }

    // Start mDNS discovery on screen show; stop on dispose.
    val discovered by viewModel.discoveredServers.collectAsStateWithLifecycle()
    DisposableEffect(Unit) {
        viewModel.mdnsDiscovery.start()
        onDispose { viewModel.mdnsDiscovery.stop() }
    }

    Scaffold(
        topBar = {
            TopAppBar(title = { Text("Connect to server") })
        }
    ) { padding ->
        Box(
            modifier = Modifier
                .fillMaxSize()
                .padding(padding),
            contentAlignment = Alignment.TopCenter,
        ) {
            Column(
                modifier = Modifier
                    .widthIn(max = 480.dp)
                    .fillMaxHeight()
                    .verticalScroll(rememberScrollState())
                    .padding(horizontal = 16.dp),
            ) {
                Spacer(Modifier.height(8.dp))

                OutlinedTextField(
                    value = url,
                    onValueChange = { url = it },
                    label = { Text("Server URL") },
                    placeholder = { Text("http://192.168.1.10:4096") },
                    singleLine = true,
                    enabled = !formState.checking,
                    isError = formState.problem == ConnectionProblem.InvalidAddress,
                    keyboardOptions = KeyboardOptions(keyboardType = KeyboardType.Uri),
                    modifier = Modifier.fillMaxWidth().testTag("server-url"),
                )

                ListItem(
                    headlineContent = { Text(if (showAdvanced) "Hide advanced" else "Show advanced") },
                    leadingContent = {
                        Icon(if (showAdvanced) Icons.Default.ExpandLess else Icons.Default.ExpandMore, contentDescription = null)
                    },
                    modifier = Modifier.clickable { showAdvanced = !showAdvanced },
                )

                if (showAdvanced) {
                    Spacer(Modifier.height(4.dp))
                    OutlinedTextField(
                        value = password,
                        onValueChange = { password = it },
                        label = { Text("Password (optional)") },
                        singleLine = true,
                        enabled = !formState.checking,
                        isError = formState.problem == ConnectionProblem.Authentication,
                        visualTransformation = PasswordVisualTransformation(),
                        keyboardOptions = KeyboardOptions(keyboardType = KeyboardType.Password),
                        modifier = Modifier.fillMaxWidth().testTag("server-password"),
                    )
                    Spacer(Modifier.height(8.dp))
                }

                // Nearby servers (mDNS) — M3 ListItems; tap to autofill the URL field.
                if (discovered.isNotEmpty()) {
                    Text(
                        "Nearby servers",
                        style = MaterialTheme.typography.labelMedium,
                        fontWeight = FontWeight.Bold,
                        color = MaterialTheme.colorScheme.primary,
                        modifier = Modifier.padding(start = 0.dp, top = 16.dp, bottom = 4.dp),
                    )
                    discovered.forEach { server ->
                        ListItem(
                            headlineContent = { Text(server.name) },
                            supportingContent = { Text(server.url) },
                            leadingContent = { Icon(Icons.Default.Dns, contentDescription = null) },
                            trailingContent = { Icon(Icons.AutoMirrored.Filled.KeyboardArrowRight, contentDescription = null) },
                            modifier = Modifier.clickable(enabled = !formState.checking) { url = server.url },
                        )
                        HorizontalDivider()
                    }
                }

                // "How to run a server" — expandable ListItem with supporting text.
                ListItem(
                    headlineContent = { Text("How to run a server") },
                    leadingContent = { Icon(Icons.Default.Lan, contentDescription = null) },
                    modifier = Modifier.clickable { showHelp = !showHelp },
                )
                if (showHelp) {
                    Surface(
                        color = MaterialTheme.colorScheme.surfaceContainerLow,
                        shape = MaterialTheme.shapes.medium,
                        modifier = Modifier.fillMaxWidth(),
                    ) {
                        Column(Modifier.padding(16.dp)) {
                            Text("On the host running OpenCode V2", style = MaterialTheme.typography.labelLarge)
                            Spacer(Modifier.height(8.dp))
                            Text("opencode serve --hostname 0.0.0.0 --port 4096", style = MaterialTheme.typography.bodySmall)
                        }
                    }
                }

                Spacer(Modifier.height(16.dp))
                ConnectionError(formState.problem)

                Button(
                    onClick = {
                        viewModel.addServer(rawUrl = url, password = password.takeIf(String::isNotEmpty))
                    },
                    modifier = Modifier.fillMaxWidth(),
                    enabled = url.isNotBlank() && !formState.checking,
                ) {
                    Text(if (formState.checking) "Checking server…" else "Connect")
                }

                Spacer(Modifier.height(24.dp))
            }
        }
    }
}

@Composable
internal fun ConnectionError(problem: ConnectionProblem?) {
    if (problem != null) {
        Text(
            text = problem.message,
            color = MaterialTheme.colorScheme.error,
            style = MaterialTheme.typography.bodyMedium,
            modifier = Modifier.padding(bottom = 8.dp).testTag("server-verification-error"),
        )
    }
}
