package serverv2

import (
	"encoding/json"
	"maps"
	"math"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf16"

	"github.com/dlclark/regexp2"
	whatwgurl "github.com/nlnwa/whatwg-url/url"
	"github.com/santhosh-tekuri/jsonschema/v6"
)

type formField struct {
	Key         string           `json:"key"`
	Type        string           `json:"type"`
	Title       *string          `json:"title,omitempty"`
	Description *string          `json:"description,omitempty"`
	Required    *bool            `json:"required,omitempty"`
	Hidden      *bool            `json:"hidden,omitempty"`
	When        *[]formCondition `json:"when,omitempty"`
	Default     json.RawMessage  `json:"default,omitempty"`
	Format      *string          `json:"format,omitempty"`
	MinLength   *int64           `json:"minLength,omitempty"`
	MaxLength   *int64           `json:"maxLength,omitempty"`
	Pattern     *string          `json:"pattern,omitempty"`
	Placeholder *string          `json:"placeholder,omitempty"`
	Minimum     any              `json:"minimum,omitempty"`
	Maximum     any              `json:"maximum,omitempty"`
	Options     *[]formOption    `json:"options,omitempty"`
	MinItems    *int64           `json:"minItems,omitempty"`
	MaxItems    *int64           `json:"maxItems,omitempty"`
	Custom      *bool            `json:"custom,omitempty"`
	URL         *string          `json:"url,omitempty"`
}

type formCondition struct {
	Key   string `json:"key"`
	Op    string `json:"op"`
	Value any    `json:"value"`
}

type formOption struct {
	Value       string  `json:"value"`
	Label       string  `json:"label"`
	Description *string `json:"description,omitempty"`
}

func decodeFormAnswer(schema *jsonschema.Schema, values map[string]any, path string) (map[string]any, error) {
	valueSchema := schema.AdditionalProperties.(*jsonschema.Schema)
	for _, key := range slices.Sorted(maps.Keys(values)) {
		decoded, err := decodeSessionWriteValue(valueSchema, values[key], writePropertyPath(path, key))
		if err != nil {
			return nil, err
		}
		values[key] = decoded
	}
	return values, nil
}

func validateFormFields(fields []formField) string {
	known := make(map[string]formField, len(fields))
	for _, field := range fields {
		if _, exists := known[field.Key]; exists {
			return "Duplicate form field key: " + field.Key
		}
		if field.When != nil {
			for _, condition := range *field.When {
				target, exists := known[condition.Key]
				if !exists || target.Type == "external" {
					return "Form field condition must reference an earlier field: " + field.Key + " -> " + condition.Key
				}
				if invalid := validateFormCondition(condition, target); invalid != "" {
					return invalid + ": " + field.Key + " -> " + condition.Key
				}
			}
		}
		known[field.Key] = field
	}
	return ""
}

func validateFormCondition(condition formCondition, target formField) string {
	switch target.Type {
	case "boolean":
		if _, ok := condition.Value.(bool); !ok {
			return "Form field condition value must be a boolean"
		}
	case "number", "integer":
		if _, ok := condition.Value.(float64); !ok {
			return "Form field condition value must be a number"
		}
	default:
		value, ok := condition.Value.(string)
		if !ok {
			return "Form field condition value must be a string"
		}
		if target.hasClosedOptions() && !target.hasOption(value) {
			return "Form field condition value must be one of the field's options"
		}
	}
	return ""
}

func validateFormAnswer(fields []formField, answer map[string]any) string {
	known := make(map[string]struct{}, len(fields))
	for _, field := range fields {
		known[field.Key] = struct{}{}
	}
	for _, key := range slices.Sorted(maps.Keys(answer)) {
		if _, ok := known[key]; !ok {
			return "Unknown form field: " + key
		}
	}
	for _, field := range fields {
		value, present := answer[field.Key]
		if field.Type == "external" {
			if value != true {
				return "External form field must be acknowledged: " + field.Key
			}
			continue
		}
		active := field.isActive(answer)
		switch {
		case !present && active && field.required():
			return "Missing required form field: " + field.Key
		case !present:
			continue
		case !active:
			return "Form field is not active: " + field.Key
		default:
			if invalid := field.validateValue(value); invalid != "" {
				return invalid + ": " + field.Key
			}
		}
	}
	return ""
}

func (field formField) required() bool { return field.Required != nil && *field.Required }

func (field formField) isActive(answer map[string]any) bool {
	if field.When == nil {
		return true
	}
	for _, condition := range *field.When {
		value, present := answer[condition.Key]
		if !present || !condition.matches(value) {
			return false
		}
	}
	return true
}

func (condition formCondition) matches(value any) bool {
	var equal bool
	if selected, ok := value.([]any); ok {
		equal = slices.Contains(selected, condition.Value)
	} else {
		equal = value == condition.Value
	}
	return equal == (condition.Op == "eq")
}

func (field formField) hasClosedOptions() bool {
	return field.Options != nil && (field.Custom == nil || !*field.Custom)
}

func (field formField) hasOption(candidate string) bool {
	return slices.ContainsFunc(*field.Options, func(option formOption) bool {
		return option.Value == candidate
	})
}

func (field formField) validateValue(value any) string {
	switch field.Type {
	case "string":
		text, ok := value.(string)
		if !ok {
			return "Expected string for form field"
		}
		return field.validateString(text)
	case "integer", "number":
		number, ok := value.(float64)
		if !ok || math.IsNaN(number) || math.IsInf(number, 0) {
			return "Expected number for form field"
		}
		switch {
		case field.Type == "integer" && math.Trunc(number) != number:
			return "Expected integer for form field"
		case field.Minimum != nil && number < formLimit(field.Minimum):
			return "Form field is too small"
		case field.Maximum != nil && number > formLimit(field.Maximum):
			return "Form field is too large"
		}
	case "boolean":
		if _, ok := value.(bool); !ok {
			return "Expected boolean for form field"
		}
	case "multiselect":
		selected, ok := value.([]any)
		if !ok {
			return "Expected string array for form field"
		}
		switch length := int64(len(selected)); {
		case length == 0 && field.required():
			return "Missing required form field"
		case field.MinItems != nil && length < *field.MinItems:
			return "Too few selections for form field"
		case field.MaxItems != nil && length > *field.MaxItems:
			return "Too many selections for form field"
		case field.hasClosedOptions():
			for _, candidate := range selected {
				if !field.hasOption(candidate.(string)) {
					return "Invalid option for form field"
				}
			}
		}
	}
	return ""
}

func formLimit(value any) float64 {
	switch value := value.(type) {
	case float64:
		return value
	case string:
		switch value {
		case "Infinity":
			return math.Inf(1)
		case "-Infinity":
			return math.Inf(-1)
		}
	}
	return math.NaN()
}

func (field formField) validateString(text string) string {
	if field.required() && text == "" {
		return "Missing required form field"
	}
	if field.MinLength != nil || field.MaxLength != nil {
		var length int64
		// JavaScript measures string limits in UTF-16 code units.
		for _, ch := range text {
			length++
			if ch > 0xffff {
				length++
			}
		}
		if field.MinLength != nil && length < *field.MinLength {
			return "Form field is too short"
		}
		if field.MaxLength != nil && length > *field.MaxLength {
			return "Form field is too long"
		}
	}
	if field.Pattern != nil {
		pattern, err := regexp2.Compile(formPattern(*field.Pattern), regexp2.ECMAScript)
		if err != nil {
			return "Form field has invalid pattern"
		}
		pattern.MatchTimeout = 50 * time.Millisecond
		if !formPatternMatches(pattern, text) {
			return "Form field does not match pattern"
		}
	}
	if field.Format != nil && !validFormFormat(*field.Format, text) {
		return "Expected " + *field.Format + " for form field"
	}
	if field.hasClosedOptions() && !field.hasOption(text) {
		return "Invalid option for form field"
	}
	return ""
}

func validFormFormat(format, value string) bool {
	switch format {
	case "email":
		local, domain, _ := strings.Cut(value, "@")
		return local != "" && len(domain) > 2 && strings.ContainsRune(domain[1:len(domain)-1], '.') && !strings.ContainsRune(domain, '@') &&
			!strings.ContainsFunc(value, func(ch rune) bool {
				return ch == '\ufeff' || ch != '\u0085' && unicode.IsSpace(ch)
			})
	case "uri":
		_, err := whatwgurl.Parse(value)
		return err == nil
	case "date":
		_, err := time.Parse(time.DateOnly, value)
		return err == nil
	case "date-time":
		return validFormDateTime(value)
	default:
		return false
	}
}

// JavaScript RegExp without the Unicode flag matches UTF-16 code units.
func formPattern(pattern string) string {
	if strings.IndexFunc(pattern, isSupplementary) < 0 {
		return pattern
	}
	var encoded strings.Builder
	var escaped bool
	for _, ch := range pattern {
		if isSupplementary(ch) {
			high, low := utf16.EncodeRune(ch)
			if !escaped {
				encoded.WriteByte('\\')
			}
			encoded.WriteByte('u')
			encoded.WriteString(strconv.FormatInt(int64(high), 16))
			encoded.WriteString(`\u`)
			encoded.WriteString(strconv.FormatInt(int64(low), 16))
		} else {
			encoded.WriteRune(ch)
		}
		escaped = ch == '\\' && !escaped
	}
	return encoded.String()
}

func formPatternMatches(pattern *regexp2.Regexp, text string) bool {
	if strings.IndexFunc(text, isSupplementary) < 0 {
		match, _ := pattern.MatchString(text)
		return match
	}
	units := make([]rune, 0, len(text))
	for _, ch := range text {
		if isSupplementary(ch) {
			high, low := utf16.EncodeRune(ch)
			units = append(units, high, low)
		} else {
			units = append(units, ch)
		}
	}
	match, _ := pattern.MatchRunes(units)
	return match
}

func isSupplementary(ch rune) bool { return ch > 0xffff }

var formISODateTime = regexp.MustCompile(`^([+-][0-9]{6}|[0-9]{4})(?:-([0-9]{2})(?:-([0-9]{2}))?)?(?:[Tt ]([0-9]{2}):([0-9]{2})(?::([0-9]{2})(?:\.([0-9]+))?)?(?:[Zz]|([+-])([0-9]{2}):?([0-9]{2}))?)?$`)

func validFormDateTime(value string) bool {
	value = strings.TrimSpace(value)
	if parts := formISODateTime.FindStringSubmatch(value); parts != nil {
		return validFormISODateTime(parts)
	}
	for _, layout := range []string{time.RFC1123, time.RFC1123Z, time.RFC822, time.RFC822Z, time.ANSIC, time.UnixDate} {
		if _, err := time.Parse(layout, value); err == nil {
			return true
		}
	}
	return false
}

func validFormISODateTime(parts []string) bool {
	year := formDatePart(parts[1], 0)
	month := formDatePart(parts[2], 1)
	day := formDatePart(parts[3], 1)
	hour := formDatePart(parts[4], 0)
	minute := formDatePart(parts[5], 0)
	second := formDatePart(parts[6], 0)
	millis := formDatePart((parts[7] + "000")[:3], 0)
	offsetHours := formDatePart(parts[9], 0)
	offsetMinutes := formDatePart(parts[10], 0)
	if parts[1] == "-000000" || month < 1 || month > 12 || day < 1 || day > 31 || hour > 24 ||
		minute > 59 || second > 59 || offsetHours > 23 || offsetMinutes > 59 {
		return false
	}
	if hour == 24 && (minute != 0 || second != 0 || millis != 0) {
		return false
	}
	offset := offsetHours*3600 + offsetMinutes*60
	if parts[8] == "-" {
		offset = -offset
	}
	// JavaScript normalizes calendar overflow through day 31 and at 24:00.
	timestamp := time.Date(year, time.Month(month), day, hour, minute, second-offset, millis*int(time.Millisecond), time.UTC).UnixMilli()
	return timestamp >= -maxEpochMillis && timestamp <= maxEpochMillis
}

func formDatePart(text string, fallback int) int {
	if text == "" {
		return fallback
	}
	value, _ := strconv.Atoi(text)
	return value
}
