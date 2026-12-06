package dev.opcode42.core.sdk

import dev.opcode42.core.model.ModelInfo
import dev.opcode42.core.model.ModelLimit
import dev.opcode42.core.model.ModelRef
import dev.opcode42.core.model.Opcode42Json
import dev.opcode42.core.model.ProviderInfo
import dev.opcode42.core.model.ProvidersResponse
import java.io.IOException
import javax.inject.Inject
import javax.inject.Singleton
import kotlin.time.Duration.Companion.seconds
import kotlin.time.TimeSource
import kotlinx.coroutines.CancellationException
import kotlinx.coroutines.NonCancellable
import kotlinx.coroutines.async
import kotlinx.coroutines.coroutineScope
import kotlinx.coroutines.currentCoroutineContext
import kotlinx.coroutines.ensureActive
import kotlinx.coroutines.sync.Mutex
import kotlinx.coroutines.sync.withLock
import kotlinx.coroutines.withContext
import kotlinx.coroutines.withTimeoutOrNull
import kotlinx.serialization.ExperimentalSerializationApi
import kotlinx.serialization.KSerializer
import kotlinx.serialization.SerialName
import kotlinx.serialization.Serializable
import kotlinx.serialization.builtins.ListSerializer
import kotlinx.serialization.builtins.nullable
import kotlinx.serialization.json.JsonNull
import kotlinx.serialization.json.decodeFromStream
import kotlinx.serialization.json.jsonObject
import okhttp3.ResponseBody
import okio.Buffer
import okio.ForwardingSource
import okio.buffer

private const val MAX_CATALOG_BYTES = 16L * 1024 * 1024
private const val CACHED_DIRECTORIES = 2
private const val CACHED_ALIASES = 4
private val catalogLifetime = 30.seconds

data class V2CatalogModelKey(val providerId: String, val modelId: String)

@Serializable
data class V2ModelCapabilities(
    val tools: Boolean,
    val input: Set<String>,
    val output: Set<String>,
    val temperature: Boolean? = null,
    val freeform: Set<String> = emptySet(),
)

data class V2CatalogAgent(
    val id: String,
    val name: String,
    val description: String?,
    val mode: String,
    val hidden: Boolean,
    val model: ModelRef?,
) {
    val isPrimary: Boolean get() = !hidden && (mode == "primary" || mode == "all")
}

data class V2CatalogSnapshot(
    val directory: String,
    val providers: ProvidersResponse,
    val defaultModel: ModelRef?,
    val agents: List<V2CatalogAgent>,
    val modelCapabilities: Map<V2CatalogModelKey, V2ModelCapabilities>,
)

/** Loads catalog snapshots once for concurrent chats at the same server-resolved location. */
@Singleton
class V2Catalog @Inject constructor(private val transport: HttpTransport) {
    private data class Entry(val value: V2CatalogSnapshot, val loadedAt: TimeSource.Monotonic.ValueTimeMark)

    // Serializing snapshots keeps two large workspaces from decoding simultaneously.
    private val loadLock = Mutex()
    private val entries = LinkedHashMap<String, Entry>(CACHED_DIRECTORIES, 0.75f, true)
    private val aliases = LinkedHashMap<String?, String>(CACHED_ALIASES, 0.75f, true)
    private var connectionIdentity: Any? = null
    private var connectionUrl: String? = null

    suspend fun get(target: ServerRequestTarget, directory: String? = null): V2CatalogSnapshot {
        val catalog = loadLock.withLock {
            checkConnection(target)
            if (connectionIdentity !== target.identity || connectionUrl != target.url) {
                entries.clear()
                aliases.clear()
                connectionIdentity = target.identity
                connectionUrl = target.url
            }
            entries.values.removeAll { it.loadedAt.elapsedNow() >= catalogLifetime }
            val cachedDirectory = aliases[directory] ?: directory
            cachedDirectory?.let { entries[it] }?.let { return@withLock it.value }

            // Finish a shared load if the chat that started it closes. A following chat can
            // reuse the result, but a changed connection still invalidates the response.
            withContext(NonCancellable) {
                withTimeoutOrNull(12_000) {
                    val resolved = transport.readV2(target, "/api/location", locationQuery(directory)) {
                        it.jsonObject.string("directory")
                    }
                    checkConnection(target)
                    val loaded = entries[resolved]?.value ?: load(target, resolved).also { snapshot ->
                        checkConnection(target)
                        entries[resolved] = Entry(snapshot, TimeSource.Monotonic.markNow())
                        if (entries.size > CACHED_DIRECTORIES) entries.remove(entries.keys.first())
                    }
                    aliases[directory] = resolved
                    if (aliases.size > CACHED_ALIASES) aliases.remove(aliases.keys.first())
                    loaded
                } ?: throw IOException("The V2 catalog request timed out")
            }
        }
        currentCoroutineContext().ensureActive()
        checkConnection(target)
        return catalog
    }

    /** Invalidate a resolved directory, or every cached directory for a locationless event. */
    suspend fun invalidate(target: ServerRequestTarget, directory: String?) = loadLock.withLock {
        if (connectionIdentity !== target.identity || connectionUrl != target.url) return@withLock
        if (directory == null) {
            entries.clear()
            aliases.clear()
        } else {
            val resolved = aliases[directory] ?: directory
            entries.remove(resolved)
            aliases.values.removeAll { it == resolved }
        }
    }

    private suspend fun load(target: ServerRequestTarget, directory: String): V2CatalogSnapshot = coroutineScope {
        val models = async { read(target, directory, "/api/model", ListSerializer(CatalogModel.serializer())) }
        val providers = async {
            read(target, directory, "/api/provider", ListSerializer(CatalogProvider.serializer()))
        }
        val defaultModel = async {
            read(target, directory, "/api/model/default", CatalogModel.serializer().nullable)
        }
        val agents = async { read(target, directory, "/api/agent", ListSerializer(CatalogAgent.serializer())) }
        snapshot(directory, models.await(), providers.await(), defaultModel.await(), agents.await())
    }

    private suspend fun <T> read(
        target: ServerRequestTarget,
        directory: String,
        path: String,
        serializer: KSerializer<T>,
    ): T = transport.readV2Body(target, path, locationQuery(directory)) { body ->
        val envelope = decode(body, CatalogEnvelope.serializer(serializer))
        if (envelope.location.directory != directory) throw IOException("Catalog response location changed")
        envelope.data
    }

    private fun checkConnection(target: ServerRequestTarget) {
        val current = try {
            transport.requestTarget()
        } catch (_: NotConfiguredException) {
            null
        }
        if (current == null || target.identity !== current.identity || target.url != current.url) {
            throw CancellationException("The selected server changed while loading the catalog")
        }
    }
}

private fun locationQuery(directory: String?): Map<String, String> =
    if (directory == null) emptyMap() else mapOf("location[directory]" to directory)

private fun snapshot(
    directory: String,
    models: List<CatalogModel>,
    providers: List<CatalogProvider>,
    defaultModel: CatalogModel?,
    agents: List<CatalogAgent>,
): V2CatalogSnapshot {
    val providerNames = providers.associate { it.id to it.name }
    val disabledProviders = providers.filter { it.activation == ProviderActivation.Disabled }.mapTo(HashSet()) { it.id }
    val modelsByProvider = LinkedHashMap<String, MutableMap<String, ModelInfo>>()
    val capabilities = LinkedHashMap<V2CatalogModelKey, V2ModelCapabilities>()
    val sharedCapabilities = HashMap<V2ModelCapabilities, V2ModelCapabilities>()
    for (model in models) {
        if (!model.enabled || model.providerID in disabledProviders) continue
        modelsByProvider.getOrPut(model.providerID, ::LinkedHashMap)[model.id] = ModelInfo(
            id = model.id,
            name = model.name,
            limit = ModelLimit(
                context = model.limit.context.toDouble(),
                input = model.limit.input?.toDouble() ?: 0.0,
                output = model.limit.output.toDouble(),
            ),
            variants = model.variants.associate { it.id to JsonNull },
        )
        capabilities[V2CatalogModelKey(model.providerID, model.id)] =
            sharedCapabilities.getOrPut(model.capabilities) { model.capabilities }
    }
    val providerModels = modelsByProvider.map { (id, items) -> ProviderInfo(id, providerNames[id], items) }
    val default = defaultModel?.let { ModelRef(it.providerID, it.id) }
    return V2CatalogSnapshot(
        directory = directory,
        providers = ProvidersResponse(
            all = providerModels,
            default = if (default == null) emptyMap() else mapOf(default.providerID to default.modelID),
        ),
        defaultModel = default,
        agents = agents.map { agent ->
            V2CatalogAgent(
                id = agent.id,
                name = agent.name,
                description = agent.description,
                mode = agent.mode,
                hidden = agent.hidden,
                model = agent.model?.let { ModelRef(it.providerID, it.id, it.variant) },
            )
        },
        modelCapabilities = capabilities,
    )
}

@OptIn(ExperimentalSerializationApi::class)
private fun <T> decode(body: ResponseBody, serializer: KSerializer<T>): T {
    if (body.contentLength() > MAX_CATALOG_BYTES) throw catalogTooLarge()
    // Count decoded bytes as well, including responses with chunked or compressed transfer.
    val source = object : ForwardingSource(body.source()) {
        private var remaining = MAX_CATALOG_BYTES

        override fun read(sink: Buffer, byteCount: Long): Long {
            val count = super.read(sink, minOf(byteCount, remaining + 1))
            if (count > remaining) throw catalogTooLarge()
            if (count > 0) remaining -= count
            return count
        }
    }.buffer()
    return Opcode42Json.decodeFromStream(serializer, source.inputStream())
}

private fun catalogTooLarge() = IOException("Catalog response exceeds ${MAX_CATALOG_BYTES / (1024 * 1024)} MiB")

@Serializable private data class CatalogEnvelope<T>(val location: CatalogLocation, val data: T)
@Serializable private data class CatalogLocation(val directory: String)
@Serializable private data class CatalogLimit(val context: Long, val output: Long, val input: Long? = null)
@Serializable private data class CatalogVariant(val id: String)

@Serializable
private data class CatalogModel(
    val id: String,
    val providerID: String,
    val name: String,
    val limit: CatalogLimit,
    val capabilities: V2ModelCapabilities,
    val variants: List<CatalogVariant>,
    val enabled: Boolean,
)

@Serializable private data class CatalogProvider(val id: String, val name: String, val activation: ProviderActivation)

@Serializable private enum class ProviderActivation {
    @SerialName("auto") Auto,
    @SerialName("enabled") Enabled,
    @SerialName("disabled") Disabled,
}

@Serializable private data class CatalogModelRef(val providerID: String, val id: String, val variant: String? = null)

@Serializable
private data class CatalogAgent(
    val id: String,
    val name: String,
    val description: String? = null,
    val mode: String,
    val hidden: Boolean,
    val model: CatalogModelRef? = null,
)
