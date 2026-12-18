package pluginbridge

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/rotemmiz/opcode42/internal/config"
	"github.com/rotemmiz/opcode42/internal/storage"
)

func TestV2BuiltinBrowserSharesProcessNotPeerLifetime(t *testing.T) {
	stage := os.Getenv("OPCODE42_V2_PLUGIN_PROBE")
	if stage == "" {
		t.Skip("run packages/opcode42-plugin-host/v2-probe/run.sh to install the pinned runtime")
	}
	db, err := storage.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	host := NewV2Host(db, "bun", filepath.Join(stage, "worker.ts"))
	host.shared = true
	defer func() {
		if err := host.Close(ctx); err != nil {
			t.Error(err)
		}
	}()
	if !host.EnableBrowser(func(_ context.Context, _ string, owner *V2Plugin, method string, _ json.RawMessage) (any, error) {
		if owner.BrowserDone() == nil || method != "browser.info" {
			return nil, fmt.Errorf("unexpected Browser callback %s", method)
		}
		return map[string]any{"enabled": false, "reservedPorts": []int{4096}}, nil
	}) {
		t.Fatal("pinned Browser package could not be enabled")
	}
	excluded := []config.Entry{{Info: map[string]any{"plugins": []any{"-opencode.browser"}}}}
	loadExcluded := func(directory string) {
		t.Helper()
		plugins, err := host.Load(ctx, directory, func() []config.Entry { return excluded }, V2PluginCallbacks{})
		if len(plugins) != 0 || err != nil {
			t.Fatalf("excluded Browser workspace: %v (%+v)", err, host.Catalog(directory))
		}
	}
	loadExcluded(t.TempDir())
	host.mu.Lock()
	started := host.browserProcess != nil
	host.mu.Unlock()
	if started {
		t.Fatal("the excluded Browser started a process")
	}
	load := func(directory string, entries []config.Entry) []*V2Plugin {
		t.Helper()
		plugins, err := host.Load(ctx, directory, func() []config.Entry { return entries }, V2PluginCallbacks{
			LocationInfo: func(context.Context) any {
				return map[string]any{"directory": directory, "project": map[string]any{
					"id": "global", "directory": directory, "canonical": directory,
				}}
			},
			SubscribeEvents: func([]string) (V2PluginEvents, error) {
				done := make(chan struct{})
				return V2PluginEvents{
					Close: sync.OnceFunc(func() { close(done) }), Done: done, Overflowed: func() bool { return false },
					Next: func(ctx context.Context) (json.RawMessage, error) {
						select {
						case <-done:
							return nil, nil
						case <-ctx.Done():
							return nil, ctx.Err()
						}
					},
				}, nil
			},
		})
		if err != nil || len(plugins) == 0 || plugins[len(plugins)-1].id != "opencode.browser" || !plugins[len(plugins)-1].running() {
			t.Fatalf("Browser activation in %s: %v (%+v)", directory, err, host.Catalog(directory))
		}
		if targets := host.PackageTargets(directory); len(targets) != 0 {
			t.Fatalf("packaged Browser must not be an update target: %v", targets)
		}
		return plugins
	}
	localPlugin := func(id string) string {
		t.Helper()
		directory := t.TempDir()
		source := fmt.Sprintf("export default { id: %q, async setup() {} }", id)
		if err := os.WriteFile(filepath.Join(directory, "index.js"), []byte(source), 0o600); err != nil {
			t.Fatal(err)
		}
		return directory
	}
	firstDirectory := t.TempDir()
	entries := []config.Entry{{Info: map[string]any{"plugins": []any{localPlugin("first"), localPlugin("second")}}}}
	plugins := load(firstDirectory, entries)
	if len(plugins) != 3 || !plugins[0].running() || !plugins[1].running() || plugins[0].process != plugins[1].process ||
		plugins[0].process == plugins[2].process {
		t.Fatal("ordinary plugins should share a workspace process separate from Browser")
	}
	secondDirectory := t.TempDir()
	first, second := plugins[2], load(secondDirectory, nil)[0]
	if first.process.Pid != second.process.Pid || first.BrowserDone() == second.BrowserDone() {
		t.Fatal("Browser locations should use separate peers in one pinned runtime")
	}
	singleDirectory := t.TempDir()
	single := load(singleDirectory, []config.Entry{{Info: map[string]any{"plugins": []any{localPlugin("solo")}}}})
	if len(single) != 2 || !single[0].running() || single[0].shared != nil {
		t.Fatal("a single ordinary plugin should be dedicated when Browser runs separately")
	}
	host.Refresh(firstDirectory, nil)
	remaining := load(firstDirectory, nil)
	if len(remaining) != 1 || remaining[0] != first {
		t.Fatal("removing ordinary plugins changed the Browser peer")
	}
	select {
	case <-plugins[0].done:
	default:
		t.Fatal("Browser kept an empty workspace plugin process running")
	}
	if evicted, err := host.Evict(ctx, firstDirectory); !evicted || err != nil {
		t.Fatalf("evict Browser location: evicted=%v, error=%v", evicted, err)
	}
	select {
	case <-first.BrowserDone():
	case <-ctx.Done():
		t.Fatal("evicted Browser peer is still accepting calls")
	}
	if !second.running() {
		t.Fatal("evicting a sibling stopped the Browser process")
	}
	var evictions sync.WaitGroup
	for _, directory := range []string{singleDirectory, secondDirectory} {
		evictions.Go(func() {
			if evicted, err := host.Evict(ctx, directory); !evicted || err != nil {
				t.Errorf("evict %s: evicted=%v, error=%v", directory, evicted, err)
			}
		})
	}
	evictions.Wait()
	select {
	case <-second.done:
	case <-time.After(2 * time.Second):
		t.Fatal("Browser process remained after evicting the last location")
	}
	reopened := load(firstDirectory, nil)[0]
	if reopened.process == second.process {
		t.Fatal("reopened location reused the retired Browser process")
	}
	host.Refresh(firstDirectory, excluded)
	loadExcluded(firstDirectory)
	select {
	case <-reopened.done:
	case <-ctx.Done():
		t.Fatal("excluding Browser kept the last process running")
	}
	host.Refresh(firstDirectory, nil)
	if restored := load(firstDirectory, nil)[0]; restored.process == reopened.process {
		t.Fatal("removing the exclusion reused the retired Browser process")
	}
}
