package dev.opcode42.core.sdk

import dev.opcode42.core.model.AgentInfo
import dev.opcode42.core.model.ProvidersResponse
import dev.opcode42.core.model.ServerInfo
import kotlinx.coroutines.sync.Mutex
import kotlinx.coroutines.sync.withLock
import javax.inject.Inject
import javax.inject.Singleton

@Singleton
class Opcode42Client @Inject constructor(
    private val transport: HttpTransport,
    private val catalog: V2Catalog = V2Catalog(transport),
) {
    val v2 = V2Client(transport)
    val decisions = V2DecisionClient(transport)
    val pushV2 = V2PushClient(transport)

    suspend fun discover(url: String, password: String?): ServerInfo = v2.discover(url, password)

    private val catalogInvalidation = Mutex()
    private var invalidatedIdentity: Any? = null
    private var invalidatedRevision: Long = 0

    suspend fun invalidateCatalog(revision: Long) {
        val target = transport.requestTarget()
        catalogInvalidation.withLock {
            if (invalidatedIdentity === target.identity && invalidatedRevision >= revision) return@withLock
            catalog.invalidate(target, directory = null)
            invalidatedIdentity = target.identity
            invalidatedRevision = revision
        }
    }

    suspend fun listProviders(directory: String? = null): ProvidersResponse =
        catalog.get(transport.requestTarget(), directory).providers

    suspend fun listAgents(directory: String? = null): List<AgentInfo> =
        catalog.get(transport.requestTarget(), directory).agents.filter { it.isPrimary }.map {
            AgentInfo(name = it.name, description = it.description, mode = it.mode, model = it.model, id = it.id)
        }
}
