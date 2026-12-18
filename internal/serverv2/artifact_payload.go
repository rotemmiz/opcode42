package serverv2

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"unicode"
)

type artifactInput struct {
	Title     *string           `json:"title"`
	Entry     *string           `json:"entry"`
	Provider  *string           `json:"provider"`
	SessionID *string           `json:"sessionID"`
	Files     map[string]string `json:"files"`
	paths     []string
}

func readArtifactInput(w http.ResponseWriter, r *http.Request, operation string) (artifactInput, bool) {
	var wire bytes.Buffer
	if r.Body != nil {
		r.Body = struct {
			io.Reader
			io.Closer
		}{io.TeeReader(r.Body, &wire), r.Body}
	}
	var input artifactInput
	if !decodeMutation(w, r, operation, &input) {
		return artifactInput{}, false
	}
	// The protocol takes the last value when two paths normalize to the
	// same name. Retain the object key order from the validated JSON.
	var ordered struct {
		Files json.RawMessage `json:"files"`
	}
	if err := json.Unmarshal(wire.Bytes(), &ordered); err != nil {
		writeUnexpected(w, r, err)
		return artifactInput{}, false
	}
	reader := json.NewDecoder(bytes.NewReader(ordered.Files))
	if _, err := reader.Token(); err != nil {
		writeUnexpected(w, r, err)
		return artifactInput{}, false
	}
	seen := make(map[string]bool, len(input.Files))
	for reader.More() {
		key, err := reader.Token()
		if err != nil {
			writeUnexpected(w, r, err)
			return artifactInput{}, false
		}
		path := key.(string)
		if !seen[path] {
			input.paths = append(input.paths, path)
			seen[path] = true
		}
		var discard json.RawMessage
		if err := reader.Decode(&discard); err != nil {
			writeUnexpected(w, r, err)
			return artifactInput{}, false
		}
	}
	return input, true
}

func artifactTrim(value string) string {
	return strings.TrimFunc(value, func(char rune) bool {
		return char == '\ufeff' || char != '\u0085' && unicode.IsSpace(char)
	})
}

func artifactPath(raw string) (string, string) {
	clean := strings.ReplaceAll(raw, `\`, "/")
	for strings.HasPrefix(clean, "./") {
		clean = clean[2:]
	}
	clean = strings.TrimLeft(clean, "/")
	if clean == "" || strings.ContainsRune(clean, 0) {
		return "", "Invalid artifact file path: " + quoteJSONString(raw)
	}
	for segment := range strings.SplitSeq(clean, "/") {
		if segment == "" || segment == "." || segment == ".." {
			return "", "Artifact file path must stay relative: " + quoteJSONString(raw)
		}
	}
	return clean, ""
}

func quoteJSONString(raw string) string {
	var quoted bytes.Buffer
	encoder := json.NewEncoder(&quoted)
	encoder.SetEscapeHTML(false)
	_ = encoder.Encode(raw)
	return strings.TrimSuffix(quoted.String(), "\n")
}

func (input artifactInput) bundle(previousEntry string) (map[string]string, string, string, string) {
	if len(input.Files) == 0 {
		return nil, "", "files", "Artifact must include at least one file"
	}
	files := make(map[string]string, len(input.Files))
	for _, path := range input.paths {
		key, reason := artifactPath(path)
		if reason != "" {
			return nil, "", "files", reason
		}
		files[key] = input.Files[path]
	}
	if input.Entry != nil {
		entry, reason := artifactPath(*input.Entry)
		if reason != "" {
			return nil, "", "files", reason
		}
		if _, exists := files[entry]; !exists {
			return nil, "", "entry", "Entry file not found in files: " + entry
		}
		return files, entry, "", ""
	}
	for _, entry := range []string{previousEntry, "index.html", "index.md"} {
		if _, exists := files[entry]; exists {
			return files, entry, "", ""
		}
	}
	if len(files) == 1 {
		for entry := range files {
			return files, entry, "", ""
		}
	}
	return nil, "", "entry", `Include "index.html" or "index.md", or specify "entry" when publishing multiple files`
}
