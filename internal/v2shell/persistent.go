package v2shell

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/rotemmiz/opcode42/internal/ptyhelper"
)

// PipeHelper is the listener's shared process-daemon owner.
type PipeHelper interface {
	Client(context.Context, bool) (*ptyhelper.Client, error)
}

// ToolShellOwner binds a shell and its original tool call to one session incarnation.
type ToolShellOwner struct {
	Slug           string `json:"slug"`
	Created        int64  `json:"created"`
	NotificationID string `json:"notificationID"`
	AssistantID    string `json:"assistantID,omitempty"`
	CallID         string `json:"callID,omitempty"`
	RestartID      string `json:"restartID,omitempty"`
	Automation     bool   `json:"automation,omitempty"`
}

func (owner ToolShellOwner) hasToolCall() bool {
	return owner.AssistantID != "" && owner.CallID != "" && owner.RestartID != ""
}

// RecoveredToolShell associates an adopted pipe with its session.
type RecoveredToolShell struct {
	SessionID  string
	Location   string
	Owner      ToolShellOwner
	Process    *Process
	Background bool
	Finished   bool
}

type storedToolShell struct {
	ID         string         `json:"id"`
	SessionID  string         `json:"sessionID"`
	Location   string         `json:"location"`
	Command    string         `json:"command"`
	Shell      string         `json:"shell"`
	Metadata   map[string]any `json:"metadata"`
	Owner      ToolShellOwner `json:"owner"`
	Deadline   time.Time      `json:"deadline,omitempty"`
	Background bool           `json:"background"`
	StopReason Status         `json:"stopReason,omitempty"`
}

type pipeMetadata struct {
	Shell storedToolShell `json:"opcode42_shell"`
}

type retainedPipe struct {
	client   *ptyhelper.Client
	id       int64
	state    storedToolShell
	stopWait context.CancelFunc
}

// UsePipeHelper takes back tool shells from an adopted helper.
// A fresh listener remains lazy and takes no ownership until a tool needs it.
func (m *Manager) UsePipeHelper(ctx context.Context, helper PipeHelper) ([]RecoveredToolShell, error) {
	m.helper = helper
	client, err := helper.Client(ctx, false)
	if err != nil || client == nil {
		return nil, err
	}
	records, err := client.ListPipes(ctx)
	if err != nil {
		return nil, err
	}
	var recovered []RecoveredToolShell
	for _, record := range records {
		var metadata pipeMetadata
		if record.Output == nil || json.Unmarshal(record.Output.Metadata, &metadata) != nil {
			continue
		}
		state := metadata.Shell
		if (!state.Background && !state.Owner.Automation && !state.Owner.hasToolCall()) || state.Owner.NotificationID == "" || state.SessionID == "" ||
			!filepath.IsAbs(state.Location) || !strings.HasPrefix(state.ID, "sh_") || filepath.Base(state.ID) != state.ID {
			continue
		}
		path := shellOutputPath(state.Location, state.ID)
		p := &Process{manager: m, location: state.Location, session: state.SessionID, path: path,
			done: make(chan struct{}), notificationID: state.Owner.NotificationID,
			info: Info{ID: state.ID, Status: Running, Command: state.Command, Cwd: record.Cwd, Shell: state.Shell,
				File: filepath.Join(m.outputDir, path), Metadata: state.Metadata}}
		reap, err := m.attachPipe(p, client, record, state)
		if err != nil {
			slog.Warn("skip retained shell", "shell", state.ID, "error", err)
			continue
		}
		recovered = append(recovered, RecoveredToolShell{
			SessionID: state.SessionID, Location: state.Location, Owner: state.Owner, Process: p,
			Background: state.Background, Finished: record.Lifecycle.Status != "running",
		})
		go reap()
	}
	return recovered, nil
}

func (m *Manager) startPipe(ctx context.Context, p *Process, client *ptyhelper.Client,
	program string, args, env []string, owner ToolShellOwner, timeout time.Duration) (*Process, func(), error) {
	state := storedToolShell{ID: p.info.ID, SessionID: p.session, Location: p.location, Command: p.info.Command,
		Shell: p.info.Shell, Metadata: p.info.Metadata, Owner: owner}
	if timeout > 0 {
		state.Deadline = time.Now().Add(timeout)
	}
	environment := make(map[string]string, len(env))
	for _, entry := range env {
		if key, value, ok := strings.Cut(entry, "="); ok {
			environment[key] = value
		}
	}
	record, err := client.CreatePipe(ctx, ptyhelper.CreatePipe{Program: program, Args: args, Cwd: p.info.Cwd,
		Env: environment, Group: p.session, OutputPath: p.info.File, Metadata: pipeMetadata{state}})
	if err != nil {
		var rejected *ptyhelper.RejectedError
		if errors.As(err, &rejected) {
			_ = m.output.Remove(p.path)
		}
		return nil, nil, err
	}
	reap, err := m.attachPipe(p, client, record, state)
	if err != nil {
		cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Second)
		defer cancel()
		return nil, nil, errors.Join(err, client.RemovePipe(cleanup, record.ID))
	}
	return p, reap, nil
}

func (m *Manager) attachPipe(p *Process, client *ptyhelper.Client, record ptyhelper.Pipe, state storedToolShell) (func(), error) {
	if record.ID <= 0 || record.Mode != "pipe" || record.Output == nil || record.Output.Path != p.info.File {
		return nil, errors.New("unexpected retained shell output path")
	}
	file, err := m.output.OpenFile(p.path, outputReadFlags, 0)
	if err != nil && (!state.Background || !errors.Is(err, os.ErrNotExist)) {
		return nil, err
	}
	if file != nil {
		defer func() { _ = file.Close() }()
		info, err := file.Stat()
		if err != nil {
			return nil, err
		}
		if !info.Mode().IsRegular() || info.Mode().Perm()&0o077 != 0 {
			return nil, errors.New("retained shell output must be a private regular file")
		}
		if p.original != nil && !os.SameFile(p.original, info) {
			return nil, errors.New("retained shell output file changed")
		}
		p.original = info
	}
	ctx, cancel := context.WithCancel(context.Background())
	p.pipe = &retainedPipe{client: client, id: record.ID, state: state, stopWait: cancel}
	p.info.PID, p.info.Time.Started = record.PID, record.StartedAt
	p.stop = state.StopReason
	m.processes[p.info.ID] = p
	running := record.Lifecycle.Status == "running"
	deadline := state.Deadline
	if !running || state.StopReason != "" {
		deadline = time.Time{}
	}
	return func() {
		if running && state.StopReason != "" {
			// The previous listener owned the stop's grace timer.
			p.signal(true)
		}
		p.reapPipe(ctx, deadline)
	}, nil
}

func (p *Process) reapPipe(ctx context.Context, deadline time.Time) {
	defer close(p.done)
	defer p.pipe.stopWait()
	if !deadline.IsZero() {
		timer := time.AfterFunc(time.Until(deadline), func() { p.terminate(TimedOut) })
		defer timer.Stop()
	}
	exit, err := p.pipe.client.WaitPipe(ctx, p.pipe.id)
	p.mu.Lock()
	if p.grace != nil {
		p.grace.Stop()
	}
	if ctx.Err() != nil {
		p.waitErr = ctx.Err()
		p.mu.Unlock()
		return
	}
	p.info.Status = Exited
	if p.stop != "" {
		p.info.Status = p.stop
	} else if err != nil {
		p.info.Status = Killed
		p.info.LostReason = "Command was killed: the process daemon stopped"
	}
	if exit.ExitedAt == 0 {
		exit.ExitedAt = time.Now().UnixMilli()
	}
	p.info.Time.Completed, p.info.Exit, p.info.Signal = &exit.ExitedAt, exit.ExitCode, exit.Signal
	p.outputSize, p.outputNewlines = exit.OutputTail, exit.OutputLines
	p.waitErr = err
	if exit.OutputError != "" {
		p.waitErr = errors.Join(err, errors.New(exit.OutputError))
	}
	info := cloneInfo(p.info)
	p.mu.Unlock()
	if p.manager.onExit != nil {
		p.manager.onExit(p.location, info)
	}
}

// Background records that a detached pipe needs a completion after handoff.
func (p *Process) Background(ctx context.Context) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.pipe == nil || p.pipe.state.Background {
		return nil
	}
	state := p.pipe.state
	state.Background, state.StopReason = true, p.stop
	return p.setPipeMetadata(ctx, state)
}

// storeStopReason runs under p.mu, before signalling the retained pipe.
func (p *Process) storeStopReason() {
	if p.pipe == nil || !p.pipe.state.Background {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	state := p.pipe.state
	state.StopReason = p.stop
	if err := p.setPipeMetadata(ctx, state); err != nil {
		slog.Warn("retain shell stop during handoff", "shell", p.info.ID, "error", err)
	}
}

func (p *Process) setPipeMetadata(ctx context.Context, state storedToolShell) error {
	if err := p.pipe.client.SetPipeMetadata(ctx, p.pipe.id, pipeMetadata{state}); err != nil {
		return err
	}
	p.pipe.state = state
	return nil
}

// NotificationID is the inbox receipt reused for a shell's completion.
func (p *Process) NotificationID() string { return p.notificationID }

// PrepareHandoff preserves bound tool pipes during shutdown until expires.
func (m *Manager) PrepareHandoff(expires time.Time) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.handoffBy = expires
}

// HandingOff reports whether a foreground wait can leave its pipe for the
// replacement listener. A user stop still owns cancellation.
func (p *Process) HandingOff() bool {
	p.manager.mu.Lock()
	prepared := time.Now().Before(p.manager.handoffBy)
	p.manager.mu.Unlock()
	p.mu.Lock()
	defer p.mu.Unlock()
	return prepared && p.retainForHandoff()
}

// retainForHandoff is called with p.mu held.
func (p *Process) retainForHandoff() bool {
	return p.pipe != nil && (p.pipe.state.Background || (p.stop == "" && p.pipe.state.Owner.hasToolCall()))
}

func (p *Process) detachPipe() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	if !p.retainForHandoff() {
		return false
	}
	p.pipe.stopWait()
	return true
}
