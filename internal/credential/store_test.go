package credential

import (
	"encoding/json"
	"path/filepath"
	"sync"
	"testing"

	"github.com/rotemmiz/opcode42/internal/storage"
)

func TestConcurrentCreatesKeepOneSelected(t *testing.T) {
	path := filepath.Join(t.TempDir(), "credentials.db")
	ctx := t.Context()
	stores := make([]*Store, 2)
	for index := range stores {
		db, err := storage.OpenPrivate(path)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = db.Close() })
		stores[index] = NewStore(db)
	}

	start := make(chan struct{})
	var writes sync.WaitGroup
	for _, store := range stores {
		writes.Go(func() {
			<-start
			entry := Entry{ID: NewID(), IntegrationID: "fixture", Label: "Fixture",
				Value: json.RawMessage(`{"type":"key","key":"fixture-key"}`)}
			if _, _, err := store.Create(ctx, entry, false); err != nil {
				t.Error(err)
			}
		})
	}
	close(start)
	writes.Wait()
	entries, err := stores[0].List(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 2 || entries[0].Active || !entries[1].Active {
		t.Fatalf("expected one selected credential after concurrent creates, got %+v", entries)
	}
	change, err := stores[1].Remove(ctx, entries[1].ID)
	if err != nil {
		t.Fatal(err)
	}
	if !change.Switched || change.SelectedID == nil || *change.SelectedID != entries[0].ID {
		t.Fatalf("expected the remaining credential to become selected, got %+v", change)
	}
}
