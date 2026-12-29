//go:build unix

package ptyhelper

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestRegistrationChecksDirectoryAfterPublication(t *testing.T) {
	directory := t.TempDir()
	if err := os.Chmod(directory, 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := readRegistration(directory); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("unpublished registration should still be pending: %v", err)
	}
	if err := os.WriteFile(filepath.Join(directory, "service.json"), []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := readRegistration(directory); err == nil || !strings.Contains(err.Error(), "not private") {
		t.Fatalf("published registration in a non-private directory was not rejected: %v", err)
	}
}

func TestPinnedHelperOwnership(t *testing.T) {
	binary := os.Getenv("OPCODE42_TEST_PTY_HELPER")
	if binary == "" {
		t.Skip("set OPCODE42_TEST_PTY_HELPER to the verified opencode-pty 0.6.0 binary")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 16*time.Second)
	defer cancel()
	root := filepath.Join(t.TempDir(), "helpers")
	first, err := NewManager(binary, root)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(first.Close)
	if client, err := first.Client(ctx, false); err != nil || client != nil {
		t.Fatalf("discovery started a helper: client=%v err=%v", client, err)
	}
	client, err := first.Client(ctx, true)
	if err != nil {
		t.Fatal(err)
	}
	created, err := client.CreateTerminal(ctx, CreateTerminal{
		Program: "/bin/sh", Args: []string{"-c", "read line"}, Cwd: t.TempDir(),
		Env: map[string]string{}, Group: "ownership-test", Title: "Ownership test", Cols: 80, Rows: 24,
	})
	if err != nil || created.PID <= 1 || created.PTY == nil || created.Group != "ownership-test" {
		t.Fatalf("create retained terminal: %+v, %v", created, err)
	}
	if err := client.TerminalCommand(ctx, "resize", created.ID, map[string]any{
		"attachment_id": nil, "cols": 95, "rows": 31,
	}); err != nil {
		t.Fatal(err)
	}
	if err := client.TerminalCommand(ctx, "rename", created.ID, map[string]any{"title": "Retained"}); err != nil {
		t.Fatal(err)
	}
	handoff, err := first.PrepareHandoff(ctx)
	if err != nil || handoff == nil {
		t.Fatalf("prepare ownership handoff: %v", err)
	}
	if second, err := first.PrepareHandoff(ctx); err != nil || second == nil || *second != *handoff {
		t.Fatalf("repeated prepare changed handoff: %v", err)
	}
	exited := first.active.exited
	first.Close()
	second, err := NewManager(binary, root)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(second.Close)
	if err := second.Adopt(ctx, *handoff); err != nil {
		t.Fatal(err)
	}
	client, err = second.Client(ctx, false)
	if err != nil || client == nil {
		t.Fatalf("missing adopted helper: %v", err)
	}
	if listed, err := client.ListTerminals(ctx); err != nil || len(listed) != 1 || listed[0].ID != created.ID {
		t.Fatalf("list adopted terminal: %+v, %v", listed, err)
	}
	if found, err := client.FindTerminal(ctx, created.ID); err != nil || found == nil || found.PTY == nil || found.PTY.Title != "Retained" {
		t.Fatalf("find renamed terminal: %+v, %v", found, err)
	}
	snapshot, err := client.SnapshotTerminal(ctx, created.ID)
	if err != nil || snapshot.Process.ID != created.ID || snapshot.Process.PID != created.PID || snapshot.Process.PTY == nil || snapshot.Process.PTY.Rows != 31 || snapshot.Process.PTY.Cols != 95 || len(snapshot.Checkpoint) == 0 {
		t.Fatalf("snapshot did not retain the original terminal: %+v, %v", snapshot, err)
	}
	lines := 3
	if rows, err := client.ReadTerminalRows(ctx, created.ID, &lines); err != nil || len(rows.Lines) != lines {
		t.Fatalf("read retained terminal rows: %d, %v", len(rows.Lines), err)
	}
	if err := second.Shutdown(ctx); err != nil {
		t.Fatal(err)
	}
	select {
	case <-exited:
	case <-ctx.Done():
		t.Fatal("explicit shutdown did not stop the helper")
	}
}

func TestManagerRecoversAfterAdoptedHelperDies(t *testing.T) {
	binary := os.Getenv("OPCODE42_TEST_PTY_HELPER")
	if binary == "" {
		t.Skip("set OPCODE42_TEST_PTY_HELPER to the verified opencode-pty 0.6.0 binary")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 8*time.Second)
	defer cancel()
	root := filepath.Join(t.TempDir(), "helpers")
	first, err := NewManager(binary, root)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(first.Close)
	if _, err := first.Client(ctx, true); err != nil {
		t.Fatal(err)
	}
	exited := first.active.exited
	handoff, err := first.PrepareHandoff(ctx)
	if err != nil || handoff == nil {
		t.Fatalf("prepare handoff: %v", err)
	}
	reg, err := readRegistration(handoff.Directory)
	if err != nil {
		t.Fatal(err)
	}
	second, err := NewManager(binary, root)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(second.Close)
	if err := second.Adopt(ctx, *handoff); err != nil {
		t.Fatal(err)
	}
	first.Close()
	old := second.active.client
	child, err := os.FindProcess(reg.PID)
	if err != nil {
		t.Fatal(err)
	}
	if err := child.Kill(); err != nil {
		t.Fatal(err)
	}
	select {
	case <-exited:
	case <-ctx.Done():
		t.Fatal("helper did not exit")
	}
	if client, err := second.Client(ctx, false); client != nil || err != nil {
		t.Fatalf("dead adopted instance was still active: %v", err)
	}
	if replacement, err := second.Client(ctx, true); err != nil || replacement == nil || replacement == old {
		t.Fatalf("start helper after adopted instance died: %v", err)
	}
	if err := second.Shutdown(ctx); err != nil {
		t.Fatal(err)
	}
}
