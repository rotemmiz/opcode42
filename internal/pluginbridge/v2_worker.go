package pluginbridge

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"sync/atomic"
	"time"
)

type v2Worker struct {
	peer    *conn
	process *os.Process
	done    <-chan struct{}
	shared  *atomic.Bool
}

// A registration may outlive the request that created it, so handlers receive
// both the peer lifetime and the context of the individual callback.
type v2WorkerRequest func(peer, call context.Context, method string, params json.RawMessage) (any, error)

func startV2Worker(ctx context.Context, cmd *exec.Cmd, request v2WorkerRequest) (v2Worker, error) {
	childInput, input, err := os.Pipe()
	if err != nil {
		return v2Worker{}, err
	}
	defer func() { _ = childInput.Close() }()
	output, childOutput, err := os.Pipe()
	if err != nil {
		_ = input.Close()
		return v2Worker{}, err
	}
	defer func() { _ = childOutput.Close() }()
	cmd.Stdin, cmd.Stdout, cmd.Stderr = childInput, childOutput, os.Stderr
	stream := v2WorkerStream{input: input, output: output}
	if err := cmd.Start(); err != nil {
		_ = stream.Close()
		return v2Worker{}, err
	}
	peerCtx, cancel := context.WithCancel(ctx)
	peer := newPeer(peerCtx, stream, nil, func(callCtx context.Context, method string, params json.RawMessage) (any, error) {
		return request(peerCtx, callCtx, method, params)
	})
	done := make(chan struct{})
	go func() {
		_ = cmd.Wait()
		close(done)
	}()
	go func() {
		defer cancel()
		select {
		case <-done:
			_ = stream.Close()
		case <-peer.Done():
			_ = cmd.Process.Kill()
		}
	}()
	return v2Worker{peer: peer, process: cmd.Process, done: done}, nil
}

type v2WorkerStream struct {
	input  *os.File
	output *os.File
}

func (stream v2WorkerStream) Read(data []byte) (int, error)  { return stream.output.Read(data) }
func (stream v2WorkerStream) Write(data []byte) (int, error) { return stream.input.Write(data) }
func (stream v2WorkerStream) Close() error {
	return errors.Join(stream.input.Close(), stream.output.Close())
}

func (stream v2WorkerStream) SetWriteDeadline(deadline time.Time) error {
	return stream.input.SetWriteDeadline(deadline)
}
