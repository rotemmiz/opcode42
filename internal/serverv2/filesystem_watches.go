package serverv2

import (
	"log/slog"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/fsnotify/fsnotify"
)

const (
	fileWatchTTL       = 24 * time.Hour
	fileWatchSweep     = 5 * time.Minute
	maxLocationWatches = 256
)

type fileWatch struct {
	location string
	path     string
	parent   string
	expires  time.Time
	missing  bool
}

type watchedDirectory struct {
	info  os.FileInfo
	files map[*fileWatch]struct{}
}

// fileWatches is owned by the listener so watches survive location eviction.
// The mutex orders registration, event publication, and expiry.
type fileWatches struct {
	events    *eventFeed
	mu        sync.Mutex
	watcher   *fsnotify.Watcher
	done      chan struct{}
	closed    bool
	locations map[string]map[string]*fileWatch
	parents   map[string]*watchedDirectory
}

func newFileWatches(events *eventFeed) *fileWatches {
	return &fileWatches{events: events, locations: make(map[string]map[string]*fileWatch),
		parents: make(map[string]*watchedDirectory)}
}

func (watches *fileWatches) add(location, path, parent string) error {
	watches.mu.Lock()
	defer watches.mu.Unlock()
	if watches.closed {
		return os.ErrClosed
	}
	if watches.watcher == nil {
		watcher, err := fsnotify.NewWatcher()
		if err != nil {
			return err
		}
		watches.watcher, watches.done = watcher, make(chan struct{})
		go watches.run(watcher)
	}
	info, err := os.Lstat(parent)
	if err != nil || !info.IsDir() {
		return os.ErrNotExist
	}
	if current := watches.parents[parent]; current != nil && !os.SameFile(current.info, info) {
		for watch := range current.files {
			watches.removeLocked(watch)
		}
	}
	expires := time.Now().Add(fileWatchTTL)
	if previous := watches.locations[location][path]; previous != nil {
		if previous.parent == parent {
			previous.expires = expires
			previous.missing = false
			return nil
		}
		watches.removeLocked(previous)
	}
	if files := watches.locations[location]; len(files) >= maxLocationWatches {
		var oldest *fileWatch
		for _, candidate := range files {
			if oldest == nil || candidate.expires.Before(oldest.expires) {
				oldest = candidate
			}
		}
		watches.removeLocked(oldest)
	}
	directory := watches.parents[parent]
	if directory == nil {
		if err := watches.watcher.Add(parent); err != nil {
			return err
		}
		after, err := os.Lstat(parent)
		if err != nil || !os.SameFile(info, after) {
			_ = watches.watcher.Remove(parent)
			return os.ErrNotExist
		}
		directory = &watchedDirectory{info: info, files: make(map[*fileWatch]struct{})}
		watches.parents[parent] = directory
	}
	watch := &fileWatch{location: location, path: path, parent: parent, expires: expires}
	directory.files[watch] = struct{}{}
	files := watches.locations[location]
	if files == nil {
		files = make(map[string]*fileWatch)
		watches.locations[location] = files
	}
	files[path] = watch
	return nil
}

func (watches *fileWatches) remove(location, path string) {
	watches.mu.Lock()
	defer watches.mu.Unlock()
	if watch := watches.locations[location][path]; watch != nil && !watches.closed {
		watches.removeLocked(watch)
	}
}

func (watches *fileWatches) removeLocked(watch *fileWatch) {
	files := watches.locations[watch.location]
	delete(files, watch.path)
	if len(files) == 0 {
		delete(watches.locations, watch.location)
	}
	directory := watches.parents[watch.parent]
	delete(directory.files, watch)
	if len(directory.files) == 0 {
		delete(watches.parents, watch.parent)
		_ = watches.watcher.Remove(watch.parent)
	}
}

func (watches *fileWatches) run(watcher *fsnotify.Watcher) {
	defer close(watches.done)
	timer := time.NewTicker(fileWatchSweep)
	defer timer.Stop()
	for {
		select {
		case event, ok := <-watcher.Events:
			if !ok {
				return
			}
			watches.changed(event)
		case err, ok := <-watcher.Errors:
			if !ok {
				return
			}
			slog.Warn("watch V2 workspace files", "error", err)
		case now := <-timer.C:
			watches.expire(now)
		}
	}
}

func (watches *fileWatches) expire(now time.Time) {
	watches.mu.Lock()
	defer watches.mu.Unlock()
	if watches.closed {
		return
	}
	for _, files := range watches.locations {
		for _, watch := range files {
			if !watch.expires.After(now) {
				watches.removeLocked(watch)
			}
		}
	}
}

func (watches *fileWatches) changed(event fsnotify.Event) {
	watches.mu.Lock()
	defer watches.mu.Unlock()
	if watches.closed {
		return
	}
	if directory := watches.parents[event.Name]; directory != nil && event.Op&(fsnotify.Rename|fsnotify.Remove) != 0 {
		info, err := os.Lstat(event.Name)
		if err != nil || !os.SameFile(info, directory.info) {
			for watch := range directory.files {
				watches.removeLocked(watch)
			}
		}
	}
	parent, name := filepath.Dir(event.Name), filepath.Base(event.Name)
	directory := watches.parents[parent]
	if directory == nil {
		return
	}
	for watch := range directory.files {
		base := filepath.Base(watch.path)
		matches := base == name
		if !matches && !watch.missing {
			continue
		}
		// On kqueue, a directory scan can report an alias before a recreated
		// file under its own name. Recheck missing entries on directory activity.
		_, err := os.Stat(filepath.Join(parent, base))
		watch.missing = err != nil
		if !matches && watch.missing {
			continue
		}
		change := "change"
		if watch.missing {
			change = "unlink"
		}
		watches.events.publishVolatile("filesystem.changed", watch.location, struct {
			File  string `json:"file"`
			Event string `json:"event"`
		}{watch.path, change})
	}
}

func (watches *fileWatches) close() error {
	watches.mu.Lock()
	watches.closed = true
	watcher := watches.watcher
	watches.mu.Unlock()
	if watcher == nil {
		return nil
	}
	if err := watcher.Close(); err != nil {
		return err
	}
	<-watches.done
	return nil
}
