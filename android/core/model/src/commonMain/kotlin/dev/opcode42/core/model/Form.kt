package dev.opcode42.core.model

import kotlinx.serialization.SerialName
import kotlinx.serialization.Serializable
import kotlinx.serialization.json.JsonArray
import kotlinx.serialization.json.JsonElement
import kotlinx.serialization.json.JsonNull
import kotlinx.serialization.json.JsonObject
import kotlinx.serialization.json.JsonPrimitive
import kotlinx.serialization.json.booleanOrNull
import kotlinx.serialization.json.doubleOrNull

@Serializable
data class FormInfo(
    val id: String,
    val sessionID: String,
    val title: String,
    val fields: List<FormField>,
)

@Serializable
data class FormDetail(
    val id: String,
    val sessionID: String,
    val title: String,
    val fields: List<FormField>,
    val state: FormState,
)

@Serializable
data class FormState(
    val status: FormStatus,
    val answer: JsonObject? = null,
    val message: String? = null,
)

@Serializable
enum class FormStatus {
    @SerialName("pending") Pending,
    @SerialName("answered") Answered,
    @SerialName("cancelled") Cancelled,
}

@Serializable
enum class FormFieldType {
    @SerialName("string") StringValue,
    @SerialName("number") Number,
    @SerialName("integer") Integer,
    @SerialName("boolean") BooleanValue,
    @SerialName("multiselect") MultiSelect,
    @SerialName("external") External,
}

@Serializable
data class FormField(
    val key: String,
    val type: FormFieldType,
    val title: String? = null,
    val description: String? = null,
    val placeholder: String? = null,
    val required: Boolean = false,
    val hidden: Boolean = false,
    @SerialName("when") val conditions: List<FormCondition> = emptyList(),
    @SerialName("default") val defaultValue: JsonElement? = null,
    val options: List<FormOption> = emptyList(),
    val custom: Boolean = false,
    val minimum: JsonPrimitive? = null,
    val maximum: JsonPrimitive? = null,
    val minLength: Long? = null,
    val maxLength: Long? = null,
    val minItems: Long? = null,
    val maxItems: Long? = null,
    val format: String? = null,
    val url: String? = null,
) {
    val label: String get() = title?.takeIf { it.isNotBlank() } ?: key

    fun visibleIn(answers: Map<String, JsonElement>): Boolean =
        !hidden && conditions.all { it.matches(answers[it.key]) }
}

@Serializable
data class FormCondition(val key: String, val op: FormOperator, val value: JsonPrimitive) {
    fun matches(answer: JsonElement?): Boolean {
        val equal = when (answer) {
            null, JsonNull -> return false
            is JsonPrimitive -> value.equalTo(answer)
            is JsonArray -> answer.any { it is JsonPrimitive && value.equalTo(it) }
            else -> return false
        }
        return if (op == FormOperator.Equal) equal else !equal
    }

    private fun JsonPrimitive.equalTo(other: JsonPrimitive): Boolean = when {
        isString != other.isString -> false
        isString -> content == other.content
        booleanOrNull != null -> booleanOrNull == other.booleanOrNull
        doubleOrNull != null -> doubleOrNull == other.doubleOrNull
        else -> this == other
    }
}

@Serializable
enum class FormOperator {
    @SerialName("eq") Equal,
    @SerialName("neq") NotEqual,
}

@Serializable
data class FormOption(val value: String, val label: String, val description: String? = null)
