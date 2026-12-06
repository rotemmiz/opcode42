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
import androidx.compose.ui.Modifier
import androidx.compose.ui.graphics.Color
import androidx.compose.ui.layout.onSizeChanged
import androidx.compose.ui.platform.LocalDensity
import androidx.compose.ui.platform.testTag
import androidx.compose.ui.text.TextStyle
import androidx.compose.ui.text.font.FontFamily
import androidx.compose.ui.text.input.ImeAction
import androidx.lifecycle.compose.collectAsStateWithLifecycle
import androidx.compose.ui.unit.dp
import androidx.compose.ui.unit.sp
import androidx.hilt.navigation.compose.hiltViewModel
import dev.opcode42.core.design.theme.Opcode42Typography
import dev.opcode42.feature.terminal.TerminalViewModel

@OptIn(ExperimentalMaterial3Api::class)
@Composable
fun TerminalScreen(
    directory: String,
    onBack: () -> Unit,
    viewModel: TerminalViewModel = hiltViewModel(),
) {
    LaunchedEffect(directory) { viewModel.connect(directory) }
    val status by viewModel.status.collectAsStateWithLifecycle()

    Scaffold(
        topBar = {
            TopAppBar(
                title = {
                    Column {
                        Text("Terminal", fontFamily = FontFamily.Monospace)
                        Text(status.message, modifier = Modifier.testTag("terminal-status"), fontSize = 11.sp)
                    }
                },
                actions = {
                    if (status.canReconnect) {
                        IconButton(onClick = viewModel::reconnect) {
                            Icon(Icons.Default.Refresh, contentDescription = "Reconnect terminal", tint = Color.White)
                        }
                    }
                    if (status.canClose) {
                        IconButton(onClick = { viewModel.closeShell(onBack) }) {
                            Icon(Icons.Default.Close, contentDescription = "Close shell", tint = Color.White)
                        }
                    }
                },
                navigationIcon = {
                    IconButton(onClick = onBack) {
                        Icon(Icons.AutoMirrored.Filled.ArrowBack, contentDescription = "Back")
                    }
                },
                colors = TopAppBarDefaults.topAppBarColors(
                    containerColor = Color(0xFF1A1A1A),
                    titleContentColor = Color(0xFF00FF00),
                    navigationIconContentColor = Color.White,
                ),
            )
        },
    ) { padding ->
        Column(
            Modifier
                .fillMaxSize()
                .padding(padding)
                .background(Color.Black),
        ) {
            // Scrolling terminal output
            val scrollState = rememberScrollState()
            val density = LocalDensity.current

            var followTail by remember { mutableStateOf(true) }
            LaunchedEffect(scrollState) {
                snapshotFlow { scrollState.isScrollInProgress to (scrollState.value == scrollState.maxValue) }
                    .collect { (scrolling, atEnd) ->
                        if (scrolling || atEnd) followTail = atEnd
                    }
            }
            LaunchedEffect(viewModel.revision, scrollState.maxValue, followTail) {
                if (followTail) scrollState.scrollTo(scrollState.maxValue)
            }

            // Estimate visible rows/cols from the viewport and report to the daemon
            // so shell wrapping and progress bars match what the user sees.
            val charWidthPx = with(density) { (12.sp.toPx()) * 0.6f } // mono advance ≈ 0.6em
            val rowHeightPx = with(density) { 16.sp.toPx() }

            Column(
                Modifier
                    .weight(1f)
                    .fillMaxWidth()
                    .onSizeChanged { size ->
                        if (charWidthPx > 0f && rowHeightPx > 0f) {
                            val inset = with(density) { 16.dp.toPx() }
                            val cols = ((size.width - inset) / charWidthPx).toInt()
                            val rows = ((size.height - inset) / rowHeightPx).toInt()
                            viewModel.resize(rows, cols)
                        }
                    }
                    .verticalScroll(scrollState)
                    .padding(8.dp),
            ) {
                viewModel.lines.forEach { line ->
                    Text(
                        text = line,
                        fontFamily = FontFamily.Monospace,
                        fontSize = 12.sp,
                        color = Color(0xFF00FF00),
                        style = Opcode42Typography.terminal,
                        softWrap = false,
                    )
                }
            }

            // Input row
            var input by remember { mutableStateOf("") }
            fun sendLine() {
                if (viewModel.sendInput(input + "\r")) input = ""
            }
            HorizontalDivider(color = Color(0xFF333333), thickness = 1.dp)
            Row(
                Modifier
                    .fillMaxWidth()
                    .imePadding()
                    .background(Color(0xFF1A1A1A))
                    .padding(horizontal = 8.dp, vertical = 4.dp),
                verticalAlignment = androidx.compose.ui.Alignment.CenterVertically,
            ) {
                BasicTextField(
                    value = input,
                    onValueChange = { input = it },
                    modifier = Modifier
                        .weight(1f)
                        .testTag("terminal-input")
                        .background(Color(0xFF2A2A2A))
                        .padding(horizontal = 8.dp, vertical = 8.dp),
                    textStyle = TextStyle(
                        color = Color.White,
                        fontFamily = FontFamily.Monospace,
                        fontSize = 12.sp,
                    ),
                    enabled = status.connected,
                    keyboardOptions = KeyboardOptions(imeAction = ImeAction.Send),
                    keyboardActions = KeyboardActions(onSend = { sendLine() }),
                    singleLine = true,
                    cursorBrush = androidx.compose.ui.graphics.SolidColor(Color(0xFF00FF00)),
                )
                IconButton(
                    onClick = ::sendLine,
                    enabled = status.connected,
                    modifier = Modifier.testTag("terminal-send"),
                ) {
                    Icon(
                        Icons.AutoMirrored.Filled.Send,
                        contentDescription = "Send",
                        tint = Color(0xFF00FF00),
                    )
                }
            }
        }
    }
}
