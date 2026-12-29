package serverv2

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"math/big"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"unicode"

	"github.com/rotemmiz/opcode42/internal/session"
)

const defaultSessionLimit = 50

var (
	errInvalidCursor     = errors.New("invalid cursor")
	sessionDecimalNumber = regexp.MustCompile(`^[+-]?(?:[0-9]+(?:\.[0-9]*)?|\.[0-9]+)(?:[eE][+-]?[0-9]+)?$`)
)

// sessionScope is the filter serialized in a native cursor. An explicit empty
// value must survive paging, especially for a project's root subpath.
type sessionScope struct {
	Order     *string `json:"order,omitempty"`
	Search    *string `json:"search,omitempty"`
	ParentID  *string `json:"parentID,omitempty"`
	Archived  *string `json:"archived,omitempty"`
	Directory *string `json:"directory,omitempty"`
	Project   *string `json:"project,omitempty"`
	Subpath   *string `json:"subpath,omitempty"`
}

type sessionCursor struct {
	sessionScope
	Anchor sessionCursorAnchor `json:"anchor"`
}

type sessionCursorAnchor struct {
	ID        string   `json:"id"`
	Time      *float64 `json:"time"`
	Direction string   `json:"direction"`
}

type sessionListQuery struct {
	scope  sessionScope
	limit  int
	cursor *string
}

func (q *sessionListQuery) read(raw string) *invalidRequestError {
	q.limit = defaultSessionLimit
	if value, message := queryString(raw, "limit"); message != "" {
		return invalidRequest("Query", "limit", message)
	} else if value != nil {
		limit, message := sessionLimit(*value)
		if message != "" {
			return invalidRequest("Query", "limit", message)
		}
		q.limit = limit
	}

	for _, field := range q.scope.fields() {
		value, message := queryString(raw, field.name)
		if message != "" {
			if field.expected != "" {
				message = field.expected
			}
			return invalidRequest("Query", field.name, message)
		}
		if value != nil && !field.valid(*value) {
			return invalidRequest("Query", field.name, field.expected)
		}
		*field.value = value
	}

	value, message := queryString(raw, "cursor")
	if message != "" {
		return invalidRequest("Query", "cursor", message)
	}
	q.cursor = value
	return nil
}

type sessionScopeField struct {
	name     string
	value    **string
	expected string
	check    func(string) bool
}

func (f sessionScopeField) valid(value string) bool { return f.check == nil || f.check(value) }

func (scope *sessionScope) fields() []sessionScopeField {
	return append(scope.commonFields(),
		sessionScopeField{name: "directory", value: &scope.Directory},
		sessionScopeField{name: "project", value: &scope.Project},
		sessionScopeField{name: "subpath", value: &scope.Subpath},
	)
}

func (scope *sessionScope) commonFields() []sessionScopeField {
	return []sessionScopeField{
		{"order", &scope.Order, `Expected "asc" | "desc"`, func(v string) bool { return v == "asc" || v == "desc" }},
		{name: "search", value: &scope.Search},
		{"parentID", &scope.ParentID, invalidSessionID, func(v string) bool { return v == "null" || validSessionID(v) }},
		{"archived", &scope.Archived, `Expected "true" | "false"`, func(v string) bool { return v == "true" || v == "false" }},
	}
}

func queryString(raw, name string) (*string, string) {
	var result *string
	for value := range formValues(raw, name) {
		if result != nil {
			return nil, "Expected string"
		}
		result = &value
	}
	return result, ""
}

func sessionLimit(value string) (int, string) {
	number, ok := parseQueryInteger(value)
	if !ok {
		return 0, "Expected an integer"
	}
	if number <= 0 {
		return 0, "Expected a value greater than 0"
	}
	if number >= int64(math.MaxInt) {
		return math.MaxInt, ""
	}
	return int(number), ""
}

func parseQueryInteger(value string) (int64, bool) {
	number, ok := parseSessionNumber(trimSessionNumber(value))
	const maxSafeInteger = 1<<53 - 1
	if !ok || math.Trunc(number) != number || math.Abs(number) > maxSafeInteger {
		return 0, false
	}
	return int64(number), true
}

func trimSessionNumber(value string) string {
	return strings.TrimFunc(value, func(r rune) bool {
		return r == '\ufeff' || (unicode.IsSpace(r) && r != '\u0085')
	})
}

func parseSessionNumber(value string) (float64, bool) {
	if value == "" {
		return 0, true
	}
	if sessionDecimalNumber.MatchString(value) {
		number, err := strconv.ParseFloat(value, 64)
		return number, err == nil
	}
	if len(value) <= 2 || value[0] != '0' || strings.ContainsAny(value[2:], "+-_") {
		return 0, false
	}
	var base int
	switch value[1] {
	case 'x', 'X':
		base = 16
	case 'b', 'B':
		base = 2
	case 'o', 'O':
		base = 8
	default:
		return 0, false
	}
	integer, ok := new(big.Int).SetString(value[2:], base)
	if !ok {
		return 0, false
	}
	number, _ := new(big.Float).SetInt(integer).Float64()
	return number, true
}

func decodeSessionCursor(encoded string) (sessionCursor, error) {
	object, err := decodeCursorObject(encoded)
	if err != nil {
		return sessionCursor{}, err
	}
	anchor, err := decodeSessionAnchor(object["anchor"])
	if err != nil {
		return sessionCursor{}, err
	}
	cursor := sessionCursor{Anchor: anchor}
	for _, field := range cursor.commonFields() {
		if raw, ok := object[field.name]; ok {
			value := cursorString(raw)
			if value == nil || !field.valid(*value) {
				return sessionCursor{}, errInvalidCursor
			}
			*field.value = value
		}
	}
	// The native schema tries directory scope, project scope, then the
	// global shape. Each branch ignores keys belonging to the other scopes.
	if directory := cursorString(object["directory"]); directory != nil {
		cursor.Directory = directory
	} else if project := cursorString(object["project"]); project != nil {
		raw, present := object["subpath"]
		subpath := cursorString(raw)
		if !present || subpath != nil {
			cursor.Project = project
			cursor.Subpath = subpath
		}
	}
	return cursor, nil
}

func decodeCursorObject(encoded string) (map[string]json.RawMessage, error) {
	data, err := base64.RawURLEncoding.DecodeString(encoded)
	if err != nil {
		data, err = base64.URLEncoding.DecodeString(encoded)
		if err != nil {
			return nil, errInvalidCursor
		}
	}
	var object map[string]json.RawMessage
	if err := json.Unmarshal(data, &object); err != nil {
		return nil, errInvalidCursor
	}
	return object, nil
}

func decodeSessionAnchor(raw json.RawMessage) (sessionCursorAnchor, error) {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil {
		return sessionCursorAnchor{}, errInvalidCursor
	}
	id, direction := cursorString(fields["id"]), cursorString(fields["direction"])
	var timestamp *float64
	if id == nil || !validSessionID(*id) || direction == nil ||
		(*direction != "next" && *direction != "previous") ||
		json.Unmarshal(fields["time"], &timestamp) != nil || timestamp == nil {
		return sessionCursorAnchor{}, errInvalidCursor
	}
	return sessionCursorAnchor{ID: *id, Time: timestamp, Direction: *direction}, nil
}

func cursorString(raw json.RawMessage) *string {
	var value *string
	if err := json.Unmarshal(raw, &value); err != nil {
		return nil
	}
	return value
}

func (scope sessionScope) cursorScope() sessionScope {
	if scope.Directory != nil {
		scope.Project = nil
	}
	if scope.Project == nil {
		scope.Subpath = nil
	}
	return scope
}

func (scope sessionScope) readFilter(limit int, anchor *session.ReadAnchor) (session.ReadFilter, error) {
	filter := session.ReadFilter{Limit: limit, Anchor: anchor, Directory: scope.Directory, Project: scope.Project}
	if scope.Directory != nil && *scope.Directory != "" && !filepath.IsAbs(*scope.Directory) {
		return session.ReadFilter{}, fmt.Errorf("session directory filter is relative: %q", *scope.Directory)
	}
	if scope.Order != nil {
		filter.Order = *scope.Order
	}
	if scope.Search != nil {
		filter.Search = *scope.Search
	}
	if scope.ParentID != nil {
		filter.ParentID = *scope.ParentID
	}
	if scope.Archived != nil {
		archived := *scope.Archived == "true"
		filter.Archived = &archived
	}
	if scope.Project != nil {
		filter.Subpath = scope.Subpath
	}
	return filter, nil
}
