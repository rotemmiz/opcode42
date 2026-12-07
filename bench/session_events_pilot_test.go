//go:build bench && (darwin || linux)

package bench

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

const pilotPassword = "session-event-pilot-local"

type pilotLaunch struct {
	Source       string   `json:"source"`
	Version      string   `json:"version"`
	Arguments    []string `json:"arguments"`
	Readiness    string   `json:"readiness"`
	BinarySHA256 string   `json:"binary_sha256"`
	PasswordEnv  string   `json:"password_env"`
}

type pilotWorkload struct {
	ID           string                `json:"id"`
	Subscribers  []int                 `json:"subscribers"`
	SeedSessions int                   `json:"seed_sessions"`
	PageSize     int                   `json:"page_size"`
	Jobs         int                   `json:"jobs"`
	IntervalMS   int                   `json:"interval_ms"`
	EventDrainMS int                   `json:"event_drain_ms"`
	SampleMS     int                   `json:"sample_every_ms"`
	History      *pilotHistoryWorkload `json:"history,omitempty"`
	Burst        *pilotBurstWorkload   `json:"burst,omitempty"`
}

func (w pilotWorkload) validate() error {
	if w.ID == "" || !slices.Equal(w.Subscribers, []int{1, 50}) ||
		w.SeedSessions < 2 || w.SeedSessions > 1000 || w.PageSize < 1 ||
		w.PageSize >= w.SeedSessions || w.SeedSessions > 2*w.PageSize ||
		w.Jobs < 1 || w.Jobs > 1000 || w.IntervalMS < 1 || w.IntervalMS > 1000 ||
		w.EventDrainMS < 1 || w.EventDrainMS > 30000 || w.SampleMS < 1 || w.SampleMS > 5000 ||
		w.Jobs*w.IntervalMS > 60000 {
		return fmt.Errorf("invalid pilot workload: %+v", w)
	}
	if w.History != nil {
		if err := w.History.validate(w.SeedSessions); err != nil {
			return err
		}
	}
	if w.Burst != nil {
		return w.Burst.validate()
	}
	return nil
}

type pilotSession struct {
	ID    string `json:"id"`
	Title string `json:"title"`
}
type pilotPage struct {
	Data   []pilotSession `json:"data"`
	Cursor struct {
		Next string `json:"next"`
	} `json:"cursor"`
}
type pilotRequest struct {
	Operation string  `json:"operation"`
	Status    int     `json:"status"`
	StartMS   float64 `json:"start_ms"`
	EndMS     float64 `json:"end_ms"`
}
type pilotJob struct {
	ID          string         `json:"session_id"`
	ScheduledMS float64        `json:"scheduled_ms"`
	Requests    []pilotRequest `json:"requests"`
	Error       string         `json:"error,omitempty"`
}
type pilotEvent struct {
	ID        string  `json:"id"`
	Type      string  `json:"type"`
	SessionID string  `json:"session_id"`
	Title     string  `json:"title,omitempty"`
	ReadMS    float64 `json:"read_ms"`
	DelayMS   float64 `json:"request_to_delivery_ms"`
}
type pilotReaderResult struct {
	HandshakeMS float64      `json:"handshake_ms"`
	Events      []pilotEvent `json:"events"`
}
type pilotRun struct {
	Subscribers int                 `json:"subscribers"`
	ReadyMS     float64             `json:"first_ready_ms"`
	Completed   int                 `json:"completed_jobs"`
	Jobs        []pilotJob          `json:"jobs"`
	Readers     []pilotReaderResult `json:"readers"`
	Active      phaseResult         `json:"active"`
	History     *pilotHistoryRun    `json:"history,omitempty"`
	Burst       *pilotBurstRun      `json:"burst,omitempty"`
	Accounting  processAccounting   `json:"process_accounting"`
	Error       string              `json:"error,omitempty"`
}

type pilotClient struct {
	base, dir string
	client    *http.Client
}

func (c pilotClient) request(ctx context.Context, method, path string, body any) (*http.Request, error) {
	var source io.Reader
	if body != nil {
		encoded, err := json.Marshal(body)
		if err != nil {
			return nil, err
		}
		source = bytes.NewReader(encoded)
	}
	request, err := http.NewRequestWithContext(ctx, method, c.base+path, source)
	if err != nil {
		return nil, err
	}
	request.SetBasicAuth("opencode", pilotPassword)
	if source != nil {
		request.Header.Set("Content-Type", "application/json")
	}
	return request, nil
}

func (c pilotClient) call(ctx context.Context, method, path string, body, value any, expected int) (int, error) {
	request, err := c.request(ctx, method, path, body)
	if err != nil {
		return 0, err
	}
	request.Header.Set("Accept", "application/json")
	response, err := c.client.Do(request)
	if err != nil {
		return 0, err
	}
	defer func() { _ = response.Body.Close() }()
	if response.StatusCode != expected {
		raw, _ := io.ReadAll(io.LimitReader(response.Body, 1024))
		return response.StatusCode, fmt.Errorf("%s %s: HTTP %d, want %d: %q", method, path, response.StatusCode, expected, raw)
	}
	if value == nil {
		_, err = io.Copy(io.Discard, io.LimitReader(response.Body, 4096))
	} else if media, _, _ := mime.ParseMediaType(response.Header.Get("Content-Type")); media != "application/json" {
		err = fmt.Errorf("%s %s: received %q", method, path, media)
	} else {
		err = json.NewDecoder(io.LimitReader(response.Body, 4<<20)).Decode(value)
	}
	return response.StatusCode, err
}

func (c pilotClient) sessionBody(id, title string) map[string]any {
	return map[string]any{"id": id, "title": title, "location": map[string]string{"directory": c.dir}}
}

type pilotEnvelope[T any] struct {
	Data T `json:"data"`
}

func (c pilotClient) runJob(ctx context.Context, origin time.Time, job *pilotJob, w pilotWorkload) error {
	title := "pilot job " + job.ID
	path := "/api/session/" + job.ID
	call := func(op, method, endpoint string, body, response any, status int) error {
		began := time.Since(origin)
		got, err := c.call(ctx, method, endpoint, body, response, status)
		job.Requests = append(job.Requests, pilotRequest{op, got, milliseconds(began), milliseconds(time.Since(origin))})
		return err
	}
	var row pilotEnvelope[pilotSession]
	if err := call("create", http.MethodPost, "/api/session", c.sessionBody(job.ID, title), &row, 200); err != nil {
		return err
	}
	if row.Data != (pilotSession{job.ID, title}) {
		return fmt.Errorf("created unexpected session: %+v", row.Data)
	}
	scope := url.Values{"directory": {c.dir}, "search": {"pilot fixture "}, "limit": {strconv.Itoa(w.PageSize)}, "order": {"desc"}}
	var first, next pilotPage
	if err := call("list", http.MethodGet, "/api/session?"+scope.Encode(), nil, &first, 200); err != nil {
		return err
	}
	if first.Cursor.Next == "" {
		return fmt.Errorf("first list page has no cursor")
	}
	cursorQuery := url.Values{"cursor": {first.Cursor.Next}}
	if err := call("page", http.MethodGet, "/api/session?"+cursorQuery.Encode(), nil, &next, 200); err != nil {
		return err
	}
	seen := make(map[string]string)
	for _, page := range []pilotPage{first, next} {
		for _, session := range page.Data {
			seen[session.ID] = session.Title
		}
	}
	if len(first.Data) != w.PageSize || len(next.Data) != w.SeedSessions-w.PageSize || len(seen) != w.SeedSessions {
		return fmt.Errorf("pagination produced %d/%d rows and %d unique IDs", len(first.Data), len(next.Data), len(seen))
	}
	for i := range w.SeedSessions {
		id, title := pilotSeed(i)
		if seen[id] != title {
			return fmt.Errorf("pagination did not return fixture %s", id)
		}
	}
	if err := call("update", http.MethodPatch, path, map[string]string{"title": title + " renamed"}, nil, 204); err != nil {
		return err
	}
	row = pilotEnvelope[pilotSession]{}
	if err := call("verify_update", http.MethodGet, path, nil, &row, 200); err != nil {
		return err
	}
	if row.Data != (pilotSession{job.ID, title + " renamed"}) {
		return fmt.Errorf("updated unexpected session: %+v", row.Data)
	}
	if err := call("delete", http.MethodDelete, path, nil, nil, 204); err != nil {
		return err
	}
	return call("verify_delete", http.MethodGet, path, nil, nil, 404)
}

func pilotSeed(i int) (id, title string) {
	return fmt.Sprintf("ses_pilot_seed_%04d", i), fmt.Sprintf("pilot fixture %04d", i)
}

func (c pilotClient) readEvents(
	ctx context.Context, origin time.Time, expected int, ready chan<- error, delivered chan<- struct{},
	result *pilotReaderResult,
) error {
	began := time.Now()
	request, err := c.request(ctx, http.MethodGet, "/api/event", nil)
	if err != nil {
		ready <- err
		return err
	}
	request.Header.Set("Accept", "text/event-stream")
	response, err := c.client.Do(request)
	if err != nil {
		ready <- err
		return err
	}
	defer func() { _ = response.Body.Close() }()
	media, _, _ := mime.ParseMediaType(response.Header.Get("Content-Type"))
	if response.StatusCode != http.StatusOK || media != "text/event-stream" {
		err = fmt.Errorf("event stream returned HTTP %d with media %q", response.StatusCode, media)
		ready <- err
		return err
	}

	connected := false
	scanner := bufio.NewScanner(response.Body)
	scanner.Buffer(make([]byte, 8192), 1<<20)
	var frame strings.Builder
	for scanner.Scan() {
		line := scanner.Text()
		if payload, ok := strings.CutPrefix(line, "data:"); ok {
			frame.WriteString(strings.TrimPrefix(payload, " "))
			frame.WriteByte('\n')
			if frame.Len() > 1<<20 {
				break
			}
		}
		if line != "" || frame.Len() == 0 {
			continue
		}
		var event struct {
			ID   string `json:"id"`
			Type string `json:"type"`
			Data struct {
				SessionID string `json:"sessionID"`
				Title     string `json:"title"`
				Stream    string `json:"stream"`
			} `json:"data"`
		}
		if err := json.Unmarshal([]byte(frame.String()), &event); err != nil {
			if !connected {
				ready <- err
			}
			return err
		}
		frame.Reset()
		if !connected {
			if event.Type != "server.connected" || event.ID == "" || event.Data.Stream == "" {
				err = fmt.Errorf("invalid SSE handshake: %q", event.Type)
				ready <- err
				return err
			}
			result.HandshakeMS = milliseconds(time.Since(began))
			connected = true
			ready <- nil
			continue
		}
		if !strings.HasPrefix(event.Data.SessionID, "ses_pilot_job_") {
			continue
		}
		switch event.Type {
		case "session.created", "session.renamed", "session.deleted":
			result.Events = append(result.Events, pilotEvent{
				ID: event.ID, Type: event.Type, SessionID: event.Data.SessionID,
				Title: event.Data.Title, ReadMS: milliseconds(time.Since(origin)),
			})
			if len(result.Events) == expected {
				delivered <- struct{}{}
			}
		}
	}
	if ctx.Err() != nil && connected {
		return nil
	}
	err = scanner.Err()
	if err == nil {
		err = fmt.Errorf("SSE stream ended before cancellation")
	}
	if !connected {
		ready <- err
	}
	return err
}

func verifyPilotReaders(jobs []pilotJob, readers []pilotReaderResult) error {
	eventTypes := []string{"session.created", "session.renamed", "session.deleted"}
	operation := map[string]string{"session.created": "create", "session.renamed": "update", "session.deleted": "delete"}
	requests := make(map[string]map[string]pilotRequest, len(jobs))
	for _, job := range jobs {
		requests[job.ID] = make(map[string]pilotRequest, len(job.Requests))
		for _, request := range job.Requests {
			requests[job.ID][request.Operation] = request
		}
	}
	if len(readers) == 0 {
		return fmt.Errorf("no SSE subscribers")
	}
	canonicalIDs := make(map[[2]string]string)
	for index, reader := range readers {
		if len(reader.Events) != len(jobs)*len(eventTypes) {
			return fmt.Errorf("subscriber %d received %d operation events, want %d", index+1, len(reader.Events), len(jobs)*len(eventTypes))
		}
		seen := make(map[string]int)
		eventIDs := make(map[string]bool)
		for i := range reader.Events {
			event := &reader.Events[i]
			key := [2]string{event.SessionID, event.Type}
			expectedOrdinal := seen[event.SessionID]
			request, ok := requests[event.SessionID][operation[event.Type]]
			if !ok || event.ID == "" || eventIDs[event.ID] || expectedOrdinal >= len(eventTypes) || event.Type != eventTypes[expectedOrdinal] {
				return fmt.Errorf("subscriber %d received unexpected, duplicate or out-of-order event %+v", index+1, event)
			}
			eventIDs[event.ID] = true
			seen[event.SessionID]++
			if event.Type == "session.renamed" && event.Title != "pilot job "+event.SessionID+" renamed" {
				return fmt.Errorf("subscriber %d received incorrect rename title %q", index+1, event.Title)
			}
			if index == 0 {
				canonicalIDs[key] = event.ID
			} else if canonicalIDs[key] != event.ID {
				return fmt.Errorf("subscriber %d received event ID %s, want %s", index+1, event.ID, canonicalIDs[key])
			}
			event.DelayMS = event.ReadMS - request.StartMS
			if event.DelayMS < 0 {
				return fmt.Errorf("subscriber %d received event before matching request %+v", index+1, event)
			}
		}
	}
	return nil
}

func pilotSleepUntil(ctx context.Context, target time.Time) error {
	timer := time.NewTimer(time.Until(target))
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

func driveSessionEvents(ctx context.Context, client pilotClient, sampler treeSampler, run *pilotRun, w pilotWorkload) error {
	origin := time.Now()
	ctx, cancel := context.WithCancel(ctx)
	var readers sync.WaitGroup
	defer readers.Wait()
	defer cancel()
	ready := make(chan error, run.Subscribers)
	delivered := make(chan struct{}, run.Subscribers)
	readerErrors := make(chan error, run.Subscribers)
	run.Readers = make([]pilotReaderResult, run.Subscribers)
	for i := range run.Readers {
		readers.Go(func() {
			if err := client.readEvents(ctx, origin, w.Jobs*3, ready, delivered, &run.Readers[i]); err != nil {
				readerErrors <- fmt.Errorf("subscriber %d: %w", i+1, err)
			}
		})
	}
	handshakeCtx, endHandshake := context.WithTimeout(ctx, 10*time.Second)
	defer endHandshake()
	for range run.Readers {
		select {
		case <-handshakeCtx.Done():
			return fmt.Errorf("SSE handshake: %w", handshakeCtx.Err())
		case err := <-ready:
			if err != nil {
				return err
			}
		}
	}
	var workloadError error
	run.Jobs = make([]pilotJob, w.Jobs)
	phase, err := samplePhase(ctx, sampler, time.Duration(w.SampleMS)*time.Millisecond, func(ctx context.Context) error {
		arrivals := time.Now()
		var jobs sync.WaitGroup
		for i := range run.Jobs {
			arrival := arrivals.Add(time.Duration(i*w.IntervalMS) * time.Millisecond)
			if err := pilotSleepUntil(ctx, arrival); err != nil {
				workloadError = err
				break
			}
			job := &run.Jobs[i]
			job.ID, job.ScheduledMS = fmt.Sprintf("ses_pilot_job_%04d", i), milliseconds(arrival.Sub(origin))
			jobs.Go(func() {
				if err := client.runJob(ctx, origin, job, w); err != nil {
					job.Error = err.Error()
				}
			})
		}
		jobs.Wait()
		for _, job := range run.Jobs {
			if job.ID != "" && job.Error == "" {
				run.Completed++
			} else if workloadError == nil {
				workloadError = fmt.Errorf("job %s failed: %s", job.ID, job.Error)
			}
		}
		drain, stopDrain := context.WithTimeout(ctx, time.Duration(w.EventDrainMS)*time.Millisecond)
		defer stopDrain()
		for range run.Readers {
			select {
			case <-drain.Done():
				if workloadError == nil {
					workloadError = fmt.Errorf("not all subscribers received their operation events: %w", drain.Err())
				}
				return nil
			case err := <-readerErrors:
				if workloadError == nil {
					workloadError = err
				}
				return nil
			case <-delivered:
			}
		}
		return nil
	})
	run.Active = phase
	if err != nil {
		return err
	}
	// Count late duplicates and reader failures just after the scheduled traffic.
	if workloadError == nil {
		_ = pilotSleepUntil(ctx, time.Now().Add(150*time.Millisecond))
	}
	cancel()
	readers.Wait()
	if workloadError != nil {
		return workloadError
	}
	select {
	case err := <-readerErrors:
		return err
	default:
		return verifyPilotReaders(run.Jobs, run.Readers)
	}
}

func availablePilotPort() (int, error) {
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		return 0, err
	}
	port := listener.Addr().(*net.TCPAddr).Port
	return port, listener.Close()
}

func runSessionEventsPilot(ctx context.Context, binary, logPath string, launch pilotLaunch, subscribers int, w pilotWorkload) (run pilotRun, runErr error) {
	run.Subscribers = subscribers
	state, err := os.MkdirTemp("", "opcode42-session-events-state-")
	if err != nil {
		return run, err
	}
	defer func() { _ = os.RemoveAll(state) }()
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
	cmd, cgroup, accounting, err := startMeasuredDaemon(newCommand, os.Getenv("OPCODE42_PILOT_CGROUP_PARENT"))
	run.Accounting = accounting
	if err != nil {
		return run, err
	}
	if cgroup != nil {
		defer func() { runErr = errors.Join(runErr, cgroup.close()) }()
	}
	exited := make(chan struct{})
	go func() {
		_ = cmd.Wait()
		close(exited)
	}()
	pid := cmd.Process.Pid
	defer func() {
		_ = syscall.Kill(-pid, syscall.SIGTERM)
		select {
		case <-exited:
		case <-time.After(3 * time.Second):
			_ = syscall.Kill(-pid, syscall.SIGKILL)
			<-exited
		}
		_ = syscall.Kill(-pid, syscall.SIGKILL)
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
	run.ReadyMS = milliseconds(time.Since(began))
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
	var corpora []pilotHistoryCorpus
	if w.History != nil {
		corpora, err = client.seedPilotHistories(ctx, *w.History)
		if err != nil {
			return run, err
		}
		run.History = &pilotHistoryRun{}
		for _, corpus := range corpora {
			run.History.Seeds = append(run.History.Seeds, corpus.seed)
		}
	} else {
		for i := range w.SeedSessions {
			id, title := pilotSeed(i)
			var session pilotEnvelope[pilotSession]
			if _, err := client.call(ctx, http.MethodPost, "/api/session", client.sessionBody(id, title), &session, 200); err != nil {
				return run, fmt.Errorf("seed %s: %w", id, err)
			}
			if session.Data != (pilotSession{id, title}) {
				return run, fmt.Errorf("unexpected seed %+v", session.Data)
			}
		}
	}
	sampler, err := newTreeSampler(pid)
	if err != nil {
		return run, err
	}
	sampler.cgroup = cgroup
	if err := driveSessionEvents(ctx, client, sampler, &run, w); err != nil {
		return run, err
	}
	if w.History != nil {
		history := *w.History
		err = drivePilotHistory(ctx, client, sampler, history, corpora, run.History, time.Duration(w.SampleMS)*time.Millisecond)
		if err != nil {
			return run, err
		}
		if err := auditPilotHistories(ctx, client, history.PageSize, corpora, &run.History.Audit); err != nil {
			return run, err
		}
	}
	if w.Burst != nil {
		run.Burst = &pilotBurstRun{}
		err = drivePilotBurst(ctx, client, sampler, *w.Burst, run.Burst, time.Duration(w.SampleMS)*time.Millisecond)
	}
	return run, err
}

func TestV2SessionEventsPilot(t *testing.T) {
	binary := os.Getenv("OPCODE42_PILOT_BINARY")
	if binary == "" {
		t.Skip("use bench/run_session_events_pilot.py with a pinned release archive or candidate")
	}
	workloadRaw, err := os.ReadFile(os.Getenv("OPCODE42_PILOT_WORKLOAD"))
	if err != nil {
		t.Fatal(err)
	}
	var workload pilotWorkload
	if err := json.Unmarshal(workloadRaw, &workload); err != nil {
		t.Fatal(err)
	}
	if err := workload.validate(); err != nil {
		t.Fatal(err)
	}
	provenance := json.RawMessage(os.Getenv("OPCODE42_PILOT_PROVENANCE"))
	if !json.Valid(provenance) {
		t.Fatal("missing pinned reference provenance")
	}
	var launch pilotLaunch
	if err := json.Unmarshal([]byte(os.Getenv("OPCODE42_PILOT_LAUNCH")), &launch); err != nil {
		t.Fatal(err)
	}
	if (launch.Source != "pinned-release" && launch.Source != "candidate-executable") ||
		!slices.Contains(launch.Arguments, "<port>") || launch.Readiness != "/api/info" ||
		launch.Version == "" || launch.BinarySHA256 == "" ||
		launch.PasswordEnv == "" || strings.ContainsAny(launch.PasswordEnv, "=\x00") {
		t.Fatal("invalid V2 daemon launch metadata")
	}
	output, err := os.MkdirTemp(os.Getenv("OPCODE42_PILOT_OUTPUT"), "session-events-pilot-")
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("pilot artifacts: %s", output)
	report := struct {
		Oracle         json.RawMessage `json:"oracle"`
		Daemon         pilotLaunch     `json:"daemon"`
		Machine        MachineInfo     `json:"machine"`
		Workload       pilotWorkload   `json:"workload"`
		WorkloadSHA256 string          `json:"workload_sha256"`
		Launch         []string        `json:"server_arguments"`
		Runs           []pilotRun      `json:"runs"`
	}{
		Oracle: provenance, Daemon: launch, Machine: collectMachineInfo(), Workload: workload,
		WorkloadSHA256: fmt.Sprintf("%x", sha256.Sum256(workloadRaw)),
		Launch:         launch.Arguments,
	}
	for _, subscribers := range workload.Subscribers {
		ctx, cancel := context.WithTimeout(t.Context(), 90*time.Second)
		run, err := runSessionEventsPilot(ctx, binary, filepath.Join(output, fmt.Sprintf("subscribers-%d.log", subscribers)), launch, subscribers, workload)
		cancel()
		if err != nil {
			run.Error = err.Error()
			t.Errorf("%d subscribers: %s", subscribers, err)
		}
		t.Logf("%d subscribers: %d/%d verified jobs", subscribers, run.Completed, workload.Jobs)
		if run.History != nil {
			t.Logf("%d-subscriber lane history: %d jobs, %d pages, %d messages, %d response bytes", subscribers,
				run.History.CompletedJobs, run.History.CompletedPages, run.History.Messages, run.History.BodyBytes)
		}
		if run.Burst != nil {
			t.Logf("%d-subscriber lane burst: %d witness events, %d gap events, %d replayed, %d reconciled sessions",
				subscribers, len(run.Burst.WitnessEvents), run.Burst.ExpectedGap, run.Burst.GapOnReconnect, len(run.Burst.ReconciledState))
		}
		report.Runs = append(report.Runs, run)
	}
	encoded, err := json.MarshalIndent(report, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(output, "report.json"), append(encoded, '\n'), 0o644); err != nil {
		t.Fatal(err)
	}
}
