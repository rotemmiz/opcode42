package pluginbridge

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"sync/atomic"
	"time"
)

// v2PluginProcess hosts independent plugin peers in a shared Bun runtime.
type v2PluginProcess struct {
	worker           v2Worker
	path             string
	input            io.Closer
	sharedUntilClose bool
}

func (host *V2Host) startPluginProcess(ctx context.Context, directory string, args ...string) (*v2PluginProcess, error) {
	// Keep the private Unix socket within sockaddr_un's path limit even when
	// TMPDIR points to a deeply nested workspace.
	root, err := os.MkdirTemp("/tmp", "opcode42-plugin-")
	if err != nil {
		return nil, err
	}
	path := filepath.Join(root, "rpc")
	cmd, err := host.workerCommand(ctx, directory, nil, append([]string{"--socket", path}, args...)...)
	if err != nil {
		_ = os.Remove(root)
		return nil, err
	}
	if !slices.Contains(args, "--browser-worker") {
		configureWorkspaceAllocator(cmd)
	}
	input, err := cmd.StdinPipe()
	if err == nil {
		cmd.Stderr = os.Stderr
		err = cmd.Start()
	}
	if err != nil {
		if input != nil {
			_ = input.Close()
		}
		_ = os.Remove(root)
		return nil, err
	}
	done := make(chan struct{})
	go func() {
		_ = cmd.Wait()
		_ = os.Remove(path)
		_ = os.Remove(root)
		close(done)
	}()
	return &v2PluginProcess{
		worker: v2Worker{process: cmd.Process, done: done},
		path:   path, input: input,
	}, nil
}

func (process *v2PluginProcess) connect(ctx, lifetime context.Context, request v2WorkerRequest) (v2Worker, error) {
	poll := time.NewTicker(15 * time.Millisecond)
	defer poll.Stop()
	var dialer net.Dialer
	for {
		socket, err := dialer.DialContext(ctx, "unix", process.path)
		if err == nil {
			peerCtx, cancel := context.WithCancel(lifetime)
			peer := newPeer(peerCtx, socket, nil, func(callCtx context.Context, method string, params json.RawMessage) (any, error) {
				return request(peerCtx, callCtx, method, params)
			})
			worker := process.worker
			worker.peer = peer
			worker.shared = new(atomic.Bool)
			worker.shared.Store(process.sharedUntilClose)
			go func() {
				defer cancel()
				<-peer.Done()
				// A timed-out worktree call closes its peer. Stop the host if
				// that call could still mutate the checkout after returning.
				if !worker.shared.Load() || peer.stalledWorktree.Load() {
					_ = worker.process.Kill()
				}
			}()
			return worker, nil
		}
		select {
		case <-ctx.Done():
			return v2Worker{}, ctx.Err()
		case <-process.worker.done:
			return v2Worker{}, errors.New("V2 plugin process exited before connecting")
		case <-poll.C:
		}
	}
}

func (process *v2PluginProcess) close(ctx context.Context) {
	_ = process.input.Close()
	select {
	case <-process.worker.done:
	case <-ctx.Done():
		_ = process.worker.process.Kill()
	}
}

func (worker v2Worker) closePeer(ctx context.Context, force bool) {
	if worker.shared != nil {
		worker.shared.Store(true)
	}
	_ = worker.peer.rw.Close()
	if worker.shared != nil && !force {
		return
	}
	if force {
		_ = worker.process.Kill()
	}
	select {
	case <-worker.done:
	case <-ctx.Done():
		_ = worker.process.Kill()
	}
}

func (host *V2Host) pluginWorker(ctx, lifetime context.Context, directory string, scope *v2PluginScope, useShared bool,
	request v2WorkerRequest,
) (v2Worker, error) {
	if err := ctx.Err(); err != nil {
		return v2Worker{}, err
	}
	if useShared && scope.process == nil {
		process, err := host.startPluginProcess(lifetime, directory)
		if err == nil {
			scope.process = process
			go host.watchSharedExit(directory, scope, process)
		} else {
			slog.Debug("V2 shared plugin process unavailable", "error", err)
		}
	}
	if useShared && scope.process != nil {
		worker, err := scope.process.connect(ctx, lifetime, request)
		if err == nil {
			return worker, nil
		}
		select {
		case <-scope.process.worker.done:
			// The shared process exited before we sent activate.
		default:
			return v2Worker{}, err
		}
	}
	if err := ctx.Err(); err != nil {
		return v2Worker{}, err
	}
	command, err := host.workerCommand(lifetime, directory, nil, "--framed")
	if err != nil {
		return v2Worker{}, err
	}
	configureWorkspaceAllocator(command)
	return startV2Worker(lifetime, command, request)
}

// Return unused allocator pages promptly in workspace workers on macOS ARM64.
func configureWorkspaceAllocator(cmd *exec.Cmd) {
	if runtime.GOOS != "darwin" || runtime.GOARCH != "arm64" {
		return
	}
	if _, configured := os.LookupEnv("MIMALLOC_PURGE_DELAY"); !configured {
		cmd.Env = append(cmd.Env, "MIMALLOC_PURGE_DELAY=0")
	}
}

// watchSharedExit reconciles the last published registrations after a shared
// process exits. The original caller sees its failed call; recovery runs setup
// in dedicated workers for subsequent requests.
func (host *V2Host) watchSharedExit(directory string, scope *v2PluginScope, process *v2PluginProcess) {
	select {
	case <-scope.ctx.Done():
		return
	case <-process.worker.done:
	}
	for {
		host.mu.Lock()
		if host.scopes[directory] != scope {
			host.mu.Unlock()
			return
		}
		ready := scope.ready
		if !pluginPending(ready) {
			if slices.ContainsFunc(scope.plugins, func(plugin *V2Plugin) bool {
				return plugin.process == process.worker.process && !plugin.guiOnly && !plugin.unresolved && plugin.problem == ""
			}) {
				host.queueActivation(directory, scope)
			}
			host.mu.Unlock()
			return
		}
		host.mu.Unlock()
		select {
		case <-scope.ctx.Done():
			return
		case <-ready:
		}
	}
}
