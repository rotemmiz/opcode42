// Package v2shell owns non-interactive shell processes and their output for
// the native daemon. A process belongs to a location independently of its cwd.
package v2shell

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"sync"
	"time"

	"github.com/rotemmiz/opcode42/internal/id"
	"github.com/rotemmiz/opcode42/internal/pty"
	"github.com/rotemmiz/opcode42/internal/ptyhelper"
)

const (
	defaultTerminationGrace = 250 * time.Millisecond
	shellIDPrefix           = id.Prefix("sh")
)

var (
	// ErrNotFound means the requested shell is absent in this location.
	ErrNotFound = errors.New("shell command not found")
	// ErrClosed means the daemon is disposing its shell manager.
	ErrClosed = errors.New("shell manager closed")
)

// Status is the observable state of a retained shell command.
type Status string

// The states are the shell's native lifecycle values.
const (
	Running  Status = "running"
	Exited   Status = "exited"
	TimedOut Status = "timeout"
	Killed   Status = "killed"
)

// Times contains Unix millisecond timestamps.
type Times struct {
	Started   int64  `json:"started"`
	Completed *int64 `json:"completed,omitempty"`
}

// Info describes a shell process. Exit is set for a numeric exit, including 0.
type Info struct {
	ID       string         `json:"id"`
	Status   Status         `json:"status"`
	Command  string         `json:"command"`
	Cwd      string         `json:"cwd"`
	Shell    string         `json:"shell"`
	File     string         `json:"file"`
	PID      int            `json:"pid"`
	Exit     *int           `json:"exit,omitempty"`
	Signal   string         `json:"signal,omitempty"`
	Metadata map[string]any `json:"metadata"`
	Time     Times          `json:"time"`

	// LostReason distinguishes a lost process from an explicit stop.
	LostReason string `json:"-"`
}

// StartOptions supplies the resolved location, configuration and caller
// metadata. Timeout ends the process itself. Use Wait with a separate context
// to stop observing a process while it continues in the background.
type StartOptions struct {
	Location  string
	Cwd       string
	Command   string
	Shell     string
	SessionID string
	Metadata  map[string]any
	Timeout   time.Duration
	Tool      *ToolShellOwner
}

// Manager tracks active shells and retains completed command output until
// explicit removal. The root is dedicated to this daemon's shell output.
type Manager struct {
	mu          sync.Mutex
	output      *os.Root
	outputDir   string
	processes   map[string]*Process
	environment map[string][]string
	onExit      func(string, Info)
	helper      PipeHelper
	handoffBy   time.Time
	closed      bool
	done        chan struct{}
	closeErr    error
}

// Process is a location-scoped handle. Wait does not change its lifetime.
type Process struct {
	mu                         sync.Mutex
	manager                    *Manager
	info                       Info
	location                   string
	session                    string
	path                       string
	original                   os.FileInfo
	cmd                        *exec.Cmd
	pipe                       *retainedPipe
	notificationID             string
	done                       chan struct{}
	stop                       Status
	grace                      *time.Timer
	waitErr                    error
	outputSize, outputNewlines int64
}

// NewManager opens a private directory for retained shell output. The exit
// observer is called after terminal info and output are available, before Wait
// unblocks. It must return without waiting on the observed shell.
func NewManager(outputRoot string, onExit func(location string, info Info)) (*Manager, error) {
	directory, err := filepath.Abs(outputRoot)
	if err != nil {
		return nil, fmt.Errorf("resolve shell output directory: %w", err)
	}
	if err := os.MkdirAll(directory, 0o700); err != nil {
		return nil, fmt.Errorf("create shell output directory: %w", err)
	}
	info, err := os.Lstat(directory)
	if err != nil {
		return nil, fmt.Errorf("stat shell output directory: %w", err)
	}
	if !info.IsDir() || info.Mode().Perm()&0o077 != 0 {
		return nil, errors.New("shell output directory must be private")
	}
	root, err := os.OpenRoot(directory)
	if err != nil {
		return nil, fmt.Errorf("open shell output directory: %w", err)
	}
	return &Manager{
		output: root, outputDir: directory, processes: make(map[string]*Process),
		environment: make(map[string][]string),
		onExit:      onExit, done: make(chan struct{}),
	}, nil
}

// SetSessionEnvironment replaces the base environment for future local shells.
// An empty replacement clears the inherited environment.
func (m *Manager) SetSessionEnvironment(sessionID string, variables map[string]string) {
	entries := make([]string, 0, len(variables))
	for name, value := range variables {
		entries = append(entries, name+"="+value)
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.environment[sessionID] = entries
}

// Start launches a shell within the selected location. The start observer is
// called before exit delivery and must return without waiting on the shell.
// The context governs admission only. Remove and Close own process cancellation.
func (m *Manager) Start(ctx context.Context, input StartOptions, onStart func(Info)) (*Process, error) {
	p, reap, err := m.start(ctx, input)
	if err != nil {
		return nil, err
	}
	defer func() { go reap() }()
	if onStart != nil {
		onStart(p.Info())
	}
	return p, nil
}

func (m *Manager) start(ctx context.Context, input StartOptions) (*Process, func(), error) {
	if input.Location == "" || input.Timeout < 0 {
		return nil, nil, errors.New("invalid shell location or timeout")
	}
	location := filepath.Clean(input.Location)
	cwd := filepath.Clean(input.Cwd)
	if !filepath.IsAbs(cwd) {
		cwd = filepath.Join(location, cwd)
	}
	if !filepath.IsAbs(cwd) {
		return nil, nil, errors.New("shell working directory must be absolute")
	}
	shell := input.Shell
	if shell == "" {
		shell = pty.ResolveNativeShell("", false)
	}
	cmd := exec.Command(shell, pty.NativeShellArgs(shell, input.Command)...) //nolint:gosec // the authorized shell command is user-supplied
	cmd.Dir = cwd
	if err := configureProcessGroup(cmd); err != nil {
		return nil, nil, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed {
		return nil, nil, ErrClosed
	}
	if err := ctx.Err(); err != nil {
		return nil, nil, err
	}
	environmentSession := input.SessionID
	if environmentSession == "" {
		environmentSession, _ = input.Metadata["sessionID"].(string)
	}
	if entries, replaced := m.environment[environmentSession]; replaced {
		cmd.Env = append(cmd.Env, entries...)
	} else {
		cmd.Env = cmd.Environ()
	}
	cmd.Env = append(cmd.Env, "TERM=xterm-256color", "OPENCODE_TERMINAL=1")
	shellID := id.Ascending(shellIDPrefix)
	path := shellOutputPath(location, shellID)
	if err := m.output.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, nil, fmt.Errorf("create shell output scope: %w", err)
	}
	metadata := cloneMetadata(input.Metadata)
	if metadata == nil {
		metadata = map[string]any{}
	}
	p := &Process{manager: m, location: location, session: input.SessionID, path: path, done: make(chan struct{}),
		info: Info{ID: shellID, Status: Running, Command: input.Command, Cwd: cwd, Shell: shell,
			File: filepath.Join(m.outputDir, path), Metadata: metadata}}
	file, err := m.output.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return nil, nil, fmt.Errorf("create shell output file: %w", err)
	}
	p.original, err = file.Stat()
	if err != nil {
		_ = file.Close()
		_ = m.output.Remove(path)
		return nil, nil, fmt.Errorf("stat shell output file: %w", err)
	}
	if input.Tool != nil {
		p.notificationID = input.Tool.NotificationID
		if m.helper != nil {
			if client, err := m.helper.Client(ctx, true); err == nil && client != nil {
				_ = file.Close()
				return m.startPipe(ctx, p, client, cmd.Path, cmd.Args[1:], cmd.Env, *input.Tool, input.Timeout)
			}
		}
	}
	spool := &outputSpool{file: file}
	if err = ctx.Err(); err == nil {
		// exec copies a shared pipe into this writer. The pipe stays open when
		// a background child inherits it, so the group remains addressable.
		cmd.Stdout, cmd.Stderr = spool, spool
		err = cmd.Start()
	}
	if err != nil {
		_ = file.Close()
		_ = m.output.Remove(path)
		return nil, nil, fmt.Errorf("start shell %s: %w", shell, err)
	}
	started := time.Now()
	p.cmd = cmd
	p.info.PID, p.info.Time.Started = cmd.Process.Pid, started.UnixMilli()
	m.processes[shellID] = p
	return p, func() { p.reap(spool, started, input.Timeout) }, nil
}

func shellOutputPath(location, shellID string) string {
	return filepath.Join(fmt.Sprintf("%x", sha256.Sum256([]byte(location))), shellID+".out")
}

func (p *Process) reap(spool *outputSpool, started time.Time, timeout time.Duration) {
	defer close(p.done)
	if timeout > 0 {
		timer := time.AfterFunc(time.Until(started.Add(timeout)), func() { p.terminate(TimedOut) })
		defer timer.Stop()
	}
	waitErr := p.cmd.Wait()
	var exitErr *exec.ExitError
	if errors.As(waitErr, &exitErr) {
		waitErr = nil // a nonzero exit or signal belongs in Info
	}
	waitErr = errors.Join(waitErr, spool.file.Close())

	p.mu.Lock()
	if p.grace != nil {
		p.grace.Stop()
		// The leader can finish before a descendant that handles SIGTERM.
		signalGroup(p.cmd.Process, true)
	}
	completed := time.Now().UnixMilli()
	p.info.Time.Completed = &completed
	p.info.Status = Exited
	if p.stop != "" {
		p.info.Status = p.stop
	}
	p.info.Exit, p.info.Signal = processOutcome(p.cmd.ProcessState)
	p.waitErr = waitErr
	p.outputSize, p.outputNewlines = spool.size, spool.newlines
	info := cloneInfo(p.info)
	p.mu.Unlock()
	if p.manager.onExit != nil {
		p.manager.onExit(p.location, info)
	}
}

func (p *Process) terminate(status Status) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.info.Status != Running || p.stop != "" {
		return false
	}
	p.stop = status
	p.storeStopReason()
	p.signal(false)
	p.grace = time.AfterFunc(defaultTerminationGrace, func() {
		p.mu.Lock()
		defer p.mu.Unlock()
		if p.info.Status == Running {
			p.signal(true)
		}
	})
	return true
}

func (p *Process) signal(force bool) {
	if p.pipe == nil {
		signalGroup(p.cmd.Process, force)
		return
	}
	signal := "SIGTERM"
	if force {
		signal = "SIGKILL"
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	_ = p.pipe.client.SignalPipe(ctx, p.pipe.id, signal)
}

// Stop requests termination of a running group, retaining its output.
func (p *Process) Stop() bool {
	return p.terminate(Killed)
}

// Info returns an owned snapshot of the shell's current state.
func (p *Process) Info() Info {
	p.mu.Lock()
	defer p.mu.Unlock()
	return cloneInfo(p.info)
}

func cloneInfo(info Info) Info {
	info.Metadata = cloneMetadata(info.Metadata)
	if info.Exit != nil {
		exit := *info.Exit
		info.Exit = &exit
	}
	if info.Time.Completed != nil {
		completed := *info.Time.Completed
		info.Time.Completed = &completed
	}
	return info
}

func cloneMetadata(metadata map[string]any) map[string]any {
	result := maps.Clone(metadata)
	for key, value := range result {
		result[key] = cloneMetadataValue(value)
	}
	return result
}

func cloneMetadataValue(value any) any {
	switch value := value.(type) {
	case map[string]any:
		return cloneMetadata(value)
	case []any:
		result := make([]any, len(value))
		for i, item := range value {
			result[i] = cloneMetadataValue(item)
		}
		return result
	default:
		return value
	}
}

// Wait waits for the process and its exit observer. Cancellation only stops
// the observation. The returned Info retains a nonzero exit as ordinary data.
func (p *Process) Wait(ctx context.Context) (Info, error) {
	select {
	case <-p.done:
		return p.Info(), p.waitErr
	default:
	}
	select {
	case <-p.done:
		return p.Info(), p.waitErr
	case <-ctx.Done():
		return p.Info(), ctx.Err()
	}
}

// Get returns the shell in the selected location, including retained completions.
func (m *Manager) Get(location, shellID string) (*Process, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	p := m.processes[shellID]
	if p == nil || p.location != filepath.Clean(location) {
		return nil, ErrNotFound
	}
	return p, nil
}

// List returns running commands in creation order for the selected location.
func (m *Manager) List(location string) []Info {
	m.mu.Lock()
	defer m.mu.Unlock()
	location = filepath.Clean(location)
	out := []Info{}
	for _, p := range m.processes {
		if p.location == location {
			if info := p.Info(); info.Status == Running {
				out = append(out, info)
			}
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out
}

// Remove terminates the shell group and removes its retained output. When a
// caller disconnects during cleanup, a retry can still find and remove it.
func (m *Manager) Remove(ctx context.Context, location, shellID string) (bool, error) {
	p, err := m.Get(location, shellID)
	if errors.Is(err, ErrNotFound) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	p.terminate(Killed)
	return m.remove(ctx, p)
}

func (m *Manager) remove(ctx context.Context, p *Process) (bool, error) {
	select {
	case <-p.done:
	case <-ctx.Done():
		return false, ctx.Err()
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.processes[p.info.ID] != p {
		return false, nil
	}
	if p.pipe != nil {
		if err := p.pipe.client.RemovePipe(ctx, p.pipe.id); err != nil {
			var rejected *ptyhelper.RejectedError
			if !errors.As(err, &rejected) {
				// A departed helper no longer owns this pipe. The retained file
				// still belongs to this listener and can be removed locally.
				active, checkErr := m.helper.Client(ctx, false)
				if checkErr != nil || active == p.pipe.client {
					return false, err
				}
			}
		}
	}
	if err := m.output.Remove(p.path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return false, fmt.Errorf("remove shell output: %w", err)
	}
	delete(m.processes, p.info.ID)
	return true, nil
}

// RemoveSession removes all shells owned by the supplied session.
func (m *Manager) RemoveSession(ctx context.Context, sessionID string) error {
	if sessionID == "" {
		return nil
	}
	m.mu.Lock()
	delete(m.environment, sessionID)
	owned := make([]*Process, 0)
	for _, p := range m.processes {
		if p.session == sessionID {
			owned = append(owned, p)
		}
	}
	m.mu.Unlock()
	for _, p := range owned {
		p.terminate(Killed)
	}
	var err error
	for _, p := range owned {
		_, removeErr := m.remove(ctx, p)
		err = errors.Join(err, removeErr)
	}
	return err
}

// Close stops admissions and terminates active shell groups, preserving
// bound tool pipes during a prepared handoff. Completed output files stay on
// disk. A later Close can finish waiting if the first caller's context expires.
func (m *Manager) Close(ctx context.Context) error {
	m.mu.Lock()
	if !m.closed {
		m.closed = true
		processes := make([]*Process, 0, len(m.processes))
		for _, p := range m.processes {
			processes = append(processes, p)
		}
		go m.close(processes, time.Now().Before(m.handoffBy))
	}
	m.mu.Unlock()
	select {
	case <-m.done:
		return m.closeErr
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (m *Manager) close(processes []*Process, handoff bool) {
	for _, p := range processes {
		if !handoff || !p.detachPipe() {
			p.terminate(Killed)
		}
	}
	for _, p := range processes {
		<-p.done
	}
	m.mu.Lock()
	clear(m.processes)
	m.closeErr = m.output.Close()
	close(m.done)
	m.mu.Unlock()
}
