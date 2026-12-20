//go:build bench && (darwin || linux)

package bench

import (
	"context"
	"fmt"
	"maps"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"syscall"
	"testing"
	"time"
)

func TestProcessDescendantsFollowPrivateGroupsAndReparentedChildren(t *testing.T) {
	known := map[processIdentity]bool{}
	root := processReading{PID: 10, ParentPID: 1, Group: 10, Start: "root"}
	worker := processReading{PID: 20, ParentPID: 10, Group: 20, Start: "worker"}
	grandchild := processReading{PID: 21, ParentPID: 20, Group: 21, Start: "helper"}
	provider := processReading{PID: 30, ParentPID: 1, Group: 30, Start: "provider"}
	rows := selectDescendants([]processReading{provider, grandchild, worker, root}, 10, known)
	if len(rows) != 3 || rows[0].PID != grandchild.PID {
		t.Fatalf("detached descendants not selected, or provider selected: %+v", rows)
	}
	grandchild.ParentPID = 1
	worker.Start, worker.ParentPID = "other-process-reused-pid", 1
	rows = selectDescendants([]processReading{provider, grandchild, worker, root}, 10, known)
	if len(rows) != 2 || rows[0].PID != grandchild.PID || rows[1].PID != root.PID {
		t.Fatalf("reparenting or PID reuse attributed incorrectly: %+v", rows)
	}
}

func TestCgroupCountersAndPhaseKeepChargedMemorySeparate(t *testing.T) {
	first, err := parseCgroupCPU([]byte("usage_usec 1000000\nuser_usec 750000\nsystem_usec 250000\nnr_periods 90\n"))
	if err != nil {
		t.Fatal(err)
	}
	last, err := parseCgroupCPU([]byte("usage_usec 2000000\nuser_usec 1250000\nsystem_usec 750000\n"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := parseCgroupCPU([]byte("usage_usec 1\n")); err == nil {
		t.Fatal("missing user/system counters accepted")
	}
	twoMiB, fourMiB := uint64(2<<20), uint64(4<<20)
	first.MemoryCurrent, last.MemoryCurrent = &twoMiB, &fourMiB
	result := summarizePhase([]treeSample{
		{Cgroup: &first, Processes: []processReading{{PID: 10, RSSKiB: 512}}},
		{Cgroup: &last, Processes: []processReading{{PID: 10, RSSKiB: 1024}}},
	}, time.Second)
	if result.CPUSeconds != 1 || *result.CPUUserSeconds != 0.5 || *result.CPUSystemSeconds != 0.5 ||
		result.MedianRSSKiB != 768 || *result.MedianCgroupMemoryBytes != 3<<20 ||
		*result.PeakSampledCgroupMemoryBytes != 4<<20 {
		t.Fatalf("incorrect cgroup/RSS accounting: %+v", result)
	}
}

func TestCgroupReadKeepsOptionalMemoryBreakdown(t *testing.T) {
	cgroup := pilotCgroup{dir: t.TempDir(), memory: true}
	for name, value := range map[string]string{
		"cpu.stat":       "usage_usec 3\nuser_usec 2\nsystem_usec 1\n",
		"memory.current": "1024\n",
		"memory.stat":    "file 128\npgfault 25\nshmem 0\nanon 512\nkernel 384\n",
	} {
		if err := os.WriteFile(filepath.Join(cgroup.dir, name), []byte(value), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	reading, err := cgroup.read()
	want := map[string]uint64{"anon": 512, "file": 128, "kernel": 384, "shmem": 0}
	if err != nil || !maps.Equal(reading.MemoryStat, want) || *reading.MemoryCurrent != 1024 {
		t.Fatalf("incorrect charged memory breakdown: %+v (%v)", reading, err)
	}
	if err := os.Remove(filepath.Join(cgroup.dir, "memory.stat")); err != nil {
		t.Fatal(err)
	}
	reading, err = cgroup.read()
	if err != nil || reading.MemoryStat != nil || *reading.MemoryCurrent != 1024 {
		t.Fatalf("missing memory.stat disrupted sampling: %+v (%v)", reading, err)
	}
}

func TestLinuxProcessCPUIncludesWaitedChildren(t *testing.T) {
	stat := "20 (worker (with) spaces) S 1 5 5 0 0 0 1 2 3 4 30 10 20 10 0 0 1 0 915 4096 25"
	var row processReading
	if err := readLinuxProcessStat([]byte(stat), 100, 4, &row); err != nil {
		t.Fatal(err)
	}
	if math.Abs(row.CPUSeconds-0.4) > 1e-9 || math.Abs(row.WaitedCPU-0.3) > 1e-9 || row.RSSKiB != 100 || row.Start != "915" {
		t.Fatalf("incorrect Linux stat attribution: %+v", row)
	}
}

func TestObservedProcessTreeIncludesReapedWorkerCPU(t *testing.T) {
	t.Run("process-tree", func(t *testing.T) { verifyProcessAccounting(t, "") })
	if parent := os.Getenv("OPCODE42_PILOT_CGROUP_PARENT"); parent != "" {
		t.Run("delegated-cgroup", func(t *testing.T) { verifyProcessAccounting(t, parent) })
	}
}

func verifyProcessAccounting(t *testing.T, parent string) {
	t.Helper()
	state := t.TempDir()
	ctx, cancel := context.WithTimeout(t.Context(), 8*time.Second)
	defer cancel()
	command := func() *exec.Cmd {
		cmd := exec.Command(os.Args[0], "-test.run=^TestAccountingProcessChild$")
		cmd.Env = append(os.Environ(), "OPCODE42_ACCOUNTING_CHILD=root", "OPCODE42_ACCOUNTING_STATE="+state)
		cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
		return cmd
	}
	cmd, cgroup, mode, err := startMeasuredDaemon(command, parent)
	if err != nil {
		t.Fatal(err)
	}
	if cgroup != nil {
		defer func() {
			if err := cgroup.close(); err != nil {
				t.Errorf("remove delegated test cgroup: %s", err)
			}
		}()
	}
	defer func() {
		_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		_ = cmd.Wait()
	}()
	defer func() { _ = os.WriteFile(filepath.Join(state, "stop"), nil, 0o600) }()
	if parent != "" && mode.Backend != "linux-cgroup-v2" {
		t.Fatalf("requested real delegated test used fallback: %s", mode.Fallback)
	}
	if parent == "" && (mode.Backend != "process-tree-snapshot" || mode.Fallback == "") {
		t.Fatalf("missing fallback reason: %+v", mode)
	}
	sampler, err := newTreeSampler(cmd.Process.Pid)
	if err != nil {
		t.Fatal(err)
	}
	sampler.cgroup = cgroup
	begin, err := sampler.read(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(state, "start"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	raw, err := waitAccountingFile(ctx, filepath.Join(state, "worker"))
	worker, parseErr := strconv.Atoi(string(raw))
	if err != nil || parseErr != nil {
		t.Fatalf("no worker PID: %v %v", err, parseErr)
	}
	middle, err := sampler.read(ctx)
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, process := range middle.Processes {
		if process.PID == worker && process.Group != cmd.Process.Pid {
			found = true
		}
		if process.PID == os.Getpid() {
			t.Fatal("benchmark driver leaked into daemon accounting")
		}
	}
	if !found {
		t.Fatalf("escaped worker %d was not sampled: %+v", worker, middle.Processes)
	}
	if err := os.WriteFile(filepath.Join(state, "stop"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := waitAccountingFile(ctx, filepath.Join(state, "reaped")); err != nil {
		t.Fatal(err)
	}
	end, err := sampler.read(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, process := range end.Processes {
		if process.PID == worker {
			t.Fatal("reaped worker is still sampled")
		}
	}
	if runtime.GOOS == "darwin" && !hasDarwinRusage {
		t.Log("no-cgo Darwin sample only verifies observable ancestry")
		return
	}
	if cpu := summarizePhase([]treeSample{begin, end}, time.Second).CPUSeconds; cpu < 0.015 ||
		*end.CumulativeSeconds+.02 < *middle.CumulativeSeconds {
		t.Fatalf("reaped worker CPU disappeared between samples (delta %.6fs, live %.6fs, reaped %.6fs; %s)",
			cpu, *middle.CumulativeSeconds, *end.CumulativeSeconds, mode.Backend)
	}
}

func waitAccountingFile(ctx context.Context, filename string) ([]byte, error) {
	for {
		raw, err := os.ReadFile(filename)
		if err == nil && len(raw) != 0 {
			return raw, nil
		}
		select {
		case <-ctx.Done():
			return nil, fmt.Errorf("waiting for %s: %w", filename, ctx.Err())
		case <-time.After(10 * time.Millisecond):
		}
	}
}

func TestAccountingProcessChild(t *testing.T) {
	role := os.Getenv("OPCODE42_ACCOUNTING_CHILD")
	if role == "" {
		t.Skip("process accounting subprocess")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 7*time.Second)
	defer cancel()
	state := os.Getenv("OPCODE42_ACCOUNTING_STATE")
	if role == "worker" {
		for end := time.Now().Add(90 * time.Millisecond); time.Now().Before(end); {
			// Keep the worker on CPU without waiting on IO.
			_ = time.Now()
		}
		if err := os.WriteFile(filepath.Join(state, "worker"), []byte(strconv.Itoa(os.Getpid())), 0o600); err != nil {
			t.Fatal(err)
		}
		for ctx.Err() == nil {
			if _, err := os.Stat(filepath.Join(state, "stop")); err == nil {
				return
			}
			time.Sleep(10 * time.Millisecond)
		}
		return
	}
	for ctx.Err() == nil {
		if _, err := os.Stat(filepath.Join(state, "start")); err == nil {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestAccountingProcessChild$")
	cmd.Env = append(os.Environ(), "OPCODE42_ACCOUNTING_CHILD=worker")
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := cmd.Run(); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(state, "reaped"), []byte("yes"), 0o600); err != nil {
		t.Fatal(err)
	}
	<-ctx.Done()
}
