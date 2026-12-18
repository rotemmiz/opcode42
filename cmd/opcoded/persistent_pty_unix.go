//go:build unix

package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"github.com/rotemmiz/opcode42/internal/ptyhelper"
	"github.com/rotemmiz/opcode42/internal/serverv2"
)

func nativePersistentPTY(ctx context.Context, dbPath string) (serverv2.PersistentPTYOwner, error) {
	binary := os.Getenv("OPCODE42_PTY_HELPER")
	if binary == "" {
		executable, err := os.Executable()
		if err != nil {
			return nil, fmt.Errorf("find packaged opencode-pty: %w", err)
		}
		binary = filepath.Join(filepath.Dir(executable), "opencode-pty")
		if _, err := os.Stat(binary); errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
	}
	binary, err := filepath.Abs(binary)
	if err != nil {
		return nil, fmt.Errorf("resolve opencode-pty path: %w", err)
	}
	root, err := filepath.Abs(filepath.Join(filepath.Dir(dbPath), "pty"))
	if err != nil {
		return nil, fmt.Errorf("resolve opencode-pty state path: %w", err)
	}
	helper, err := ptyhelper.NewManager(binary, root)
	if err != nil {
		return nil, err
	}
	if raw := os.Getenv("OPENCODE_PTY_HANDOFF"); raw != "" {
		var handoff ptyhelper.Handoff
		if err := json.Unmarshal([]byte(raw), &handoff); err != nil {
			return nil, errors.New("invalid OPENCODE_PTY_HANDOFF")
		}
		if err := helper.Adopt(ctx, handoff); err != nil {
			return nil, fmt.Errorf("adopt retained PTY helper: %w", err)
		}
	}
	return helper, nil
}
