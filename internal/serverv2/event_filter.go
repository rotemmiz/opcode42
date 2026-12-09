package serverv2

import (
	_ "embed"
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
)

//go:embed event_types.json
var eventTypeJSON []byte

var subscribableEventTypes = sync.OnceValues(func() (map[string]struct{}, string) {
	var names []string
	if err := json.Unmarshal(eventTypeJSON, &names); err != nil {
		panic(err)
	}
	types := make(map[string]struct{}, len(names))
	literals := make([]string, 0, len(names))
	for _, name := range names {
		types[name] = struct{}{}
		literals = append(literals, strconv.Quote(name))
	}
	// The pinned release truncates this union diagnostic at 1024 characters.
	// All event type literals in the generated schema are ASCII.
	const diagnosticLimit = 1024
	diagnostic := "Expected " + strings.Join(literals, " | ")
	return types, diagnostic[:diagnosticLimit]
})

type eventFilter map[string]struct{}

func eventFilters(r *http.Request) (eventFilter, *invalidRequestError) {
	values := slices.Collect(formValues(r.URL.RawQuery, "types"))
	if len(values) == 0 {
		return nil, nil
	}
	known, diagnostic := subscribableEventTypes()
	types := make(eventFilter, len(values))
	for index, value := range values {
		if _, ok := known[value]; !ok && !strings.HasPrefix(value, "rpc.") {
			return nil, invalidEventFilter(diagnostic, len(values), index)
		}
		types[value] = struct{}{}
	}
	return types, nil
}

func invalidEventFilter(diagnostic string, count, index int) *invalidRequestError {
	// The pinned scalar and array diagnostics have the same visible prefix.
	// Each extra digit in the first invalid array index adds two omitted characters.
	const scalarOmittedChars = 4015
	const arrayOmittedChars = 1498
	omitted := scalarOmittedChars
	if count > 1 {
		omitted = arrayOmittedChars + 2*(len(strconv.Itoa(index))-1)
	}
	return &invalidRequestError{
		apiError: apiError{
			Tag:     "InvalidRequestError",
			Message: fmt.Sprintf("%s... (%d more chars)", diagnostic, omitted),
		},
		Kind: "Query",
	}
}
