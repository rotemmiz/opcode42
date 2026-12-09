package serverv2

import (
	"iter"
	"net/url"
	"strings"

	"golang.org/x/text/encoding/unicode"
)

func firstFormValue(query, key string) string {
	for value := range formValues(query, key) {
		return value
	}
	return ""
}

func formValues(query, key string) iter.Seq[string] {
	return func(yield func(string) bool) {
		for field := range strings.SplitSeq(query, "&") {
			name, value, _ := strings.Cut(field, "=")
			if decodeFormValue(name) == key && !yield(decodeFormValue(value)) {
				return
			}
		}
	}
}

// URLSearchParams decodes valid escapes independently and replaces malformed UTF-8.
func decodeFormValue(value string) string {
	var decoded strings.Builder
	decoded.Grow(len(value))
	for i := 0; i < len(value); i++ {
		switch value[i] {
		case '+':
			decoded.WriteByte(' ')
			continue
		case '%':
			if i+2 < len(value) {
				if escaped, err := url.PathUnescape(value[i : i+3]); err == nil {
					decoded.WriteString(escaped)
					i += 2
					continue
				}
			}
		}
		decoded.WriteByte(value[i])
	}
	result, _ := unicode.UTF8.NewDecoder().String(decoded.String())
	return result
}
