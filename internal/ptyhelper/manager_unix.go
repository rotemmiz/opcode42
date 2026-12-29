//go:build unix

package ptyhelper

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

const protocol = 9

type registration struct {
	InstanceID string `json:"instance_id"`
	PID        int    `json:"pid"`
	Protocol   int    `json:"protocol"`
	Socket     string `json:"socket"`
	Token      string `json:"token"`
}

type instance struct {
	directory string
	identity  string
	client    *Client
	owner     *Conn
	exited    <-chan struct{}
}

// Manager owns one lazily launched helper. The ownership connection controls
// process lifetime independently of the requests and terminal streams.
type Manager struct {
	binary string
	root   string
	mu     sync.Mutex
	active *instance
	closed bool
}

// NewManager configures an explicitly selected helper and private runtime root.
// The helper is not started until a caller creates a retained terminal.
func NewManager(binary, root string) (*Manager, error) {
	if !filepath.IsAbs(binary) || !filepath.IsAbs(root) {
		return nil, errors.New("PTY helper and runtime paths must be absolute")
	}
	if err := os.MkdirAll(root, 0o700); err != nil {
		return nil, fmt.Errorf("create PTY helper runtime: %w", err)
	}
	root, err := filepath.EvalSymlinks(root)
	if err != nil {
		return nil, fmt.Errorf("resolve PTY helper runtime: %w", err)
	}
	if err := privateOwnedPath(root, os.ModeDir); err != nil {
		return nil, err
	}
	return &Manager{binary: binary, root: root}, nil
}

// Client returns the current instance. Read-only callers can decline to start
// a helper, in which case a missing instance returns a nil client.
func (m *Manager) Client(ctx context.Context, start bool) (*Client, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed {
		return nil, errors.New("PTY helper manager is closed")
	}
	if active := m.current(); active != nil {
		return active.client, nil
	}
	if !start {
		return nil, nil
	}
	return m.start(ctx)
}

// current checks liveness while m.mu is held.
func (m *Manager) current() *instance {
	active := m.active
	if active == nil {
		return nil
	}
	select {
	case <-active.exited:
	default:
		// An adopted helper has no local Wait handle. Inspect the owner
		// connection without consuming a pending protocol response.
		if !ownerDisconnected(active.owner) {
			return active
		}
	}
	_ = active.owner.Close()
	m.active = nil
	return nil
}

func ownerDisconnected(owner *Conn) bool {
	socket := owner.socket.(*net.UnixConn)
	raw, err := socket.SyscallConn()
	if err != nil {
		return errors.Is(err, net.ErrClosed)
	}
	var disconnected bool
	err = raw.Control(func(fd uintptr) {
		var probe [1]byte
		read, _, err := unix.Recvfrom(int(fd), probe[:], unix.MSG_DONTWAIT|unix.MSG_PEEK)
		disconnected = (err == nil && read == 0) || errors.Is(err, unix.ECONNRESET) || errors.Is(err, unix.ENOTCONN)
	})
	return disconnected || errors.Is(err, net.ErrClosed)
}

func (m *Manager) start(ctx context.Context) (*Client, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	name := "opcode42-" + rand.Text()
	directory := filepath.Join(m.root, name)
	cmd := exec.Command(m.binary, "daemon", "--runtime-dir", m.root, "--name", name) //nolint:gosec // absolute configured executable
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	for _, key := range []string{"HOME", "PATH", "LANG", "LC_ALL", "LC_CTYPE"} {
		if value, ok := os.LookupEnv(key); ok {
			cmd.Env = append(cmd.Env, key+"="+value)
		}
	}
	if cmd.Env == nil {
		cmd.Env = []string{}
	}
	if err := cmd.Start(); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, fmt.Errorf("ENOENT: no such file or directory, posix_spawn '%s'", m.binary)
		}
		return nil, fmt.Errorf("start PTY helper: %w", err)
	}
	exited := make(chan struct{})
	go func() { _ = cmd.Wait(); close(exited) }()
	startup, cancel := context.WithTimeout(ctx, 4*time.Second)
	defer cancel()
	reg, err := waitRegistration(startup, directory, exited)
	if err != nil {
		_ = cmd.Process.Kill()
		return nil, err
	}
	if reg.PID != cmd.Process.Pid {
		_ = cmd.Process.Kill()
		return nil, errors.New("PTY helper registration has an unexpected process identity")
	}
	active, err := claim(startup, directory, reg, "")
	if err != nil {
		_ = cmd.Process.Kill()
		return nil, err
	}
	active.exited = exited
	m.active = active
	return active.client, nil
}

func waitRegistration(ctx context.Context, directory string, exited <-chan struct{}) (registration, error) {
	ticker := time.NewTicker(20 * time.Millisecond)
	defer ticker.Stop()
	for {
		reg, err := readRegistration(directory)
		if !errors.Is(err, os.ErrNotExist) {
			return reg, err
		}
		select {
		case <-ctx.Done():
			return registration{}, fmt.Errorf("wait for PTY helper registration: %w", ctx.Err())
		case <-exited:
			return registration{}, errors.New("PTY helper exited before registering")
		case <-ticker.C:
		}
	}
}

// Adopt claims the instance of an old HTTP listener through the existing
// registration. It accepts registrations only inside this manager's root.
func (m *Manager) Adopt(ctx context.Context, handoff Handoff) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed || m.current() != nil {
		return errors.New("PTY helper manager cannot adopt another owner")
	}
	directory := filepath.Clean(handoff.Directory)
	if filepath.Dir(directory) != m.root || handoff.Ticket == "" || handoff.ExpiresAt <= time.Now().UnixMilli() {
		return errors.New("invalid or expired PTY helper handoff")
	}
	reg, err := readRegistration(directory)
	if err != nil {
		return err
	}
	if reg.InstanceID != handoff.InstanceID {
		return errors.New("PTY helper handoff identity does not match the registration")
	}
	m.active, err = claim(ctx, directory, reg, handoff.Ticket)
	return err
}

func claim(ctx context.Context, directory string, reg registration, ticket string) (*instance, error) {
	client := NewClient(reg.Socket, reg.Token)
	var ping struct {
		Type     string `json:"type"`
		PID      int    `json:"pid"`
		Protocol int    `json:"protocol"`
	}
	if err := client.Request(ctx, map[string]string{"op": "ping"}, &ping); err != nil {
		return nil, err
	}
	if ping.Type != "pong" || ping.PID != reg.PID || ping.Protocol != protocol {
		return nil, errors.New("PTY helper identity or protocol mismatch")
	}
	request := map[string]string{"op": "own", "instance_id": reg.InstanceID}
	if ticket != "" {
		request["ticket"] = ticket
	}
	var owned struct{ Type string }
	owner, err := client.Open(ctx, request, &owned)
	if err != nil {
		return nil, err
	}
	if owned.Type != "owned" {
		_ = owner.Close()
		return nil, errors.New("PTY helper did not accept ownership")
	}
	return &instance{directory: directory, identity: reg.InstanceID, client: client, owner: owner}, nil
}

func readRegistration(directory string) (registration, error) {
	path := filepath.Join(directory, "service.json")
	// The helper sets the directory's final mode before publishing this file.
	if err := privateOwnedPath(path, 0); err != nil {
		return registration{}, err
	}
	if err := privateOwnedPath(directory, os.ModeDir); err != nil {
		return registration{}, err
	}
	file, err := os.Open(path)
	if err != nil {
		return registration{}, err
	}
	defer func() { _ = file.Close() }()
	var reg registration
	if err := json.NewDecoder(io.LimitReader(file, 16*1024)).Decode(&reg); err != nil {
		return registration{}, fmt.Errorf("parse PTY helper registration: %w", err)
	}
	socketRoot := fmt.Sprintf("/tmp/opencode-pty-%d", os.Geteuid())
	if reg.InstanceID == "" || reg.Token == "" || reg.Protocol != protocol || reg.PID <= 1 || filepath.Dir(reg.Socket) != socketRoot {
		return registration{}, errors.New("invalid PTY helper registration")
	}
	if err := privateOwnedPath(socketRoot, os.ModeDir); err != nil {
		return registration{}, err
	}
	if err := privateOwnedPath(reg.Socket, os.ModeSocket); err != nil {
		return registration{}, err
	}
	return reg, nil
}

func privateOwnedPath(path string, kind os.FileMode) error {
	info, err := os.Lstat(path)
	if err != nil {
		return err
	}
	stat, ok := info.Sys().(*syscall.Stat_t)
	if info.Mode().Type() != kind || info.Mode().Perm()&0o077 != 0 || !ok || int(stat.Uid) != os.Geteuid() {
		return fmt.Errorf("PTY helper path is not private to this user: %s", path)
	}
	return nil
}

// PrepareHandoff asks the helper to retain terminals when this owner disconnects.
func (m *Manager) PrepareHandoff(ctx context.Context) (*Handoff, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	active := m.current()
	if active == nil {
		return nil, nil
	}
	var reply struct {
		Type      string `json:"type"`
		Ticket    string `json:"ticket"`
		ExpiresAt int64  `json:"expires_at"`
	}
	if err := active.owner.Exchange(ctx, map[string]string{"op": "prepare_handoff"}, &reply); err != nil {
		return nil, err
	}
	if reply.Type != "handoff" || reply.Ticket == "" || reply.ExpiresAt <= time.Now().UnixMilli() {
		return nil, errors.New("PTY helper rejected handoff preparation")
	}
	return &Handoff{active.directory, active.identity, reply.Ticket, reply.ExpiresAt}, nil
}

// Shutdown explicitly stops the helper, including during a prepared handoff.
func (m *Manager) Shutdown(ctx context.Context) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	active := m.current()
	if active == nil {
		return nil
	}
	var reply struct{ Type string }
	if err := active.owner.Exchange(ctx, map[string]string{"op": "shutdown"}, &reply); err != nil {
		return err
	}
	if reply.Type != "ok" {
		return errors.New("PTY helper rejected explicit shutdown")
	}
	_ = active.owner.Close()
	m.active = nil
	return nil
}

// Close disconnects the owner; the helper ends unless it has a valid handoff.
func (m *Manager) Close() {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.closed = true
	if m.active != nil {
		_ = m.active.owner.Close()
		m.active = nil
	}
}
