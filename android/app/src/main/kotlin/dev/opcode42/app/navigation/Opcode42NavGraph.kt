package dev.opcode42.app.navigation

import android.net.Uri
import androidx.compose.animation.EnterTransition
import androidx.compose.animation.ExitTransition
import androidx.compose.animation.AnimatedContentTransitionScope
import androidx.compose.foundation.layout.Box
import androidx.compose.foundation.layout.fillMaxSize
import androidx.compose.material3.CircularProgressIndicator
import androidx.compose.runtime.Composable
import androidx.compose.runtime.LaunchedEffect
import androidx.compose.runtime.getValue
import androidx.compose.runtime.remember
import androidx.compose.ui.Alignment
import androidx.compose.ui.Modifier
import androidx.hilt.navigation.compose.hiltViewModel
import androidx.lifecycle.compose.collectAsStateWithLifecycle
import androidx.navigation.NavBackStackEntry
import androidx.navigation.NavType
import androidx.navigation.compose.NavHost
import androidx.navigation.compose.composable
import androidx.navigation.compose.rememberNavController
import androidx.navigation.navArgument
import dev.opcode42.app.ui.AdaptiveChatScreen
import dev.opcode42.feature.chat.DRAFT_SESSION_ID
import dev.opcode42.feature.connections.ConnectionsViewModel
import dev.opcode42.feature.connections.SavedConnectionCheck
import dev.opcode42.feature.connections.ServerConnection
import dev.opcode42.feature.connections.ui.AddServerScreen
import dev.opcode42.feature.connections.ui.ConnectScreen
import dev.opcode42.feature.chat.ui.TasksScreen
import dev.opcode42.feature.settings.AppPreferences
import dev.opcode42.feature.sessions.SessionListViewModel
import dev.opcode42.feature.settings.ui.SettingsScreen
import dev.opcode42.feature.terminal.ui.TerminalScreen
import dev.opcode42.feature.terminal.ui.PersistentTerminalScreen

sealed class Screen(val route: String) {
    data object AddServer : Screen("add_server")
    data object Connect : Screen("connect")
    data object Chat : Screen("chat/{sessionId}") {
        fun route(sessionId: String) = "chat/${Uri.encode(sessionId)}"
    }
    /**
     * Lazy "new session" draft — no server session is created until the first prompt is sent.
     * This is also the app's **home**: the multi-pane main page (chat + sessions rail + info
     * panel) is what launches, so the draft sits at the bottom of the back stack and every chat
     * opens on top of it.
     */
    data object NewChat : Screen("chat_new")
    data object Settings : Screen("settings")
    data object Terminal : Screen("terminal/{directory}?serverKey={serverKey}") {
        fun route(directory: String, serverKey: String) =
            "terminal/${Uri.encode(directory)}?serverKey=${Uri.encode(serverKey)}"
    }
    data object PersistentTerminal : Screen("persistent_terminal/{sessionId}?serverKey={serverKey}") {
        fun route(sessionId: String, serverKey: String) =
            "persistent_terminal/${Uri.encode(sessionId)}?serverKey=${Uri.encode(serverKey)}"
    }
    data object Tasks : Screen("tasks/{sessionId}") {
        fun route(sessionId: String) = "tasks/$sessionId"
    }
}

/**
 * The chat/draft destinations that share [AdaptiveChatScreen]. Switching among them
 * (e.g. picking another session in the multi-pane rail) must swap the chat content in
 * place — not slide a whole new screen over the rail/sidebar — so these transitions are
 * suppressed; transitions to the other destinations (settings, add-server, terminal,
 * tasks) fall through to the NavHost default.
 */
private fun isChatFamily(entry: NavBackStackEntry): Boolean =
    entry.destination.route == Screen.Chat.route || entry.destination.route == Screen.NewChat.route

@Composable
fun Opcode42NavGraph(
    deepLinkSessionId: String? = null,
    deepLinkServerKey: String? = null,
    resetForDeepLink: Boolean = false,
    deepLinkToken: Long = -1L,
    onDeepLinkConsumed: () -> Unit = {},
    appPreferences: AppPreferences? = null,
) {
    val navController = rememberNavController()

    val connectionsViewModel: ConnectionsViewModel = hiltViewModel()
    val sessionListViewModel: SessionListViewModel = hiltViewModel()
    val connections by connectionsViewModel.connections.collectAsStateWithLifecycle()
    val active by connectionsViewModel.active.collectAsStateWithLifecycle()
    val persistentTerminalAvailable = (active as? ServerConnection.Http)?.persistentPty == true
    val savedCheck by connectionsViewModel.savedConnectionCheck.collectAsStateWithLifecycle()
    val startDestination = remember {
        if (connections.isEmpty()) Screen.Connect.route else Screen.NewChat.route
    }

    LaunchedEffect(savedCheck, active) {
        if (active == null && savedCheck is SavedConnectionCheck.Failed &&
            navController.currentDestination?.route != Screen.Settings.route
        ) {
            navController.navigate(Screen.Settings.route) { launchSingleTop = true }
        }
    }

    val onSessionsDeleted: (Set<String>) -> Unit = deleted@{ removed ->
        val openSession = navController.currentBackStackEntry?.arguments?.getString("sessionId") ?: return@deleted
        if (openSession in removed) {
            navController.navigate(Screen.NewChat.route) {
                popUpTo(Screen.NewChat.route)
                launchSingleTop = true
            }
        }
    }

    // A push-notification tap deep-links straight to the relevant Chat screen.
    // Keyed on the tap token (not the session id) so a repeat push for the same
    // session still re-navigates.
    LaunchedEffect(deepLinkToken, active?.key()) {
        if (deepLinkServerKey == null || active?.key() != deepLinkServerKey) return@LaunchedEffect
        val sessionId = deepLinkSessionId ?: return@LaunchedEffect
        if (resetForDeepLink) {
            navController.navigate(Screen.NewChat.route) {
                popUpTo(navController.graph.id)
                launchSingleTop = true
            }
        }
        navController.navigate(Screen.Chat.route(sessionId)) {
            launchSingleTop = true
        }
        onDeepLinkConsumed()
    }

    // The multi-pane main page is the app's home: it boots straight into the "new session" draft,
    // which hosts the sessions rail (formerly the standalone session-list start screen) alongside
    // the chat and info panes. There is no separate session-list destination.
    NavHost(
        navController = navController,
        startDestination = startDestination,
        enterTransition = {
            slideIntoContainer(
                AnimatedContentTransitionScope.SlideDirection.Start,
                animationSpec = androidx.compose.animation.core.tween(220, easing = androidx.compose.animation.core.LinearOutSlowInEasing)
            )
        },
        exitTransition = {
            slideOutOfContainer(
                AnimatedContentTransitionScope.SlideDirection.Start,
                targetOffset = { it / 3 },
                animationSpec = androidx.compose.animation.core.tween(220, easing = androidx.compose.animation.core.FastOutLinearInEasing)
            )
        },
        popEnterTransition = {
            slideIntoContainer(
                AnimatedContentTransitionScope.SlideDirection.End,
                initialOffset = { it / 3 },
                animationSpec = androidx.compose.animation.core.tween(220, easing = androidx.compose.animation.core.LinearOutSlowInEasing)
            )
        },
        popExitTransition = {
            slideOutOfContainer(
                AnimatedContentTransitionScope.SlideDirection.End,
                animationSpec = androidx.compose.animation.core.tween(220, easing = androidx.compose.animation.core.FastOutLinearInEasing)
            )
        }
    ) {
        composable(Screen.Connect.route) {
            ConnectScreen(
                onConnected = {
                    // Replace Connect with the home draft so back doesn't return here.
                    navController.navigate(Screen.NewChat.route) {
                        popUpTo(Screen.Connect.route) { inclusive = true }
                    }
                },
            )
        }

        composable(Screen.AddServer.route) {
            AddServerScreen(
                onNavigateBack = { navController.popBackStack() },
            )
        }

        composable(
            route = Screen.Chat.route,
            arguments = listOf(navArgument("sessionId") { type = NavType.StringType }),
            enterTransition = { if (isChatFamily(initialState)) EnterTransition.None else null },
            exitTransition = { if (isChatFamily(targetState)) ExitTransition.None else null },
            popEnterTransition = { if (isChatFamily(initialState)) EnterTransition.None else null },
            popExitTransition = { if (isChatFamily(targetState)) ExitTransition.None else null },
        ) { backStackEntry ->
            val sessionId = backStackEntry.arguments?.getString("sessionId") ?: return@composable
            if (active == null) {
                Connecting()
                return@composable
            }
            val sessionEndpoint = active?.key()
            AdaptiveChatScreen(
                sessionListViewModel = sessionListViewModel,
                onSessionsDeleted = onSessionsDeleted,
                sessionId = sessionId,
                onOpenTerminal = { directory ->
                    sessionEndpoint?.let { key -> navController.navigate(Screen.Terminal.route(directory, key)) }
                },
                onOpenPersistentTerminal = if (persistentTerminalAvailable && sessionEndpoint != null) {
                    { navController.navigate(Screen.PersistentTerminal.route(sessionId, sessionEndpoint)) }
                } else null,
                onNavigateToSession = navigate@{ newSessionId ->
                    if (navController.currentBackStackEntry?.id != backStackEntry.id) return@navigate
                    // Switch sessions in place: replace the current chat rather than stacking,
                    // so Back returns to the home draft (not a trail of previously-viewed
                    // sessions). Paired with the suppressed chat↔chat transition, this reads as
                    // the same window changing session.
                    navController.navigate(Screen.Chat.route(newSessionId)) {
                        popUpTo(Screen.Chat.route) { inclusive = true }
                        launchSingleTop = true
                    }
                },
                onNewSession = navigate@{
                    if (navController.currentBackStackEntry?.id != backStackEntry.id) return@navigate
                    // Return to the home draft as a fresh composer: pop the open chat so a new
                    // prompt starts a brand-new session and Back exits the app.
                    navController.navigate(Screen.NewChat.route) {
                        popUpTo(Screen.Chat.route) { inclusive = true }
                        launchSingleTop = true
                    }
                },
                onOpenSettings = {
                    navController.navigate(Screen.Settings.route)
                },
                onOpenTasksBoard = {
                    navController.navigate(Screen.Tasks.route(sessionId))
                },
                onCycleTheme = { appPreferences?.cycleTheme() },
            )
        }

        // Lazy "new session" draft: holds no server session. AdaptiveChatScreen runs in draft
        // mode (sessionId == DRAFT_SESSION_ID, injected as a default arg so ChatViewModel's
        // SavedStateHandle resolves to draft mode). As the app's home it stays at the bottom of
        // the back stack: opening a session (or the first prompt creating one) pushes Chat on top,
        // so Back from a chat returns here and Back from here exits the app.
        composable(
            route = Screen.NewChat.route,
            arguments = listOf(
                navArgument("sessionId") {
                    type = NavType.StringType
                    defaultValue = DRAFT_SESSION_ID
                },
            ),
            enterTransition = { if (isChatFamily(initialState)) EnterTransition.None else null },
            exitTransition = { if (isChatFamily(targetState)) ExitTransition.None else null },
            popEnterTransition = { if (isChatFamily(initialState)) EnterTransition.None else null },
            popExitTransition = { if (isChatFamily(targetState)) ExitTransition.None else null },
        ) { backStackEntry ->
            if (active == null) {
                Connecting()
                return@composable
            }
            AdaptiveChatScreen(
                sessionListViewModel = sessionListViewModel,
                onSessionsDeleted = onSessionsDeleted,
                sessionId = DRAFT_SESSION_ID,
                onOpenTerminal = { directory ->
                    active?.key()?.let { key -> navController.navigate(Screen.Terminal.route(directory, key)) }
                },
                onNavigateToSession = navigate@{ newSessionId ->
                    if (navController.currentBackStackEntry?.id != backStackEntry.id) return@navigate
                    navController.navigate(Screen.Chat.route(newSessionId)) {
                        launchSingleTop = true
                    }
                },
                onNewSession = { /* already on a fresh draft */ },
                onOpenSettings = {
                    navController.navigate(Screen.Settings.route)
                },
                onOpenTasksBoard = { /* no tasks board until a session exists */ },
                onCycleTheme = { appPreferences?.cycleTheme() },
            )
        }

        composable(
            route = Screen.Tasks.route,
            arguments = listOf(navArgument("sessionId") { type = NavType.StringType }),
        ) {
            TasksScreen(onNavigateBack = { navController.popBackStack() })
        }

        composable(Screen.Settings.route) {
            SettingsScreen(
                onNavigateBack = { navController.popBackStack() },
                onAddServer = {
                    navController.navigate(Screen.AddServer.route)
                },
                onActiveServerChanged = {
                    val destination = when {
                        connectionsViewModel.connections.value.isEmpty() -> Screen.Connect
                        connectionsViewModel.active.value == null -> Screen.Settings
                        else -> Screen.NewChat
                    }
                    navController.navigate(destination.route) {
                        popUpTo(navController.graph.id)
                        launchSingleTop = true
                    }
                },
            )
        }

        composable(
            route = Screen.Terminal.route,
            arguments = listOf(
                navArgument("directory") { type = NavType.StringType },
                navArgument("serverKey") { type = NavType.StringType },
            ),
        ) { entry ->
            val directory = entry.arguments?.getString("directory") ?: return@composable
            OnTerminalEndpoint(
                expected = entry.arguments?.getString("serverKey"),
                current = active?.key(),
                onUnavailable = unavailable@{
                    if (navController.currentBackStackEntry?.id != entry.id) return@unavailable
                    navController.navigate(Screen.NewChat.route) {
                        popUpTo(navController.graph.id)
                        launchSingleTop = true
                    }
                },
            ) {
                TerminalScreen(directory, onBack = { navController.popBackStack() })
            }
        }

        composable(
            route = Screen.PersistentTerminal.route,
            arguments = listOf(
                navArgument("sessionId") { type = NavType.StringType },
                navArgument("serverKey") { type = NavType.StringType },
            ),
        ) { entry ->
            OnTerminalEndpoint(
                expected = entry.arguments?.getString("serverKey"),
                current = active?.key(),
                available = persistentTerminalAvailable,
                onUnavailable = unavailable@{
                    if (navController.currentBackStackEntry?.id != entry.id) return@unavailable
                    navController.navigate(Screen.NewChat.route) {
                        popUpTo(navController.graph.id)
                        launchSingleTop = true
                    }
                },
            ) {
                PersistentTerminalScreen(onBack = { navController.popBackStack() })
            }
        }
    }
}


@Composable
private fun OnTerminalEndpoint(
    expected: String?,
    current: String?,
    available: Boolean = true,
    onUnavailable: () -> Unit,
    content: @Composable () -> Unit,
) {
    if (current == null) {
        Connecting()
    } else if (current == expected && available) {
        content()
    } else {
        LaunchedEffect(expected, current, available) { onUnavailable() }
    }
}

@Composable
private fun Connecting() {
    Box(Modifier.fillMaxSize(), contentAlignment = Alignment.Center) {
        CircularProgressIndicator()
    }
}
