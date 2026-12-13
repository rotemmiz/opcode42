package serverv2

import (
	"bytes"
	"context"
	"errors"
	"fmt"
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

const maxAuthCommandOutput = 1 << 20

func (attempts *integrationAttempts) connectCommand(w http.ResponseWriter, r *http.Request) {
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
	location, directory, ok := catalogLocation(w, r, attempts.routes.cwd)
	if !ok {
		return
	}
	integration, ok := attempts.routes.connectable(w, r, directory, integrationID)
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

	attemptID := id.Ascending("con")
	var stderr commandOutput
	attempt := &integrationAttempt{
		kind: "Command", directory: directory, integration: integration,
		progress: func() string {
			message, _ := stderr.read()
			return message
		},
	}
	start, err := attempts.start(attemptID, attempt, nil, func(ctx context.Context) {
		key, message := runAuthCommand(ctx, attempts.routes.cwd, *argv, &stderr)
		_ = attempts.settle(ctx, attemptID, attempt, map[string]string{"type": "key", "key": key}, message, payload.Label)
	})
	if err != nil {
		writeUnexpected(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, scopedCatalog{location, start})
}

func runAuthCommand(ctx context.Context, directory string, argv []string, stderr *commandOutput) (key, message string) {
	var stdout commandOutput
	cmd := exec.CommandContext(ctx, argv[0], argv[1:]...)
	cmd.Dir = directory
	cmd.Stdout, cmd.Stderr = &stdout, stderr
	cmd.WaitDelay = time.Second
	if err := v2shell.RunInProcessGroup(cmd); err != nil {
		output, _ := stderr.read()
		if output = strings.TrimSpace(output); output != "" {
			return "", output
		}
		if exit, ok := errors.AsType[*exec.ExitError](err); ok {
			return "", fmt.Sprintf("Authentication command exited %d", exit.ExitCode())
		}
		return "", err.Error()
	}
	key, overflow := stdout.read()
	if overflow {
		return "", "Authentication command returned too much output"
	}
	if key = strings.TrimSpace(key); key == "" {
		return "", "Authentication command returned no credential"
	}
	return key, ""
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
