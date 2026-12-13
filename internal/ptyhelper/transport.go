// Package ptyhelper speaks the pinned process daemon's private PTY protocol.
package ptyhelper

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"time"
)

const (
	maxFrameBytes   = 8 * 1024 * 1024
	exchangeTimeout = 5 * time.Second
)

// ErrResponseLost indicates that a request may have run without a usable
// response. Callers must not retry mutations on this error.
var ErrResponseLost = errors.New("PTY helper response lost")

// Handoff identifies a private registration and a short-lived ownership ticket.
type Handoff struct {
	Directory  string `json:"directory"`
	InstanceID string `json:"instanceID"`
	Ticket     string `json:"ticket"`
	ExpiresAt  int64  `json:"expiresAt"`
}

// Client opens authenticated, local connections to a PTY helper.
type Client struct {
	socket string
	token  string
}

// NewClient connects to an already validated private Unix socket.
func NewClient(socket, token string) *Client {
	return &Client{socket: socket, token: token}
}

// Request sends a one-shot request. A daemon error response is decoded like
// any other JSON response, so callers can inspect its type and message.
func (c *Client) Request(ctx context.Context, request, response any) error {
	conn, err := c.Open(ctx, request, response)
	if err != nil {
		return err
	}
	_ = conn.Close()
	return nil
}

// Open sends an initial request and returns the connection for exchanges or
// streaming reads. The context bounds the initial exchange only.
func (c *Client) Open(ctx context.Context, request, response any) (*Conn, error) {
	ctx, cancel := context.WithTimeout(ctx, exchangeTimeout)
	defer cancel()
	conn, err := c.dial(ctx)
	if err != nil {
		return nil, err
	}
	if err := conn.exchange(ctx, request, response); err != nil {
		_ = conn.Close()
		return nil, err
	}
	return conn, nil
}

func (c *Client) dial(ctx context.Context) (*Conn, error) {
	dialer := net.Dialer{Timeout: exchangeTimeout}
	socket, err := dialer.DialContext(ctx, "unix", c.socket)
	if err != nil {
		return nil, fmt.Errorf("connect to PTY helper: %w", err)
	}
	return &Conn{socket: socket, token: c.token, operation: make(chan struct{}, 1)}, nil
}

// Conn serializes frame operations on an authenticated helper connection.
// Close can interrupt a pending operation.
type Conn struct {
	socket    net.Conn
	token     string
	operation chan struct{}
}

// Exchange sends one authenticated request and consumes its JSON response.
func (c *Conn) Exchange(ctx context.Context, request, response any) error {
	ctx, cancel := context.WithTimeout(ctx, exchangeTimeout)
	defer cancel()
	return c.exchange(ctx, request, response)
}

func (c *Conn) exchange(ctx context.Context, request, response any) error {
	payload, err := json.Marshal(struct {
		Token   string `json:"token"`
		Request any    `json:"request"`
	}{Token: c.token, Request: request})
	if err != nil {
		return fmt.Errorf("encode PTY helper request: %w", err)
	}
	if len(payload) > maxFrameBytes {
		return fmt.Errorf("PTY helper request exceeds %d bytes", maxFrameBytes)
	}

	started := false
	err = c.run(ctx, func() error {
		started = true
		var header [4]byte
		binary.BigEndian.PutUint32(header[:], uint32(len(payload)))
		if _, err := c.socket.Write(header[:]); err != nil {
			return err
		}
		if _, err := c.socket.Write(payload); err != nil {
			return err
		}
		frame, err := readFrame(c.socket)
		if err != nil {
			return err
		}
		return json.Unmarshal(frame, response)
	})
	if err != nil && started {
		return fmt.Errorf("%w: %w", ErrResponseLost, err)
	}
	return err
}

// Read returns the next complete frame, including any binary stream header.
// A failed in-flight read closes the connection because a partial frame may
// already have been consumed.
func (c *Conn) Read(ctx context.Context) ([]byte, error) {
	var frame []byte
	err := c.run(ctx, func() error {
		var err error
		frame, err = readFrame(c.socket)
		return err
	})
	return frame, err
}

// Close closes the underlying stream and interrupts pending I/O.
func (c *Conn) Close() error {
	return c.socket.Close()
}

func (c *Conn) run(ctx context.Context, operation func() error) error {
	select {
	case c.operation <- struct{}{}:
		defer func() { <-c.operation }()
	case <-ctx.Done():
		return ctx.Err()
	}
	if err := ctx.Err(); err != nil {
		return err
	}

	deadline, _ := ctx.Deadline()
	if err := c.socket.SetDeadline(deadline); err != nil {
		return err
	}
	canceled := make(chan struct{})
	stop := context.AfterFunc(ctx, func() {
		_ = c.socket.SetDeadline(time.Now())
		close(canceled)
	})
	err := operation()
	if !stop() {
		<-canceled
	}
	if err == nil {
		return nil
	}
	_ = c.Close()
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if !deadline.IsZero() && !time.Now().Before(deadline) && errors.Is(err, os.ErrDeadlineExceeded) {
		return context.DeadlineExceeded
	}
	return err
}

func readFrame(reader io.Reader) ([]byte, error) {
	var header [4]byte
	if _, err := io.ReadFull(reader, header[:]); err != nil {
		return nil, err
	}
	length := binary.BigEndian.Uint32(header[:])
	if length == 0 || length > maxFrameBytes {
		return nil, fmt.Errorf("invalid PTY helper frame length %d", length)
	}
	frame := make([]byte, length)
	if _, err := io.ReadFull(reader, frame); err != nil {
		return nil, err
	}
	return frame, nil
}
