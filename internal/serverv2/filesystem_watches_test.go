package serverv2

import (
	"path/filepath"
	"strconv"
	"testing"
	"time"
)

func TestFileWatchesRenewEvictAndExpire(t *testing.T) {
	watches := newFileWatches(newEventFeed(nil))
	t.Cleanup(func() {
		if err := watches.close(); err != nil {
			t.Error(err)
		}
	})
	directory := t.TempDir()
	add := func(path string) {
		t.Helper()
		if err := watches.add(directory, filepath.Join(directory, path), directory); err != nil {
			t.Fatal(err)
		}
	}
	add("renewed")
	add("oldest")
	watches.mu.Lock()
	start := watches.locations[directory][filepath.Join(directory, "renewed")]
	start.expires = time.Now().Add(-time.Minute)
	watches.mu.Unlock()
	add("renewed")
	watches.expire(time.Now())

	for i := range maxLocationWatches - 1 {
		add(strconv.Itoa(i))
	}
	watches.mu.Lock()
	files := watches.locations[directory]
	_, hasRenewed := files[filepath.Join(directory, "renewed")]
	_, hasOldest := files[filepath.Join(directory, "oldest")]
	count := len(files)
	watches.mu.Unlock()
	if !hasRenewed || hasOldest || count != maxLocationWatches {
		t.Fatalf("incorrect watch inventory after renewal and eviction: renewed=%v oldest=%v count=%d", hasRenewed, hasOldest, count)
	}

	watches.expire(time.Now().Add(fileWatchTTL))
	watches.mu.Lock()
	defer watches.mu.Unlock()
	if len(watches.locations) != 0 || len(watches.parents) != 0 {
		t.Fatal("expiry left registered watches behind")
	}
}
