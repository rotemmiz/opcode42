//go:build unix

package pty

import (
	"context"
	"errors"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

func TestRetainingManagerCloseReapsActiveChild(t *testing.T) {
	manager := NewRetainingManager(t.TempDir(), "", Lifecycle{})
	info, err := manager.Create(CreateInput{Command: "/bin/sh", Args: []string{"-c", "sleep 30"}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(manager.Shutdown)
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
	defer cancel()
	if err := manager.Close(ctx); err != nil {
		t.Fatal(err)
	}
	if err := unix.Kill(info.Pid, 0); !errors.Is(err, unix.ESRCH) {
		t.Fatalf("PTY child %d remained after close: %v", info.Pid, err)
	}
	if _, err := manager.Get(info.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("PTY info remained after close: %v", err)
	}
	if _, err := manager.Create(CreateInput{}); !errors.Is(err, ErrClosed) {
		t.Fatalf("unexpected admission after close: %v", err)
	}
}
