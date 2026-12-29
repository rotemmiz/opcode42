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
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestClientAuthenticatedFrames(t *testing.T) {
	// Keep within the Unix socket path limit on hosts with long temporary paths.
	dir, err := os.MkdirTemp("/tmp", "pty-helper-test-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	path := filepath.Join(dir, "helper.sock")
	listener, err := net.Listen("unix", path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = listener.Close() })

	serverErr := make(chan error, 1)
	go func() {
		socket, err := listener.Accept()
		if err != nil {
			serverErr <- err
			return
		}
		defer func() { _ = socket.Close() }()
		_ = socket.SetDeadline(time.Now().Add(3 * time.Second))
		for _, op := range []string{"own", "prepare_handoff"} {
			if err := verifyRequest(socket, op); err != nil {
				serverErr <- err
				return
			}
			if err := writeTestFrame(socket, []byte(`{"type":"error","message":"test daemon error"}`)); err != nil {
				serverErr <- err
				return
			}
		}
		serverErr <- writeTestFrame(socket, []byte{0, 0xff, 0x21})
	}()

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	client := NewClient(path, "fixture-token")
	var response struct{ Type, Message string }
	conn, err := client.Open(ctx, map[string]string{"op": "own"}, &response)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close() }()
	if response.Type != "error" || response.Message != "test daemon error" {
		t.Fatalf("daemon response = %+v", response)
	}
	if err := conn.Exchange(ctx, map[string]string{"op": "prepare_handoff"}, &response); err != nil {
		t.Fatal(err)
	}
	frame, err := conn.Read(ctx)
	if err != nil || string(frame) != "\x00\xff!" {
		t.Fatalf("stream frame = %x, %v", frame, err)
	}
	if err := <-serverErr; err != nil {
		t.Fatal(err)
	}
}

func TestReadCancellationClosesInterruptedStream(t *testing.T) {
	conn, peer := testPipe(t)
	ctx, cancel := context.WithCancel(context.Background())
	readErr := make(chan error, 1)
	go func() {
		_, err := conn.Read(ctx)
		readErr <- err
	}()
	_ = peer.SetDeadline(time.Now().Add(time.Second))
	if _, err := peer.Write([]byte{0, 0}); err != nil {
		t.Fatal(err)
	}
	cancel()
	if err := <-readErr; !errors.Is(err, context.Canceled) {
		t.Fatalf("read error = %v", err)
	}
	if _, err := peer.Write([]byte{0, 1}); !errors.Is(err, io.ErrClosedPipe) {
		t.Fatalf("peer write after cancellation = %v", err)
	}
}

func TestExchangeDistinguishesRejectedAndLostRequests(t *testing.T) {
	conn, peer := testPipe(t)
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	var response any
	if err := conn.Exchange(ctx, strings.Repeat("x", maxFrameBytes), &response); err == nil || errors.Is(err, ErrResponseLost) {
		t.Fatalf("oversized request error = %v", err)
	}
	serverErr := make(chan error, 1)
	go func() {
		err := verifyRequest(peer, "create_pty")
		_ = peer.Close()
		serverErr <- err
	}()
	err := conn.Exchange(ctx, map[string]string{"op": "create_pty"}, &response)
	if !errors.Is(err, ErrResponseLost) || !errors.Is(err, io.EOF) {
		t.Fatalf("lost response error = %v", err)
	}
	if err := <-serverErr; err != nil {
		t.Fatal(err)
	}
}

func TestReadFrameBounds(t *testing.T) {
	for _, length := range []uint32{0, maxFrameBytes + 1} {
		var header [4]byte
		binary.BigEndian.PutUint32(header[:], length)
		if _, err := readFrame(strings.NewReader(string(header[:]))); err == nil {
			t.Fatalf("accepted invalid frame length %d", length)
		}
	}
}

func testPipe(t *testing.T) (*Conn, net.Conn) {
	t.Helper()
	socket, peer := net.Pipe()
	conn := &Conn{socket: socket, token: "fixture-token", operation: make(chan struct{}, 1)}
	t.Cleanup(func() {
		_ = conn.Close()
		_ = peer.Close()
	})
	return conn, peer
}

func verifyRequest(reader io.Reader, op string) error {
	frame, err := readFrame(reader)
	if err != nil {
		return err
	}
	var envelope struct {
		Token   string
		Request struct{ Op string }
	}
	if err := json.Unmarshal(frame, &envelope); err != nil {
		return err
	}
	if envelope.Token != "fixture-token" || envelope.Request.Op != op {
		return fmt.Errorf("unexpected authentication or operation for %q", op)
	}
	return nil
}

func writeTestFrame(writer io.Writer, payload []byte) error {
	var header [4]byte
	binary.BigEndian.PutUint32(header[:], uint32(len(payload)))
	if _, err := writer.Write(header[:]); err != nil {
		return err
	}
	_, err := writer.Write(payload)
	return err
}
