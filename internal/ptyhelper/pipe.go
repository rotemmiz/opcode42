package ptyhelper

import (
	"context"
	"encoding/json"
)

// Pipe is a non-interactive process retained by the same helper as PTYs.
type Pipe struct {
	ID        int64  `json:"id"`
	PID       int    `json:"pid"`
	Mode      string `json:"mode"`
	Cwd       string `json:"cwd"`
	StartedAt int64  `json:"started_at"`
	Lifecycle struct {
		Status string `json:"status"`
	} `json:"lifecycle"`
	Output *struct {
		Path     string          `json:"output_path"`
		Metadata json.RawMessage `json:"metadata"`
	} `json:"pipe"`
}

// CreatePipe specifies a command writing to an absolute, caller-owned path.
type CreatePipe struct {
	Program    string            `json:"program"`
	Args       []string          `json:"args"`
	Cwd        string            `json:"cwd"`
	Env        map[string]string `json:"env"`
	Group      string            `json:"group_id"`
	OutputPath string            `json:"output_path"`
	Metadata   any               `json:"metadata"`
}

// PipeExit reports the completed output file and the process result.
type PipeExit struct {
	ExitCode    *int   `json:"exit_code"`
	Signal      string `json:"signal"`
	OutputTail  int64  `json:"final_offset"`
	OutputLines int64  `json:"output_lines"`
	OutputError string `json:"output_error"`
	ExitedAt    int64  `json:"exited_at"`
}

type pipeReply struct {
	Type      string `json:"type"`
	Message   string `json:"message"`
	Process   Pipe   `json:"process"`
	Processes []Pipe `json:"processes"`
	PipeExit
}

func (c *Client) pipeRequest(ctx context.Context, request any, expected string) (pipeReply, error) {
	var reply pipeReply
	if err := c.Request(ctx, request, &reply); err != nil {
		return reply, err
	}
	return reply, checkResponse(reply.Type, reply.Message, expected)
}

// CreatePipe starts a non-interactive command with combined output.
func (c *Client) CreatePipe(ctx context.Context, input CreatePipe) (Pipe, error) {
	reply, err := c.pipeRequest(ctx, struct {
		Op string `json:"op"`
		CreatePipe
	}{"create_pipe", input}, "created")
	return reply.Process, err
}

// ListPipes lists the helper's non-interactive commands.
func (c *Client) ListPipes(ctx context.Context) ([]Pipe, error) {
	reply, err := c.pipeRequest(ctx, map[string]string{"op": "list", "mode": "pipe"}, "processes")
	return reply.Processes, err
}

// WaitPipe observes a pipe through exit without stopping it on cancellation.
func (c *Client) WaitPipe(ctx context.Context, id int64) (PipeExit, error) {
	// A wait can last as long as the command. The caller cancels observation
	// when relinquishing ownership, without sending a process signal.
	conn, err := c.dial(ctx)
	if err != nil {
		return PipeExit{}, err
	}
	defer func() { _ = conn.Close() }()
	var reply pipeReply
	if err := conn.exchange(ctx, terminalIDRequest("wait", id), &reply); err != nil {
		return PipeExit{}, err
	}
	return reply.PipeExit, checkResponse(reply.Type, reply.Message, "exited")
}

// SignalPipe signals the pipe's process group.
func (c *Client) SignalPipe(ctx context.Context, id int64, signal string) error {
	request := terminalIDRequest("signal", id)
	request["signal"] = signal
	_, err := c.pipeRequest(ctx, request, "ok")
	return err
}

// SetPipeMetadata replaces the caller-owned metadata for a pipe.
func (c *Client) SetPipeMetadata(ctx context.Context, id int64, metadata any) error {
	request := terminalIDRequest("set_metadata", id)
	request["metadata"] = metadata
	_, err := c.pipeRequest(ctx, request, "ok")
	return err
}

// RemovePipe stops a pipe and removes it from the helper.
func (c *Client) RemovePipe(ctx context.Context, id int64) error {
	_, err := c.pipeRequest(ctx, terminalIDRequest("terminate", id), "ok")
	return err
}
