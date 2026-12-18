//go:build bench && (darwin || linux)

package bench

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"
)

type measuredV2Run struct {
	client     pilotClient
	sampler    treeSampler
	readyMS    float64
	accounting processAccounting
	shutdown   measuredDaemonShutdown
}

type measuredDaemonShutdown struct {
	ExitCode      int    `json:"exit_code"`
	Signal        string `json:"exit_signal,omitempty"`
	TermSent      bool   `json:"term_sent"`
	ForcedCleanup bool   `json:"forced_cleanup"`
}

func (launch pilotLaunch) validate() error {
	if (launch.Source != "pinned-release" && launch.Source != "candidate-executable") ||
		!slices.Contains(launch.Arguments, "<port>") || launch.Readiness != "/api/info" ||
		launch.Version == "" || launch.BinarySHA256 == "" ||
		launch.PasswordEnv == "" || strings.ContainsAny(launch.PasswordEnv, "=\x00") {
		return fmt.Errorf("invalid V2 daemon launch metadata")
	}
	return nil
}

func runMeasuredV2Daemon(
	ctx context.Context, binary, logPath string, launch pilotLaunch, cgroupParent string,
	prepare func(string) ([]byte, error), drive func(measuredV2Run) error,
) (run measuredV2Run, runErr error) {
	state, err := os.MkdirTemp("", "opcode42-v2-benchmark-")
	if err != nil {
		return run, err
	}
	defer func(path string) { _ = os.RemoveAll(path) }(state)
	state, err = filepath.EvalSymlinks(state)
	if err != nil {
		return run, err
	}
	workspace := filepath.Join(state, "workspace")
	if err := os.Mkdir(workspace, 0o700); err != nil {
		return run, err
	}
	port, err := availablePilotPort()
	if err != nil {
		return run, err
	}
	logFile, err := os.Create(logPath)
	if err != nil {
		return run, err
	}
	defer func() { _ = logFile.Close() }()
	args := slices.Clone(launch.Arguments)
	for i, arg := range args {
		if arg == "<port>" {
			args[i] = strconv.Itoa(port)
		}
	}
	env := []string{
		"PATH=" + os.Getenv("PATH"), "HOME=" + state, "CI=1",
		"XDG_CONFIG_HOME=" + filepath.Join(state, "config"), "XDG_DATA_HOME=" + filepath.Join(state, "data"),
		"XDG_CACHE_HOME=" + filepath.Join(state, "cache"), "XDG_STATE_HOME=" + filepath.Join(state, "state"),
		"OPENCODE_DISABLE_AUTOUPDATE=true", "OPENCODE_DISABLE_MODELS_FETCH=true", "OPENCODE_DISABLE_ADS=true",
		"GIT_CONFIG_NOSYSTEM=1",
	}
	if prepare != nil {
		temp := filepath.Join(state, "tmp")
		if err := os.Mkdir(temp, 0o700); err != nil {
			return run, err
		}
		env = append(env, "TMPDIR="+temp)
		config, err := prepare(workspace)
		if err != nil {
			return run, err
		}
		env = append(env, "OPENCODE_CONFIG_CONTENT="+string(config))
	}
	for _, assignment := range env {
		if name, _, _ := strings.Cut(assignment, "="); name == launch.PasswordEnv {
			return run, fmt.Errorf("password_env must not replace the benchmark environment: %s", name)
		}
	}
	env = append(env, launch.PasswordEnv+"="+pilotPassword)
	var began time.Time
	newCommand := func() *exec.Cmd {
		cmd := exec.Command(binary, args...)
		cmd.Dir = workspace
		cmd.Env = env
		cmd.Stdout, cmd.Stderr = logFile, logFile
		cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
		began = time.Now()
		return cmd
	}
	cmd, cgroup, accounting, err := startMeasuredDaemon(newCommand, cgroupParent)
	run.accounting = accounting
	if err != nil {
		return run, err
	}
	if cgroup != nil {
		defer func() {
			processes, err := cgroup.processIDs()
			run.shutdown.ForcedCleanup = run.shutdown.ForcedCleanup || len(processes) > 0
			// Read the kernel's counters before removing the private cgroup.
			events, _ := os.ReadFile(filepath.Join(cgroup.dir, "memory.events"))
			for line := range strings.SplitSeq(string(events), "\n") {
				value, found := strings.CutPrefix(line, "oom_kill ")
				if !found {
					continue
				}
				if count, err := strconv.ParseUint(value, 10, 64); err == nil && count > 0 {
					runErr = errors.Join(runErr, fmt.Errorf("daemon cgroup recorded %d OOM kills", count))
				}
				break
			}
			runErr = errors.Join(runErr, err, cgroup.close())
		}()
	}
	exited := make(chan struct{})
	go func() {
		_ = cmd.Wait()
		close(exited)
	}()
	pid := cmd.Process.Pid
	defer func() {
		select {
		case <-exited:
		default:
			run.shutdown.TermSent = syscall.Kill(-pid, syscall.SIGTERM) == nil
		}
		select {
		case <-exited:
		case <-time.After(3 * time.Second):
			run.shutdown.ForcedCleanup = true
			_ = syscall.Kill(-pid, syscall.SIGKILL)
			<-exited
		}
		run.shutdown.ExitCode = cmd.ProcessState.ExitCode()
		if status, ok := cmd.ProcessState.Sys().(syscall.WaitStatus); ok && status.Signaled() {
			run.shutdown.Signal = status.Signal().String()
		}
		if syscall.Kill(-pid, 0) == nil {
			run.shutdown.ForcedCleanup = true
			_ = syscall.Kill(-pid, syscall.SIGKILL)
		}
	}()
	transport := &http.Transport{MaxIdleConns: 128, MaxIdleConnsPerHost: 64}
	defer transport.CloseIdleConnections()
	client := pilotClient{
		dir: workspace, base: "http://127.0.0.1:" + strconv.Itoa(port),
		client: &http.Client{Transport: transport, CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		}},
	}
	readyCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	var info struct {
		Version string `json:"version"`
		PID     int    `json:"pid"`
	}
	for {
		_, err := client.call(readyCtx, http.MethodGet, launch.Readiness, nil, &info, 200)
		if err == nil {
			if info.Version != launch.Version || info.PID != pid {
				return run, fmt.Errorf("unexpected daemon identity: got version %q, PID %d; want %q, PID %d",
					info.Version, info.PID, launch.Version, pid)
			}
			break
		}
		select {
		case <-readyCtx.Done():
			return run, fmt.Errorf("daemon did not become ready: last probe: %v", err)
		case <-exited:
			return run, fmt.Errorf("daemon exited before readiness (see %s)", logPath)
		case <-time.After(25 * time.Millisecond):
		}
	}
	run.readyMS = milliseconds(time.Since(began))
	unauthenticated, err := client.request(readyCtx, http.MethodGet, launch.Readiness, nil)
	if err != nil {
		return run, err
	}
	unauthenticated.Header.Del("Authorization")
	unauthenticated.Header.Set("Accept", "application/json")
	response, err := client.client.Do(unauthenticated)
	if err != nil {
		return run, fmt.Errorf("probe daemon without credentials: %w", err)
	}
	_ = response.Body.Close()
	if response.StatusCode != http.StatusUnauthorized {
		return run, fmt.Errorf("unauthenticated daemon returned HTTP %d, want 401", response.StatusCode)
	}
	run.client = client
	sampler, err := newTreeSampler(pid)
	if err != nil {
		return run, err
	}
	sampler.cgroup = cgroup
	run.sampler = sampler
	return run, drive(run)
}
