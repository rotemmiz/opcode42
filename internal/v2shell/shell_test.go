//go:build unix

package v2shell

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/rotemmiz/opcode42/internal/ptyhelper"
)

func newManager(t *testing.T, observer func(string, Info)) *Manager {
	t.Helper()
	manager, err := NewManager(filepath.Join(t.TempDir(), "shell"), observer)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
		defer cancel()
		if err := manager.Close(ctx); err != nil {
			t.Error(err)
		}
	})
	return manager
}

func start(t *testing.T, manager *Manager, input StartOptions, observer func(Info)) *Process {
	t.Helper()
	input.Shell = "/bin/sh"
	process, err := manager.Start(context.Background(), input, observer)
	if err != nil {
		t.Fatal(err)
	}
	return process
}

func wait(t *testing.T, process *Process) Info {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
	defer cancel()
	info, err := process.Wait(ctx)
	if err != nil {
		t.Fatal(err)
	}
	return info
}

func output(t *testing.T, process *Process, cursor, limit int64) Output {
	t.Helper()
	page, err := process.ReadOutput(cursor, limit)
	if err != nil {
		t.Fatal(err)
	}
	return page
}

func waitForLine(t *testing.T, process *Process) string {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for {
		page := output(t, process, 0, 1024)
		if strings.HasSuffix(page.Output, "\n") {
			return strings.TrimSpace(page.Output)
		}
		if time.Now().After(deadline) {
			t.Fatalf("shell output did not contain a line: %q", page.Output)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestLifecycleRetainsScopedCombinedOutput(t *testing.T) {
	events := make(chan Info, 2)
	manager := newManager(t, func(_ string, info Info) { events <- info })
	location, other := t.TempDir(), t.TempDir()
	cwd := filepath.Join(location, "nested")
	if err := os.Mkdir(cwd, 0o700); err != nil {
		t.Fatal(err)
	}
	process := start(t, manager, StartOptions{
		Location: location, Cwd: "nested",
		Command:  "printf 'aλb'; printf 'c\\n' >&2; while [ ! -f gate ]; do sleep 0.02; done; printf d; exit 7",
		Metadata: map[string]any{"sessionID": "display-only"},
	}, func(info Info) { events <- info })
	info := <-events
	if !strings.HasPrefix(info.ID, "sh_") || info.PID <= 0 || info.Status != Running ||
		info.Cwd != cwd || info.Metadata["sessionID"] != "display-only" || info.Time.Started <= 0 {
		t.Fatalf("unexpected start info: %+v", info)
	}
	if rows := manager.List(location); len(rows) != 1 || rows[0].ID != info.ID {
		t.Fatalf("expected the running shell in its location: %+v", rows)
	}
	if rows := manager.List(cwd); len(rows) != 0 {
		t.Fatalf("CWD was incorrectly granted location scope: %+v", rows)
	}
	if _, err := manager.Get(other, info.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("cross-location lookup: %v", err)
	}
	if removed, err := manager.Remove(context.Background(), other, info.ID); removed || err != nil {
		t.Fatalf("cross-location removal = %t, %v", removed, err)
	}
	if current := waitForLine(t, process); current != "aλbc" {
		t.Fatalf("combined stdout and stderr = %q", current)
	}
	for _, test := range []struct {
		cursor int64
		limit  int64
		want   Output
	}{
		{0, 1, Output{Output: "a", Cursor: 1, Size: 6}},
		{0, 2, Output{Output: "a", Cursor: 1, Size: 6}},
		{1, 1, Output{Output: "λ", Cursor: 3, Size: 6}},
		{2, 1, Output{Cursor: 3, Size: 6}},
		{99, 1, Output{Cursor: 6, Size: 6}},
		{2, 0, Output{Cursor: 2, Size: 6}},
	} {
		if actual := output(t, process, test.cursor, test.limit); actual != test.want {
			t.Errorf("output at %d with limit %d got %+v, want %+v", test.cursor, test.limit, actual, test.want)
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	if observed, err := process.Wait(ctx); !errors.Is(err, context.DeadlineExceeded) || observed.Status != Running {
		t.Fatalf("observation timeout changed command lifetime: %+v %v", observed, err)
	}
	if err := os.WriteFile(filepath.Join(cwd, "gate"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	completed := wait(t, process)
	exitedEvent := <-events
	if completed.Status != Exited || completed.Exit == nil || *completed.Exit != 7 ||
		completed.Time.Completed == nil || *completed.Time.Completed < completed.Time.Started ||
		exitedEvent.Status != Exited || exitedEvent.ID != completed.ID {
		t.Fatalf("unexpected exit: %+v / %+v", completed, exitedEvent)
	}
	if rows := manager.List(location); len(rows) != 0 {
		t.Fatalf("completed commands should not be in the running list: %+v", rows)
	}
	retained, err := manager.Get(location, completed.ID)
	if err != nil || retained != process {
		t.Fatalf("completed shell not retained: %v", err)
	}
	if page := output(t, retained, 3, 65536); page != (Output{Output: "bc\nd", Cursor: 7, Size: 7}) {
		t.Fatalf("resumed output: %+v", page)
	}
	fileInfo, err := os.Stat(completed.File)
	if err != nil {
		t.Fatal(err)
	}
	if fileInfo.Mode().Perm() != 0o600 {
		t.Fatalf("output permissions = %o", fileInfo.Mode().Perm())
	}
	if removed, err := manager.Remove(context.Background(), location, completed.ID); !removed || err != nil {
		t.Fatalf("remove completed = %t, %v", removed, err)
	}
	if removed, err := manager.Remove(context.Background(), location, completed.ID); removed || err != nil {
		t.Fatalf("repeat remove = %t, %v", removed, err)
	}
	if _, err := os.Stat(completed.File); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("removed output still on disk: %v", err)
	}
}

func TestHardTimeoutRetainsPartialOutput(t *testing.T) {
	manager := newManager(t, nil)
	process := start(t, manager, StartOptions{
		Location: t.TempDir(), Command: "printf 'partial\\n'; sleep 30", Timeout: time.Second,
	}, nil)
	info := wait(t, process)
	if info.Status != TimedOut || info.Signal != "SIGTERM" || info.Exit != nil || info.Time.Completed == nil {
		t.Fatalf("unexpected timeout info: %+v", info)
	}
	if page := output(t, process, 0, 65536); page.Output != "partial\n" || page.Cursor != 8 || page.Size != 8 {
		t.Fatalf("unexpected retained timeout output: %+v", page)
	}
}

func TestRelativeLocationOwnsShellIndependentlyOfAbsoluteCwd(t *testing.T) {
	manager := newManager(t, nil)
	directory := t.TempDir()
	process := start(t, manager, StartOptions{
		Location: "relative", Cwd: directory, Command: "printf cwd",
	}, nil)
	info := wait(t, process)
	if info.Cwd != directory {
		t.Fatalf("unexpected working directory: %q", info.Cwd)
	}
	if _, err := manager.Get("relative", info.ID); err != nil {
		t.Errorf("relative location lookup: %v", err)
	}
	if _, err := manager.Get(directory, info.ID); !errors.Is(err, ErrNotFound) {
		t.Errorf("absolute working directory gained ownership of the shell: %v", err)
	}
}

func TestRemoveSessionTerminatesExplicitlyBackgroundedChild(t *testing.T) {
	manager := newManager(t, nil)
	location := t.TempDir()
	process := start(t, manager, StartOptions{
		Location: location, SessionID: "ses_cancel",
		Command: "sleep 30 & printf '%s\\n' \"$!\"",
	}, nil)
	child, err := strconv.Atoi(waitForLine(t, process))
	if err != nil || child <= 1 {
		t.Fatalf("invalid background child PID: %d, %v", child, err)
	}
	if group, err := unix.Getpgid(child); err != nil || group != process.Info().PID {
		t.Fatalf("background child group = %d, %v", group, err)
	}
	global := start(t, manager, StartOptions{
		Location: location, Command: "sleep 30", Metadata: map[string]any{"sessionID": "ses_cancel"},
	}, nil)
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
	defer cancel()
	if err := manager.RemoveSession(ctx, "ses_cancel"); err != nil {
		t.Fatal(err)
	}
	if _, err := manager.Get(location, process.Info().ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("shell remained after session removal: %v", err)
	}
	if info := wait(t, process); info.Status != Killed {
		t.Fatalf("cancelled shell status was %s", info.Status)
	}
	deadline := time.Now().Add(time.Second)
	for {
		// A host's PID 1 may still own a zombie after its command is dead.
		state, err := exec.Command("ps", "-o", "stat=", "-p", strconv.Itoa(child)).Output()
		if err != nil || strings.HasPrefix(strings.TrimSpace(string(state)), "Z") {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("background child remained live: %s", state)
		}
		time.Sleep(10 * time.Millisecond)
	}
	if info := global.Info(); info.Status != Running {
		t.Fatalf("unowned shell was killed from metadata alone: %+v", info)
	}
	if err := manager.Close(ctx); err != nil {
		t.Fatal(err)
	}
	if info := wait(t, global); info.Status != Killed {
		t.Fatalf("shutdown did not terminate global shell: %+v", info)
	}
	if _, err := manager.Start(ctx, StartOptions{Location: location}, nil); !errors.Is(err, ErrClosed) {
		t.Fatalf("start after shutdown: %v", err)
	}
}

func TestOutputRejectsReplacedFile(t *testing.T) {
	manager := newManager(t, nil)
	process := start(t, manager, StartOptions{Location: t.TempDir(), Command: "printf original"}, nil)
	info := wait(t, process)
	if err := os.Rename(info.File, info.File+".original"); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(info.File, []byte("different"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := process.ReadOutput(0, 64); err == nil {
		t.Fatal("output handle opened a substituted file")
	}
}

func TestRetainedPipeKeepsCancellationAcrossHandoff(t *testing.T) {
	binary := os.Getenv("OPCODE42_TEST_PTY_HELPER")
	if binary == "" {
		t.Skip("set OPCODE42_TEST_PTY_HELPER to the verified opencode-pty binary")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	helperRoot := filepath.Join(t.TempDir(), "helpers")
	old, err := ptyhelper.NewManager(binary, helperRoot)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(old.Close)
	first := newManager(t, nil)
	if _, err := first.UsePipeHelper(ctx, old); err != nil {
		t.Fatal(err)
	}
	process := start(t, first, StartOptions{
		Location: t.TempDir(), SessionID: "ses_pipe_cancel", Tool: &ToolShellOwner{NotificationID: "msg_pipe_cancel"},
		Command: "trap '' TERM; printf 'ready\\n'; while :; do sleep 1; done",
	}, nil)
	if process.pipe == nil || waitForLine(t, process) != "ready" {
		t.Fatal("the retained command did not start")
	}
	if err := process.Background(ctx); err != nil {
		t.Fatal(err)
	}
	handoff, err := old.PrepareHandoff(ctx)
	if err != nil || handoff == nil {
		t.Fatalf("prepare pipe handoff: %v", err)
	}
	first.PrepareHandoff(time.UnixMilli(handoff.ExpiresAt))
	if !process.Stop() {
		t.Fatal("the live pipe did not accept cancellation")
	}
	if err := first.Close(ctx); err != nil {
		t.Fatal(err)
	}
	old.Close()

	next, err := ptyhelper.NewManager(binary, helperRoot)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(next.Close)
	if err := next.Adopt(ctx, *handoff); err != nil {
		t.Fatal(err)
	}
	second, err := NewManager(first.outputDir, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		cleanup, cancel := context.WithTimeout(context.Background(), 4*time.Second)
		defer cancel()
		if err := second.Close(cleanup); err != nil {
			t.Error(err)
		}
	})
	recovered, err := second.UsePipeHelper(ctx, next)
	if err != nil || len(recovered) != 1 {
		t.Fatalf("recover cancelled pipe: %d shells, %v", len(recovered), err)
	}
	info := wait(t, recovered[0].Process)
	if info.ID != process.Info().ID || info.Status != Killed {
		t.Fatalf("cancelled pipe changed outcome after handoff: %+v", info)
	}
	if err := next.Shutdown(ctx); err != nil {
		t.Fatal(err)
	}
}
