package serverv2

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os/exec"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/rotemmiz/opcode42/internal/id"
	"github.com/rotemmiz/opcode42/internal/v2provider"
	"github.com/rotemmiz/opcode42/internal/v2shell"
)

const (
	integrationAttemptLifetime  = 10 * time.Minute
	integrationAttemptRetention = time.Minute
	maxAuthCommandOutput        = 1 << 20
)

type integrationAttemptTime struct {
	Created int64 `json:"created"`
	Expires int64 `json:"expires"`
}

type integrationAttemptStatus struct {
	Status  string                 `json:"status"`
	Message string                 `json:"message,omitempty"`
	Time    integrationAttemptTime `json:"time"`
}

type commandAttempt struct {
	directory     string
	integrationID string
	status        integrationAttemptStatus
	stderr        commandOutput
	cancel        context.CancelFunc
	retention     *time.Timer
}

type commandAttempts struct {
	routes   integrationRoutes
	mu       sync.Mutex
	attempts map[string]*commandAttempt
	workers  sync.WaitGroup
	closed   bool
}

func (commands *commandAttempts) connect(w http.ResponseWriter, r *http.Request) {
	integrationID, ok := catalogPathID(w, r, "integrationID")
	if !ok || !validLocationQuery(w, r) {
		return
	}
	var payload struct {
		MethodID string  `json:"methodID"`
		Label    *string `json:"label"`
	}
	if !decodeMutation(w, r, "integrationCommand", &payload) {
		return
	}
	location, directory, ok := catalogLocation(w, r, commands.routes.cwd)
	if !ok {
		return
	}
	integration, ok := commands.routes.connectable(w, r, directory, integrationID)
	if !ok {
		return
	}
	index := slices.IndexFunc(integration.Methods, func(method v2provider.IntegrationMethod) bool {
		return method.Type == "command" && method.ID == payload.MethodID
	})
	if index == -1 {
		writeJSON(w, http.StatusNotFound, map[string]string{
			"_tag": "IntegrationMethodNotFoundError", "integrationID": integrationID,
			"methodID": payload.MethodID, "message": "Integration method not found: " + payload.MethodID,
		})
		return
	}
	argv := integration.Methods[index].Command
	if argv == nil || len(*argv) == 0 || (*argv)[0] == "" {
		writeUnexpected(w, r, errors.New("empty authentication command"))
		return
	}

	commands.mu.Lock()
	if commands.closed {
		commands.mu.Unlock()
		writeUnexpected(w, r, context.Canceled)
		return
	}
	attemptID := id.Ascending("con")
	now := time.Now()
	deadline := now.Add(integrationAttemptLifetime)
	ctx, cancel := context.WithDeadline(context.Background(), deadline)
	attemptTime := integrationAttemptTime{now.UnixMilli(), deadline.UnixMilli()}
	attempt := &commandAttempt{
		directory: directory, integrationID: integrationID, cancel: cancel,
		status: integrationAttemptStatus{Status: "pending", Time: attemptTime},
	}
	commands.attempts[attemptID] = attempt
	commands.workers.Go(func() {
		defer cancel()
		commands.run(ctx, attemptID, attempt, integration, *argv, payload.Label)
	})
	commands.mu.Unlock()
	writeJSON(w, http.StatusOK, scopedCatalog{location, struct {
		ID   string                 `json:"attemptID"`
		Time integrationAttemptTime `json:"time"`
	}{attemptID, attemptTime}})
}

func (commands *commandAttempts) run(ctx context.Context, attemptID string, attempt *commandAttempt,
	integration v2provider.Integration, argv []string, label *string,
) {
	var stdout commandOutput
	cmd := exec.CommandContext(ctx, argv[0], argv[1:]...)
	cmd.Dir = commands.routes.cwd
	cmd.Stdout, cmd.Stderr = &stdout, &attempt.stderr
	cmd.WaitDelay = time.Second
	err := v2shell.RunInProcessGroup(cmd)
	key, overflow := stdout.read()

	commands.mu.Lock()
	defer commands.mu.Unlock()
	// Cancel and location eviction remove the entry before signaling the process.
	if commands.attempts[attemptID] != attempt {
		return
	}
	status := &attempt.status
	switch {
	case ctx.Err() != nil:
		status.Status = "expired"
	case err != nil:
		status.Status = "failed"
		output, _ := attempt.stderr.read()
		status.Message = strings.TrimSpace(output)
		if status.Message == "" {
			status.Message = err.Error()
			if exit, ok := errors.AsType[*exec.ExitError](err); ok {
				status.Message = fmt.Sprintf("Authentication command exited %d", exit.ExitCode())
			}
		}
	case overflow:
		status.Status, status.Message = "failed", "Authentication command returned too much output"
	case strings.TrimSpace(key) == "":
		status.Status, status.Message = "failed", "Authentication command returned no credential"
	default:
		key = strings.TrimSpace(key)
		value := map[string]string{"type": "key", "key": key}
		persist, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		err := commands.routes.save(persist, integration, value, label)
		cancel()
		if err != nil {
			slog.Error("Save credential from authentication command", "integration", integration.ID, "error", err)
			status.Status, status.Message = "failed", "Authentication failed"
		} else {
			status.Status = "complete"
		}
	}
	attempt.retention = time.AfterFunc(integrationAttemptRetention, func() {
		commands.mu.Lock()
		defer commands.mu.Unlock()
		delete(commands.attempts, attemptID)
	})
}

func (commands *commandAttempts) lookup(w http.ResponseWriter, r *http.Request) {
	integrationID, ok := catalogPathID(w, r, "integrationID")
	if !ok || !validLocationQuery(w, r) {
		return
	}
	attemptID, ok := catalogPathID(w, r, "attemptID")
	if !ok {
		return
	}
	location, directory, ok := catalogLocation(w, r, commands.routes.cwd)
	if !ok {
		return
	}
	if r.Method == http.MethodGet {
		if _, ok := commands.routes.find(w, r, directory, integrationID, nil); !ok {
			return
		}
	}

	commands.mu.Lock()
	attempt := commands.attempts[attemptID]
	if attempt != nil && (attempt.integrationID != integrationID || attempt.directory != directory) {
		attempt = nil
	}
	if r.Method == http.MethodDelete {
		if attempt != nil && attempt.status.Status == "pending" {
			delete(commands.attempts, attemptID)
			attempt.cancel()
		}
		commands.mu.Unlock()
		w.WriteHeader(http.StatusNoContent)
		return
	}
	if attempt == nil {
		commands.mu.Unlock()
		writeJSON(w, http.StatusNotFound, map[string]string{
			"_tag": "IntegrationAttemptNotFoundError", "integrationID": integrationID,
			"attemptID": attemptID, "message": "Command attempt not found: " + attemptID,
		})
		return
	}
	status := attempt.status
	if status.Status == "pending" {
		status.Message, _ = attempt.stderr.read()
	}
	commands.mu.Unlock()
	writeJSON(w, http.StatusOK, scopedCatalog{location, status})
}

func (commands *commandAttempts) discard(directory string) {
	for attemptID, attempt := range commands.attempts {
		if directory == "" || attempt.directory == directory {
			delete(commands.attempts, attemptID)
			if attempt.retention != nil {
				attempt.retention.Stop()
			}
			attempt.cancel()
		}
	}
}

func (commands *commandAttempts) evict(directory string) {
	if commands != nil {
		commands.mu.Lock()
		defer commands.mu.Unlock()
		commands.discard(directory)
	}
}

func (commands *commandAttempts) close(ctx context.Context) error {
	if commands == nil {
		return nil
	}
	commands.mu.Lock()
	commands.closed = true
	commands.discard("")
	commands.mu.Unlock()
	done := make(chan struct{})
	go func() {
		commands.workers.Wait()
		close(done)
	}()
	select {
	case <-done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// Keep live command diagnostics bounded, and reject a truncated credential.
type commandOutput struct {
	mu        sync.Mutex
	buffer    bytes.Buffer
	truncated bool
}

func (output *commandOutput) Write(data []byte) (int, error) {
	output.mu.Lock()
	defer output.mu.Unlock()
	keep := min(len(data), maxAuthCommandOutput-output.buffer.Len())
	_, _ = output.buffer.Write(data[:keep])
	output.truncated = output.truncated || keep != len(data)
	return len(data), nil
}

func (output *commandOutput) read() (string, bool) {
	output.mu.Lock()
	defer output.mu.Unlock()
	return output.buffer.String(), output.truncated
}
