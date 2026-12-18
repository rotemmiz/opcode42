package ptyhelper

import (
	"context"
	"errors"
	"fmt"
)

// Terminal is a process-daemon protocol 9 record, before public V2 projection.
type Terminal struct {
	ID         int64    `json:"id"`
	PID        int      `json:"pid"`
	Mode       string   `json:"mode"`
	Command    []string `json:"command"`
	Cwd        string   `json:"cwd"`
	Group      string   `json:"group_id"`
	OutputHead int64    `json:"output_head"`
	OutputTail int64    `json:"output_tail"`
	Lifecycle  struct {
		Status   string `json:"status"`
		ExitCode *int   `json:"exit_code"`
	} `json:"lifecycle"`
	PTY *struct {
		Title             string  `json:"title"`
		UserTitle         *string `json:"user_title"`
		ForegroundProcess *string `json:"foreground_process"`
		Rows              int     `json:"rows"`
		Cols              int     `json:"cols"`
	} `json:"pty"`
}

// CreateTerminal is the validated launch plan sent to the private helper.
type CreateTerminal struct {
	Program string            `json:"program"`
	Args    []string          `json:"args"`
	Cwd     string            `json:"cwd"`
	Title   string            `json:"title"`
	Group   string            `json:"group_id"`
	Env     map[string]string `json:"env"`
	Rows    int               `json:"rows"`
	Cols    int               `json:"cols"`
}

// TerminalSnapshot is an atomic screen and process view from the helper.
type TerminalSnapshot struct {
	Process    Terminal `json:"process"`
	Text       string   `json:"text"`
	Lines      []string `json:"lines"`
	Checkpoint []byte   `json:"checkpoint_base64"`
	CursorX    int      `json:"cursor_x"`
	CursorY    int      `json:"cursor_y"`
}

// RejectedError identifies a reply explicitly rejected by the helper.
type RejectedError struct{ Message string }

func (err *RejectedError) Error() string { return err.Message }

type terminalReply struct {
	Type      string     `json:"type"`
	Message   string     `json:"message"`
	Processes []Terminal `json:"processes"`
	TerminalSnapshot
}

func (c *Client) terminalRequest(ctx context.Context, request any, expected string) (terminalReply, error) {
	var reply terminalReply
	if err := c.Request(ctx, request, &reply); err != nil {
		return reply, err
	}
	return reply, checkResponse(reply.Type, reply.Message, expected)
}

func checkResponse(kind, message, expected string) error {
	if kind == "error" {
		return &RejectedError{Message: message}
	}
	if kind != expected {
		return fmt.Errorf("unexpected opencode-pty response: %s", kind)
	}
	return nil
}

// ListTerminals returns only the helper's PTY records.
func (c *Client) ListTerminals(ctx context.Context) ([]Terminal, error) {
	reply, err := c.terminalRequest(ctx, map[string]string{"op": "list", "mode": "pty"}, "processes")
	return reply.Processes, err
}

// FindTerminal returns nil if the ID does not name a retained terminal.
func (c *Client) FindTerminal(ctx context.Context, id int64) (*Terminal, error) {
	reply, err := c.terminalRequest(ctx, terminalIDRequest("get", id), "process")
	var rejected *RejectedError
	if errors.As(err, &rejected) || (err == nil && reply.Process.Mode != "pty") {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &reply.Process, nil
}

// CreateTerminal starts a program in a retained PTY.
func (c *Client) CreateTerminal(ctx context.Context, input CreateTerminal) (Terminal, error) {
	reply, err := c.terminalRequest(ctx, struct {
		Op string `json:"op"`
		CreateTerminal
	}{"create_pty", input}, "created")
	return reply.Process, err
}

// SnapshotTerminal reads the emulator checkpoint, display, and live grid.
func (c *Client) SnapshotTerminal(ctx context.Context, id int64) (TerminalSnapshot, error) {
	reply, err := c.terminalRequest(ctx, terminalIDRequest("snapshot", id), "snapshot")
	return reply.TerminalSnapshot, err
}

// ReadTerminalRows reads physical rows without taking control of the terminal.
func (c *Client) ReadTerminalRows(ctx context.Context, id int64, rows *int) (TerminalSnapshot, error) {
	request := terminalIDRequest("read_rows", id)
	if rows != nil {
		request["rows"] = *rows
	}
	reply, err := c.terminalRequest(ctx, request, "rows")
	return reply.TerminalSnapshot, err
}

// TerminalCommand sends a mutation that must be acknowledged by the helper.
func (c *Client) TerminalCommand(ctx context.Context, op string, id int64, fields map[string]any) error {
	request := terminalIDRequest(op, id)
	for name, value := range fields {
		request[name] = value
	}
	_, err := c.terminalRequest(ctx, request, "ok")
	return err
}

func terminalIDRequest(op string, id int64) map[string]any {
	return map[string]any{"op": op, "id": id}
}
