package serverv2

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"strings"
	"time"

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

type sessionShellStartError struct{ message string }

func (err *sessionShellStartError) Error() string { return err.message }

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

func (routes *sessionShellRoutes) setEnvironment(w http.ResponseWriter, r *http.Request) {
	sessionID, ok := sessionPathID(w, r)
	if !ok || !acceptJSON(w, r) {
		return
	}
	payload, ok := readV2Payload(w, r, "sessionEnvironment")
	if !ok {
		return
	}
	values := payload["variables"].(map[string]any)
	variables := make(map[string]string, len(values))
	for name, value := range values {
		variables[name] = value.(string)
	}
	defer routes.writer.lockMutations()()
	_, err := routes.writer.sessions.GetV2(r.Context(), sessionID)
	if err == nil {
		routes.shells.SetSessionEnvironment(sessionID, variables)
	}
	writeMutationResult(w, r, sessionID, err)
}

func (routes *sessionShellRoutes) execute(w http.ResponseWriter, r *http.Request) {
	sessionID, ok := fieldSessionPathID(w, r)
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
		var start *sessionShellStartError
		switch {
		case errors.Is(err, session.ErrNotFound):
			writeSessionNotFound(w, sessionID)
		case errors.As(err, &start):
			writeShellUnavailable(w, start.Error())
		default:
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
		writeShellUnavailable(w, "Session shell service is stopping")
	}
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
	cfg, err := config.LoadV2(cwd)
	if err != nil {
		return nil, err
	}
	preferred, _ := cfg["shell"].(string)
	shell := pty.ResolveNativeShell(preferred, false)
	run := &sessionShellRun{sessionID: sessionID, directory: directory, valid: true, done: make(chan struct{})}
	var projectionErr error
	process, err := routes.shells.Start(ctx, v2shell.StartOptions{
		Location: directory, Cwd: cwd, Command: command, Shell: shell, SessionID: sessionID,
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
		failure := &sessionShellStartError{message: shellSpawnMessage(command, shell, err)}
		return nil, routes.recordStartFailure(ctx, run, command, failure)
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

func (routes *sessionShellRoutes) recordStartFailure(ctx context.Context, run *sessionShellRun, command string, failure *sessionShellStartError) error {
	payload, err := json.Marshal(struct {
		Text        string            `json:"text"`
		Description string            `json:"description"`
		Metadata    map[string]string `json:"metadata"`
	}{
		Text:        "User shell command failed to start:\n" + command + "\n\n" + failure.Error(),
		Description: command,
		Metadata:    map[string]string{"source": "shell", "state": "error"},
	})
	if err != nil {
		return err
	}
	now := time.Now().UnixMilli()
	item := session.InboxItem{
		ID: id.Ascending(id.Message), SessionID: run.sessionID, Type: "synthetic",
		Delivery: inboxSteer, Time: session.InboxTime{Created: now}, Payload: payload,
	}
	commitCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	_, inserted, seq, err := routes.writer.sessions.EnqueueV2(commitCtx, item)
	if err != nil {
		return errors.Join(err, errors.New(failure.Error()))
	}
	if inserted {
		routes.writer.events.publishSession("session.inbox.enqueued", seq, 1, run.directory, inboxEventData{
			SessionID: item.SessionID, InboxID: item.ID,
			Item: &inboxPayload{Type: item.Type, Delivery: item.Delivery, Payload: item.Payload},
		}, item.SessionID, now)
	}
	return failure
}

func (routes *sessionShellRoutes) complete(run *sessionShellRun) {
	info, waitErr := run.process.Wait(context.Background())
	const historyLimit = 1 << 20
	const unavailable = "Shell command output is no longer available."
	var output v2shell.Output
	var captured string
	var truncated bool
	var readErr error
	if info.Status != v2shell.Killed {
		output, readErr = run.process.ReadOutput(0, historyLimit)
		if readErr == nil {
			captured, truncated, readErr = run.process.CaptureOutput(shellToolOutputLimit, shellNotificationLines)
		}
	}
	// Removal invalidates the retained output even if the process and its
	// completion worker observe the file just before it is unlinked.
	if info.Status == v2shell.Killed || errors.Is(readErr, os.ErrNotExist) {
		output = v2shell.Output{Output: unavailable, Cursor: int64(len(unavailable)), Size: int64(len(unavailable))}
		captured = unavailable
		readErr = nil
	}
	now := time.Now().UnixMilli()
	record := run.record
	record.Time.Completed = &now
	record.Status, record.Exit, record.Output = info.Status, info.Exit, &output
	raw, recordErr := json.Marshal(record)
	payload, payloadErr := shellNotification(info, captured, truncated, "")

	// Potentially large file reads and rendering run without excluding other
	// sessions. Only a still-owned run can commit the prepared result.
	defer routes.writer.lockMutations()()
	defer close(run.done)
	defer delete(routes.runs, run)
	if !run.valid {
		return
	}
	if err := errors.Join(recordErr, payloadErr); err != nil {
		run.err = err
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	item := session.InboxItem{
		ID: id.Ascending(id.Message), SessionID: run.sessionID, Type: "synthetic",
		Delivery: inboxSteer, Time: session.InboxTime{Created: now}, Payload: payload,
	}
	ended, enqueued, err := routes.writer.sessions.CompleteV2SessionShell(ctx, raw, item)
	if err != nil {
		run.err = err
		return
	}
	run.record = record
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

func shellNotification(info v2shell.Info, text string, truncated bool, jobID string) (json.RawMessage, error) {
	state := "completed"
	empty := text == ""
	meta := map[string]any{"source": "shell", "shellID": info.ID, "truncated": truncated}
	if empty {
		text = "(no output)"
	}
	switch {
	case info.LostReason != "":
		text = strings.TrimSuffix(text, "\n") + "\n\n" + info.LostReason
		meta["killed"] = true
	case info.Status == v2shell.Killed:
		state = "cancelled"
		if jobID == "" {
			text += "\n\nCancelled"
		} else {
			if empty {
				text = "Cancelled"
			}
			delete(meta, "truncated")
		}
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
	text = fmt.Sprintf("<background-result kind=\"shell\" id=\"%s\" state=\"%s\" command=\"%s\">\n%s\n</background-result>",
		info.ID, state, info.Command, text,
	)
	description := ""
	if jobID == "" {
		text = "The following shell command was executed by the user:\n" + text
	} else {
		meta["jobID"], description = jobID, info.Command
		if info.Status == v2shell.TimedOut {
			meta["timeout"] = true
		}
	}
	return json.Marshal(struct {
		Text        string         `json:"text"`
		Metadata    map[string]any `json:"metadata"`
		Description string         `json:"description,omitempty"`
	}{text, meta, description})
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
