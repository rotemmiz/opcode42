package dev.opcode42.core.sdk

import dev.opcode42.core.model.FormFieldType
import dev.opcode42.core.model.FormStatus
import dev.opcode42.core.model.Opcode42Json
import dev.opcode42.core.model.PermissionDecision
import java.io.File
import kotlinx.coroutines.test.runTest
import kotlinx.serialization.json.JsonNull
import kotlinx.serialization.json.JsonObject
import kotlinx.serialization.json.int
import kotlinx.serialization.json.jsonArray
import kotlinx.serialization.json.jsonObject
import kotlinx.serialization.json.jsonPrimitive
import okhttp3.OkHttpClient
import okhttp3.mockwebserver.MockResponse
import okhttp3.mockwebserver.MockWebServer
import org.junit.Assert.assertEquals
import org.junit.Assert.assertFalse
import org.junit.Assert.assertTrue
import org.junit.Test

class V2DecisionClientTest {
    private val capture by lazy {
        val fixture = generateSequence(File(requireNotNull(System.getProperty("user.dir")))) { it.parentFile }
            .map { File(it, "conformance/rewrite/fixtures/android-interactions-v2.4.5.json") }
            .first { it.isFile }
        Opcode42Json.parseToJsonElement(fixture.readText()).jsonObject.getValue("http").jsonArray
            .map { it.jsonObject }.associateBy { it.string("name") }
    }

    @Test fun replaysConditionalFormValidationAndTypedReply() = runTest {
        MockWebServer().use { server ->
            val (client, target) = server.connect()
            val forms = server.enqueueCapture("pending-forms-with-conditional")
            val invalid = server.enqueueCapture("form-rejects-string-for-integer")
            val valid = server.enqueueCapture("form-accepts-typed-answer")
            val detail = server.enqueueCapture("answered-form-detail")
            val cancel = server.enqueueCapture("form-cancel")
            val owner = "ses_android_interactions_owner"

            val pending = client.forms(target, owner).single()
            server.verify(forms)
            val note = pending.fields.single { it.key == "note" }
            assertFalse(note.visibleIn(emptyMap()))
            assertTrue(note.visibleIn(valid.answer()))
            assertEquals(FormFieldType.Integer, pending.fields.single { it.key == "count" }.type)

            val error = runCatching { client.replyForm(target, owner, pending.id, invalid.answer()) }.exceptionOrNull()
            assertEquals(400, (error as HttpException).code)
            server.verify(invalid)

            client.replyForm(target, owner, pending.id, valid.answer())
            server.verify(valid)
            val settled = client.form(target, owner, pending.id).state
            assertEquals(FormStatus.Answered, settled.status)
            assertEquals(valid.answer(), settled.answer)
            server.verify(detail)

            client.cancelForm(target, owner, "frm_android_cancelled")
            server.verify(cancel, path = cancel.string("path").substringBefore('?'))
        }
    }

    @Test fun replaysWrongSessionRejectionBeforeOwnerApproval() = runTest {
        MockWebServer().use { server ->
            val (client, target) = server.connect()
            val pending = server.enqueueCapture("owner-pending-permissions")
            val wrong = server.enqueueCapture("wrong-session-cannot-reply-to-permission")
            val ownerReply = server.enqueueCapture("owner-approves-and-saves-permission")
            val owner = "ses_android_interactions_owner"
            val other = "ses_android_interactions_other"

            val permission = client.permissions(target, owner).single()
            assertEquals(owner, permission.sessionID)
            assertEquals(listOf("/fixture/android-interactions/README.md"), permission.resources)
            assertEquals(permission.resources, permission.save)
            server.verify(pending)

            val error = runCatching {
                client.replyPermission(target, other, permission.id, PermissionDecision.Always)
            }.exceptionOrNull()
            assertEquals(404, (error as HttpException).code)
            server.verify(wrong)

            client.replyPermission(target, owner, permission.id, PermissionDecision.Always)
            server.verify(ownerReply)
        }
    }

    private fun JsonObject.answer() = getValue("request").jsonObject.getValue("answer").jsonObject

    private fun MockWebServer.connect(): Pair<V2DecisionClient, ServerRequestTarget> {
        val base = url("/").toString()
        val provider = object : BaseUrlProvider { override val baseUrl = base }
        val http = OkHttpClient()
        return V2DecisionClient(HttpTransport(http, http, provider)) to ServerRequestTarget(base, "fixture", Any())
    }

    private fun MockWebServer.enqueueCapture(name: String): JsonObject {
        val record = capture.getValue(name)
        val response = MockResponse().setResponseCode(record.getValue("status").jsonPrimitive.int)
        record.optionalString("mediaType")?.let { response.setHeader("Content-Type", it) }
        record.getValue("body").takeUnless { it == JsonNull }?.let { response.setBody(it.toString()) }
        enqueue(response)
        return record
    }

    private fun MockWebServer.verify(record: JsonObject, path: String = record.string("path")) {
        val request = takeRequest()
        assertEquals(record.string("method"), request.method)
        assertEquals(path, request.path)
        val body = request.body.readUtf8()
        val observed = if (body.isEmpty()) JsonNull else Opcode42Json.parseToJsonElement(body)
        assertEquals(record.getValue("request"), observed)
    }
}
