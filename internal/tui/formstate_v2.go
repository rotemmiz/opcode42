package tui

import (
	"bytes"
	"encoding/json"
	"fmt"
	"math"
	"math/big"
	"net/mail"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf16"

	openv2 "github.com/rotemmiz/opcode42/sdk/go/v2"
)

// formStateV2 owns editable values for one native form. It retains inactive
// edits so users can change a previous choice and come back to their work.
type formStateV2 struct {
	form  openv2.Form
	edits map[string]any
}

type formFieldError struct {
	Key     string
	Message string
}

func (e *formFieldError) Error() string { return e.Key + ": " + e.Message }

func newFormStateV2(form openv2.Form) *formStateV2 {
	state := &formStateV2{form: form, edits: make(map[string]any)}
	for _, field := range form.Fields {
		if value := formDefaultV2(field); value != nil {
			state.edits[field.Key] = value
		}
	}
	return state
}

// VisibleFields lists editable fields in server order.
func (s *formStateV2) VisibleFields() []openv2.FormField {
	visible, _, _ := s.evaluate()
	return visible
}

// Value returns a visible field's raw edit, including unfinished number text.
func (s *formStateV2) Value(key string) (any, bool) {
	if !s.editable(key) {
		return nil, false
	}
	value, exists := s.edits[key]
	if options, ok := value.([]string); ok {
		return slices.Clone(options), exists
	}
	return value, exists
}

// Set replaces an editable field's input; nil clears it.
func (s *formStateV2) Set(key string, value any) error {
	if !s.editable(key) {
		return &formFieldError{key, "field is not editable"}
	}
	switch value := value.(type) {
	case nil:
		delete(s.edits, key)
	case []string:
		s.edits[key] = slices.Clone(value)
	case string, bool, json.Number, int, int8, int16, int32, int64, uint, uint8, uint16, uint32, uint64, float32, float64:
		s.edits[key] = value
	default:
		return &formFieldError{key, "unsupported input type"}
	}
	return nil
}

// Answer returns a fresh, typed reply for the form's active fields.
func (s *formStateV2) Answer() (map[string]any, error) {
	if status := s.form.State.Status; status != "" && status != "pending" {
		return nil, fmt.Errorf("form is %s", status)
	}
	_, answer, err := s.evaluate()
	if err != nil {
		return nil, err
	}
	return answer, nil
}

func (s *formStateV2) editable(key string) bool {
	return slices.ContainsFunc(s.VisibleFields(), func(field openv2.FormField) bool {
		return field.Key == key
	})
}

func (s *formStateV2) evaluate() ([]openv2.FormField, map[string]any, error) {
	var visible []openv2.FormField
	answer := make(map[string]any)
	conditions := make(map[string]any)
	var firstError error
	for _, field := range s.form.Fields {
		// Hidden fields can supply a declared value, but never an editable row.
		conditional := field
		conditional.Hidden = false
		if !conditional.Visible(conditions) {
			continue
		}
		if !field.Hidden {
			visible = append(visible, field)
		}
		value, problem := formValueV2(field, s.edits[field.Key])
		if problem != "" {
			if firstError == nil {
				firstError = &formFieldError{field.Key, problem}
			}
			continue
		}
		if value != nil {
			answer[field.Key] = value
			if number, ok := value.(json.Number); ok {
				// The SDK compares condition operands as native JSON numbers.
				value, _ = number.Float64()
			}
			conditions[field.Key] = value
		}
	}
	return visible, answer, firstError
}

func formDefaultV2(field openv2.FormField) any {
	raw := field.Default
	if len(raw) == 0 || bytes.Equal(bytes.TrimSpace(raw), []byte("null")) {
		return nil
	}
	if field.Type == "multiselect" {
		var values []string
		if err := json.Unmarshal(raw, &values); err == nil {
			return values
		}
	} else {
		var value any
		decoder := json.NewDecoder(bytes.NewReader(raw))
		decoder.UseNumber()
		if err := decoder.Decode(&value); err == nil {
			return value
		}
	}
	return raw
}

func formValueV2(field openv2.FormField, input any) (any, string) {
	if field.Type == "external" {
		if acknowledged, ok := input.(bool); ok && acknowledged {
			return true, ""
		}
		return nil, "acknowledge this step"
	}
	if text, ok := input.(string); ok && (field.Type == "number" || field.Type == "integer") &&
		strings.TrimSpace(text) == "" {
		input = nil
	}
	if input == nil {
		if field.Required {
			return nil, "required"
		}
		return nil, ""
	}
	switch field.Type {
	case "string":
		text, ok := input.(string)
		if !ok {
			return nil, "enter text"
		}
		return formStringV2(field, text)
	case "boolean":
		if value, ok := input.(bool); ok {
			return value, ""
		}
		return nil, "choose yes or no"
	case "number", "integer":
		return formNumberV2(field, input)
	case "multiselect":
		options, ok := input.([]string)
		if !ok {
			return nil, "choose a list of values"
		}
		return formOptionsV2(field, options)
	default:
		return nil, "unsupported field type " + field.Type
	}
}

func formStringV2(field openv2.FormField, text string) (any, string) {
	if field.Required && text == "" {
		return nil, "required"
	}
	if len(field.Options) > 0 && !field.Custom && !formOptionExistsV2(field, text) {
		return nil, "choose a listed option"
	}
	length := 0
	// The V2 schema measures string bounds in JavaScript UTF-16 code units.
	for _, r := range text {
		length += utf16.RuneLen(r)
	}
	if field.MinLength != nil && length < *field.MinLength {
		return nil, fmt.Sprintf("enter at least %d characters", *field.MinLength)
	}
	if field.MaxLength != nil && length > *field.MaxLength {
		return nil, fmt.Sprintf("enter at most %d characters", *field.MaxLength)
	}
	if !formStringMatchesFormatV2(field.Format, text) {
		return nil, "enter a valid " + field.Format
	}
	return text, ""
}

func formStringMatchesFormatV2(format, value string) bool {
	switch format {
	case "email":
		address, err := mail.ParseAddress(value)
		return err == nil && address.Address == value
	case "uri":
		uri, err := url.ParseRequestURI(value)
		return err == nil && uri.IsAbs()
	case "date":
		_, err := time.Parse(time.DateOnly, value)
		return err == nil
	case "date-time":
		_, err := time.Parse(time.RFC3339, value)
		return err == nil
	default:
		return true
	}
}

func formNumberV2(field openv2.FormField, input any) (any, string) {
	text := strings.TrimSpace(fmt.Sprint(input))
	number, err := strconv.ParseFloat(text, 64)
	if err != nil || math.IsNaN(number) || math.IsInf(number, 0) {
		return nil, "enter a finite number"
	}
	var result any = number
	if field.Type == "integer" {
		// Check the decimal before rounding so a large fractional edit cannot
		// become a whole number merely because it rounds to a float64 integer.
		exact, ok := new(big.Rat).SetString(text)
		if !ok || !exact.IsInt() {
			return nil, "enter a whole number"
		}
		if integer := exact.Num(); integer.IsInt64() {
			result = integer.Int64()
		} else {
			result = json.Number(integer.String())
		}
	}
	if field.Minimum != nil && number < *field.Minimum {
		return nil, fmt.Sprintf("enter at least %g", *field.Minimum)
	}
	if field.Maximum != nil && number > *field.Maximum {
		return nil, fmt.Sprintf("enter at most %g", *field.Maximum)
	}
	return result, ""
}

func formOptionsV2(field openv2.FormField, selected []string) (any, string) {
	options := make([]string, 0, len(selected))
	for _, option := range selected {
		if !formOptionExistsV2(field, option) {
			if !field.Custom {
				return nil, "choose listed options"
			}
			option = strings.TrimSpace(option)
			if option == "" {
				continue
			}
		}
		if !slices.Contains(options, option) {
			options = append(options, option)
		}
	}
	if field.Required && len(options) == 0 {
		return nil, "choose a value"
	}
	if field.MinItems != nil && len(options) < *field.MinItems {
		return nil, fmt.Sprintf("choose at least %d values", *field.MinItems)
	}
	if field.MaxItems != nil && len(options) > *field.MaxItems {
		return nil, fmt.Sprintf("choose at most %d values", *field.MaxItems)
	}
	return options, ""
}

func formOptionExistsV2(field openv2.FormField, value string) bool {
	return slices.ContainsFunc(field.Options, func(option openv2.FormOption) bool {
		return option.Value == value
	})
}
