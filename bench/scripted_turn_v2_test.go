//go:build bench && (darwin || linux)

package bench

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/rotemmiz/opcode42/bench/scripted"
)

const scriptedSampleInterval = 100 * time.Millisecond
const scriptedIdleWindow = time.Second

type scriptedTurnWorkload struct {
	ID            string          `json:"id"`
	ProviderID    string          `json:"provider_id"`
	SessionTitle  string          `json:"session_title"`
	Prompt        string          `json:"prompt_template"`
	ExpectedReply string          `json:"expected_reply"`
	ReadFixture   *scriptedRead   `json:"read_fixture,omitempty"`
	Script        scripted.Script `json:"script"`
}

type scriptedRead struct {
	File  string `json:"file"`
	Value string `json:"value"`
}

type scriptedTurnTarget struct {
	Binary string      `json:"binary"`
	Launch pilotLaunch `json:"launch"`
}

type scriptedTurnOptions struct {
	Workload       string               `json:"workload"`
	Targets        []scriptedTurnTarget `json:"targets"`
	Oracle         json.RawMessage      `json:"oracle"`
	Pairs          int                  `json:"pairs"`
	Turns          int                  `json:"turns"`
	CgroupParent   string               `json:"cgroup_parent"`
	WithoutBrowser bool                 `json:"without_browser"`
}

type scriptedTurnRun struct {
	Target     string                 `json:"target"`
	Pair       int                    `json:"pair"`
	Sequence   int                    `json:"sequence"`
	ReadyMS    float64                `json:"first_ready_ms"`
	Accounting processAccounting      `json:"process_accounting"`
	Shutdown   measuredDaemonShutdown `json:"shutdown"`
	processTeardown
	Idle        phaseResult         `json:"warm_idle"`
	Active      phaseResult         `json:"active"`
	Completed   int                 `json:"completed_turns"`
	ModelCalls  []scriptedModelCall `json:"model_calls"`
	LatenciesMS []float64           `json:"turn_latency_ms"`
	P50MS       float64             `json:"p50_ms"`
	P95MS       float64             `json:"p95_ms"`
	P99MS       float64             `json:"p99_ms"`
	Throughput  float64             `json:"turns_per_second"`
	CPUPerTurn  float64             `json:"cpu_seconds_observed_per_turn"`
	Error       string              `json:"error,omitempty"`
}

func TestV2ScriptedTurn(t *testing.T) {
	optionsPath := os.Getenv("OPCODE42_SCRIPTED_TURN_OPTIONS")
	if optionsPath == "" {
		t.Skip("use bench/run_v2_scripted_turn.py with the pinned release archive")
	}
	options := readScriptedTurnJSON[scriptedTurnOptions](t, optionsPath)
	if len(options.Targets) == 0 || len(options.Targets) > 2 || options.Pairs < 1 || options.Turns < 1 ||
		!json.Valid(options.Oracle) {
		t.Fatal("invalid V2 scripted benchmark options")
	}
	for i, target := range options.Targets {
		source := "pinned-release"
		if i > 0 {
			source = "candidate-executable"
		}
		if err := target.Launch.validate(); err != nil || target.Binary == "" || target.Launch.Source != source {
			t.Fatalf("invalid V2 scripted benchmark target %d: %v", i, err)
		}
	}
	raw, err := os.ReadFile(options.Workload)
	if err != nil {
		t.Fatal(err)
	}
	var workload scriptedTurnWorkload
	if err := json.Unmarshal(raw, &workload); err != nil {
		t.Fatal(err)
	}
	if workload.ID == "" || workload.ProviderID == "" || workload.SessionTitle == "" ||
		workload.Prompt == "" || workload.ExpectedReply == "" {
		t.Fatal("incomplete scripted turn workload")
	}

	output, err := os.MkdirTemp(os.Getenv("OPCODE42_SCRIPTED_TURN_OUTPUT"), "v2-scripted-turn-")
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("scripted turn artifacts: %s", output)
	report := struct {
		Oracle         json.RawMessage      `json:"oracle"`
		Machine        MachineInfo          `json:"machine"`
		Workload       scriptedTurnWorkload `json:"workload"`
		WorkloadSHA256 string               `json:"workload_sha256"`
		Turns          int                  `json:"turns_per_process"`
		Pairs          int                  `json:"pairs"`
		SampleEveryMS  int64                `json:"sample_every_ms"`
		IdleWindowMS   int64                `json:"idle_window_ms"`
		WithoutBrowser bool                 `json:"without_browser"`
		Targets        []pilotLaunch        `json:"targets"`
		Runs           []scriptedTurnRun    `json:"runs"`
	}{
		Oracle: options.Oracle, Machine: collectMachineInfo(), Workload: workload,
		WorkloadSHA256: fmt.Sprintf("%x", sha256.Sum256(raw)), Turns: options.Turns, Pairs: options.Pairs,
		SampleEveryMS: scriptedSampleInterval.Milliseconds(), IdleWindowMS: scriptedIdleWindow.Milliseconds(),
		WithoutBrowser: options.WithoutBrowser,
	}
	for _, target := range options.Targets {
		report.Targets = append(report.Targets, target.Launch)
	}
	for pair := range options.Pairs {
		for sequence := range options.Targets {
			target := options.Targets[(pair+sequence)%len(options.Targets)]
			log := filepath.Join(output, fmt.Sprintf("pair-%02d-%s.log", pair+1, target.Launch.Source))
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Minute)
			run, err := runScriptedTurn(ctx, target, workload, options, log)
			cancel()
			run.Pair, run.Sequence = pair+1, sequence+1
			if err != nil {
				run.Error = err.Error()
				t.Errorf("pair %d %s: %v (see %s)", pair+1, target.Launch.Source, err, log)
			}
			t.Logf("pair %d %s: %d/%d verified turns", pair+1, target.Launch.Source, run.Completed, options.Turns)
			report.Runs = append(report.Runs, run)
		}
	}
	if err := writeScriptedTurnJSON(filepath.Join(output, "report.json"), report); err != nil {
		t.Fatal(err)
	}
}

func readScriptedTurnJSON[T any](t *testing.T, path string) T {
	t.Helper()
	var value T
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(raw, &value); err != nil {
		t.Fatal(err)
	}
	return value
}

func writeScriptedTurnJSON(path string, value any) error {
	data, err := json.MarshalIndent(value, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(path, append(data, '\n'), 0o600)
}

func runScriptedTurn(
	ctx context.Context, target scriptedTurnTarget, workload scriptedTurnWorkload, options scriptedTurnOptions, logPath string,
) (run scriptedTurnRun, runErr error) {
	run.Target = target.Launch.Source
	var provider *httptest.Server
	var model *scripted.Model
	defer func() {
		if provider != nil {
			provider.Close()
		}
		if model != nil {
			runErr = errors.Join(runErr, writeScriptedTurnJSON(logPath+".requests.json", model.Requests()))
		}
	}()

	prepare := func(workspace string) ([]byte, error) {
		var err error
		model, err = buildScriptedTurnModel(workload, workspace)
		if err != nil {
			return nil, err
		}
		listener, err := net.Listen("tcp4", "127.0.0.1:0")
		if err != nil {
			return nil, err
		}
		provider = &httptest.Server{Listener: listener, Config: &http.Server{Handler: model}}
		provider.Start()
		config := scriptedTurnConfig(workload, provider.URL+"/v1")
		if options.WithoutBrowser {
			config["plugins"] = []string{"-opencode.browser"}
		}
		return json.Marshal(config)
	}
	daemon, err := runMeasuredV2Daemon(ctx, target.Binary, logPath, target.Launch, options.CgroupParent, prepare,
		func(daemon measuredV2Run) error {
			return measureScriptedTurns(ctx, daemon, model, workload, options.Turns, &run)
		},
	)
	run.ReadyMS, run.Accounting, run.Shutdown = daemon.readyMS, daemon.accounting, daemon.shutdown
	if daemon.client.base != "" {
		observed := make(map[processIdentity]bool)
		recordSoakProcesses(observed, run.Idle, run.Active)
		err = errors.Join(err, verifyMeasuredTeardown(context.WithoutCancel(ctx), daemon, &run.processTeardown, observed))
	}
	return run, err
}

func measureScriptedTurns(
	ctx context.Context, daemon measuredV2Run, model *scripted.Model, workload scriptedTurnWorkload, turns int, run *scriptedTurnRun,
) error {
	sessions := make([]string, turns+1)
	for i := range sessions {
		id, err := createScriptedSession(ctx, daemon.client, workload)
		if err != nil {
			return fmt.Errorf("seed session %d: %w", i, err)
		}
		sessions[i] = id
	}

	prompt := func(i int) string { return fmt.Sprintf(workload.Prompt, i) }
	if err := completeScriptedTurn(ctx, daemon.client, sessions[0], prompt(0), workload); err != nil {
		return fmt.Errorf("warm-up: %w", err)
	}
	var err error
	run.Idle, err = samplePhase(ctx, daemon.sampler, scriptedSampleInterval, func(ctx context.Context) error {
		timer := time.NewTimer(scriptedIdleWindow)
		defer timer.Stop()
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-timer.C:
			return nil
		}
	})
	if err != nil {
		return err
	}

	run.Active, err = samplePhase(ctx, daemon.sampler, scriptedSampleInterval, func(ctx context.Context) error {
		for i, id := range sessions[1:] {
			started := time.Now()
			if err := completeScriptedTurn(ctx, daemon.client, id, prompt(i+1), workload); err != nil {
				return fmt.Errorf("turn %d: %w", i+1, err)
			}
			run.LatenciesMS = append(run.LatenciesMS, milliseconds(time.Since(started)))
		}
		return nil
	})
	if err != nil {
		return err
	}
	callsPerTurn := 1
	if workload.ReadFixture != nil {
		callsPerTurn = 2
	}
	requests := model.Requests()
	if expected := len(sessions) * callsPerTurn; len(requests) != expected {
		return fmt.Errorf("loopback model received %d calls, want %d including warm-up", len(requests), expected)
	}
	for i, request := range requests {
		followUp := i%callsPerTurn != 0
		call, err := verifyScriptedModelCall(request, workload, prompt(i/callsPerTurn), followUp, daemon.client.dir)
		if err != nil {
			return fmt.Errorf("model request %d: %w", i, err)
		}
		run.ModelCalls = append(run.ModelCalls, call)
	}
	run.Completed = len(run.LatenciesMS)
	sorted := slices.Clone(run.LatenciesMS)
	slices.Sort(sorted)
	run.P50MS, run.P95MS, run.P99MS = percentile(sorted, 50), percentile(sorted, 95), percentile(sorted, 99)
	run.Throughput = float64(run.Completed) * 1000 / run.Active.WallMS
	run.CPUPerTurn = run.Active.CPUSeconds / float64(run.Completed)
	return nil
}
