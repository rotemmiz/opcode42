package serverv2

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"unicode/utf8"

	"github.com/go-chi/chi/v5"

	"github.com/rotemmiz/opcode42/internal/session"
)

const maxInstructionValueBytes = 256 * 1024

var instructionKeyPattern = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]*$`)

func (writer sessionWriter) listInstructions(w http.ResponseWriter, r *http.Request) {
	sessionID, ok := sessionPathID(w, r)
	if !ok {
		return
	}
	entries, err := writer.sessions.ListV2Instructions(r.Context(), sessionID)
	if err != nil {
		writeMutationResult(w, r, sessionID, err)
		return
	}
	var body bytes.Buffer
	encoder := json.NewEncoder(&body)
	encoder.SetEscapeHTML(false)
	if err := encoder.Encode(dataResponse[[]session.V2InstructionEntry]{Data: entries}); err != nil {
		writeUnexpected(w, r, err)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write(bytes.TrimSuffix(body.Bytes(), []byte{'\n'}))
}

func (writer sessionWriter) putInstruction(w http.ResponseWriter, r *http.Request) {
	sessionID, key, ok := instructionPath(w, r)
	if !ok || !acceptJSON(w, r) {
		return
	}
	value, invalid := readInstructionValue(r.Body)
	if invalid != nil {
		writeJSON(w, http.StatusBadRequest, invalid)
		return
	}
	ctx := r.Context()
	if len(value) > maxInstructionValueBytes {
		if _, err := writer.sessions.GetV2(ctx, sessionID); err != nil {
			writeMutationResult(w, r, sessionID, err)
			return
		}
		writeJSON(w, http.StatusRequestEntityTooLarge, struct {
			Tag         string `json:"_tag"`
			ActualBytes int    `json:"actualBytes"`
			MaxBytes    int    `json:"maxBytes"`
			Message     string `json:"message"`
		}{
			Tag: "InstructionEntryValueTooLargeError", ActualBytes: len(value), MaxBytes: maxInstructionValueBytes,
			Message: fmt.Sprintf("Instruction entry value is %d bytes; the limit is %d bytes", len(value), maxInstructionValueBytes),
		})
		return
	}
	defer writer.lockMutations()()
	writeMutationResult(w, r, sessionID, writer.sessions.PutV2Instruction(ctx, sessionID, key, value))
}

func (writer sessionWriter) removeInstruction(w http.ResponseWriter, r *http.Request) {
	sessionID, key, ok := instructionPath(w, r)
	if !ok {
		return
	}
	defer writer.lockMutations()()
	writeMutationResult(w, r, sessionID, writer.sessions.RemoveV2Instruction(r.Context(), sessionID, key))
}

func instructionPath(w http.ResponseWriter, r *http.Request) (sessionID, key string, ok bool) {
	sessionID, ok = sessionPathID(w, r)
	if !ok {
		return "", "", false
	}
	key, err := url.PathUnescape(chi.URLParam(r, "key"))
	if err != nil || !utf8.ValidString(key) {
		notFound(w, r)
		return "", "", false
	}
	if !instructionKeyPattern.MatchString(key) {
		writeJSON(w, http.StatusBadRequest, invalidRequest("Params", "key", "Expected a string matching the RegExp "+instructionKeyPattern.String()))
		return "", "", false
	}
	return sessionID, key, true
}

func readInstructionValue(body io.Reader) (json.RawMessage, *invalidRequestError) {
	if body == nil {
		return nil, invalidSessionPayload("", "Expected object")
	}
	var payload map[string]json.RawMessage
	raw, err := io.ReadAll(body)
	if err != nil {
		return nil, invalidSessionPayload("", "Expected a valid JSON body")
	}
	if len(raw) == 0 {
		return nil, invalidSessionPayload("", "Expected object")
	}
	if err := json.Unmarshal(raw, &payload); err != nil {
		var wrongType *json.UnmarshalTypeError
		if errors.As(err, &wrongType) {
			return nil, invalidSessionPayload("", "Expected object")
		}
		return nil, invalidSessionPayload("", "Expected a valid JSON body")
	}
	if payload == nil {
		return nil, invalidSessionPayload("", "Expected object")
	}
	value, ok := payload["value"]
	if !ok {
		return nil, invalidRequest("Payload", "value", "Missing key")
	}
	encoded, err := session.CompactV2InstructionJSON(value)
	if err != nil {
		return nil, invalidRequest("Payload", "value", "Expected JSON value")
	}
	return encoded, nil
}
