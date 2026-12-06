package dev.opcode42.feature.terminal.ui

import androidx.compose.foundation.background
import androidx.compose.foundation.layout.*
import androidx.compose.foundation.rememberScrollState
import androidx.compose.foundation.text.BasicTextField
import androidx.compose.foundation.text.KeyboardActions
import androidx.compose.foundation.text.KeyboardOptions
import androidx.compose.foundation.verticalScroll
import androidx.compose.material.icons.Icons
import androidx.compose.material.icons.automirrored.filled.ArrowBack
import androidx.compose.material.icons.automirrored.filled.Send
import androidx.compose.material.icons.filled.Close
import androidx.compose.material.icons.filled.Refresh
import androidx.compose.material3.*
import androidx.compose.runtime.*
import androidx.compose.ui.Alignment
import androidx.compose.ui.Modifier
import androidx.compose.ui.graphics.Color
import androidx.compose.ui.layout.onSizeChanged
import androidx.compose.ui.platform.LocalDensity
import androidx.compose.ui.platform.testTag
import androidx.compose.ui.text.TextStyle
import androidx.compose.ui.text.font.FontFamily
import androidx.compose.ui.text.input.ImeAction
import androidx.compose.ui.unit.dp
import androidx.compose.ui.unit.sp
import androidx.hilt.navigation.compose.hiltViewModel
import androidx.lifecycle.compose.LifecycleStartEffect
import androidx.lifecycle.compose.collectAsStateWithLifecycle
import dev.opcode42.core.design.theme.Opcode42Typography
import dev.opcode42.feature.terminal.PersistentTerminalViewModel

@OptIn(ExperimentalMaterial3Api::class)
@Composable
fun PersistentTerminalScreen(onBack: () -> Unit, viewModel: PersistentTerminalViewModel = hiltViewModel()) {
    LifecycleStartEffect(viewModel) {
        viewModel.resume()
        onStopOrDispose { viewModel.pause() }
    }
    val status by viewModel.status.collectAsStateWithLifecycle()
    var confirmClose by remember { mutableStateOf(false) }

    Scaffold(topBar = {
        TopAppBar(
            title = {
                Column {
                    Text("Persistent terminal", fontFamily = FontFamily.Monospace)
                    Text(status.message, modifier = Modifier.testTag("persistent-terminal-status"), fontSize = 11.sp)
                }
            },
            navigationIcon = {
                IconButton(onClick = onBack) {
                    Icon(Icons.AutoMirrored.Filled.ArrowBack, contentDescription = "Detach persistent terminal")
                }
            },
            actions = {
                if (status.observer) TextButton(onClick = viewModel::takeControl) { Text("Take control") }
                if (status.canReconnect) IconButton(onClick = viewModel::reconnect) {
                    Icon(Icons.Default.Refresh, contentDescription = "Reconnect persistent terminal")
                }
                if (status.canClose) IconButton(onClick = { confirmClose = true }) {
                    Icon(Icons.Default.Close, contentDescription = "Close persistent shell")
                }
            },
            colors = TopAppBarDefaults.topAppBarColors(
                containerColor = Color(0xFF1A1A1A), titleContentColor = Color(0xFF00FF00),
                navigationIconContentColor = Color.White, actionIconContentColor = Color.White,
            ),
        )
    }) { padding ->
        Column(Modifier.fillMaxSize().padding(padding).background(Color.Black)) {
            PersistentTerminalOutputPane(
                lines = viewModel.lines,
                revision = viewModel.revision,
                onResize = viewModel::resize,
                modifier = Modifier.weight(1f),
            )
            PersistentTerminalInput(enabled = status.controller, onSend = viewModel::send)
        }
    }

    if (confirmClose) {
        AlertDialog(
            onDismissRequest = { confirmClose = false },
            title = { Text("Close persistent shell?") },
            text = { Text("This ends the shell for all attached clients.") },
            confirmButton = {
                TextButton(onClick = { confirmClose = false; viewModel.closeShell(onBack) }) { Text("Close shell") }
            },
            dismissButton = { TextButton(onClick = { confirmClose = false }) { Text("Cancel") } },
        )
    }
}

@Composable
private fun PersistentTerminalOutputPane(
    lines: List<String>,
    revision: Int,
    onResize: (rows: Int, cols: Int) -> Unit,
    modifier: Modifier = Modifier,
) {
    val scroll = rememberScrollState()
    var followTail by remember { mutableStateOf(true) }
    LaunchedEffect(scroll) {
        snapshotFlow { scroll.isScrollInProgress to (scroll.value == scroll.maxValue) }
            .collect { (scrolling, atEnd) -> if (scrolling || atEnd) followTail = atEnd }
    }
    LaunchedEffect(revision, scroll.maxValue, followTail) {
        if (followTail) scroll.scrollTo(scroll.maxValue)
    }
    val density = LocalDensity.current
    val charWidth = with(density) { 12.sp.toPx() * 0.6f }
    val rowHeight = with(density) { 16.sp.toPx() }
    val padding = with(density) { 16.dp.toPx() }
    Column(modifier.fillMaxWidth().onSizeChanged { size ->
        onResize(((size.height - padding) / rowHeight).toInt(), ((size.width - padding) / charWidth).toInt())
    }.verticalScroll(scroll).padding(8.dp)) {
        lines.forEach { text ->
            Text(text, color = Color(0xFF00FF00), style = Opcode42Typography.terminal,
                fontFamily = FontFamily.Monospace, fontSize = 12.sp, softWrap = false)
        }
    }
}

@Composable
private fun PersistentTerminalInput(enabled: Boolean, onSend: (String) -> Boolean) {
    var input by remember { mutableStateOf("") }
    fun sendLine() {
        if (enabled && onSend(input + "\r")) input = ""
    }
    HorizontalDivider(color = Color(0xFF333333), thickness = 1.dp)
    Row(
        Modifier.fillMaxWidth().imePadding().background(Color(0xFF1A1A1A)).padding(horizontal = 8.dp, vertical = 4.dp),
        verticalAlignment = Alignment.CenterVertically,
    ) {
        BasicTextField(
            value = input,
            onValueChange = { input = it },
            modifier = Modifier.weight(1f).testTag("persistent-terminal-input")
                .background(Color(0xFF2A2A2A)).padding(8.dp),
            textStyle = TextStyle(color = Color.White, fontFamily = FontFamily.Monospace, fontSize = 12.sp),
            enabled = enabled,
            keyboardOptions = KeyboardOptions(imeAction = ImeAction.Send),
            keyboardActions = KeyboardActions(onSend = { sendLine() }),
            singleLine = true,
        )
        IconButton(onClick = ::sendLine, enabled = enabled, modifier = Modifier.testTag("persistent-terminal-send")) {
            Icon(Icons.AutoMirrored.Filled.Send, contentDescription = "Send", tint = Color(0xFF00FF00))
        }
    }
}
