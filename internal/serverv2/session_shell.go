package serverv2

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/go-chi/chi/v5"

	"github.com/rotemmiz/opcode42/internal/config"
	"github.com/rotemmiz/opcode42/internal/id"
	"github.com/rotemmiz/opcode42/internal/pty"
	"github.com/rotemmiz/opcode42/internal/session"
	"github.com/rotemmiz/opcode42/internal/v2shell"
)

type sessionShellRecord struct {
	ID       string           `json:"id"`
	Metadata map[string]any   `json:"metadata"`
	Time     sessionShellTime `json:"time"`
	Type     string           `json:"type"`
	ShellID  string           `json:"shellID"`
	Command  string           `json:"command"`
	Status   v2shell.Status   `json:"status"`
	Exit     *int             `json:"exit,omitempty"`
	Output   *v2shell.Output  `json:"output,omitempty"`
}

type sessionShellTime struct {
	Created   int64  `json:"created"`
	Completed *int64 `json:"completed,omitempty"`
}

type sessionShellRun struct {
	sessionID, directory string
	record               sessionShellRecord
	process              *v2shell.Process
	valid                bool
	done                 chan struct{}
	err                  error
}

// The writer mutation lock protects admissions and all run identities. A run
// survives its HTTP request, but never the deletion of its owning session.
type sessionShellRoutes struct {
	writer   sessionWriter
	shells   *v2shell.Manager
	stopping <-chan struct{}
	closed   bool
	runs     map[*sessionShellRun]struct{}
}

func newSessionShellRoutes(writer sessionWriter, shells *v2shell.Manager, stopping <-chan struct{}) *sessionShellRoutes {
	return &sessionShellRoutes{writer: writer, shells: shells, stopping: stopping, runs: make(map[*sessionShellRun]struct{})}
}

func (routes *sessionShellRoutes) execute(w http.ResponseWriter, r *http.Request) {
	sessionID, ok := sessionShellPathID(w, r)
	if !ok || !acceptJSON(w, r) {
		return
	}
	payload, ok := readV2Payload(w, r, "sessionShell")
	if !ok {
		return
	}
	var input struct {
		ID      *string `json:"id"`
		Command string  `json:"command"`
	}
	if invalid := decodeSessionWritePayload(payload, &input); invalid != nil {
		writeJSON(w, http.StatusBadRequest, invalid)
		return
	}
	run, err := routes.admit(r.Context(), sessionID, input.ID, input.Command)
	if err != nil {
		if errors.Is(err, session.ErrNotFound) {
			writeSessionNotFound(w, sessionID)
		} else {
			writeUnexpected(w, r, err)
		}
		return
	}
	// Client cancellation does not cancel a command explicitly requested by the
	// user. Its final durable projection is owned by the service worker.
	select {
	case <-run.done:
		if run.err != nil {
			writeUnexpected(w, r, run.err)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	case <-r.Context().Done():
	case <-routes.stopping:
		writeJSON(w, http.StatusServiceUnavailable, struct {
			apiError
			Service string `json:"service"`
		}{apiError{Tag: "ServiceUnavailableError", Message: "Session shell service is stopping"}, "shell"})
	}
}

func sessionShellPathID(w http.ResponseWriter, r *http.Request) (string, bool) {
	sessionID, err := url.PathUnescape(chi.URLParam(r, "sessionID"))
	if err != nil || !utf8.ValidString(sessionID) {
		notFound(w, r)
		return "", false
	}
	if !validSessionID(sessionID) {
		writeJSON(w, http.StatusBadRequest, struct {
			apiError
			Field string `json:"field"`
		}{apiError{Tag: "InvalidRequestError", Message: "Invalid session ID"}, "sessionID"})
		return "", false
	}
	return sessionID, true
}

func (routes *sessionShellRoutes) admit(ctx context.Context, sessionID string, supplied *string, command string) (*sessionShellRun, error) {
	defer routes.writer.lockMutations()()
	if routes.closed {
		return nil, errors.New("session shell service stopped")
	}
	select {
	case <-routes.stopping:
		return nil, errors.New("session shell service stopping")
	default:
	}
	row, err := routes.writer.sessions.GetV2(ctx, sessionID)
	if err != nil {
		return nil, err
	}
	messageID := id.Ascending(id.Message)
	if supplied != nil {
		messageID = *supplied
	}
	reserved, err := routes.writer.sessions.V2MessageIDReserved(ctx, messageID)
	if err != nil {
		return nil, err
	}
	if reserved {
		return nil, errors.New("duplicate session shell message ID")
	}
	directory := row.Directory
	if directory == "" {
		directory = routes.writer.cwd
	}
	cwd := resolveLocationPath(routes.writer.cwd, directory)
	cfg, err := config.Load(cwd)
	if err != nil {
		return nil, err
	}
	preferred, _ := cfg["shell"].(string)
	run := &sessionShellRun{sessionID: sessionID, directory: directory, valid: true, done: make(chan struct{})}
	var projectionErr error
	process, err := routes.shells.Start(ctx, v2shell.StartOptions{
		Location: directory, Cwd: cwd, Command: command, Shell: pty.PreferredShell(preferred), SessionID: sessionID,
		Metadata: map[string]any{"sessionID": sessionID, "background": true},
	}, func(info v2shell.Info) {
		now := time.Now().UnixMilli()
		run.record = sessionShellRecord{ID: messageID, Metadata: map[string]any{"background": true}, Time: sessionShellTime{Created: now}, Type: "shell", ShellID: info.ID, Command: command, Status: info.Status}
		raw, encodeErr := json.Marshal(run.record)
		if encodeErr != nil {
			projectionErr = encodeErr
			return
		}
		commitCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		seq, commitErr := routes.writer.sessions.CommitV2TurnEvent(commitCtx, sessionID, session.V2TurnChange{Append: []json.RawMessage{raw}, Updated: &now})
		if commitErr != nil {
			projectionErr = commitErr
			return
		}
		routes.writer.events.publishVolatile("shell.created", directory, map[string]any{"info": info})
		routes.writer.events.publishSessionID(strings.Replace(messageID, "msg_", "evt_", 1), "session.shell.started", seq, 1, directory, map[string]any{"sessionID": sessionID, "shell": info}, sessionID, now)
	})
	if err != nil {
		return nil, err
	}
	if projectionErr != nil {
		process.Stop()
		return nil, projectionErr
	}
	run.process = process
	routes.runs[run] = struct{}{}
	go routes.complete(run)
	return run, nil
}

func (routes *sessionShellRoutes) complete(run *sessionShellRun) {
	info, waitErr := run.process.Wait(context.Background())
	defer routes.writer.lockMutations()()
	defer close(run.done)
	defer delete(routes.runs, run)
	if !run.valid {
		return
	}
	output, readErr := run.process.ReadOutput(0, math.MaxInt64)
	// Removal invalidates the retained output even if the process and its
	// completion worker observe the file just before it is unlinked.
	if info.Status == v2shell.Killed || errors.Is(readErr, os.ErrNotExist) {
		const unavailable = "Shell command output is no longer available."
		output = v2shell.Output{Output: unavailable, Cursor: int64(len(unavailable)), Size: int64(len(unavailable))}
		readErr = nil
	}
	now := time.Now().UnixMilli()
	run.record.Time.Completed = &now
	run.record.Status, run.record.Exit, run.record.Output = info.Status, info.Exit, &output
	raw, err := json.Marshal(run.record)
	if err != nil {
		run.err = err
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	payload, err := sessionShellNotification(info, output.Output)
	if err != nil {
		run.err = err
		return
	}
	item := session.InboxItem{
		ID: id.Ascending(id.Message), SessionID: run.sessionID, Type: "synthetic",
		Delivery: inboxSteer, Time: session.InboxTime{Created: now}, Payload: payload,
	}
	ended, enqueued, err := routes.writer.sessions.CompleteV2SessionShell(ctx, raw, item)
	if err != nil {
		run.err = err
		return
	}
	run.err = errors.Join(waitErr, readErr)
	if ended == 0 {
		return
	}
	routes.writer.events.publishSession("session.shell.ended", ended, 1, run.directory, map[string]any{"sessionID": run.sessionID, "shell": info, "output": output}, run.sessionID, now)
	routes.writer.events.publishSession("session.inbox.enqueued", enqueued, 1, run.directory, inboxEventData{
		SessionID: item.SessionID, InboxID: item.ID,
		Item: &inboxPayload{Type: item.Type, Delivery: item.Delivery, Payload: item.Payload},
	}, run.sessionID, now)
}

func sessionShellNotification(info v2shell.Info, text string) (json.RawMessage, error) {
	state := "completed"
	empty := text == ""
	text, truncated := sessionShellTruncatedOutput(info.File, text)
	meta := map[string]any{"source": "shell", "shellID": info.ID, "truncated": truncated}
	if empty {
		text = "(no output)"
	}
	switch {
	case info.Status == v2shell.Killed:
		state = "cancelled"
		text += "\n\nCancelled"
	case info.Exit != nil:
		meta["exit"] = *info.Exit
		if *info.Exit != 0 {
			text += fmt.Sprintf("\n\nExit code: %d", *info.Exit)
		} else if empty {
			text = "(no output, exit code 0)"
		}
	case info.Signal != "":
		meta["signal"] = info.Signal
		if code, ok := v2shell.SignalExitCode(info.Signal); ok {
			text += fmt.Sprintf("\n\nExit code: %d (%s)", code, info.Signal)
		}
	}
	meta["state"] = state
	text = fmt.Sprintf(
		"The following shell command was executed by the user:\n<background-result kind=\"shell\" id=\"%s\" state=\"%s\" command=\"%s\">\n%s\n</background-result>",
		info.ID, state, info.Command, text,
	)
	return json.Marshal(struct {
		Text     string         `json:"text"`
		Metadata map[string]any `json:"metadata"`
	}{text, meta})
}

func sessionShellTruncatedOutput(file, text string) (string, bool) {
	const lineLimit = 2000
	const halfBytes = shellToolOutputLimit / 2
	lines := strings.Split(strings.TrimSuffix(text, "\n"), "\n")
	if len(lines) <= lineLimit && len(text) <= shellToolOutputLimit {
		return text, false
	}
	headLines := sessionShellKeptLines(lines, lineLimit/2, halfBytes, false)
	tailLines := sessionShellKeptLines(lines, lineLimit/2, halfBytes, true)
	head := strings.Join(lines[:headLines], "\n")
	tail := strings.Join(lines[len(lines)-tailLines:], "\n")
	first, last := headLines+1, len(lines)-tailLines
	span := fmt.Sprintf("lines %d-%d of %d", first, last, len(lines))
	if headLines == 0 {
		end := min(len(lines[0]), halfBytes)
		for end < len(lines[0]) && !utf8.RuneStart(lines[0][end]) {
			end--
		}
		head = lines[0][:end]
	}
	if tailLines == 0 {
		line := lines[len(lines)-1]
		start := max(0, len(line)-halfBytes)
		for start < len(line) && !utf8.RuneStart(line[start]) {
			start++
		}
		tail = line[start:]
	}
	if first == last {
		if headLines == 0 || tailLines == 0 {
			span = fmt.Sprintf("part of line %d of %d", first, len(lines))
		} else {
			span = fmt.Sprintf("line %d of %d", first, len(lines))
		}
	}
	omitted := len(text) - len(head) - len(tail)
	size := fmt.Sprintf("%d B", omitted)
	if omitted >= 1024 {
		size = fmt.Sprintf("%d KB", (omitted+512)/1024)
	}
	return fmt.Sprintf("%s\n\n[%s cut (%s); full output saved to %s]\n\n%s", head, span, size, file, tail), true
}

func sessionShellKeptLines(lines []string, maximum, budget int, reverse bool) int {
	used := 0
	for count := 0; count < min(maximum, len(lines)); count++ {
		index := count
		if reverse {
			index = len(lines) - count - 1
		}
		if used+len(lines[index])+1 > budget {
			return count
		}
		used += len(lines[index]) + 1
	}
	return min(maximum, len(lines))
}

// forgetSession runs under the shared mutation lock, before shell removal.
func (routes *sessionShellRoutes) forgetSession(sessionID string) {
	for run := range routes.runs {
		if run.sessionID == sessionID {
			run.valid = false
		}
	}
}

func (routes *sessionShellRoutes) shutdown(ctx context.Context) error {
	unlock := routes.writer.lockMutations()
	routes.closed = true
	runs := make([]*sessionShellRun, 0, len(routes.runs))
	for run := range routes.runs {
		runs = append(runs, run)
		run.process.Stop()
	}
	unlock()
	var result error
	for _, run := range runs {
		select {
		case <-run.done:
			result = errors.Join(result, run.err)
		case <-ctx.Done():
			return errors.Join(result, ctx.Err())
		}
	}
	return result
}
