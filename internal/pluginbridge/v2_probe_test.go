package pluginbridge

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

type probeMessage struct {
	ID     int             `json:"id"`
	Method string          `json:"method,omitempty"`
	Params json.RawMessage `json:"params,omitempty"`
	Result any             `json:"result,omitempty"`
	Error  string          `json:"error,omitempty"`
}

type v2Probe struct {
	input   io.WriteCloser
	output  *bufio.Scanner
	write   *json.Encoder
	nextID  int
	storage map[string]map[string]any
	trace   []string
}

func startV2Probe(t *testing.T, dir string) (*v2Probe, *exec.Cmd) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	t.Cleanup(cancel)
	cmd := exec.CommandContext(ctx, "bun", "worker.ts")
	cmd.Dir = dir
	home := t.TempDir()
	cmd.Env = []string{
		"PATH=" + os.Getenv("PATH"),
		"HOME=" + home,
		"TMPDIR=" + home,
		"XDG_CONFIG_HOME=" + filepath.Join(home, "config"),
		"XDG_CACHE_HOME=" + filepath.Join(home, "cache"),
		"XDG_DATA_HOME=" + filepath.Join(home, "data"),
		"XDG_STATE_HOME=" + filepath.Join(home, "state"),
		"GIT_CONFIG_NOSYSTEM=1",
	}
	cmd.Stderr = os.Stderr
	stdin, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if cmd.ProcessState == nil {
			cancel()
			_ = cmd.Wait()
		}
	})
	reader := bufio.NewScanner(stdout)
	reader.Buffer(make([]byte, 4096), 256<<10)
	return &v2Probe{
		input: stdin, output: reader, write: json.NewEncoder(stdin),
		storage: make(map[string]map[string]any),
	}, cmd
}

func (p *v2Probe) callback(request probeMessage) (any, error) {
	var params struct {
		PluginID string            `json:"pluginID"`
		Args     []json.RawMessage `json:"args"`
	}
	if err := json.Unmarshal(request.Params, &params); err != nil {
		return nil, err
	}
	if params.PluginID == "" || len(params.Args) == 0 {
		return nil, fmt.Errorf("callback requires plugin ID and arguments")
	}
	p.trace = append(p.trace, params.PluginID+":"+request.Method)
	namespace := p.storage[params.PluginID]
	if namespace == nil {
		namespace = make(map[string]any)
		p.storage[params.PluginID] = namespace
	}
	if request.Method == "storage.scan" {
		var options struct{ Prefix string }
		if err := json.Unmarshal(params.Args[0], &options); err != nil {
			return nil, err
		}
		var keys []string
		for key := range namespace {
			if strings.HasPrefix(key, options.Prefix) {
				keys = append(keys, key)
			}
		}
		slices.Sort(keys)
		entries := make([]map[string]any, 0, len(keys))
		for _, key := range keys {
			entries = append(entries, map[string]any{"key": key, "value": namespace[key]})
		}
		return map[string]any{"entries": entries}, nil
	}
	var key string
	if err := json.Unmarshal(params.Args[0], &key); err != nil {
		return nil, err
	}
	switch request.Method {
	case "storage.set":
		if len(params.Args) != 2 {
			return nil, fmt.Errorf("storage.set requires a value")
		}
		var value any
		if err := json.Unmarshal(params.Args[1], &value); err != nil {
			return nil, err
		}
		namespace[key] = value
	case "storage.get":
		return namespace[key], nil
	case "storage.remove":
		delete(namespace, key)
	default:
		return nil, fmt.Errorf("unknown callback %q", request.Method)
	}
	return nil, nil
}

func (p *v2Probe) call(method string, input, result any) error {
	p.nextID++
	params, err := json.Marshal(input)
	if err != nil {
		return err
	}
	if err := p.write.Encode(probeMessage{ID: p.nextID, Method: method, Params: params}); err != nil {
		return err
	}
	for p.output.Scan() {
		var response struct {
			ID     int             `json:"id"`
			Method string          `json:"method"`
			Params json.RawMessage `json:"params"`
			Result json.RawMessage `json:"result"`
			Error  string          `json:"error"`
		}
		if err := json.Unmarshal(p.output.Bytes(), &response); err != nil {
			return err
		}
		if response.Method != "" {
			// There is one outstanding Go call in this probe. Service the
			// worker's nested request before waiting for its outer response.
			value, callbackErr := p.callback(probeMessage{Method: response.Method, Params: response.Params})
			reply := probeMessage{ID: response.ID, Result: value}
			if callbackErr != nil {
				reply.Error = callbackErr.Error()
			}
			if err := p.write.Encode(reply); err != nil {
				return err
			}
			continue
		}
		if response.ID != p.nextID {
			return fmt.Errorf("expected response ID %d, got %d", p.nextID, response.ID)
		}
		if response.Error != "" {
			return fmt.Errorf("%s: %s", method, response.Error)
		}
		if result != nil {
			return json.Unmarshal(response.Result, result)
		}
		return nil
	}
	if err := p.output.Err(); err != nil {
		return err
	}
	return io.ErrUnexpectedEOF
}

func TestV2PluginColdCommonJS(t *testing.T) {
	dir := os.Getenv("OPCODE42_V2_PLUGIN_PROBE")
	if dir == "" {
		t.Skip("run packages/opcode42-plugin-host/v2-probe/run.sh to install the pinned SDK")
	}
	fixture := t.TempDir()
	if err := os.WriteFile(filepath.Join(fixture, "package.json"),
		[]byte(`{"name":"fixture-cold-commonjs","exports":"./index.cjs"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	const plugin = `
const { Effect, Schema } = require("effect")
const { succeed } = require("effect/Effect")
const { String: stringSchema } = require("effect/Schema")
module.exports = {
  id: "fixture.cold-commonjs",
  async setup() {
    const imported = await import("effect")
    if (imported.Effect !== Effect || imported.Schema !== Schema ||
        Effect.succeed !== succeed || Schema.String !== stringSchema) {
      throw new Error("Effect exports changed between root, subpath, and import")
    }
  },
}
`
	if err := os.WriteFile(filepath.Join(fixture, "index.cjs"), []byte(plugin), 0o600); err != nil {
		t.Fatal(err)
	}
	worker, cmd := startV2Probe(t, dir)
	var ready struct{ PluginID string }
	if err := worker.call("activate", map[string]any{"directory": fixture, "options": map[string]any{}}, &ready); err != nil {
		t.Fatal(err)
	}
	if ready.PluginID != "fixture.cold-commonjs" {
		t.Fatalf("unexpected plugin ID %q", ready.PluginID)
	}
	if err := worker.input.Close(); err != nil {
		t.Fatal(err)
	}
	if err := cmd.Wait(); err != nil {
		t.Fatal(err)
	}
}

func TestV2PluginProbe(t *testing.T) {
	dir := os.Getenv("OPCODE42_V2_PLUGIN_PROBE")
	if dir == "" {
		t.Skip("run packages/opcode42-plugin-host/v2-probe/run.sh to install the pinned SDK")
	}
	dir, err := filepath.Abs(dir)
	if err != nil {
		t.Fatal(err)
	}
	lock, err := os.ReadFile(filepath.Join(dir, "bun.lock"))
	if err != nil {
		t.Fatal(err)
	}
	sdk, err := os.ReadFile(filepath.Join(dir, "node_modules", "@opencode", "plugin", "package.json"))
	if err != nil {
		t.Fatal(err)
	}
	var manifest struct{ Name, Version string }
	if err := json.Unmarshal(sdk, &manifest); err != nil {
		t.Fatal(err)
	}
	if manifest.Name != "@opencode/plugin" || manifest.Version != "2.4.5" {
		t.Fatalf("unexpected installed plugin SDK %s@%s", manifest.Name, manifest.Version)
	}
	t.Logf("installed %s@%s with staged Bun lock SHA-256=%x", manifest.Name, manifest.Version, sha256.Sum256(lock))
	sourceBytes, err := os.ReadFile(filepath.Join(dir, "fixtures", "worktree", "index.ts"))
	if err != nil {
		t.Fatal(err)
	}
	if digest := fmt.Sprintf("%x", sha256.Sum256(sourceBytes)); digest != "693883a6d4b8bf9a28bfdec9e016012822b60c8bcbe27ec716aecf4e8aecd8c3" {
		t.Fatalf("upstream fixture digest changed: %s", digest)
	}
	start := time.Now()
	worker, cmd := startV2Probe(t, dir)
	call := func(method string, input, result any) {
		t.Helper()
		if err := worker.call(method, input, result); err != nil {
			t.Fatal(err)
		}
	}
	activate := func(fixture string, options map[string]string, id, entry string) map[string]json.RawMessage {
		t.Helper()
		var ready struct {
			PluginID string
			Server   string
			Methods  map[string]json.RawMessage
			Metrics  json.RawMessage
		}
		call("activate", map[string]any{
			"directory": filepath.Join(dir, "fixtures", fixture),
			"options":   options,
		}, &ready)
		if ready.PluginID != id || filepath.Base(ready.Server) != entry {
			t.Fatalf("unexpected activation %+v", ready)
		}
		t.Logf("activate id=%s entry=%s pid=%d elapsed_since_worker_start=%s metrics=%s", id, entry, cmd.Process.Pid, time.Since(start), ready.Metrics)
		return ready.Methods
	}

	activate("worktree", map[string]string{"strategy": "probe-copy"}, "test.worktree", "index.ts")
	source := t.TempDir()
	for _, args := range [][]string{
		{"init", "-q"},
		{"-c", "user.name=Opcode42 Test", "-c", "user.email=probe@example.invalid", "commit", "-q", "--allow-empty", "-m", "fixture"},
	} {
		git := exec.Command("git", args...)
		git.Dir = source
		git.Env = cmd.Env
		if out, err := git.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v: %s", args, err, out)
		}
	}
	destination := filepath.Join(t.TempDir(), "checkout")
	var created struct{ Directory string }
	call("worktree.probe-copy.create", map[string]string{"directory": destination, "sourceDirectory": source}, &created)
	if created.Directory != destination {
		t.Fatalf("unexpected worktree %q", created.Directory)
	}
	var list []struct{ Directory, Type string }
	call("worktree.probe-copy.list", source, &list)
	if len(list) != 1 || list[0].Directory != destination || list[0].Type != "worktree" {
		t.Fatalf("unexpected worktree list %+v", list)
	}
	call("worktree.probe-copy.remove", map[string]any{"directory": destination, "force": false}, nil)
	if _, err := os.Stat(destination); !os.IsNotExist(err) {
		t.Fatalf("expected worktree removal, stat returned %v", err)
	}
	call("worktree.probe-copy.list", source, &list)
	if len(list) != 0 {
		t.Fatalf("expected empty worktree list after remove, got %+v", list)
	}
	call("shutdown", nil, nil)
	if err := worker.call("worktree.probe-copy.list", source, nil); err == nil || !strings.Contains(err.Error(), "no handler") {
		t.Fatalf("expected registrations to be removed, got %v", err)
	}
	wantTrace := []string{
		"test.worktree:storage.set",
		"test.worktree:storage.scan",
		"test.worktree:storage.get",
		"test.worktree:storage.remove",
		"test.worktree:storage.scan",
	}
	if !slices.Equal(worker.trace, wantTrace) {
		t.Fatalf("callback trace %v, want %v", worker.trace, wantTrace)
	}
	t.Logf("unchanged upstream fixture callbacks %v", worker.trace)

	methods := activate("tool-hook", map[string]string{"prefix": "probe: "}, "opcode42.probe", "plugin.ts")
	var tool struct {
		Description string
		Input       struct{ Required []string }
	}
	if err := json.Unmarshal(methods["tool.echo"], &tool); err != nil {
		t.Fatal(err)
	}
	if tool.Description == "" || !slices.Equal(tool.Input.Required, []string{"text"}) {
		t.Fatalf("unexpected tool schema %+v", tool)
	}
	var hook struct{ Prompt struct{ Text string } }
	call("session.hook.prompt", map[string]any{"prompt": map[string]string{"text": "original"}}, &hook)
	if hook.Prompt.Text != "probe: original" {
		t.Fatalf("unexpected prompt mutation %q", hook.Prompt.Text)
	}
	for provider, want := range map[string]string{
		"fixture": "## Objective\n- Resume the probe.\n- Provider-specific detail.",
		"other":   "## Objective\n- Resume the probe.",
	} {
		var compaction struct{ Result struct{ Summary string } }
		call("session.hook.compaction", map[string]any{"model": map[string]string{"providerID": provider}}, &compaction)
		if compaction.Result.Summary != want {
			t.Fatalf("compaction summary for %s = %q, want %q", provider, compaction.Result.Summary, want)
		}
	}
	var echo struct{ Content string }
	call("tool.echo", map[string]string{"text": "first"}, &echo)
	if echo.Content != "probe: first" {
		t.Fatalf("unexpected first tool result %q", echo.Content)
	}
	wantFirst := []string{"opcode42.probe:storage.set", "opcode42.probe:storage.get", "opcode42.probe:storage.get"}
	if got := worker.trace[len(wantTrace):]; !slices.Equal(got, wantFirst) {
		t.Fatalf("setup, prompt hook and first tool callbacks %v, want %v", got, wantFirst)
	}
	t.Logf("test fixture setup, hook and first tool callbacks %v", wantFirst)

	var before, after json.RawMessage
	call("metrics", nil, &before)
	warm := time.Now()
	for range 100 {
		call("tool.echo", map[string]string{"text": "warm"}, &echo)
		if echo.Content != "probe: warm" {
			t.Fatalf("unexpected warm tool result %q", echo.Content)
		}
	}
	elapsed := time.Since(warm)
	call("metrics", nil, &after)
	t.Logf("100 warm tool calls with storage callback elapsed=%s mean=%s metrics_before=%s metrics_after=%s", elapsed, elapsed/100, before, after)
	call("shutdown", nil, nil)
	if len(worker.storage["opcode42.probe"]) != 0 || worker.trace[len(worker.trace)-1] != "opcode42.probe:storage.remove" {
		t.Fatal("plugin cleanup did not remove its Go-owned storage")
	}
	if err := worker.input.Close(); err != nil {
		t.Fatal(err)
	}
	if err := cmd.Wait(); err != nil {
		t.Fatal(err)
	}
	t.Logf("worker exited cleanly user=%s system=%s", cmd.ProcessState.UserTime(), cmd.ProcessState.SystemTime())
}
