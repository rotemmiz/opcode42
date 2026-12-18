//go:build unix

package credential

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/rotemmiz/opcode42/internal/storage"
)

func TestRefreshLockUsesCanonicalDatabasePath(t *testing.T) {
	path := filepath.Join(t.TempDir(), "credentials.db")
	db, err := storage.OpenPrivate(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	alias := path + ".alias"
	if err := os.Symlink(path, alias); err != nil {
		t.Fatal(err)
	}

	first, second := NewStore(db, path), NewStore(db, alias)
	unlock, err := first.LockRefresh(t.Context(), "same")
	if err != nil {
		t.Fatal(err)
	}
	defer unlock()
	ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()
	if release, err := second.LockRefresh(ctx, "same"); !errors.Is(err, context.DeadlineExceeded) {
		if release != nil {
			release()
		}
		t.Fatalf("expected the second handle to wait for the shared lock, got %v", err)
	}
	independent, err := second.LockRefresh(t.Context(), "different")
	if err != nil {
		t.Fatal(err)
	}
	independent()
}
