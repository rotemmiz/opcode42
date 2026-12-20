package pluginbridge

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/rotemmiz/opcode42/internal/config"
)

func TestV2SharedPluginPeers(t *testing.T) {
	stage := os.Getenv("OPCODE42_V2_PLUGIN_PROBE")
	if stage == "" {
		t.Skip("run packages/opcode42-plugin-host/v2-probe/run.sh to install the pinned runtime")
	}
	if _, err := exec.LookPath("bun"); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	host := NewV2Host(nil, "bun", filepath.Join(stage, "worker.ts"))
	defer host.cancel()
	directory := t.TempDir()
	if err := os.WriteFile(filepath.Join(directory, ".env"), []byte("OPCODE42_PLUGIN_PROBE_LOCATION=workspace\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	plugin := `import { spawnSync } from "node:child_process"
	import { closeSync, openSync } from "node:fs"
	export default {
		id: "lifecycle",
		async setup(ctx) {
			if (ctx.options.fail) throw new Error("fixture activation rejected")
			if (process.env.OPCODE42_PLUGIN_PROBE_LOCATION !== "workspace" || !await Bun.file("index.js").exists()) {
				throw new Error("fixture did not start in the workspace environment")
			}
			const env = { ...process.env }
			delete env.OPCODE42_PLUGIN_PROBE_LOCATION
			const fd = openSync("index.js", "r")
			try {
				const probe = [
					'const file = require("node:fs").readFileSync(3, "utf8")',
					'console.log(JSON.stringify({ version: Bun.version,',
					'  marker: process.env.OPCODE42_PLUGIN_PROBE_LOCATION, file: file.includes("lifecycle") }))',
				].join("\n")
				const cli = spawnSync(process.execPath, ["--no-env-file", "-e", probe], {env, stdio: ["ignore", "pipe", "pipe", fd]})
				if (cli.status !== 0) throw new Error("fixture could not invoke Bun through process.execPath: " + cli.stderr)
				const result = JSON.parse(cli.stdout.toString())
				if (result.version !== Bun.version || result.marker !== undefined || !result.file) {
					throw new Error("Bun CLI changed the environment or lost its inherited descriptor")
				}
			} finally {
				closeSync(fd)
			}
			const reply = await ctx.storage.get("marker")
			await ctx.rpc.register({id:"test", methods:{echo:{input:{},output:{}}}}, {echo: () => reply})
			const registration = await ctx.integration.transform(() => {})
			await ctx.worktree.transform(editor => editor.add({
				id: "fixture",
				async create(_input, {signal}) {
					await Bun.write(ctx.options.disposer + ".started", "")
					while (!signal.aborted) await Bun.sleep(5)
					await Bun.write(ctx.options.disposer + ".aborted", "")
					while (!await Bun.file(ctx.options.disposer + ".release").exists()) await Bun.sleep(5)
					return "committed"
				},
			}))
			return async () => {
				await registration.dispose()
				await Bun.write(ctx.options.disposer, reply)
				if (ctx.options.failCleanup) throw new Error("fixture cleanup rejected")
			}
		},
	}`
	if err := os.WriteFile(filepath.Join(directory, "index.js"), []byte(plugin), 0o600); err != nil {
		t.Fatal(err)
	}
	process, err := host.startPluginProcess(ctx, directory)
	if err != nil {
		t.Fatal(err)
	}
	defer process.close(ctx)

	attach := func(name string, fail bool) (v2Worker, error) {
		t.Helper()
		worker, err := process.connect(ctx, ctx, func(_, _ context.Context, method string, _ json.RawMessage) (any, error) {
			if method == "integration.changed" {
				return nil, nil
			}
			if method != "storage.get" {
				t.Errorf("unexpected callback %q for %s", method, name)
			}
			return name, nil
		})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { worker.closePeer(context.Background(), false) })
		_, err = worker.peer.call(ctx, "activate", map[string]any{
			"directory": directory,
			"options": map[string]any{
				"disposer": filepath.Join(directory, name), "fail": fail, "failCleanup": name == "first",
			},
		})
		return worker, err
	}
	check := func(worker v2Worker, want string) {
		t.Helper()
		raw, err := worker.peer.call(ctx, "rpc.4.test.echo", nil)
		var result string
		if err != nil || json.Unmarshal(raw, &result) != nil || result != want {
			t.Fatalf("plugin returned %s, error %v, want %q", raw, err, want)
		}
	}
	first, err := attach("first", false)
	if err != nil {
		t.Fatal(err)
	}
	second, err := attach("second", false)
	if err != nil {
		t.Fatal(err)
	}
	if first.process.Pid != second.process.Pid {
		t.Fatal("peers did not share a workspace process")
	}
	check(first, "first")
	check(second, "second")
	failed, err := attach("failed", true)
	if err == nil {
		t.Fatal("fixture activation unexpectedly succeeded")
	}
	failed.closePeer(ctx, false)

	awaitMarker := func(name string) {
		t.Helper()
		for {
			_, err := os.Stat(filepath.Join(directory, name))
			if err == nil {
				return
			}
			if !errors.Is(err, os.ErrNotExist) {
				t.Fatal(err)
			}
			select {
			case <-ctx.Done():
				t.Fatalf("worktree did not write %s", name)
			case <-time.After(10 * time.Millisecond):
			}
		}
	}
	work := make(chan error, 1)
	go func() {
		reply, err := first.peer.call(ctx, "worktree.fixture.create", nil)
		if err == nil && string(reply) != `"committed"` {
			err = errors.New("missing committed worktree result")
		}
		work <- err
	}()
	awaitMarker("first.started")
	stopped := make(chan struct{})
	go func() {
		stopV2Plugins(ctx, []*V2Plugin{{v2Worker: first}})
		close(stopped)
	}()
	awaitMarker("first.aborted")
	select {
	case <-stopped:
		t.Fatal("retirement finished while the Worktree handler was still active")
	case <-time.After(100 * time.Millisecond):
	}
	_, err = first.peer.call(ctx, "worktree.fixture.create", nil)
	var rejected *rpcError
	if !errors.As(err, &rejected) || rejected.Message != "plugin is shutting down" {
		t.Fatalf("retiring peer accepted another checkout operation: %v", err)
	}
	if err := os.WriteFile(filepath.Join(directory, "first.release"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := <-work; err != nil {
		t.Fatalf("retirement discarded a committed Worktree result: %v", err)
	}
	<-stopped
	if data, err := os.ReadFile(filepath.Join(directory, "first")); err != nil || string(data) != "first" {
		t.Fatalf("removed plugin did not run its disposer: %q, %v", data, err)
	}
	check(second, "second")

	go func() {
		_, err := second.peer.call(ctx, "worktree.fixture.create", nil)
		work <- err
	}()
	awaitMarker("second.started")
	stopCtx, stop := context.WithTimeout(ctx, 150*time.Millisecond)
	defer stop()
	stopV2Plugins(stopCtx, []*V2Plugin{{v2Worker: second}})
	select {
	case <-second.done:
	case <-ctx.Done():
		t.Fatal("shared worker with a stalled checkout operation did not exit")
	}
	if err := <-work; err == nil {
		t.Fatal("stalled checkout operation returned success after the worker was stopped")
	}
}

type connectContext struct {
	context.Context
	onDone func()
}

func (ctx connectContext) Done() <-chan struct{} {
	ctx.onDone()
	return ctx.Context.Done()
}

func TestV2SharedWorkerFallsBackBeforeActivation(t *testing.T) {
	stage := os.Getenv("OPCODE42_V2_PLUGIN_PROBE")
	if stage == "" {
		t.Skip("run packages/opcode42-plugin-host/v2-probe/run.sh to install the pinned runtime")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	host := NewV2Host(nil, "bun", filepath.Join(stage, "worker.ts"))
	defer host.cancel()
	directory := t.TempDir()
	exited := make(chan struct{})
	scope := &v2PluginScope{process: &v2PluginProcess{
		worker: v2Worker{done: exited}, path: filepath.Join(directory, "absent"),
	}}
	start := func(startup context.Context) (v2Worker, error) {
		return host.pluginWorker(startup, ctx, directory, scope, true,
			func(context.Context, context.Context, string, json.RawMessage) (any, error) {
				return nil, errors.New("no callbacks expected before activation")
			})
	}
	checkCancelled := func() {
		t.Helper()
		startup, cancel := context.WithCancel(ctx)
		cancel()
		worker, err := start(startup)
		if worker.process != nil {
			worker.closePeer(ctx, true)
		}
		if worker.process != nil || !errors.Is(err, context.Canceled) {
			t.Fatalf("cancelled startup returned process %v and error %v", worker.process, err)
		}
	}
	checkCancelled()
	// The socket is absent and the process exits as the dial starts.
	worker, err := start(connectContext{Context: ctx, onDone: sync.OnceFunc(func() { close(exited) })})
	if err != nil {
		t.Fatal(err)
	}
	defer worker.closePeer(ctx, true)
	if worker.peer == nil || worker.shared != nil {
		t.Fatal("expected a fresh dedicated worker")
	}
	checkCancelled()
}

func TestV2SharedHostReload(t *testing.T) {
	stage := os.Getenv("OPCODE42_V2_PLUGIN_PROBE")
	if stage == "" {
		t.Skip("run packages/opcode42-plugin-host/v2-probe/run.sh to install the pinned runtime")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	host := NewV2Host(nil, "bun", filepath.Join(stage, "worker.ts"))
	host.shared = true
	defer func() { _ = host.Close(ctx) }()
	workspace := t.TempDir()
	common := []byte("let calls = 0; export const next = () => ++calls")
	for _, name := range []string{"common.js", "deferred.js"} {
		if err := os.WriteFile(filepath.Join(workspace, name), common, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	ready := make(chan struct{}, 3)
	waitReady := func() {
		t.Helper()
		select {
		case <-ready:
		case <-ctx.Done():
			t.Fatal("worker readiness was never published")
		}
	}
	write := func(id, reply string) string {
		t.Helper()
		dir := filepath.Join(workspace, id)
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		source := `import { next } from "../common.js"
		export default { id: ` + strconv.Quote(id) + `, async setup(ctx) {
			await ctx.rpc.register({id:"test", methods:{echo:{input:{},output:{}}}},
				{echo: async () => {
					const deferred = await import(["..", "deferred.js"].join("/"))
					return {text: ` + strconv.Quote(reply) + `, calls: next(), deferred: deferred.next()}
				}})
		} }`
		if err := os.WriteFile(filepath.Join(dir, "index.js"), []byte(source), 0o600); err != nil {
			t.Fatal(err)
		}
		return dir
	}
	first := write("first", "old module")
	second := write("second", "unchanged module")
	entries := func(revision int) []config.Entry {
		return []config.Entry{{Info: map[string]any{"plugins": []any{
			map[string]any{"package": first, "options": map[string]any{"revision": revision}}, second,
		}}}}
	}
	read := func(plugin *V2Plugin, want string, calls, deferred int) {
		t.Helper()
		raw, err := plugin.Call(ctx, "rpc.4.test.echo", nil)
		var result struct {
			Text     string
			Calls    int
			Deferred int
		}
		if err != nil || json.Unmarshal(raw, &result) != nil || result.Text != want || result.Calls != calls || result.Deferred != deferred {
			t.Fatalf("plugin returned %s (%v), want %q with static count %d and deferred count %d", raw, err, want, calls, deferred)
		}
	}
	load := func() []*V2Plugin {
		t.Helper()
		plugins, err := host.Load(ctx, workspace, func() []config.Entry { return entries(1) },
			V2PluginCallbacks{Ready: func() { ready <- struct{}{} }})
		if err != nil || len(plugins) != 2 || !plugins[0].running() || !plugins[1].running() {
			t.Fatalf("plugins did not activate: %v, %v", plugins, err)
		}
		return plugins
	}
	prior := load()
	waitReady()
	if prior[0].process != prior[1].process {
		t.Fatal("initial plugins did not share a process")
	}
	read(prior[0], "old module", 1, 1)
	read(prior[1], "unchanged module", 1, 2)

	// A second location can keep using the old module while this location is reopened.
	neighbor, err := host.Load(ctx, t.TempDir(), func() []config.Entry { return entries(1) }, V2PluginCallbacks{})
	if err != nil || len(neighbor) != 2 {
		t.Fatalf("neighbor plugins did not activate: %v, %v", neighbor, err)
	}
	if evicted, err := host.Evict(ctx, workspace); err != nil || !evicted {
		t.Fatalf("workspace eviction = %t, %v", evicted, err)
	}
	write("first", "reopened module")
	prior = load()
	waitReady()
	read(prior[0], "reopened module", 1, 1)
	read(prior[1], "unchanged module", 1, 2)
	read(neighbor[0], "old module", 1, 1)

	write("first", "new module")
	host.Refresh(workspace, entries(2))
	updated := load()
	waitReady()
	if updated[1] != prior[1] || updated[0] == prior[0] || updated[0].process != prior[0].process || prior[0].running() {
		t.Fatal("the edited plugin should get a fresh peer in the same worker and retain its sibling")
	}
	read(updated[0], "new module", 1, 3)
	read(updated[1], "unchanged module", 2, 4)

	host.Refresh(workspace, entries(3))
	reconfigured := load()
	waitReady()
	if reconfigured[0] == updated[0] || reconfigured[0].process != updated[0].process || reconfigured[1] != updated[1] {
		t.Fatal("the options change did not replace just its peer")
	}
	read(reconfigured[0], "new module", 2, 5)
	read(reconfigured[1], "unchanged module", 3, 6)

	if err := reconfigured[1].process.Kill(); err != nil {
		t.Fatal(err)
	}
	waitReady()
	recovered := load()
	for i, plugin := range recovered {
		if plugin.process == reconfigured[i].process || plugin.shared != nil {
			t.Fatal("recovery did not replace the crashed worker with dedicated workers")
		}
	}
	read(neighbor[0], "old module", 2, 2)
	read(recovered[0], "new module", 1, 1)
	read(recovered[1], "unchanged module", 1, 1)
}

func TestV2LocalPluginFailedReload(t *testing.T) {
	stage := os.Getenv("OPCODE42_V2_PLUGIN_PROBE")
	if stage == "" {
		t.Skip("run packages/opcode42-plugin-host/v2-probe/run.sh to install the pinned runtime")
	}
	for _, mode := range []string{"default", "shared"} {
		t.Run(mode, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
			defer cancel()
			host := NewV2Host(nil, "bun", filepath.Join(stage, "worker.ts"))
			host.shared = mode == "shared"
			defer func() { _ = host.Close(ctx) }()
			workspace := t.TempDir()
			first, second := filepath.Join(workspace, "first"), filepath.Join(workspace, "second")
			write := func(dir, source string) {
				t.Helper()
				if err := os.MkdirAll(dir, 0o700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(dir, "index.js"), []byte(source), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			source := `import { closeSync, openSync, unlinkSync } from "node:fs"
				import { Effect, Schema } from "effect"
				const id = import.meta.dir.split("/").at(-1)
				export default { id, effect: (ctx) => Effect.gen(function* () {
					const file = import.meta.dir + "/setup.lock"
					yield* Effect.acquireRelease(
						Effect.sync(() => openSync(file, "wx")),
						(lock) => Effect.sync(() => { closeSync(lock); unlinkSync(file) }),
					)
					const revision = ctx.options.revision ?? "sibling"
					if (revision === "bad-setup") throw Error("rejected setup")
					yield* ctx.permission.hook("evaluate", (event) => Effect.sync(() => { event.effect = "deny" }))
					let calls = 0
					const output = Schema.Tuple([Schema.Number, Schema.String, Schema.Number])
					yield* ctx.rpc.register({id, methods:{echo:{input:Schema.Null,output}}, events:{}},
						{echo: () => Effect.sync(() => [BUILD, revision, ++calls])})
				}) }`
			write(first, strings.Replace(source, "BUILD", "1", 1))
			write(second, strings.Replace(source, "BUILD", "1", 1))
			entries := func(revision string) []config.Entry {
				plugins := []any{first}
				if revision != "" {
					plugins = append(plugins, map[string]any{"package": second, "options": map[string]any{"revision": revision}})
				}
				return []config.Entry{{Info: map[string]any{"plugins": plugins}}}
			}
			load := func(revision string, count int) []*V2Plugin {
				t.Helper()
				host.Refresh(workspace, entries(revision))
				plugins, err := host.Load(ctx, workspace, func() []config.Entry { return entries(revision) }, V2PluginCallbacks{
					LocationInfo: func(context.Context) any {
						return map[string]any{"directory": workspace, "project": map[string]any{
							"id": "global", "directory": workspace, "canonical": workspace,
						}}
					},
				})
				if err != nil || len(plugins) != count {
					t.Fatalf("load %q got %d workers, want %d: %v", revision, len(plugins), count, err)
				}
				return plugins
			}
			echo := func(plugin *V2Plugin, want string) {
				t.Helper()
				method := "rpc." + strconv.Itoa(len(plugin.id)) + "." + plugin.id + ".echo"
				raw, err := plugin.CallEffectRPC(ctx, method, map[string]any{"input": nil})
				if err != nil || string(raw) != `{"output":`+want+`}` || plugin.Methods()[method] == nil {
					t.Fatalf("%s replied %s, want %s: %v", plugin.id, raw, want, err)
				}
			}
			catalog := func(wantFailure, wantID string, count int) {
				t.Helper()
				rows := host.Catalog(workspace)
				if len(rows) != count {
					t.Fatalf("catalog entries = %v, want %d rows", rows, count)
				}
				row := rows[len(rows)-1].(map[string]any)
				state := row["state"].(map[string]string)
				id, _ := row["id"].(string)
				if state["status"] != "failed" || !strings.Contains(state["error"], wantFailure) || id != wantID {
					t.Fatalf("failure = %v, want %q for ID %q", row, wantFailure, wantID)
				}
			}

			initial := load("good", 2)
			if (initial[0].process == initial[1].process) != host.shared {
				t.Fatal("unexpected worker layout")
			}
			echo(initial[0], `[1,"sibling",1]`)
			echo(initial[1], `[1,"good",1]`)
			previousHook := initial[1].PermissionHookVersion()
			if previousHook == 0 {
				t.Fatal("fixture did not register its permission hook")
			}
			write(second, strings.Replace(source, "BUILD", "2", 1))
			afterSetup := load("bad-setup", 2)
			catalog("rejected setup", "second", 2)
			echo(afterSetup[1], `[1,"good",1]`)
			if afterSetup[1] != initial[1] || afterSetup[1].PermissionHookVersion() <= previousHook {
				t.Fatal("setup fallback did not reactivate the loaded definition and permission hook")
			}
			reply, err := afterSetup[1].Call(ctx, "permission.hook.evaluate", map[string]string{"effect": "allow"})
			if err != nil || string(reply) != `{"effect":"deny"}` {
				t.Fatalf("restored permission hook returned %s: %v", reply, err)
			}
			echo(afterSetup[0], `[1,"sibling",2]`)

			repaired := load("fixed", 2)
			echo(repaired[1], `[2,"fixed",1]`)
			if repaired[1] == initial[1] || initial[1].running() {
				t.Fatal("successful replacement did not retire old setup")
			}

			write(second, `throw Error("rejected import")`)
			afterImport := load("bad-import", 2)
			catalog("rejected import", "", 3)
			echo(afterImport[1], `[2,"fixed",2]`)
			echo(afterImport[0], `[1,"sibling",3]`)
			if afterImport[0] != initial[0] || afterImport[1] != repaired[1] {
				t.Fatal("import rejection changed a live activation")
			}

			if err := os.Remove(filepath.Join(second, "index.js")); err != nil {
				t.Fatal(err)
			}
			host.RefreshLocalSources(workspace)
			load("bad-import", 2)
			if len(host.Catalog(workspace)) != 1 || repaired[1].running() {
				t.Fatal("a missing entrypoint remained active or visible")
			}

			entry := strings.Replace(source, "BUILD", "3", 1)
			write(second, entry)
			host.RefreshLocalSources(workspace)
			recreated := load("bad-import", 2)
			echo(recreated[1], `[3,"bad-import",1]`)
			if (recreated[1].process == initial[0].process) != host.shared {
				t.Fatal("entrypoint recovery changed the worker layout")
			}
			write(second, entry)
			host.RefreshLocalSources(workspace)
			if load("bad-import", 2)[1] != recreated[1] {
				t.Fatal("an unchanged save restarted the plugin")
			}

			removed := load("", 1)
			if removed[0] != initial[0] || len(host.Catalog(workspace)) != 1 || recreated[1].running() {
				t.Fatal("removing the source did not clear its activation and failure")
			}
		})
	}
}
