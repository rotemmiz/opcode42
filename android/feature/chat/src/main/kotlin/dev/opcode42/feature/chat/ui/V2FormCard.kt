package dev.opcode42.feature.chat.ui

import androidx.compose.foundation.layout.Arrangement
import androidx.compose.foundation.layout.Column
import androidx.compose.foundation.layout.Row
import androidx.compose.foundation.layout.fillMaxWidth
import androidx.compose.foundation.layout.padding
import androidx.compose.foundation.layout.size
import androidx.compose.foundation.selection.selectable
import androidx.compose.foundation.selection.selectableGroup
import androidx.compose.foundation.selection.toggleable
import androidx.compose.foundation.text.KeyboardOptions
import androidx.compose.material.icons.Icons
import androidx.compose.material.icons.automirrored.filled.HelpOutline
import androidx.compose.material3.Button
import androidx.compose.material3.Checkbox
import androidx.compose.material3.Icon
import androidx.compose.material3.MaterialTheme
import androidx.compose.material3.OutlinedButton
import androidx.compose.material3.OutlinedTextField
import androidx.compose.material3.RadioButton
import androidx.compose.material3.Text
import androidx.compose.material3.TextButton
import androidx.compose.runtime.Composable
import androidx.compose.runtime.getValue
import androidx.compose.runtime.key
import androidx.compose.runtime.mutableStateMapOf
import androidx.compose.runtime.mutableStateOf
import androidx.compose.runtime.remember
import androidx.compose.runtime.setValue
import androidx.compose.ui.Alignment
import androidx.compose.ui.Modifier
import androidx.compose.ui.platform.LocalContext
import androidx.compose.ui.platform.LocalUriHandler
import androidx.compose.ui.platform.testTag
import androidx.compose.ui.semantics.Role
import androidx.compose.ui.text.input.KeyboardType
import androidx.compose.ui.text.style.TextOverflow
import androidx.compose.ui.unit.dp
import androidx.compose.ui.unit.sp
import dev.opcode42.core.design.theme.HeaderPurple
import dev.opcode42.core.design.theme.OnSurfaceVariant
import dev.opcode42.core.design.theme.Opcode42Mono
import dev.opcode42.core.model.FormField
import dev.opcode42.core.model.FormFieldType
import dev.opcode42.core.model.FormInfo
import java.net.URI
import android.content.ClipData
import android.content.ClipboardManager
import kotlinx.serialization.json.JsonArray
import kotlinx.serialization.json.JsonElement
import kotlinx.serialization.json.JsonObject
import kotlinx.serialization.json.JsonPrimitive
import kotlinx.serialization.json.booleanOrNull
import kotlinx.serialization.json.doubleOrNull

@Composable
fun V2FormCard(
    form: FormInfo,
    onReply: (JsonObject) -> Unit,
    onCancel: () -> Unit,
    isReplying: Boolean,
    modifier: Modifier = Modifier,
) {
    var expanded by remember(form.sessionID, form.id) { mutableStateOf(true) }
    var submitted by remember(form.sessionID, form.id) { mutableStateOf(false) }
    val inputs = remember(form.sessionID, form.id) {
        mutableStateMapOf<String, JsonElement>().apply {
            form.fields.forEach { field -> field.defaultValue?.let { put(field.key, it) } }
        }
    }
    val customModes = remember(form.sessionID, form.id) { mutableStateMapOf<String, Boolean>() }
    val customTexts = remember(form.sessionID, form.id) { mutableStateMapOf<String, String>() }
    val answer = collectFormAnswer(form.fields, inputs, customTexts)

    CollapsibleToolCard(
        expanded = expanded,
        onToggle = { expanded = !expanded },
        modifier = modifier.fillMaxWidth().testTag("form-card:${form.id}"),
        leading = {
            Icon(
                Icons.AutoMirrored.Filled.HelpOutline,
                contentDescription = null,
                tint = HeaderPurple,
                modifier = Modifier.size(16.dp),
            )
        },
        title = {
            Text(
                text = form.title.ifBlank { "Form" },
                color = HeaderPurple,
                fontFamily = Opcode42Mono,
                fontSize = 13.sp,
                maxLines = 1,
                overflow = TextOverflow.Ellipsis,
                modifier = Modifier.weight(1f),
            )
        },
    ) {
        Column(
            modifier = Modifier.padding(12.dp),
            verticalArrangement = Arrangement.spacedBy(12.dp),
        ) {
            answer.visible.forEach { field ->
                key(field.key) {
                    val value = inputs[field.key]
                    val customText = customTexts[field.key].orEmpty()
                    val customMode = customModes[field.key] ?: (
                        value is JsonPrimitive && field.options.none { it.value == value.content }
                    )
                    V2FormField(
                        field = field,
                        value = value,
                        enabled = !isReplying,
                        customMode = customMode,
                        customText = customText,
                        error = answer.errors[field.key].takeIf { submitted },
                        updateValue = {
                            if (it != null) inputs[field.key] = it else inputs.remove(field.key)
                        },
                        setCustomMode = { customModes[field.key] = it },
                        setCustomText = { customTexts[field.key] = it },
                    )
                }
            }
            if (submitted && answer.errors.keys.any { key -> answer.visible.none { it.key == key } }) {
                FormFieldError("This form needs a hidden value. Cancel to return to the conversation.")
            }
            Row(Modifier.fillMaxWidth(), horizontalArrangement = Arrangement.spacedBy(12.dp)) {
                OutlinedButton(
                    onClick = onCancel,
                    enabled = !isReplying,
                    modifier = Modifier.weight(1f).testTag("form-cancel"),
                ) { Text("Cancel") }
                Button(
                    onClick = {
                        submitted = true
                        if (answer.errors.isEmpty()) onReply(answer.values)
                    },
                    enabled = !isReplying,
                    modifier = Modifier.weight(1f).testTag("form-submit"),
                ) { Text(if (isReplying) "Sending…" else "Submit") }
            }
        }
    }
}

private data class FormAnswer(
    val visible: List<FormField>,
    val values: JsonObject,
    val errors: Map<String, String>,
)

private fun collectFormAnswer(
    fields: List<FormField>,
    inputs: Map<String, JsonElement>,
    customTexts: Map<String, String>,
): FormAnswer {
    val visible = mutableListOf<FormField>()
    val values = mutableMapOf<String, JsonElement>()
    val errors = mutableMapOf<String, String>()
    // Conditions reference earlier fields. Omit inactive answers here so a hidden branch
    // cannot continue to activate another field through a saved, but now inactive, value.
    for (field in fields) {
        if (!field.conditions.all { it.matches(values[it.key]) }) continue
        if (!field.hidden) visible.add(field)
        val input = inputs[field.key]
        val customText = customTexts[field.key]?.trim().orEmpty()
        val value = when (field.type) {
            FormFieldType.Number, FormFieldType.Integer -> formNumber(input, field.type)
            FormFieldType.MultiSelect -> if (customText.isEmpty()) {
                input
            } else {
                JsonArray(((input as? JsonArray).orEmpty() + JsonPrimitive(customText)).distinct())
            }
            else -> input
        }
        if (value != null) values[field.key] = value
        val error = fieldError(field, value, input != null)
        if (error != null) errors[field.key] = error
    }
    return FormAnswer(visible, JsonObject(values), errors)
}

private fun formNumber(input: JsonElement?, type: FormFieldType): JsonPrimitive? {
    val text = (input as? JsonPrimitive)?.content ?: return null
    val number = text.trim().toBigDecimalOrNull() ?: return null
    if (!number.toDouble().isFinite()) return null
    if (type == FormFieldType.Number) return JsonPrimitive(number)
    val integer = number.stripTrailingZeros()
    return if (integer.scale() <= 0) JsonPrimitive(integer.toBigIntegerExact()) else null
}

private fun fieldError(field: FormField, value: JsonElement?, hasInput: Boolean): String? {
    if (field.type == FormFieldType.External) {
        return if (value == JsonPrimitive(true)) null else "Acknowledge this step to continue."
    }
    if (value == null) {
        return when {
            hasInput && field.type == FormFieldType.Integer -> "Enter a whole number."
            hasInput && field.type == FormFieldType.Number -> "Enter a number."
            field.required -> "Required"
            else -> null
        }
    }
    return when (field.type) {
        FormFieldType.StringValue -> {
            val text = (value as? JsonPrimitive)?.takeIf { it.isString }?.content.orEmpty()
            val length = text.length.toLong()
            val min = field.minLength
            val max = field.maxLength
            when {
                field.required && text.isEmpty() -> "Required"
                min != null && length < min -> "Enter at least $min characters."
                max != null && length > max -> "Enter at most $max characters."
                else -> null
            }
        }
        FormFieldType.Number, FormFieldType.Integer -> {
            val number = (value as? JsonPrimitive)?.doubleOrNull ?: return "Enter a number."
            val min = field.minimum?.doubleOrNull
            val max = field.maximum?.doubleOrNull
            when {
                min != null && number < min -> "Enter a value of at least ${field.minimum?.content}."
                max != null && number > max -> "Enter a value of at most ${field.maximum?.content}."
                else -> null
            }
        }
        FormFieldType.MultiSelect -> {
            val size = (value as? JsonArray)?.size?.toLong() ?: 0L
            val min = field.minItems
            val max = field.maxItems
            when {
                field.required && size == 0L -> "Select or enter a value."
                min != null && size < min -> "Choose at least $min values."
                max != null && size > max -> "Choose at most $max values."
                else -> null
            }
        }
        else -> null
    }
}

@Composable
private fun V2FormField(
    field: FormField,
    value: JsonElement?,
    enabled: Boolean,
    customMode: Boolean,
    customText: String,
    error: String?,
    updateValue: (JsonElement?) -> Unit,
    setCustomMode: (Boolean) -> Unit,
    setCustomText: (String) -> Unit,
) {
    val text = (value as? JsonPrimitive)?.content.orEmpty()
    val isTextEntry = field.type == FormFieldType.Number || field.type == FormFieldType.Integer ||
        (field.type == FormFieldType.StringValue && field.options.isEmpty())
    Column(verticalArrangement = Arrangement.spacedBy(4.dp)) {
        if (!isTextEntry) Text(field.label, style = MaterialTheme.typography.bodyLarge)
        field.description?.takeIf { it.isNotBlank() }?.let {
            Text(it, style = MaterialTheme.typography.bodySmall, color = OnSurfaceVariant)
        }
        when (field.type) {
            FormFieldType.StringValue -> if (field.options.isEmpty()) {
                FormTextField(field, text, field.label, enabled, error, "form-field:${field.key}") {
                    updateValue(it.takeIf(String::isNotEmpty)?.let { raw -> JsonPrimitive(raw) })
                }
            } else {
                Column(Modifier.selectableGroup()) {
                    field.options.forEach { option ->
                        FormOptionRow(
                            option.label, option.description, "form-option:${field.key}:${option.value}",
                            !customMode && text == option.value && value != null, enabled,
                        ) {
                            setCustomMode(false)
                            updateValue(JsonPrimitive(option.value))
                        }
                    }
                    if (field.custom) {
                        FormOptionRow("Custom value", null, "form-custom-toggle:${field.key}", customMode, enabled) {
                            if (!customMode) updateValue(null)
                            setCustomMode(true)
                        }
                    }
                }
                if (field.custom && customMode) {
                    FormTextField(field, text, "Custom value", enabled, error, "form-custom:${field.key}") {
                        updateValue(it.takeIf(String::isNotEmpty)?.let { raw -> JsonPrimitive(raw) })
                    }
                }
            }
            FormFieldType.Number, FormFieldType.Integer ->
                FormTextField(field, text, field.label, enabled, error, "form-field:${field.key}") {
                    updateValue(it.takeIf(String::isNotBlank)?.let { raw -> JsonPrimitive(raw) })
                }
            FormFieldType.BooleanValue -> {
                val boolean = (value as? JsonPrimitive)?.takeUnless { it.isString }?.booleanOrNull
                Column(Modifier.selectableGroup()) {
                    FormOptionRow("Yes", null, "form-option:${field.key}:true", boolean == true, enabled) {
                        updateValue(JsonPrimitive(true))
                    }
                    FormOptionRow("No", null, "form-option:${field.key}:false", boolean == false, enabled) {
                        updateValue(JsonPrimitive(false))
                    }
                }
            }
            FormFieldType.MultiSelect -> FormMultiSelect(
                field, value as? JsonArray, enabled, customText, setCustomText, updateValue,
            )
            FormFieldType.External -> FormExternal(
                field, value == JsonPrimitive(true), enabled,
            ) { checked -> updateValue(if (checked) JsonPrimitive(true) else null) }
        }
        if (error != null) FormFieldError(error)
    }
}

@Composable
private fun FormTextField(
    field: FormField,
    text: String,
    label: String,
    enabled: Boolean,
    error: String?,
    tag: String,
    onTextChange: (String) -> Unit,
) {
    val keyboard = when {
        field.format == "email" -> KeyboardType.Email
        field.format == "uri" -> KeyboardType.Uri
        (field.type == FormFieldType.Number || field.type == FormFieldType.Integer) &&
            (field.minimum?.doubleOrNull ?: -1.0) >= 0 -> KeyboardType.Decimal
        else -> KeyboardType.Text
    }
    OutlinedTextField(
        value = text,
        onValueChange = onTextChange,
        label = { Text(label) },
        placeholder = { field.placeholder?.let { Text(it) } },
        keyboardOptions = KeyboardOptions(keyboardType = keyboard),
        enabled = enabled,
        isError = error != null,
        singleLine = true,
        modifier = Modifier.fillMaxWidth().testTag(tag),
    )
}

@Composable
private fun FormMultiSelect(
    field: FormField,
    value: JsonArray?,
    enabled: Boolean,
    customText: String,
    setCustomText: (String) -> Unit,
    updateValue: (JsonElement?) -> Unit,
) {
    val selected = value.orEmpty()
    val declared = field.options.map { JsonPrimitive(it.value) }.toSet()
    for (option in field.options) {
        val item = JsonPrimitive(option.value)
        FormOptionRow(
            option.label, option.description, "form-option:${field.key}:${option.value}",
            item in selected, enabled, multiple = true,
        ) {
            updateValue(JsonArray(if (item in selected) selected - item else selected + item))
        }
    }
    for (item in selected.filterNot { it in declared }.filterIsInstance<JsonPrimitive>()) {
        FormOptionRow(
            item.content, null, "form-option:${field.key}:${item.content}", true, enabled, multiple = true,
        ) { updateValue(JsonArray(selected - item)) }
    }
    if (field.custom) {
        FormTextField(field, customText, "Custom value", enabled, null, "form-custom:${field.key}", setCustomText)
        val text = customText.trim()
        TextButton(
            onClick = {
                updateValue(JsonArray((selected + JsonPrimitive(text)).distinct()))
                setCustomText("")
            },
            enabled = enabled && text.isNotEmpty(),
        ) { Text("Add custom value") }
    }
    if (!field.required) {
        TextButton(
            onClick = {
                updateValue(null)
                setCustomText("")
            },
            enabled = enabled && (value != null || customText.isNotEmpty()),
            modifier = Modifier.testTag("form-clear:${field.key}"),
        ) { Text("Clear answer") }
    }
}

@Composable
private fun FormExternal(
    field: FormField,
    acknowledged: Boolean,
    enabled: Boolean,
    setAcknowledged: (Boolean) -> Unit,
) {
    val uri = remember(field.url) {
        val parsed = field.url?.let { runCatching { URI(it) }.getOrNull() }
        parsed?.takeIf {
            it.scheme?.lowercase() in setOf("http", "https") && it.host != null && it.rawUserInfo == null
        }
    }
    if (uri == null) {
        FormFieldError("This link is unavailable.")
        return
    }
    val uriHandler = LocalUriHandler.current
    val context = LocalContext.current
    var visited by remember(uri) { mutableStateOf(false) }
    var openFailed by remember(uri) { mutableStateOf(false) }
    Row {
        TextButton(
            onClick = {
                openFailed = runCatching { uriHandler.openUri(uri.toString()) }.isFailure
                if (!openFailed) visited = true
            },
            enabled = enabled,
            modifier = Modifier.testTag("form-link:${field.key}"),
        ) { Text("Open ${uri.host}") }
        TextButton(
            onClick = {
                context.getSystemService(ClipboardManager::class.java)?.let { clipboard ->
                    clipboard.setPrimaryClip(ClipData.newPlainText("Form link", uri.toString()))
                    visited = true
                }
            },
            enabled = enabled,
            modifier = Modifier.testTag("form-copy:${field.key}"),
        ) { Text("Copy link") }
    }
    if (openFailed) FormFieldError("Couldn't open the link.")
    FormOptionRow(
        "I completed this step", null, "form-option:${field.key}:true",
        acknowledged, enabled && (visited || acknowledged), multiple = true,
    ) { setAcknowledged(!acknowledged) }
}

@Composable
private fun FormOptionRow(
    label: String,
    description: String?,
    tag: String,
    selected: Boolean,
    enabled: Boolean,
    multiple: Boolean = false,
    onClick: () -> Unit,
) {
    val inputRole = if (multiple) {
        Modifier.toggleable(selected, enabled = enabled, role = Role.Checkbox, onValueChange = { onClick() })
    } else {
        Modifier.selectable(selected, enabled = enabled, role = Role.RadioButton, onClick = onClick)
    }
    Row(
        verticalAlignment = Alignment.CenterVertically,
        modifier = Modifier.fillMaxWidth().then(inputRole).testTag(tag),
    ) {
        if (multiple) Checkbox(selected, onCheckedChange = null, enabled = enabled)
        else RadioButton(selected, onClick = null, enabled = enabled)
        Column(Modifier.padding(start = 8.dp, top = 8.dp, bottom = 8.dp)) {
            Text(label, style = MaterialTheme.typography.bodyMedium)
            if (!description.isNullOrBlank()) {
                Text(description, style = MaterialTheme.typography.bodySmall, color = OnSurfaceVariant)
            }
        }
    }
}

@Composable
private fun FormFieldError(message: String) {
    Text(message, color = MaterialTheme.colorScheme.error, style = MaterialTheme.typography.bodySmall)
}
