package pluginbridge

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/rotemmiz/opcode42/internal/config"
)

func TestV2SharedHostRecoversAfterWorktreeCancellation(t *testing.T) {
	stage := os.Getenv("OPCODE42_V2_PLUGIN_PROBE")
	if stage == "" {
		t.Skip("run packages/opcode42-plugin-host/v2-probe/run.sh to install the pinned runtime")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	host := NewV2Host(nil, "bun", filepath.Join(stage, "worker.ts"))
	host.shared = true
	defer func() { _ = host.Close(context.Background()) }()

	writePlugin := func(id, setup string) string {
		t.Helper()
		dir := t.TempDir()
		source := fmt.Sprintf(`import { appendFile } from "node:fs/promises"
export default { id: %q, async setup(ctx) {
  const record = (event) => appendFile(ctx.options.trace, %q + " " + event + "\n")
  await record("setup")
  %s
} }`, id, id, setup)
		if err := os.WriteFile(filepath.Join(dir, "index.js"), []byte(source), 0o600); err != nil {
			t.Fatal(err)
		}
		return dir
	}
	faulting := writePlugin("faulting", `
await ctx.worktree.transform(editor => editor.add({
  id: "fixture",
  async create() { await record("create"); await new Promise(() => {}) },
  async list() { return [] },
  async remove() {},
}))`)
	healthy := writePlugin("healthy", `
await ctx.rpc.register({ id: "test", methods: { echo: { input: {}, output: {} } } }, {
  async echo(input) {
    if (input.hold) { await record("pending"); await new Promise(() => {}) }
    return "healthy"
  },
})`)
	policy := writePlugin("policy", `
if (await Bun.file(ctx.options.marker).exists()) throw new Error("fixture setup failed on recovery")
await Bun.write(ctx.options.marker, "ready")`)
	trace := filepath.Join(t.TempDir(), "calls")
	entries := func(paths ...string) []config.Entry {
		var plugins []any
		for _, path := range paths {
			plugins = append(plugins, map[string]any{"package": path, "options": map[string]any{
				"trace": trace, "marker": filepath.Join(filepath.Dir(trace), "policy"),
			}})
		}
		return []config.Entry{{Info: map[string]any{"plugins": plugins}}}
	}
	directory, otherDirectory := t.TempDir(), t.TempDir()
	ready := make(chan struct{}, 3)
	load := func(directory string, configuration []config.Entry, callbacks V2PluginCallbacks) []*V2Plugin {
		t.Helper()
		plugins, err := host.Load(ctx, directory, func() []config.Entry { return configuration }, callbacks)
		if err != nil {
			t.Fatal(err)
		}
		return plugins
	}
	other := load(otherDirectory, entries(healthy), V2PluginCallbacks{})[0]
	configuration := entries(faulting, healthy, policy)
	prior := load(directory, configuration, V2PluginCallbacks{Ready: func() { ready <- struct{}{} }})
	if len(prior) != 3 || prior[0].process != prior[1].process || prior[0].process != prior[2].process ||
		!prior[0].running() || !prior[1].running() || !prior[2].running() {
		t.Fatal("expected three peers in one shared process")
	}
	// Simulate established policy registrations to verify they cannot vanish on failure.
	prior[0].permissionHook.Store(3)
	prior[2].agents.Store(true)

	waitReady := func() {
		t.Helper()
		select {
		case <-ready:
		case <-ctx.Done():
			t.Fatal("worker readiness was never published")
		}
	}
	waitReady()
	workCtx, cancelWork := context.WithCancel(ctx)
	defer cancelWork()
	pending, work := make(chan error, 1), make(chan error, 1)
	go func() {
		_, err := prior[1].Call(ctx, "rpc.4.test.echo", map[string]bool{"hold": true})
		pending <- err
	}()
	go func() {
		_, err := prior[0].Call(workCtx, "worktree.fixture.create", nil)
		work <- err
	}()
	for {
		calls, _ := os.ReadFile(trace)
		if strings.Contains(string(calls), "faulting create\n") && strings.Contains(string(calls), "healthy pending\n") {
			break
		}
		select {
		case <-ctx.Done():
			t.Fatalf("worker did not start both calls: %s", calls)
		case <-time.After(10 * time.Millisecond):
		}
	}
	cancelWork()
	if err := <-work; !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled worktree returned %v", err)
	}
	waitReady()
	if err := <-pending; err == nil {
		t.Fatal("the interrupted sibling call succeeded")
	}

	current := load(directory, configuration, V2PluginCallbacks{})
	if len(current) != 3 || current[0] != prior[0] || current[0].running() || current[0].PermissionHookVersion() != 3 {
		t.Fatal("the unresponsive peer lost its failed registration or was retried")
	}
	if current[2] != prior[2] || current[2].running() || !current[2].EditsAgents() {
		t.Fatal("the failed recovery dropped an agent policy registration")
	}
	if current[1] == prior[1] || current[1].shared != nil || !current[1].running() || !other.running() {
		t.Fatal("healthy peers did not keep or recover their independent worker")
	}
	reply, err := current[1].Call(ctx, "rpc.4.test.echo", map[string]bool{"hold": false})
	var result string
	if err != nil || json.Unmarshal(reply, &result) != nil || result != "healthy" {
		t.Fatalf("fresh sibling call = %s (%v)", reply, err)
	}
	calls, err := os.ReadFile(trace)
	if err != nil || strings.Count(string(calls), "faulting setup\n") != 1 ||
		strings.Count(string(calls), "faulting create\n") != 1 || strings.Count(string(calls), "healthy pending\n") != 1 ||
		strings.Count(string(calls), "healthy setup\n") != 3 || strings.Count(string(calls), "policy setup\n") != 2 {
		t.Fatalf("unexpected setup or call replay: %s (%v)", calls, err)
	}

	if err := current[1].process.Kill(); err != nil {
		t.Fatal(err)
	}
	select {
	case <-current[1].done:
	case <-ctx.Done():
		t.Fatal("dedicated worker did not exit")
	}
	host.Refresh(directory, configuration)
	if after := load(directory, configuration, V2PluginCallbacks{}); after[1] != current[1] || after[1].running() {
		t.Fatal("the dedicated failure restarted or replaced the peer")
	}
	if !other.running() {
		t.Fatal("the other location lost its plugin")
	}
}
