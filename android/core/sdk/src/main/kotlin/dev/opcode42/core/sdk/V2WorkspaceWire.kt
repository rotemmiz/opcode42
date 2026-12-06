package dev.opcode42.core.sdk

import dev.opcode42.core.model.SnapshotFileDiff
import kotlinx.serialization.SerializationException
import kotlinx.serialization.json.JsonElement
import kotlinx.serialization.json.booleanOrNull
import kotlinx.serialization.json.int
import kotlinx.serialization.json.jsonArray
import kotlinx.serialization.json.jsonObject
import kotlinx.serialization.json.jsonPrimitive

/** Ranked filesystem result relative to the server-resolved location. */
data class V2FileEntry(val path: String, val type: V2FileType, val directory: String)

enum class V2FileType(internal val wire: String) {
    File("file"),
    Directory("directory"),
}

enum class V2VcsDiffMode(internal val wire: String) {
    Working("working"),
    Branch("branch"),
    Committed("committed"),
}

enum class V2Untracked(internal val wire: String) {
    Files("files"),
    Folders("folders"),
}

internal fun JsonElement.decodeV2Files(): List<V2FileEntry> {
    val envelope = jsonObject
    val directory = envelope.getValue("location").jsonObject.string("directory")
    return envelope.getValue("data").jsonArray.map { item ->
        val entry = item.jsonObject
        val type = entry.string("type")
        val kind = V2FileType.entries.firstOrNull { it.wire == type }
            ?: throw SerializationException("Unknown V2 filesystem entry type")
        V2FileEntry(entry.string("path"), kind, directory)
    }
}

internal fun JsonElement.decodeV2Diffs(includePatch: Boolean): List<SnapshotFileDiff> =
    jsonObject.getValue("data").jsonArray.map { item ->
        val diff = item.jsonObject
        SnapshotFileDiff(
            file = diff.string("file"),
            patch = if (includePatch) diff.string("patch") else null,
            additions = diff.getValue("additions").jsonPrimitive.int,
            deletions = diff.getValue("deletions").jsonPrimitive.int,
            status = diff.string("status"),
            more = diff["more"]?.jsonPrimitive?.booleanOrNull == true,
        )
    }
