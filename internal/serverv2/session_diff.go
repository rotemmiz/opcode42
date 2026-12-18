package serverv2

import (
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"strings"

	"github.com/rotemmiz/opcode42/internal/session"
	"github.com/rotemmiz/opcode42/internal/transcript"
)

func sessionDiffHandler(sessions *session.Store, history *transcript.Store, prompts *promptRuntime, state, cwd string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		sessionID, ok := sessionPathID(w, r)
		if !ok {
			return
		}
		raw := r.URL.RawQuery
		bounds := map[string]string{}
		for _, name := range []string{"from", "to"} {
			value, reason := queryString(raw, name)
			if value != nil && !strings.HasPrefix(*value, "msg_") {
				reason = `Expected a string starting with "msg_"`
			}
			if reason != "" {
				writeJSON(w, http.StatusBadRequest, invalidRequest("Query", name, reason))
				return
			}
			if value != nil {
				bounds[name] = *value
			}
		}
		lines, invalid := parseDiffContext(raw)
		if invalid != nil {
			writeJSON(w, http.StatusBadRequest, invalid)
			return
		}

		ctx := r.Context()
		row, err := sessions.GetV2(ctx, sessionID)
		if errors.Is(err, session.ErrNotFound) {
			writeSessionNotFound(w, sessionID)
			return
		}
		if err != nil {
			writeUnexpected(w, r, err)
			return
		}
		entries, err := history.WorkspaceTimeline(ctx, sessionID)
		if err != nil {
			writeUnexpected(w, r, err)
			return
		}
		start, end, ok := sessionDiffRange(w, sessionID, entries, bounds["from"], bounds["to"])
		if !ok {
			return
		}
		changes := []vcsFileDiff{}
		first := slices.IndexFunc(entries[start:end], isAssistant)
		last := lastIndexType(entries[start:end], "assistant")
		if first >= 0 {
			first, last = start+first, start+last
			directory, ok := sessionDiffDirectory(entries, first, last, row.Directory)
			if !ok {
				writeDiffBoundError(w, "to", "Turn range spans a location change")
				return
			}
			from, to, err := sessionDiffSnapshots(entries[first : last+1])
			if err != nil {
				writeUnexpected(w, r, err)
				return
			}
			if from != "" {
				checkout := locateSnapshots(ctx, state, resolveLocationPath(cwd, directory))
				if checkout.repo != "" && !entries[last].Completed && prompts.activeSession(sessionID) {
					if tree, err := checkout.capture(ctx); err == nil {
						to = tree
					}
				}
				if to != "" {
					changes, err = checkout.diff(ctx, from, to, lines)
					if err != nil {
						writeUnexpected(w, r, err)
						return
					}
				}
			}
		}
		writeJSON(w, http.StatusOK, dataResponse[[]vcsFileDiff]{Data: changes})
	}
}

// Both bounds select a user turn inclusively. With no bounds, use the newest turn.
func sessionDiffRange(w http.ResponseWriter, sessionID string, entries []transcript.WorkspaceEntry, from, to string) (start, end int, ok bool) {
	user := func(field, id string) int {
		index := slices.IndexFunc(entries, func(entry transcript.WorkspaceEntry) bool { return entry.ID == id })
		if index < 0 {
			writeMessageNotFound(w, sessionID, id)
		} else if entries[index].Type != "user" {
			writeDiffBoundError(w, field, "Message "+id+" is not a user message")
			index = -1
		}
		return index
	}
	first := -1
	if from != "" {
		first = user("from", from)
		if first < 0 {
			return 0, 0, false
		}
	} else {
		for i := len(entries) - 1; i >= 0; i-- {
			if entries[i].Type == "user" {
				first = i
				break
			}
		}
	}
	if first < 0 {
		return 0, 0, true
	}
	last := first
	if to != "" {
		last = user("to", to)
		if last < 0 {
			return 0, 0, false
		}
		if last < first {
			writeDiffBoundError(w, "to", "Message "+to+" precedes "+entries[first].ID)
			return 0, 0, false
		}
	}
	boundary := "user"
	if slices.ContainsFunc(entries, func(entry transcript.WorkspaceEntry) bool { return entry.Type == "idle" }) {
		// Steering after the first user input shares its turn through the idle event.
		boundary = "idle"
		open := lastIndexType(entries[:first], "idle")
		for i := open + 1; i < first; i++ {
			if entries[i].Type == "user" {
				first = i
				break
			}
		}
	}
	end = last + 1
	for end < len(entries) && entries[end].Type != boundary {
		end++
	}
	return first + 1, end, true
}

func writeDiffBoundError(w http.ResponseWriter, field, message string) {
	writeJSON(w, http.StatusBadRequest, struct {
		apiError
		Field string `json:"field"`
	}{apiError{Tag: "InvalidRequestError", Message: message}, field})
}

func isAssistant(entry transcript.WorkspaceEntry) bool { return entry.Type == "assistant" }

func lastIndexType(entries []transcript.WorkspaceEntry, kind string) int {
	for i := len(entries) - 1; i >= 0; i-- {
		if entries[i].Type == kind {
			return i
		}
	}
	return -1
}

func sessionDiffDirectory(entries []transcript.WorkspaceEntry, first, last int, directory string) (string, bool) {
	for i := first + 1; i < last; i++ {
		if entries[i].Type == "location-switched" {
			return "", false
		}
	}
	if index := lastIndexType(entries[:first], "location-switched"); index >= 0 && entries[index].Directory != "" {
		return entries[index].Directory, true
	}
	for _, entry := range entries[first+1:] {
		if entry.Type == "location-switched" {
			if entry.PreviousDirectory != "" {
				return entry.PreviousDirectory, true
			}
			break
		}
	}
	return directory, true
}

func sessionDiffSnapshots(entries []transcript.WorkspaceEntry) (from, to string, err error) {
	for _, entry := range entries {
		if !isAssistant(entry) || len(entry.Snapshot) == 0 {
			continue
		}
		var snapshot assistantSnapshot
		if err := json.Unmarshal(entry.Snapshot, &snapshot); err != nil {
			return "", "", err
		}
		if from == "" {
			from = snapshot.Start
		}
		if snapshot.End != "" {
			to = snapshot.End
		}
	}
	return from, to, nil
}
