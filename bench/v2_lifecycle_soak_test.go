//go:build bench && (darwin || linux)

package bench

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/url"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"syscall"
	"testing"
	"time"

	v2 "github.com/rotemmiz/opcode42/sdk/go/v2"
	"golang.org/x/sync/errgroup"
)

type soakWorkload struct {
	pilotWorkload
	Epochs      int `json:"epochs"`
	IdleSeconds int `json:"idle_seconds"`
}

type soakEpoch struct {
	Number           int         `json:"epoch"`
	StartedMS        float64     `json:"start_ms"`
	CompletedMS      float64     `json:"completed_ms"`
	CompletedJobs    int         `json:"completed_jobs"`
	SSEDeliveries    int         `json:"sse_deliveries"`
	FirstRequestMS   float64     `json:"first_crud_request_ms"`
	LastResponseMS   float64     `json:"last_crud_response_ms"`
	MaxHandshakeMS   float64     `json:"max_cohort_handshake_ms"`
	MaxArrivalLagMS  float64     `json:"max_job_arrival_lag_ms"`
	WorktreeTurnover bool        `json:"worktree_turnover"`
	HeldPTYVerified  bool        `json:"held_pty_verified"`
	ShortPTYVerified bool        `json:"short_pty_verified"`
	Resources        phaseResult `json:"crud_resources"`
}

type soakReport struct {
	Oracle             json.RawMessage        `json:"oracle"`
	Daemon             pilotLaunch            `json:"daemon"`
	Machine            MachineInfo            `json:"machine"`
	Workload           soakWorkload           `json:"workload"`
	WorkloadSHA256     string                 `json:"workload_sha256"`
	WorktreePluginHash string                 `json:"worktree_plugin_sha256"`
	Accounting         processAccounting      `json:"process_accounting"`
	Warm               phaseResult            `json:"warm_idle"`
	Recovery           phaseResult            `json:"recovery_idle"`
	CompletedEpochs    int                    `json:"completed_epochs"`
	CompletedJobs      int                    `json:"completed_jobs"`
	SSEDeliveries      int                    `json:"sse_deliveries"`
	WitnessDeliveries  int                    `json:"continuous_witness_deliveries"`
	ActiveMS           float64                `json:"active_ms"`
	HeldPTY            int                    `json:"held_pty_pid"`
	Shutdown           measuredDaemonShutdown `json:"shutdown"`
	ListenerClosed     bool                   `json:"listener_closed"`
	ObservedTreeExited bool                   `json:"observed_tree_exited"`
	Passed             bool                   `json:"passed"`
	VerifiedHour       bool                   `json:"verified_hour"`
	Error              string                 `json:"error,omitempty"`
}

func TestV2LifecycleSoak(t *testing.T) {
	binary := os.Getenv("OPCODE42_PILOT_BINARY")
	plugin := os.Getenv("OPCODE42_PILOT_SOAK_PLUGIN")
	if binary == "" || plugin == "" {
		t.Skip("use bench/run_session_events_pilot.py --soak")
	}
	raw, err := os.ReadFile(os.Getenv("OPCODE42_PILOT_WORKLOAD"))
	if err != nil {
		t.Fatal(err)
	}
	var w soakWorkload
	if err := json.Unmarshal(raw, &w); err != nil {
		t.Fatal(err)
	}
	if err := w.pilotWorkload.validate(); err != nil {
		t.Fatal(err)
	}
	if w.Epochs < 2 || w.Epochs > 120 || w.IdleSeconds < 1 || w.IdleSeconds > 60 || w.History != nil || w.Burst != nil {
		t.Fatal("invalid lifecycle soak workload")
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
	ctx, stop := signal.NotifyContext(t.Context(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	ctx, cancel := context.WithTimeout(ctx, 3*time.Hour)
	defer cancel()
	pluginSource, err := os.ReadFile(filepath.Join(plugin, "index.ts"))
	if err != nil {
		t.Fatal(err)
	}
	output, err := os.MkdirTemp(os.Getenv("OPCODE42_PILOT_OUTPUT"), "v2-lifecycle-soak-")
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("soak artifacts: %s", output)
	trace, err := os.Create(filepath.Join(output, "epochs.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	report := soakReport{
		Oracle: provenance, Daemon: launch, Machine: collectMachineInfo(), Workload: w,
		WorkloadSHA256:     fmt.Sprintf("%x", sha256.Sum256(raw)),
		WorktreePluginHash: fmt.Sprintf("%x", sha256.Sum256(pluginSource)),
	}
	observed := make(map[processIdentity]bool)
	writeEpoch := func(epoch soakEpoch) error {
		recordSoakProcesses(observed, epoch.Resources)
		if err := json.NewEncoder(trace).Encode(epoch); err != nil {
			return err
		}
		t.Logf("epoch %d/%d: %d jobs, %d verified deliveries", epoch.Number, w.Epochs, epoch.CompletedJobs, epoch.SSEDeliveries)
		return nil
	}
	measured, runErr := runMeasuredV2Daemon(ctx, binary, filepath.Join(output, "daemon.log"), launch,
		os.Getenv("OPCODE42_PILOT_CGROUP_PARENT"),
		func(dir string) ([]byte, error) { return prepareSoakWorkspace(dir, plugin) },
		func(daemon measuredV2Run) error { return driveLifecycleSoak(ctx, daemon, &report, writeEpoch) },
	)
	report.Accounting, report.Shutdown = measured.accounting, measured.shutdown
	runErr = errors.Join(runErr, trace.Close())
	if measured.client.base != "" {
		recordSoakProcesses(observed, report.Warm, report.Recovery)
		runErr = errors.Join(runErr, verifySoakTeardown(context.WithoutCancel(ctx), measured, &report, observed))
	}
	runErr = errors.Join(runErr, ctx.Err())
	wantJobs := w.Epochs * w.Jobs
	if runErr == nil && (report.CompletedEpochs != w.Epochs || report.CompletedJobs != wantJobs ||
		report.SSEDeliveries != wantJobs*3*w.Subscribers[1] || report.WitnessDeliveries != wantJobs*3 ||
		report.ActiveMS < float64(wantJobs*w.IntervalMS)) {
		runErr = errors.New("soak did not complete the declared time and workload")
	}
	report.Passed = runErr == nil
	report.VerifiedHour = report.Passed && wantJobs*w.IntervalMS >= int(time.Hour/time.Millisecond)
	if runErr != nil {
		report.Error = runErr.Error()
	}
	encoded, err := json.MarshalIndent(report, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(output, "report.json"), append(encoded, '\n'), 0o644); err != nil {
		t.Fatal(err)
	}
	if runErr != nil {
		t.Fatal(runErr)
	}
}

func driveLifecycleSoak(ctx context.Context, daemon measuredV2Run, report *soakReport, writeEpoch func(soakEpoch) error) (runErr error) {
	w, client := report.Workload, daemon.client
	setup, cancelSetup := context.WithTimeout(ctx, 20*time.Second)
	defer cancelSetup()
	if err := seedPilotSessions(setup, client, w.SeedSessions); err != nil {
		return err
	}
	worktrees, err := newSoakWorktrees(setup, client)
	if err != nil {
		return err
	}
	api, err := v2.New(client.base, v2.Options{Password: pilotPassword, HTTPClient: client.client})
	if err != nil {
		return err
	}
	period := time.Duration(w.SampleMS) * time.Millisecond
	idle := func(ctx context.Context) error {
		return pilotSleepUntil(ctx, time.Now().Add(time.Duration(w.IdleSeconds)*time.Second))
	}
	report.Warm, err = samplePhase(ctx, daemon.sampler, period, idle)
	if err != nil {
		return err
	}
	create, cancelCreate := context.WithTimeout(ctx, 10*time.Second)
	held, err := openSoakPTY(create, api, client.dir)
	cancelCreate()
	if err != nil {
		return err
	}
	defer func() {
		cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
		defer cancel()
		runErr = errors.Join(runErr, held.close(cleanup))
	}()
	report.HeldPTY = held.info.PID

	subscriptions, active := errgroup.WithContext(ctx)
	witnessCtx, stopWitness := context.WithCancel(active)
	defer stopWitness()
	origin := time.Now()
	var witness pilotReaderResult
	var cohort pilotReaderResult
	var allJobs []pilotJob
	ready, delivered := make(chan error, 1), make(chan struct{}, 1)
	subscriptions.Go(func() error {
		return client.readEvents(witnessCtx, origin, w.Epochs*w.Jobs*3, ready, delivered, &witness)
	})
	subscriptions.Go(func() error {
		defer stopWitness()
		if err := waitSoakWitness(active, ready); err != nil {
			return err
		}
		began := time.Now()
		for number := 1; number <= w.Epochs; number++ {
			start := time.Now()
			epoch, run, err := driveSoakEpoch(active, daemon, w, api, worktrees, held, number, origin)
			if err != nil {
				return fmt.Errorf("epoch %d: %w", number, err)
			}
			if err := pilotSleepUntil(active, start.Add(time.Duration(w.Jobs*w.IntervalMS)*time.Millisecond)); err != nil {
				return err
			}
			epoch.StartedMS, epoch.CompletedMS = milliseconds(start.Sub(origin)), milliseconds(time.Since(origin))
			if err := writeEpoch(epoch); err != nil {
				return err
			}
			report.CompletedEpochs++
			report.CompletedJobs += epoch.CompletedJobs
			report.SSEDeliveries += epoch.SSEDeliveries
			allJobs = append(allJobs, run.Jobs...)
			cohort.Events = append(cohort.Events, run.Readers[0].Events...)
		}
		report.ActiveMS = milliseconds(time.Since(began))
		wait, cancel := context.WithTimeout(active, time.Duration(w.EventDrainMS)*time.Millisecond)
		defer cancel()
		select {
		case <-delivered:
			return nil
		case <-wait.Done():
			return fmt.Errorf("continuous SSE witness: %w", wait.Err())
		}
	})
	if err := subscriptions.Wait(); err != nil {
		return err
	}
	report.WitnessDeliveries = len(witness.Events)
	if err := verifyPilotReaders(allJobs, []pilotReaderResult{witness, cohort}); err != nil {
		return fmt.Errorf("continuous SSE witness: %w", err)
	}
	stop, cancelStop := context.WithTimeout(ctx, 10*time.Second)
	defer cancelStop()
	if err := held.finish(stop); err != nil {
		return fmt.Errorf("finish held PTY: %w", err)
	}
	report.Recovery, err = samplePhase(ctx, daemon.sampler, period, idle)
	return err
}

func waitSoakWitness(ctx context.Context, ready <-chan error) error {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	select {
	case err := <-ready:
		return err
	case <-ctx.Done():
		return fmt.Errorf("continuous SSE witness handshake: %w", ctx.Err())
	}
}

func driveSoakEpoch(ctx context.Context, daemon measuredV2Run, w soakWorkload, api *v2.Client,
	worktrees *soakWorktrees, held *soakPTY, number int, origin time.Time,
) (soakEpoch, pilotRun, error) {
	ctx, cancel := context.WithTimeout(ctx, time.Duration(w.Jobs*w.IntervalMS)*time.Millisecond+30*time.Second)
	defer cancel()
	group, ctx := errgroup.WithContext(ctx)
	run := pilotRun{Subscribers: w.Subscribers[1]}
	group.Go(func() error {
		return driveSessionEvents(ctx, daemon.client, daemon.sampler, &run, w.pilotWorkload, (number-1)*w.Jobs, origin)
	})
	group.Go(func() error {
		return worktrees.rotate(ctx, number, func(dir string) (err error) {
			terminal, err := openSoakPTY(ctx, api, dir)
			if err != nil {
				return err
			}
			defer func() {
				cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
				defer cancel()
				err = errors.Join(err, terminal.close(cleanup))
			}()
			if err := terminal.probe(ctx, number); err != nil {
				return err
			}
			return terminal.finish(ctx)
		})
	})
	group.Go(func() error { return held.probe(ctx, number) })
	if err := group.Wait(); err != nil {
		return soakEpoch{}, run, err
	}
	epoch := soakEpoch{Number: number, CompletedJobs: run.Completed,
		FirstRequestMS: run.Jobs[0].Requests[0].StartMS, WorktreeTurnover: true, HeldPTYVerified: true,
		ShortPTYVerified: true, Resources: run.Active}
	for _, reader := range run.Readers {
		epoch.SSEDeliveries += len(reader.Events)
		epoch.MaxHandshakeMS = max(epoch.MaxHandshakeMS, reader.HandshakeMS)
	}
	for _, job := range run.Jobs {
		epoch.MaxArrivalLagMS = max(epoch.MaxArrivalLagMS, job.Requests[0].StartMS-job.ScheduledMS)
		epoch.LastResponseMS = max(epoch.LastResponseMS, job.Requests[len(job.Requests)-1].EndMS)
	}
	return epoch, run, nil
}

func recordSoakProcesses(observed map[processIdentity]bool, phases ...phaseResult) {
	for _, phase := range phases {
		for _, sample := range phase.Samples {
			for _, process := range sample.Processes {
				observed[processIdentity{process.PID, process.Start}] = true
			}
		}
	}
}

func verifySoakTeardown(ctx context.Context, daemon measuredV2Run, report *soakReport, observed map[processIdentity]bool) error {
	address, err := url.Parse(daemon.client.base)
	if err != nil {
		return err
	}
	probe, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	connection, err := (&net.Dialer{}).DialContext(probe, "tcp", address.Host)
	if err == nil {
		_ = connection.Close()
		return errors.New("daemon listener still accepts connections after shutdown")
	}
	if !errors.Is(err, syscall.ECONNREFUSED) {
		return fmt.Errorf("verify daemon listener shutdown: %w", err)
	}
	report.ListenerClosed = true
	if len(observed) == 0 {
		return errors.New("no process identities recorded before shutdown")
	}
	for {
		pid, err := findSoakProcess(probe, daemon.sampler, observed)
		if err != nil {
			return err
		}
		if pid == 0 {
			break
		}
		if err := pilotSleepUntil(probe, time.Now().Add(100*time.Millisecond)); err != nil {
			return fmt.Errorf("observed process %d survived daemon shutdown: %w", pid, err)
		}
	}
	report.ObservedTreeExited = true
	shutdown := daemon.shutdown
	termExit := shutdown.Signal == syscall.SIGTERM.String() || shutdown.ExitCode == 128+int(syscall.SIGTERM)
	if !shutdown.TermSent || shutdown.ForcedCleanup || (shutdown.ExitCode != 0 && !termExit) {
		return fmt.Errorf("daemon did not exit on the requested shutdown: %+v", shutdown)
	}
	return nil
}

func findSoakProcess(ctx context.Context, sampler treeSampler, observed map[processIdentity]bool) (int, error) {
	if runtime.GOOS == "linux" {
		for identity := range observed {
			row := processReading{PID: identity.pid}
			if err := sampler.linuxReading(&row); os.IsNotExist(err) {
				continue
			} else if err != nil {
				return 0, err
			}
			if row.Start == identity.start {
				return row.PID, nil
			}
		}
		return 0, nil
	}
	raw, err := exec.CommandContext(ctx, "ps", "-axo", "pid=,ppid=,pgid=,rss=,time=,lstart=").Output()
	if err != nil {
		return 0, err
	}
	rows, err := processInventory(raw)
	if err != nil {
		return 0, err
	}
	for _, row := range rows {
		if observed[processIdentity{row.PID, row.Start}] {
			return row.PID, nil
		}
	}
	return 0, nil
}
