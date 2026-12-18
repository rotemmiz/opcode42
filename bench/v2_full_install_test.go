//go:build bench && (darwin || linux)

package bench

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/signal"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sync/errgroup"

	"github.com/rotemmiz/opcode42/bench/scripted"
	v2 "github.com/rotemmiz/opcode42/sdk/go/v2"
)

const fullInstallExtensionID = "opcode42-tui-extension-fixture"

const fullInstallTypecheckSource = `package benchmark

func jobCounts(names []string) map[string]int {
	counts := make(map[string]int)
	for _, name := range names {
		counts[name]++
	}
	return counts
}
`

type fullInstallLocation struct {
	Label         string  `json:"name"`
	ProjectID     string  `json:"project_id"`
	SessionID     string  `json:"session_id"`
	StandardPID   int     `json:"standard_pty_pid"`
	PersistentPID int     `json:"persistent_pty_pid"`
	MCPPID        int     `json:"mcp_pid"`
	MCPParent     int     `json:"mcp_parent_pid"`
	QueueMS       float64 `json:"queue_ms"`
	ServiceMS     float64 `json:"service_ms"`
	TypecheckMS   float64 `json:"typecheck_ms"`
	TypecheckExit *int    `json:"typecheck_exit"`
	dir           string
	events        string
	model         *scripted.Model
	turn          *fullInstallTurnTrace
	standard      *soakPTY
	persistent    *fullInstallPersistentPTY
}

type fullInstallReport struct {
	Oracle           json.RawMessage        `json:"oracle"`
	Daemon           pilotLaunch            `json:"daemon"`
	Machine          MachineInfo            `json:"machine"`
	FixtureSHA256    map[string]string      `json:"fixture_sha256"`
	TypecheckCommand string                 `json:"typecheck_command"`
	Accounting       processAccounting      `json:"process_accounting"`
	Requested        int                    `json:"requested_locations"`
	Completed        int                    `json:"completed_jobs"`
	Concurrency      int                    `json:"job_concurrency_limit"`
	Locations        []fullInstallLocation  `json:"locations"`
	ReadyMS          float64                `json:"ready_ms"`
	Activation       phaseResult            `json:"activation"`
	Warm             phaseResult            `json:"warm"`
	Active           phaseResult            `json:"active"`
	PostWorkPSS      []proportionalMemory   `json:"post_work_pss,omitempty"`
	Shutdown         measuredDaemonShutdown `json:"shutdown"`
	processTeardown
	Passed bool   `json:"passed"`
	Error  string `json:"error,omitempty"`
}

const fullInstallConcurrency = 5

func TestV2FullInstallComponents(t *testing.T) {
	binary, plugin := os.Getenv("OPCODE42_PILOT_BINARY"), os.Getenv("OPCODE42_PILOT_SOAK_PLUGIN")
	if binary == "" || plugin == "" || os.Getenv("OPCODE42_PILOT_FULL_INSTALL") != "1" {
		t.Skip("use bench/run_session_events_pilot.py --full-install-components")
	}
	var launch pilotLaunch
	if err := json.Unmarshal([]byte(os.Getenv("OPCODE42_PILOT_LAUNCH")), &launch); err != nil {
		t.Fatal(err)
	}
	if err := launch.validate(); err != nil {
		t.Fatal(err)
	}
	provenance := json.RawMessage(os.Getenv("OPCODE42_PILOT_PROVENANCE"))
	if !json.Valid(provenance) {
		t.Fatal("missing pinned reference provenance")
	}
	python := os.Getenv("OPCODE42_PILOT_FIXTURE_PYTHON")
	mcp := os.Getenv("OPCODE42_PILOT_MCP_FIXTURE")
	extension := os.Getenv("OPCODE42_PILOT_FIXTURE_EXTENSION")
	compiler := os.Getenv("OPCODE42_PILOT_FIXTURE_COMPILER")
	if !filepath.IsAbs(python) || !filepath.IsAbs(mcp) || !filepath.IsAbs(extension) || !filepath.IsAbs(compiler) {
		t.Fatal("full-install fixtures require absolute paths")
	}
	typecheckCommand := "exec '" + strings.ReplaceAll(compiler, "'", "'\"'\"'") + "' -p benchmark -o /dev/null typecheck.go"
	hashes := map[string]string{"typecheck.go": fmt.Sprintf("%x", sha256.Sum256([]byte(fullInstallTypecheckSource)))}
	for label, file := range map[string]string{
		"compile": compiler, "mcp_echo.py": mcp, "worktree/index.ts": filepath.Join(plugin, "index.ts"),
		"extension/package.json": filepath.Join(extension, "package.json"), "extension/server.js": filepath.Join(extension, "server.js"),
	} {
		raw, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		hashes[label] = fmt.Sprintf("%x", sha256.Sum256(raw))
	}
	ctx, stop := signal.NotifyContext(t.Context(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	for _, count := range []int{1, 5, 20} {
		if err := ctx.Err(); err != nil {
			t.Fatal(err)
		}
		t.Run(fmt.Sprint(count), func(t *testing.T) {
			report := fullInstallReport{
				Oracle: provenance, Daemon: launch, Machine: collectMachineInfo(), Requested: count,
				FixtureSHA256: hashes, Locations: make([]fullInstallLocation, count), Concurrency: fullInstallConcurrency,
				TypecheckCommand: typecheckCommand,
			}
			output, err := os.MkdirTemp(os.Getenv("OPCODE42_PILOT_OUTPUT"), fmt.Sprintf("v2-full-install-%02d-", count))
			if err != nil {
				t.Fatal(err)
			}
			t.Logf("full-install artifacts: %s", output)
			runCtx, cancel := context.WithTimeout(ctx, 3*time.Minute)
			defer cancel()
			mux := http.NewServeMux()
			model := httptest.NewServer(mux)
			defer model.Close()
			daemon, runErr := runMeasuredV2Daemon(runCtx, binary, filepath.Join(output, "daemon.log"), launch,
				os.Getenv("OPCODE42_PILOT_CGROUP_PARENT"),
				func(workspace string) ([]byte, error) {
					return prepareFullInstall(workspace, output, plugin, extension, python, mcp, model.URL, mux, report.Locations)
				},
				func(daemon measuredV2Run) error { return driveFullInstall(runCtx, daemon, &report) },
			)
			report.ReadyMS, report.Accounting, report.Shutdown = daemon.readyMS, daemon.accounting, daemon.shutdown
			if daemon.client.base != "" {
				observed := make(map[processIdentity]bool)
				recordSoakProcesses(observed, report.Activation, report.Warm, report.Active)
				runErr = errors.Join(runErr, verifyMeasuredTeardown(context.WithoutCancel(ctx), daemon, &report.processTeardown, observed))
			}
			for _, location := range report.Locations {
				if location.turn == nil {
					continue
				}
				raw, err := json.Marshal(location.turn)
				if err == nil {
					err = os.WriteFile(filepath.Join(output, location.Label+"-turn.json"), append(raw, '\n'), 0o600)
				}
				runErr = errors.Join(runErr, err)
			}
			report.Passed = runErr == nil
			if runErr != nil {
				report.Error = runErr.Error()
			}
			raw, err := json.MarshalIndent(report, "", "  ")
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(output, "report.json"), append(raw, '\n'), 0o644); err != nil {
				t.Fatal(err)
			}
			if runErr != nil {
				t.Fatal(runErr)
			}
		})
	}
}

func prepareFullInstall(workspace, output, plugin, extension, python, mcp, modelURL string, mux *http.ServeMux, locations []fullInstallLocation) ([]byte, error) {
	for i := range locations {
		loc := &locations[i]
		loc.Label = fmt.Sprintf("location-%02d", i+1)
		loc.dir = filepath.Join(filepath.Dir(workspace), loc.Label)
		loc.events = filepath.Join(output, loc.Label+"-mcp.jsonl")
		if err := os.Mkdir(loc.dir, 0o700); err != nil {
			return nil, err
		}
		if err := initBenchmarkProject(loc.dir, loc.Label); err != nil {
			return nil, err
		}
		if err := os.WriteFile(filepath.Join(loc.dir, "typecheck.go"), []byte(fullInstallTypecheckSource), 0o600); err != nil {
			return nil, err
		}
		model, err := fullInstallEchoModel(loc.Label)
		if err != nil {
			return nil, err
		}
		loc.model = model
		prefix := "/" + loc.Label
		mux.Handle(prefix+"/", http.StripPrefix(prefix, model))
		config := scriptedTurnConfig(scriptedTurnWorkload{
			ProviderID: fullInstallProvider, Script: scripted.Script{Model: fullInstallModel},
		}, modelURL+prefix+"/v1")
		config["shell"] = "/bin/sh"
		config["plugins"] = []map[string]any{
			{"package": plugin, "options": map[string]string{"strategy": soakWorktreeStrategy}},
			{"package": extension},
		}
		config["mcp"] = map[string]any{"servers": map[string]any{"fixture": map[string]any{
			"type": "local", "protocol": "legacy", "pool": false, "codemode": false,
			"command": []string{python, mcp, loc.Label, loc.events},
		}}}
		raw, err := json.Marshal(config)
		if err != nil {
			return nil, err
		}
		if err := os.WriteFile(filepath.Join(loc.dir, "opencode.json"), raw, 0o600); err != nil {
			return nil, err
		}
	}
	return json.Marshal(map[string]any{"worktree": map[string]string{"directory": soakWorktreeRoot(workspace)}})
}

func driveFullInstall(ctx context.Context, daemon measuredV2Run, report *fullInstallReport) (runErr error) {
	client := daemon.client
	api, err := v2.New(client.base, v2.Options{Password: pilotPassword, HTTPClient: client.client})
	if err != nil {
		return err
	}
	defer func() {
		cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
		defer cancel()
		for i := range report.Locations {
			loc := &report.Locations[i]
			if loc.standard != nil {
				runErr = errors.Join(runErr, loc.standard.close(cleanup))
			}
			if loc.persistent != nil {
				runErr = errors.Join(runErr, loc.persistent.cleanup(cleanup))
			}
		}
		_, err := client.call(cleanup, http.MethodPost, "/api/experimental/persistent-pty/shutdown", nil, nil, http.StatusNoContent)
		runErr = errors.Join(runErr, err)
	}()

	const interval = 100 * time.Millisecond
	report.Activation, err = samplePhase(ctx, daemon.sampler, interval, func(ctx context.Context) error {
		projectIDs := make(map[string]bool)
		for i := range report.Locations {
			loc := &report.Locations[i]
			ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
			err := loc.activate(ctx, client, api, i+1)
			cancel()
			if err != nil {
				return fmt.Errorf("%s activation: %w", loc.Label, err)
			}
			if projectIDs[loc.ProjectID] {
				return fmt.Errorf("%s reused another location's project ID", loc.Label)
			}
			projectIDs[loc.ProjectID] = true
		}
		return nil
	})
	if err != nil {
		return err
	}
	report.Warm, err = samplePhase(ctx, daemon.sampler, interval, func(ctx context.Context) error {
		return pilotSleepUntil(ctx, time.Now().Add(3*time.Second))
	})
	if err != nil {
		return err
	}
	report.Active, err = samplePhase(ctx, daemon.sampler, interval, func(ctx context.Context) error {
		group, work := errgroup.WithContext(ctx)
		group.SetLimit(fullInstallConcurrency)
		queuedAt := time.Now()
		for i := range report.Locations {
			if work.Err() != nil {
				break
			}
			loc := &report.Locations[i]
			group.Go(func() error {
				began := time.Now()
				ctx, cancel := context.WithTimeout(work, 30*time.Second)
				defer cancel()
				process, err := verifyFullInstallEcho(ctx, client, loc)
				if err == nil {
					err = loc.typecheck(ctx, api, report.TypecheckCommand)
				}
				if err == nil {
					err = loc.standard.probe(ctx, 2)
				}
				if err == nil {
					err = loc.persistent.probe(ctx, 2)
				}
				if err != nil {
					return fmt.Errorf("%s active work: %w", loc.Label, err)
				}
				loc.QueueMS = milliseconds(began.Sub(queuedAt))
				loc.MCPPID, loc.MCPParent, loc.ServiceMS = process.PID, process.Parent, milliseconds(time.Since(began))
				return nil
			})
		}
		return group.Wait()
	})
	for _, loc := range report.Locations {
		if loc.MCPPID > 0 {
			report.Completed++
		}
	}
	if err != nil {
		return err
	}
	if report.Completed != report.Requested {
		return fmt.Errorf("completed %d of %d requested jobs", report.Completed, report.Requested)
	}
	if runtime.GOOS == "linux" {
		last := report.Active.Samples[len(report.Active.Samples)-1]
		report.PostWorkPSS = daemon.sampler.linuxPSS(last.Processes)
	}
	return verifyFullInstallAccounting(report)
}

func (loc *fullInstallLocation) typecheck(ctx context.Context, api *v2.Client, command string) error {
	id := "msg_fullinstalltypecheck" + strings.ReplaceAll(loc.Label, "-", "")
	start := time.Now()
	if err := api.RunShell(ctx, loc.SessionID, id, command); err != nil {
		return fmt.Errorf("run typecheck: %w", err)
	}
	row, err := api.Message(ctx, loc.SessionID, id)
	if err != nil {
		return fmt.Errorf("read typecheck result: %w", err)
	}
	if row.ID != id || row.Type != "shell" || row.Command != command || row.Status != "exited" || string(row.Exit) != "0" {
		return fmt.Errorf("unexpected typecheck result: id=%q type=%q command=%q status=%q exit=%s output=%+v",
			row.ID, row.Type, row.Command, row.Status, row.Exit, row.Output)
	}
	loc.TypecheckMS = milliseconds(time.Since(start))
	loc.TypecheckExit = new(0)
	return nil
}

func (loc *fullInstallLocation) activate(ctx context.Context, client pilotClient, api *v2.Client, index int) error {
	client.dir = loc.dir
	worktrees, err := newSoakWorktrees(ctx, client)
	if err != nil {
		return err
	}
	loc.ProjectID = worktrees.projectID
	if err := worktrees.rotate(ctx, index, func(string) error { return nil }); err != nil {
		return err
	}
	scope := url.Values{"location[directory]": {loc.dir}}.Encode()
	if err := activateFullInstallExtension(ctx, client, scope); err != nil {
		return err
	}
	if err := fullInstallMCPLoad(ctx, client, scope, loc.dir); err != nil {
		return err
	}
	body := map[string]any{
		"title":       "Full-install benchmark",
		"location":    map[string]string{"directory": loc.dir},
		"model":       map[string]string{"providerID": fullInstallProvider, "id": fullInstallModel},
		"permissions": []map[string]string{{"action": fullInstallMCPTool, "resource": "*", "effect": "allow"}},
	}
	var session pilotEnvelope[pilotSession]
	if _, err := client.call(ctx, http.MethodPost, "/api/session", body, &session, http.StatusOK); err != nil {
		return err
	}
	if session.Data.ID == "" {
		return errors.New("full-install session missing its ID")
	}
	loc.SessionID = session.Data.ID
	loc.standard, err = openSoakPTY(ctx, api, loc.dir)
	if err != nil {
		return err
	}
	loc.StandardPID = loc.standard.info.PID
	loc.persistent, err = openFullInstallPersistentPTY(ctx, api, loc.SessionID, loc.dir)
	if err != nil {
		return err
	}
	loc.PersistentPID = loc.persistent.info.PID
	return errors.Join(loc.standard.probe(ctx, 1), loc.persistent.probe(ctx, 1))
}

func activateFullInstallExtension(ctx context.Context, client pilotClient, scope string) error {
	type command struct {
		Name string `json:"name"`
	}
	type plugin struct {
		ID    string `json:"id"`
		State struct {
			Status string `json:"status"`
		} `json:"state"`
		Source struct {
			Type string `json:"type"`
		} `json:"source"`
		Features struct {
			Server bool `json:"server"`
		} `json:"features"`
	}
	for {
		var commands pilotEnvelope[[]command]
		if _, err := client.call(ctx, http.MethodGet, "/api/command?"+scope, nil, &commands, http.StatusOK); err != nil {
			return err
		}
		var plugins pilotEnvelope[[]plugin]
		if _, err := client.call(ctx, http.MethodGet, "/api/plugin?"+scope, nil, &plugins, http.StatusOK); err != nil {
			return err
		}
		active := slices.ContainsFunc(plugins.Data, func(p plugin) bool {
			return p.ID == fullInstallExtensionID && p.State.Status == "active" && p.Source.Type == "local" && p.Features.Server
		})
		if active && slices.ContainsFunc(commands.Data, func(c command) bool { return c.Name == "fixture-extension" }) {
			break
		}
		if err := pilotSleepUntil(ctx, time.Now().Add(100*time.Millisecond)); err != nil {
			return fmt.Errorf("extension did not activate: %w", err)
		}
	}
	var result struct {
		Output json.RawMessage `json:"output"`
	}
	body := map[string]any{"input": map[string]any{}}
	_, err := client.call(ctx, http.MethodPost, "/api/rpc/"+fullInstallExtensionID+"/status?"+scope, body, &result, http.StatusOK)
	if err != nil {
		return err
	}
	var status struct {
		Command string          `json:"command"`
		Last    json.RawMessage `json:"last"`
	}
	if err := json.Unmarshal(result.Output, &status); err != nil || status.Command != "fixture-extension" || strings.TrimSpace(string(status.Last)) != "null" {
		return fmt.Errorf("unexpected fixture extension output: %s", result.Output)
	}
	return nil
}

func verifyFullInstallAccounting(report *fullInstallReport) error {
	required := make(map[int]string)
	for _, loc := range report.Locations {
		for _, pid := range []int{loc.StandardPID, loc.PersistentPID, loc.MCPPID} {
			if _, seen := required[pid]; seen || pid <= 0 {
				return fmt.Errorf("%s has invalid or repeated helper PID %d", loc.Label, pid)
			}
			required[pid] = loc.Label
		}
	}
	identities := make(map[int]string)
	for _, phase := range []phaseResult{report.Warm, report.Active} {
		for _, sample := range phase.Samples {
			present := make(map[int]processReading)
			for _, row := range sample.Processes {
				present[row.PID] = row
			}
			for pid, label := range required {
				row, accounted := present[pid]
				if !accounted || row.Start == "" {
					return fmt.Errorf("%s helper %d absent from process accounting", label, pid)
				}
				if start, seen := identities[pid]; seen && start != row.Start {
					return fmt.Errorf("%s helper PID %d changed identity between samples", label, pid)
				}
				identities[pid] = row.Start
			}
			for _, loc := range report.Locations {
				pid := present[loc.PersistentPID].ParentPID
				if _, accounted := present[pid]; !accounted {
					return fmt.Errorf("%s persistent PTY parent %d absent from process accounting", loc.Label, pid)
				}
				if present[loc.MCPPID].ParentPID != loc.MCPParent {
					return fmt.Errorf("%s MCP process has unexpected parent: recorded %d, sampled %d", loc.Label, loc.MCPParent, present[loc.MCPPID].ParentPID)
				}
			}
		}
	}
	return nil
}
