package dev.opcode42.core.sdk

import dev.opcode42.core.model.Opcode42Json
import kotlinx.coroutines.suspendCancellableCoroutine
import kotlinx.serialization.json.JsonElement
import kotlinx.serialization.json.JsonObject
import okhttp3.MediaType.Companion.toMediaType
import okhttp3.Call
import okhttp3.Callback
import okhttp3.ConnectionPool
import okhttp3.Credentials
import okhttp3.OkHttpClient
import okhttp3.Request
import okhttp3.RequestBody
import okhttp3.RequestBody.Companion.toRequestBody
import okhttp3.Response
import okhttp3.ResponseBody
import okhttp3.HttpUrl
import okhttp3.HttpUrl.Companion.toHttpUrl
import okhttp3.WebSocket
import okhttp3.WebSocketListener
import okio.BufferedSink
import java.io.IOException
import java.net.URLEncoder
import java.util.concurrent.TimeUnit
import javax.inject.Inject
import javax.inject.Named
import javax.inject.Singleton

private val JSON_MEDIA = "application/json; charset=utf-8".toMediaType()

/** Non-2xx HTTP response. [body] is the (possibly truncated/raw) response body for logging. */
class HttpException(val code: Int, val body: String?) : IOException("HTTP $code")

/** No server has been configured/selected yet (no base URL). */
class ResponseTooLargeException : IOException("The server response exceeded the size limit.")

class NotConfiguredException : IllegalStateException("No server configured")

/** Source of the active daemon base URL (bound by :feature:connections). */
interface BaseUrlProvider {
    val baseUrl: String?

    /** Identifies the selected connection, including changes to its credentials. */
    val connectionIdentity: Any? get() = baseUrl

    fun requestTarget(): ServerRequestTarget? =
        baseUrl?.let { ServerRequestTarget(it, null, null) }
}

/** URL and credentials captured together before a request or a cursor sequence starts. */
class ServerRequestTarget(val url: String, val password: String?, val identity: Any?)

/**
 * The transport seam: owns OkHttp, URL building, the `X-Opencode-Directory` routing header,
 * IO dispatch, and non-2xx → [HttpException] mapping. Endpoint definitions live in
 * [Opcode42Client]; JSON→domain mapping lives in `Mappers.kt`.
 *
 * GET requests carry the directory in BOTH the `?directory=` query and the header; writes
 * carry it in the header only — this asymmetry mirrors the prior hand-rolled client and the
 * daemon's routing (plan 06), so it is preserved deliberately.
 */
@Singleton
class HttpTransport @Inject constructor(
    private val httpClient: OkHttpClient,
    // Long-lived PTY WebSocket must not inherit the REST client's finite read timeout, or an
    // idle shell would drop after ~30s. Name must match NetworkModule.STREAMING_CLIENT.
    @Named("streaming") private val streamingClient: OkHttpClient,
    private val baseUrlProvider: BaseUrlProvider,
) {
    val baseUrl: String? get() = baseUrlProvider.baseUrl
    internal val connectionIdentity: Any? get() = baseUrlProvider.connectionIdentity

    // Each request binds credentials when its URL is built. Keep authenticated requests
    // on that URL, including when two server endpoints share a host and use different paths.
    private val scopedClient = httpClient.newBuilder().apply {
        interceptors().clear()
        followRedirects(false)
        followSslRedirects(false)
    }.build()

    // Several V2 writes have no retry ID. A response can be lost after a write is accepted.
    private val scopedWriteClient = scopedClient.newBuilder()
        .retryOnConnectionFailure(false)
        .connectionPool(ConnectionPool(0, 1, TimeUnit.SECONDS))
        .build()

    private val scopedStreamingClient = streamingClient.newBuilder().apply {
        interceptors().clear()
        followRedirects(false)
        followSslRedirects(false)
    }.build()

    private val ptyTicketClient = scopedStreamingClient.newBuilder().retryOnConnectionFailure(false).build()

    internal fun requestTarget(): ServerRequestTarget =
        baseUrlProvider.requestTarget() ?: throw NotConfiguredException()

    internal suspend fun <T> readV2(
        target: ServerRequestTarget,
        path: String,
        query: Map<String, String> = emptyMap(),
        maxDecodedBytes: Long? = null,
        parse: (JsonElement) -> T,
    ): T = jsonV2(v2Request(target, path, query).build(), parse, maxDecodedBytes)

    /** Lets large V2 readers decode straight from the checked response body. */
    internal suspend fun <T> readV2Body(
        target: ServerRequestTarget,
        path: String,
        query: Map<String, String> = emptyMap(),
        parse: (ResponseBody) -> T,
    ): T {
        val request = v2Request(target, path, query).build()
        return callScoped(request) { response -> parse(requireV2Json(request, response)) }
    }

    internal suspend fun <T> postV2(
        target: ServerRequestTarget,
        path: String,
        body: JsonObject?,
        query: Map<String, String> = emptyMap(),
        headers: Map<String, String> = emptyMap(),
        parse: (JsonElement) -> T,
    ): T {
        val request = v2Request(target, path, query).apply {
            headers.forEach { (name, value) -> header(name, value) }
        }.post(body.toV2WriteBody()).build()
        return jsonV2(request, parse)
    }

    internal suspend fun <T> putV2(
        target: ServerRequestTarget,
        path: String,
        body: JsonObject,
        query: Map<String, String> = emptyMap(),
        parse: (JsonElement) -> T,
    ): T = jsonV2(v2Request(target, path, query).put(body.toV2WriteBody()).build(), parse)

    internal suspend fun postV2NoContent(target: ServerRequestTarget, path: String, body: JsonObject? = null) =
        requireNoContent(v2Request(target, path).post(body.toV2WriteBody()).build())

    internal suspend fun <T> patchV2(
        target: ServerRequestTarget,
        path: String,
        body: JsonObject,
        parse: (JsonElement) -> T,
    ): T = jsonV2(v2Request(target, path).patch(body.toV2WriteBody()).build(), parse)

    internal suspend fun patchV2(target: ServerRequestTarget, path: String, body: JsonObject) =
        requireNoContent(v2Request(target, path).patch(body.toV2WriteBody()).build())

    internal suspend fun deleteV2(target: ServerRequestTarget, path: String, query: Map<String, String> = emptyMap()) =
        requireNoContent(v2Request(target, path, query).delete(null.toV2WriteBody()).build())

    internal fun ptyWebSocket(
        target: ServerRequestTarget,
        path: String,
        query: Map<String, String>,
        listener: WebSocketListener,
    ): WebSocket {
        val request = v2Request(target, path, query).removeHeader("Authorization").removeHeader("Accept").build()
        return ptyTicketClient.newWebSocket(request, listener)
    }

    private fun v2Request(
        target: ServerRequestTarget,
        path: String,
        query: Map<String, String> = emptyMap(),
    ): Request.Builder {
        val base = target.url.trimEnd('/').toHttpUrl()
        require(base.username.isEmpty() && base.password.isEmpty() && base.query == null && base.fragment == null) {
            "Enter a server URL without credentials, query, or fragment."
        }
        val url = base.newBuilder().apply {
            path.trimStart('/').split('/').forEach(::addPathSegment)
            query.forEach { (name, value) -> addQueryParameter(name, value) }
        }.build()
        return requestFor(target, url).header("Accept", "application/json")
    }

    private suspend fun <T> jsonV2(
        request: Request,
        parse: (JsonElement) -> T,
        maxDecodedBytes: Long? = null,
    ): T =
        callScoped(request, if (request.method == "GET") scopedClient else scopedWriteClient) { response ->
            val body = requireV2Json(request, response)
            if (maxDecodedBytes != null && body.source().request(maxDecodedBytes + 1)) {
                throw ResponseTooLargeException()
            }
            parse(Opcode42Json.parseToJsonElement(body.string()))
        }

    private fun requireV2Json(request: Request, response: Response): ResponseBody {
        if (!response.isSuccessful) {
            if (request.url.encodedPath.endsWith("/api/info") &&
                (response.code in 300..399 || response.code == 404)
            ) throw IncompatibleServerException()
            throw HttpException(response.code, response.peekBody(4096).string())
        }
        val body = response.body
        val mediaType = body?.contentType()
        if (body == null || mediaType?.type != "application" || mediaType.subtype != "json") {
            throw IncompatibleServerException()
        }
        return body
    }

    private suspend fun requireNoContent(request: Request) = callScoped(request, scopedWriteClient) { response ->
        if (response.code != 204) throw HttpException(response.code, response.peekBody(4096).string())
    }

    private suspend fun <T> callScoped(
        request: Request,
        client: OkHttpClient = scopedClient,
        parse: (Response) -> T,
    ): T = suspendCancellableCoroutine { continuation ->
        val call = client.newCall(request)
        continuation.invokeOnCancellation { call.cancel() }
        call.enqueue(object : Callback {
            override fun onFailure(call: Call, e: IOException) {
                continuation.resumeWith(Result.failure(e))
            }

            override fun onResponse(call: Call, response: Response) {
                response.use {
                    if (continuation.isActive) continuation.resumeWith(runCatching { parse(it) })
                }
            }
        })
    }

    private fun requestFor(target: ServerRequestTarget, url: HttpUrl): Request.Builder =
        Request.Builder().url(url).apply {
            target.password?.takeIf { it.isNotEmpty() }?.let {
                header("Authorization", Credentials.basic("opencode", it))
            }
        }

    internal fun request(
        path: String,
        directory: String? = null,
        query: Map<String, String> = emptyMap(),
        includeDirectoryQuery: Boolean = true,
    ): Request.Builder {
        val target = requestTarget()
        val url = "${target.url.trimEnd('/')}$path".toHttpUrl().newBuilder().apply {
            query.forEach { (name, value) -> addQueryParameter(name, value) }
            if (includeDirectoryQuery && directory != null) addQueryParameter("directory", directory)
        }.build()
        return requestFor(target, url).withDirectory(directory)
    }

    internal fun webSocket(request: Request, listener: WebSocketListener): WebSocket =
        scopedStreamingClient.newWebSocket(request, listener)

    /** Runs [request] and hands the raw [Response] to [block] (no status check). */
    internal suspend fun <T> call(request: Request, block: (Response) -> T): T =
        callScoped(request, parse = block)

    /**
     * Runs [request], throws [HttpException] on non-2xx, then parses the body via [parse].
     * [tolerant] (write responses) falls back to an empty object when the body is absent or
     * not valid JSON; strict (reads) lets a parse failure propagate.
     */
    suspend fun <T> execute(
        request: Request,
        tolerant: Boolean = false,
        parse: (JsonElement) -> T,
    ): T = call(request) { resp ->
        val body = resp.body?.string() ?: "{}"
        if (!resp.isSuccessful) throw HttpException(resp.code, body)
        val elem = if (tolerant) {
            runCatching { Opcode42Json.parseToJsonElement(body) }.getOrDefault(JsonObject(emptyMap()))
        } else {
            Opcode42Json.parseToJsonElement(body)
        }
        parse(elem)
    }

    // ─── Verb helpers ─────────────────────────────────────────────────────────────

    suspend fun <T> get(path: String, directory: String? = null, parse: (JsonElement) -> T): T =
        execute(getRequest(path, directory), parse = parse)

    internal fun getRequest(path: String, directory: String?): Request =
        request(path, directory).build()

    suspend fun <T> post(
        path: String,
        body: JsonObject,
        directory: String? = null,
        parse: (JsonElement) -> T,
    ): T = execute(
        request(path, directory, includeDirectoryQuery = false)
            .post(body.toString().toRequestBody(JSON_MEDIA))
            .build(),
        tolerant = true,
        parse = parse,
    )

    suspend fun <T> patch(
        path: String,
        body: JsonObject,
        directory: String? = null,
        parse: (JsonElement) -> T,
    ): T = execute(
        request(path, directory, includeDirectoryQuery = false)
            .patch(body.toString().toRequestBody(JSON_MEDIA))
            .build(),
        tolerant = true,
        parse = parse,
    )

    suspend fun <T> put(
        path: String,
        body: JsonObject,
        directory: String? = null,
        parse: (JsonElement) -> T,
    ): T = execute(
        request(path, directory, includeDirectoryQuery = false)
            .put(body.toString().toRequestBody(JSON_MEDIA))
            .build(),
        tolerant = true,
        parse = parse,
    )

    /** DELETE that parses a response body (e.g. `/share` returns the updated session). */
    suspend fun <T> delete(path: String, directory: String? = null, parse: (JsonElement) -> T): T =
        execute(
            request(path, directory, includeDirectoryQuery = false).delete()
                .build(),
            tolerant = true,
            parse = parse,
        )

    /** DELETE with no response body; throws [HttpException] on non-2xx. */
    suspend fun delete(path: String) {
        val req = request(path).delete().build()
        call(req) { resp -> if (!resp.isSuccessful) throw HttpException(resp.code, resp.body?.string()) }
    }

    private fun Request.Builder.withDirectory(directory: String?): Request.Builder = also {
        directory?.let { d -> it.header("X-Opencode-Directory", enc(d)) }
    }

    companion object {
        /**
         * Encodes a path/query/header component with `encodeURIComponent` semantics (UTF-8).
         *
         * `URLEncoder.encode` emits space as `+`, but the daemon decodes the
         * `X-Opencode-Directory` header with Go's `url.PathUnescape`, which decodes `%xx` yet
         * leaves `+` literal (server/directory.go) — so a directory path containing a space would
         * route to the wrong instance (`/a b` → `/a+b`). Emitting `%20` instead round-trips
         * through both `PathUnescape` (the header) and `QueryUnescape` (the `?directory=` query).
         */
        fun enc(value: String): String = URLEncoder.encode(value, "UTF-8").replace("+", "%20")
    }
}

/** Stop OkHttp response follow-ups as well as connection-failure retries for V2 writes. */
private fun JsonObject?.toV2WriteBody(): RequestBody {
    val body = this?.toString()?.toRequestBody(JSON_MEDIA) ?: ByteArray(0).toRequestBody()
    return object : RequestBody() {
        override fun contentType() = body.contentType()
        override fun contentLength() = body.contentLength()
        override fun writeTo(sink: BufferedSink) = body.writeTo(sink)
        override fun isOneShot() = true
    }
}
