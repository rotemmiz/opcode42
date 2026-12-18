package pluginbridge

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"testing"
	"time"
)

func TestPeerDeadlineClosesStalledWrite(t *testing.T) {
	local, worker := net.Pipe()
	defer func() { _ = worker.Close() }()
	peer := newPeer(t.Context(), local, nil, nil)
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Millisecond)
	defer cancel()
	if _, err := peer.call(ctx, "stalled", nil); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("call with stalled worker: %v", err)
	}
	select {
	case <-peer.Done():
	case <-time.After(time.Second):
		t.Fatal("peer remained open after a partial frame")
	}
}

func TestWorktreeCancellationWaitsForWorkerResult(t *testing.T) {
	local, worker := net.Pipe()
	defer func() { _ = worker.Close() }()
	if err := worker.SetDeadline(time.Now().Add(2 * time.Second)); err != nil {
		t.Fatal(err)
	}
	peer := newPeer(t.Context(), local, nil, func(context.Context, string, json.RawMessage) (any, error) { return nil, nil })
	defer func() { _ = peer.Close() }()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	result := make(chan error, 1)
	go func() {
		reply, err := peer.call(ctx, "worktree.fixture.create", nil)
		if err == nil && string(reply) != `{"directory":"/tree"}` {
			err = errors.New("worker result did not contain the created checkout")
		}
		result <- err
	}()
	request, err := readFrame(worker)
	var call rpcRequest
	if err != nil || json.Unmarshal(request, &call) != nil || call.ID == nil {
		t.Fatalf("worktree call = %s, %v", request, err)
	}
	cancel()
	request, err = readFrame(worker)
	var notification rpcRequest
	if err != nil || json.Unmarshal(request, &notification) != nil || notification.Method != "$/cancelRequest" {
		t.Fatalf("cancellation = %s, %v", request, err)
	}
	// Report a checkout that committed just before the worker received cancellation.
	if err := writeFrame(worker, rpcResponse{JSONRPC: "2.0", ID: *call.ID, Result: json.RawMessage(`{"directory":"/tree"}`)}); err != nil {
		t.Fatal(err)
	}
	if err := <-result; err != nil {
		t.Fatalf("completed worktree was lost on cancellation: %v", err)
	}
}
