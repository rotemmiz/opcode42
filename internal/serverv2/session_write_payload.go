package serverv2

import (
	"bufio"
	"bytes"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"

	"github.com/santhosh-tekuri/jsonschema/v6"
	"github.com/santhosh-tekuri/jsonschema/v6/kind"

	"github.com/rotemmiz/opcode42/internal/session"
)

type createPayload struct {
	ID          *string          `json:"id"`
	ParentID    *string          `json:"parentID"`
	Title       *string          `json:"title"`
	Agent       *string          `json:"agent"`
	Model       *writeModel      `json:"model"`
	Location    *sessionLocation `json:"location"`
	Metadata    json.RawMessage  `json:"metadata"`
	Permissions json.RawMessage  `json:"permissions"`
}

type writeModel = session.V2ModelRef

type importPayload struct {
	Info     importInfo        `json:"info"`
	Messages []json.RawMessage `json:"messages"`
	Location *sessionLocation  `json:"location"`
}

type importInfo struct {
	ID          string          `json:"id"`
	ProjectID   string          `json:"projectID"`
	ParentID    *string         `json:"parentID"`
	Title       *string         `json:"title"`
	Agent       *string         `json:"agent"`
	Model       *writeModel     `json:"model"`
	Outcome     *string         `json:"outcome"`
	Cost        float64         `json:"cost"`
	Tokens      session.Tokens  `json:"tokens"`
	Time        importTime      `json:"time"`
	Location    sessionLocation `json:"location"`
	Metadata    json.RawMessage `json:"metadata"`
	Permissions json.RawMessage `json:"permissions"`
	Fork        json.RawMessage `json:"fork"`
	Revert      json.RawMessage `json:"revert"`
}

type importTime struct {
	Created  float64  `json:"created"`
	Updated  float64  `json:"updated"`
	Busy     *float64 `json:"busy"`
	Idle     *float64 `json:"idle"`
	Viewed   *float64 `json:"viewed"`
	Archived *float64 `json:"archived"`
}

//go:embed session_write_schema.json
var sessionWriteSchemaJSON []byte

const sessionWriteSchemaURL = "urn:opcode42:v2.4.5:session-write"

// DateTimeUtcFromMillis in the pinned Effect schema uses ECMAScript TimeClip.
// The bound applies before truncation. Both endpoints are valid.
const maxEpochMillis = 8640000000000000

var sessionWriteSchemas = sync.OnceValue(func() map[string]*jsonschema.Schema {
	doc, err := jsonschema.UnmarshalJSON(bytes.NewReader(sessionWriteSchemaJSON))
	if err != nil {
		panic(fmt.Errorf("parse embedded session write schema: %w", err))
	}
	compiler := jsonschema.NewCompiler()
	compiler.UseLoader(jsonschema.SchemeURLLoader{})
	if err := compiler.AddResource(sessionWriteSchemaURL, doc); err != nil {
		panic(fmt.Errorf("register embedded session write schema: %w", err))
	}
	return map[string]*jsonschema.Schema{
		"create":                compiler.MustCompile(sessionWriteSchemaURL + "#/$defs/create"),
		"fork":                  compiler.MustCompile(sessionWriteSchemaURL + "#/$defs/fork"),
		"import":                compiler.MustCompile(sessionWriteSchemaURL + "#/$defs/import"),
		"sessionMessage":        compiler.MustCompile(sessionWriteSchemaURL + "#/$defs/Session.Message.Info"),
		"selectAgent":           compiler.MustCompile(sessionWriteSchemaURL + "#/$defs/selectAgent"),
		"selectModel":           compiler.MustCompile(sessionWriteSchemaURL + "#/$defs/selectModel"),
		"viewSession":           compiler.MustCompile(sessionWriteSchemaURL + "#/$defs/viewSession"),
		"sessionMove":           compiler.MustCompile(sessionWriteSchemaURL + "#/$defs/sessionMove"),
		"sessionCompact":        compiler.MustCompile(sessionWriteSchemaURL + "#/$defs/sessionCompact"),
		"update":                compiler.MustCompile(sessionWriteSchemaURL + "#/$defs/update"),
		"command":               compiler.MustCompile(sessionWriteSchemaURL + "#/$defs/command"),
		"prompt":                compiler.MustCompile(sessionWriteSchemaURL + "#/$defs/prompt"),
		"generate":              compiler.MustCompile(sessionWriteSchemaURL + "#/$defs/generate"),
		"synthetic":             compiler.MustCompile(sessionWriteSchemaURL + "#/$defs/synthetic"),
		"sessionSkill":          compiler.MustCompile(sessionWriteSchemaURL + "#/$defs/sessionSkill"),
		"revertStage":           compiler.MustCompile(sessionWriteSchemaURL + "#/$defs/revertStage"),
		"projectUpdate":         compiler.MustCompile(sessionWriteSchemaURL + "#/$defs/projectUpdate"),
		"worktreeCreate":        compiler.MustCompile(sessionWriteSchemaURL + "#/$defs/worktreeCreate"),
		"worktreeRemove":        compiler.MustCompile(sessionWriteSchemaURL + "#/$defs/worktreeRemove"),
		"worktreeRefresh":       compiler.MustCompile(sessionWriteSchemaURL + "#/$defs/worktreeRefresh"),
		"delivery":              compiler.MustCompile(sessionWriteSchemaURL + "#/$defs/delivery"),
		"formCreate":            compiler.MustCompile(sessionWriteSchemaURL + "#/$defs/formCreate"),
		"formReply":             compiler.MustCompile(sessionWriteSchemaURL + "#/$defs/formReply"),
		"permissionCreate":      compiler.MustCompile(sessionWriteSchemaURL + "#/$defs/permissionCreate"),
		"permissionReply":       compiler.MustCompile(sessionWriteSchemaURL + "#/$defs/permissionReply"),
		"permissionSavedUpdate": compiler.MustCompile(sessionWriteSchemaURL + "#/$defs/permissionSavedUpdate"),
		"shellCreate":           compiler.MustCompile(sessionWriteSchemaURL + "#/$defs/shellCreate"),
		"sessionShell":          compiler.MustCompile(sessionWriteSchemaURL + "#/$defs/sessionShell"),
		"sessionEnvironment":    compiler.MustCompile(sessionWriteSchemaURL + "#/$defs/sessionEnvironment"),
		"ptyCreate":             compiler.MustCompile(sessionWriteSchemaURL + "#/$defs/ptyCreate"),
		"ptyUpdate":             compiler.MustCompile(sessionWriteSchemaURL + "#/$defs/ptyUpdate"),
		"persistentPTYCreate":   compiler.MustCompile(sessionWriteSchemaURL + "#/$defs/persistentPTYCreate"),
		"persistentPTYUpdate":   compiler.MustCompile(sessionWriteSchemaURL + "#/$defs/persistentPTYUpdate"),
		"mcpAdd":                compiler.MustCompile(sessionWriteSchemaURL + "#/$defs/mcpAdd"),
		"configPatch":           compiler.MustCompile(sessionWriteSchemaURL + "#/$defs/configPatch"),
		"filesystemWatch":       compiler.MustCompile(sessionWriteSchemaURL + "#/$defs/filesystemWatch"),
		"credentialCreate":      compiler.MustCompile(sessionWriteSchemaURL + "#/$defs/credentialCreate"),
		"credentialUpdate":      compiler.MustCompile(sessionWriteSchemaURL + "#/$defs/credentialUpdate"),
		"integrationKey":        compiler.MustCompile(sessionWriteSchemaURL + "#/$defs/integrationKey"),
		"integrationExternal":   compiler.MustCompile(sessionWriteSchemaURL + "#/$defs/integrationExternal"),
		"integrationCommand":    compiler.MustCompile(sessionWriteSchemaURL + "#/$defs/integrationCommand"),
		"oauthStart":            compiler.MustCompile(sessionWriteSchemaURL + "#/$defs/oauthStart"),
		"oauthComplete":         compiler.MustCompile(sessionWriteSchemaURL + "#/$defs/oauthComplete"),
		"oauthCredential":       compiler.MustCompile(sessionWriteSchemaURL + "#/$defs/Credential.OAuth"),
	}
})

func readCreatePayload(r *http.Request) (createPayload, *invalidRequestError) {
	var result createPayload
	value, err := readSessionWritePayload(r, "create")
	if err != nil {
		var invalid *invalidRequestError
		if errors.As(err, &invalid) {
			return result, invalid
		}
		return result, invalidSessionPayload("", "Expected a valid JSON body")
	}
	invalid := decodeSessionWritePayload(value, &result)
	return result, invalid
}

func readImportPayload(r *http.Request) (importPayload, *invalidRequestError, error) {
	return decodeImportPayload(r.Body)
}

func decodeImportPayload(body io.Reader) (importPayload, *invalidRequestError, error) {
	var result importPayload
	value, err := readSessionWriteBody(body, "import")
	if err != nil {
		var invalid *invalidRequestError
		if errors.As(err, &invalid) {
			return result, invalid, nil
		}
		return result, nil, err
	}
	invalid := decodeSessionWritePayload(value, &result)
	return result, invalid, nil
}

func readSessionWritePayload(r *http.Request, operation string) (map[string]any, error) {
	return readSessionWriteBody(r.Body, operation)
}

func readSessionWriteBody(body io.Reader, operation string) (map[string]any, error) {
	missing := "Expected object"
	if operation == "configPatch" {
		missing = "Expected Config.Patch"
	}
	if body == nil {
		return nil, invalidSessionPayload("", missing)
	}
	reader := bufio.NewReader(body)
	if _, err := reader.Peek(1); err == io.EOF {
		return nil, invalidSessionPayload("", missing)
	} else if err != nil {
		return nil, invalidSessionPayload("", "Expected a valid JSON body")
	}
	var importWire bytes.Buffer
	var input io.Reader = reader
	if operation == "import" {
		input = io.TeeReader(input, &importWire)
	}
	value, err := jsonschema.UnmarshalJSON(input)
	if err != nil {
		return nil, invalidSessionPayload("", "Expected a valid JSON body")
	}
	if operation == "import" {
		if object, ok := value.(map[string]any); ok {
			if messages, ok := object["messages"].([]any); ok {
				for _, message := range messages {
					normalizeImportedMessage(message)
				}
			}
		}
	}
	projected, err := decodeSessionWriteValue(sessionWriteSchemas()[operation], value, "")
	if err != nil {
		return nil, err
	}
	result := projected.(map[string]any)
	if operation == "import" {
		if err := retainImportedToolInput(result, importWire.Bytes()); err != nil {
			return nil, err
		}
	}
	if operation == "persistentPTYUpdate" {
		// A present null title clears the override; omission leaves it alone.
		if title, present := value.(map[string]any)["title"]; present && title == nil {
			result["title"] = nil
		}
	}
	if operation == "configPatch" {
		raw := value.(map[string]any)
		if shell, present := raw["shell"]; present && shell == nil {
			result["shell"] = nil
		}
		if title := configTitle(raw); title != nil {
			if model, present := title["model"]; present && model == nil {
				configTitle(result)["model"] = nil
			}
		}
	}
	return result, nil
}

func decodeSessionWritePayload(value map[string]any, result any) *invalidRequestError {
	encoded, err := json.Marshal(value)
	if err == nil {
		err = json.Unmarshal(encoded, result)
	}
	if err != nil {
		return invalidSessionPayload("", "Expected a valid JSON body")
	}
	return nil
}

// Effect structs discard unknown keys on decode. Keep that behavior while
// validating the known fields against the pinned public schema.
func decodeSessionWriteValue(schema *jsonschema.Schema, value any, path string) (any, error) {
	schema = dereferenceWriteSchema(schema)
	if len(schema.AnyOf) > 0 {
		return decodeSessionWriteUnion(schema, value, path)
	}
	switch value := value.(type) {
	case map[string]any:
		if writeSchemaExpectation(schema) == "Form.Answer" {
			return decodeFormAnswer(schema, value, path)
		}
		if schema.AdditionalProperties == false {
			projected := make(map[string]any)
			for field := range strings.SplitSeq(schema.Comment, ",") {
				raw, present := value[field]
				if !present {
					if slices.Contains(schema.Required, field) {
						return nil, invalidSessionPayload(writePropertyPath(path, field), "Missing key")
					}
					continue
				}
				decoded, err := decodeSessionWriteValue(schema.Properties[field], raw, writePropertyPath(path, field))
				if err != nil {
					return nil, err
				}
				if decoded != nil || slices.Contains(schema.Required, field) {
					projected[field] = decoded
				}
			}
			if err := schema.Validate(projected); err != nil {
				return nil, sessionWriteValidationError(schema, path, err)
			}
			return projected, nil
		}
		if items, ok := schema.AdditionalProperties.(*jsonschema.Schema); ok && len(schema.Properties) == 0 {
			for _, key := range slices.Sorted(maps.Keys(value)) {
				if err := validateSessionWriteValue(items, value[key], writePropertyPath(path, key)); err != nil {
					return nil, err
				}
			}
		}
	case []any:
		if len(value) < len(schema.PrefixItems) && schema.MinItems != nil && len(value) < *schema.MinItems {
			return nil, invalidSessionPayload(path+"["+strconv.Itoa(len(value))+"]", "Missing key")
		}
		for i, item := range value {
			itemSchema := schema.Items2020
			if i < len(schema.PrefixItems) {
				itemSchema = schema.PrefixItems[i]
			}
			if itemSchema == nil {
				break
			}
			decoded, err := decodeSessionWriteValue(itemSchema, item, path+"["+strconv.Itoa(i)+"]")
			if err != nil {
				return nil, err
			}
			value[i] = decoded
		}
	case json.Number:
		number, err := value.Float64()
		if err != nil {
			return nil, invalidSessionPayload(path, "Expected a finite number")
		}
		// Effect decodes JSON numbers as IEEE 754 binary64. Do the same before
		// checking bounds and integer constraints.
		if err := validateSessionWriteValue(schema, number, path); err != nil {
			return nil, err
		}
		if schema.Comment == "DateTimeUtcFromMillis" {
			if number < -maxEpochMillis || number > maxEpochMillis {
				return nil, fmt.Errorf("transcript timestamp at %s is outside the representable datetime range", path)
			}
			number = float64(int64(number))
		}
		return number, nil
	}
	return value, validateSessionWriteValue(schema, value, path)
}

func validateSessionWriteValue(schema *jsonschema.Schema, value any, path string) error {
	if err := schema.Validate(value); err != nil {
		return sessionWriteValidationError(schema, path, err)
	}
	return nil
}

func decodeSessionWriteUnion(schema *jsonschema.Schema, value any, path string) (any, error) {
	if len(schema.AnyOf) == 2 && writeSchemaType(schema.AnyOf[1]) == "null" {
		if value == nil {
			return nil, nil
		}
		branch := dereferenceWriteSchema(schema.AnyOf[0])
		if writeSchemaType(branch) == writeValueType(value) {
			return decodeSessionWriteValue(branch, value, path)
		}
		return nil, invalidSessionPayload(path, "Expected "+writeSchemaExpectation(branch)+" | null")
	}

	if object, ok := value.(map[string]any); ok {
		// Public object unions discriminate by type, then by status for the tool
		// states and the compaction variants.
		branches := schema.AnyOf
		for _, key := range []string{"type", "status"} {
			matching := matchWriteUnionBranches(branches, key, object[key])
			if matching == nil {
				continue
			}
			switch len(matching) {
			case 1:
				return decodeSessionWriteValue(matching[0], value, path)
			case 0:
				if _, present := object[key]; !present && key == "status" && writeSchemaExpectation(schema) == "Session.Message.Compaction" {
					return nil, errorsFromWriteUnionBranches(branches, value, path)
				}
				return nil, invalidSessionPayload(path, "Expected "+writeSchemaExpectation(schema))
			}
			branches = matching
		}
	}
	for _, branch := range schema.AnyOf {
		if _, array := value.([]any); array && writeSchemaExpectation(schema) == "Form.Value" && writeSchemaType(branch) == "array" {
			return decodeSessionWriteValue(branch, value, path)
		}
		if branch.Validate(value) == nil {
			return decodeSessionWriteValue(branch, value, path)
		}
	}
	return nil, invalidSessionPayload(path, "Expected "+writeSchemaExpectation(schema))
}

// A key is a discriminator only when every branch declares a literal for it.
func matchWriteUnionBranches(branches []*jsonschema.Schema, key string, value any) []*jsonschema.Schema {
	matching := make([]*jsonschema.Schema, 0, 1)
	for _, branch := range branches {
		declared, matches := writeSchemaTagMatch(branch, key, value)
		if !declared {
			return nil
		}
		if matches {
			matching = append(matching, branch)
		}
	}
	return matching
}

func writeSchemaTagMatch(schema *jsonschema.Schema, key string, value any) (declared, matches bool) {
	schema = dereferenceWriteSchema(schema)
	if len(schema.AnyOf) > 0 {
		matching := matchWriteUnionBranches(schema.AnyOf, key, value)
		return matching != nil, len(matching) > 0
	}
	tag := schema.Properties[key]
	if tag == nil {
		return false, false
	}
	tag = dereferenceWriteSchema(tag)
	if tag.Enum == nil || len(tag.Enum.Values) != 1 {
		return false, false
	}
	return true, tag.Enum.Values[0] == value
}

func errorsFromWriteUnionBranches(branches []*jsonschema.Schema, value any, path string) error {
	messages := make([]string, 0, len(branches))
	for _, branch := range branches {
		_, err := decodeSessionWriteValue(branch, value, path)
		if err != nil {
			var invalid *invalidRequestError
			if !errors.As(err, &invalid) {
				return err
			}
			messages = append(messages, invalid.Message)
		}
	}
	return invalidSessionPayload("", strings.Join(messages, "\n"))
}

func dereferenceWriteSchema(schema *jsonschema.Schema) *jsonschema.Schema {
	for schema.Ref != nil {
		schema = schema.Ref
	}
	return schema
}

func writeSchemaType(schema *jsonschema.Schema) string {
	if schema.Types != nil {
		return strings.Join(schema.Types.ToStrings(), " | ")
	}
	return ""
}

func writeValueType(value any) string {
	switch value.(type) {
	case map[string]any:
		return "object"
	case []any:
		return "array"
	case string:
		return "string"
	case json.Number:
		return "number"
	case bool:
		return "boolean"
	default:
		return "null"
	}
}

func writeSchemaExpectation(schema *jsonschema.Schema) string {
	if schema.Title != "" {
		return schema.Title
	}
	if _, name, ok := strings.Cut(schema.Location, "#/$defs/"); ok &&
		!strings.Contains(name, "/") && name != "create" && name != "import" && name != "update" && name != "fork" {
		return name
	}
	if schema.Enum != nil {
		values := make([]string, 0, len(schema.Enum.Values))
		for _, value := range schema.Enum.Values {
			encoded, _ := json.Marshal(value)
			values = append(values, string(encoded))
		}
		return strings.Join(values, " | ")
	}
	if len(schema.AnyOf) > 0 {
		expected := make([]string, 0, len(schema.AnyOf))
		for _, branch := range schema.AnyOf {
			branch = dereferenceWriteSchema(branch)
			if tag := branch.Properties["type"]; tag != nil {
				expected = append(expected, `{ readonly "type": `+writeSchemaExpectation(tag)+", ... }")
			} else if tag := branch.Properties["status"]; tag != nil {
				expected = append(expected, `{ readonly "status": `+writeSchemaExpectation(tag)+", ... }")
			} else {
				expected = append(expected, writeSchemaExpectation(branch))
			}
		}
		return strings.Join(expected, " | ")
	}
	return writeSchemaType(schema)
}

func sessionWriteValidationError(schema *jsonschema.Schema, path string, err error) *invalidRequestError {
	var validation *jsonschema.ValidationError
	if errors.As(err, &validation) && len(validation.Causes) == 1 {
		switch issue := validation.Causes[0].ErrorKind.(type) {
		case *kind.Pattern:
			switch issue.Want {
			case "^ses", "^msg_", "^sh_", "^frm_":
				return invalidSessionPayload(path, "Expected a string starting with "+strconv.Quote(strings.TrimPrefix(issue.Want, "^")))
			default:
				return invalidSessionPayload(path, "Expected a string matching the RegExp "+issue.Want)
			}
		case *kind.Type:
			if issue.Got == "number" && slices.Contains(issue.Want, "integer") {
				return invalidSessionPayload(path, "Expected an integer")
			}
		case *kind.Minimum:
			return invalidSessionPayload(path, "Expected a value greater than or equal to "+issue.Want.RatString())
		case *kind.ExclusiveMinimum:
			return invalidSessionPayload(path, "Expected a value greater than "+issue.Want.RatString())
		case *kind.Maximum:
			return invalidSessionPayload(path, "Expected a value less than or equal to "+issue.Want.RatString())
		}
	}
	return invalidSessionPayload(path, "Expected "+writeSchemaExpectation(schema))
}

func writePropertyPath(path, field string) string {
	return path + "[" + strconv.Quote(field) + "]"
}

func (e *invalidRequestError) Error() string {
	return e.Message
}

func invalidSessionPayload(path, reason string) *invalidRequestError {
	if path != "" {
		reason += "\n  at " + path
	}
	return &invalidRequestError{
		apiError: apiError{Tag: "InvalidRequestError", Message: reason},
		Kind:     "Payload",
	}
}
