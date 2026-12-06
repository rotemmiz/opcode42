package dev.opcode42.app

import android.Manifest
import android.content.Intent
import android.content.pm.PackageManager
import android.os.Build
import android.os.Bundle
import androidx.activity.ComponentActivity
import androidx.activity.compose.setContent
import androidx.activity.enableEdgeToEdge
import androidx.activity.result.contract.ActivityResultContracts
import androidx.compose.foundation.layout.Box
import androidx.compose.foundation.isSystemInDarkTheme
import androidx.compose.runtime.collectAsState
import androidx.compose.runtime.getValue
import androidx.compose.runtime.mutableStateOf
import androidx.compose.runtime.remember
import androidx.compose.ui.ExperimentalComposeUiApi
import androidx.compose.ui.Modifier
import androidx.compose.ui.semantics.semantics
import androidx.compose.ui.semantics.testTagsAsResourceId
import androidx.core.content.ContextCompat
import androidx.core.view.WindowCompat
import androidx.lifecycle.lifecycleScope
import dagger.hilt.android.AndroidEntryPoint
import dev.opcode42.app.navigation.Opcode42NavGraph
import dev.opcode42.core.design.theme.Opcode42Theme
import dev.opcode42.feature.notifications.PushController
import dev.opcode42.feature.connections.ServerConnectionManager
import dev.opcode42.feature.notifications.V2PushDelivery
import dev.opcode42.feature.notifications.VerifiedPushTap
import kotlinx.coroutines.launch
import dev.opcode42.feature.notifications.PushDeepLink
import dev.opcode42.feature.settings.AppPreferences
import dev.opcode42.feature.settings.ThemeMode
import kotlinx.coroutines.flow.MutableStateFlow
import javax.inject.Inject

@AndroidEntryPoint
class MainActivity : ComponentActivity() {
    @Inject
    lateinit var pushController: PushController
    @Inject lateinit var pushDelivery: V2PushDelivery
    @Inject lateinit var serverConnections: ServerConnectionManager

    @Inject
    lateinit var appPreferences: AppPreferences

    // Latest push deep-link tap, updated on launch + onNewIntent. Wrapped in a
    // monotonic token so repeat taps for the SAME session still re-navigate (the
    // token changes even when the session id does not).
    private data class DeepLinkTap(val token: Long, val target: VerifiedPushTap, val resetNavigation: Boolean)
    private val deepLink = MutableStateFlow<DeepLinkTap?>(null)
    private var deepLinkSeq = 0L
    private var deepLinkNeedsReset = false

    private fun emitDeepLink(intent: Intent?) {
        val target = PushDeepLink.fromIntent(intent) ?: return
        val sequence = deepLinkSeq++
        lifecycleScope.launch {
            val verified = pushDelivery.verify(target) ?: return@launch
            if (sequence != deepLinkSeq - 1L) return@launch
            if (serverConnections.active?.url != verified.serverKey) {
                val previousReset = deepLinkNeedsReset
                deepLinkNeedsReset = true
                serverConnections.setActive(verified.serverKey)
                if (serverConnections.active?.url != verified.serverKey) {
                    if (sequence == deepLinkSeq - 1L) deepLinkNeedsReset = previousReset
                    return@launch
                }
            }
            if (sequence == deepLinkSeq - 1L) {
                deepLink.value = DeepLinkTap(sequence, verified, deepLinkNeedsReset)
            }
        }
    }

    private val requestNotificationPermission =
        registerForActivityResult(ActivityResultContracts.RequestPermission()) { /* result ignored */ }

    @OptIn(ExperimentalComposeUiApi::class)
    override fun onCreate(savedInstanceState: Bundle?) {
        super.onCreate(savedInstanceState)
        enableEdgeToEdge()
        // Belt-and-suspenders with enableEdgeToEdge: explicitly opt out of decor-fits-system-windows
        // so content draws behind the system bars on all API levels (A2).
        WindowCompat.setDecorFitsSystemWindows(window, false)
        emitDeepLink(intent)
        maybeRequestNotificationPermission()
        setContent {
            val themeMode by appPreferences.themeMode.collectAsState(initial = ThemeMode.System)
            val dynamicColor by appPreferences.dynamicColor.collectAsState(initial = false)
            val darkTheme = when (themeMode) {
                ThemeMode.System -> isSystemInDarkTheme()
                ThemeMode.Light -> false
                ThemeMode.Dark -> true
            }

            // Dynamically adjust status and navigation bar icons to match the theme (toggled or system)
            androidx.compose.runtime.DisposableEffect(darkTheme) {
                enableEdgeToEdge(
                    statusBarStyle = androidx.activity.SystemBarStyle.auto(
                        android.graphics.Color.TRANSPARENT,
                        android.graphics.Color.TRANSPARENT
                    ) { darkTheme },
                    navigationBarStyle = androidx.activity.SystemBarStyle.auto(
                        android.graphics.Color.TRANSPARENT,
                        android.graphics.Color.TRANSPARENT
                    ) { darkTheme }
                )
                onDispose {}
            }

            val tap by deepLink.collectAsState()
            val consumedToken = remember { mutableStateOf(-1L) }
            // Surface the tap once (keyed by token, so a repeat push for the same
            // session re-navigates). Cleared by bumping consumedToken on consume.
            val pending = tap?.takeIf { it.token != consumedToken.value }
            Opcode42Theme(darkTheme = darkTheme, dynamicColor = dynamicColor) {
                Box(Modifier.semantics { testTagsAsResourceId = true }) {
                    Opcode42NavGraph(
                        deepLinkSessionId = pending?.target?.sessionId,
                        deepLinkServerKey = pending?.target?.serverKey,
                        resetForDeepLink = pending?.resetNavigation == true,
                        deepLinkToken = pending?.token ?: -1L,
                        onDeepLinkConsumed = {
                            consumedToken.value = pending?.token ?: -1L
                            if (pending?.resetNavigation == true &&
                                pending.token == deepLink.value?.token && pending.token == deepLinkSeq - 1L
                            ) {
                                deepLinkNeedsReset = false
                            }
                        },
                        appPreferences = appPreferences,
                    )
                }
            }
        }
    }

    override fun onNewIntent(intent: Intent) {
        super.onNewIntent(intent)
        setIntent(intent)
        emitDeepLink(intent)
    }

    private fun maybeRequestNotificationPermission() {
        if (Build.VERSION.SDK_INT < Build.VERSION_CODES.TIRAMISU) return
        if (!pushController.isPushAvailable) return
        val granted = ContextCompat.checkSelfPermission(
            this, Manifest.permission.POST_NOTIFICATIONS,
        ) == PackageManager.PERMISSION_GRANTED
        if (!granted) requestNotificationPermission.launch(Manifest.permission.POST_NOTIFICATIONS)
    }
}
