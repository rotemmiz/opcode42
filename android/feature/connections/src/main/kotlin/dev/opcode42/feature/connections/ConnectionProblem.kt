package dev.opcode42.feature.connections

import dev.opcode42.core.sdk.HttpException
import dev.opcode42.core.sdk.IncompatibleServerException
import java.io.IOException
import javax.net.ssl.SSLException

enum class ConnectionProblem(val message: String) {
    InvalidAddress("Enter a valid HTTP or HTTPS server URL."),
    Authentication("Check the server password and try again."),
    Incompatible("Enter the URL of an OpenCode V2 server or upgrade the server and try again."),
    Tls("Check the server's HTTPS address and TLS certificate, then try again."),
    Unreachable("Could not reach the server. Check the address and your network, then try again."),
    ServerError("Could not verify the server. Check the server log and try again."),
}

internal fun Throwable.toConnectionProblem(): ConnectionProblem = when (this) {
    is IncompatibleServerException -> ConnectionProblem.Incompatible
    is HttpException -> when (code) {
        401, 403 -> ConnectionProblem.Authentication
        404, 405, 410, 501 -> ConnectionProblem.Incompatible
        else -> ConnectionProblem.ServerError
    }
    is SSLException -> ConnectionProblem.Tls
    is IllegalArgumentException -> ConnectionProblem.InvalidAddress
    is IOException -> ConnectionProblem.Unreachable
    else -> ConnectionProblem.ServerError
}

sealed interface SavedConnectionCheck {
    data object Idle : SavedConnectionCheck
    data class Checking(val key: String) : SavedConnectionCheck
    data class Failed(val key: String, val problem: ConnectionProblem) : SavedConnectionCheck {
        val message: String get() = problem.message
    }
}
