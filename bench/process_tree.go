//go:build bench && (darwin || linux)

package bench

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"
)

type processReading struct {
	PID        int     `json:"pid"`
	ParentPID  int     `json:"parent_pid"`
	Group      int     `json:"process_group"`
	Start      string  `json:"start"`
	RSSKiB     int     `json:"rss_kib"`
	CPUSeconds float64 `json:"cpu_seconds"`
	WaitedCPU  float64 `json:"waited_child_cpu_seconds,omitempty"`
}

type processIdentity struct {
	pid   int
	start string
}

type treeSampler struct {
	group   int
	tickHz  float64
	pageKiB int
	known   map[processIdentity]bool
	cgroup  *pilotCgroup
}

func newTreeSampler(group int) (treeSampler, error) {
	s := treeSampler{
		group: group, pageKiB: os.Getpagesize() / 1024,
		known: make(map[processIdentity]bool),
	}
	if runtime.GOOS == "linux" {
		out, err := exec.Command("getconf", "CLK_TCK").Output()
		if err != nil {
			return s, err
		}
		s.tickHz, err = strconv.ParseFloat(strings.TrimSpace(string(out)), 64)
		if err != nil || s.tickHz <= 0 {
			return s, fmt.Errorf("invalid Linux CPU clock rate %q", out)
		}
	}
	return s, nil
}

// selectDescendants includes the private group, children and grandchildren
// that form their own groups, and already-observed children after reparenting.
func selectDescendants(rows []processReading, group int, known map[processIdentity]bool) []processReading {
	children := make(map[int][]int)
	var queue []int
	for i, row := range rows {
		children[row.ParentPID] = append(children[row.ParentPID], i)
		if row.PID == group || row.Group == group || known[processIdentity{row.PID, row.Start}] {
			queue = append(queue, i)
		}
	}
	selected := make(map[int]bool)
	for len(queue) != 0 {
		i := queue[0]
		queue = queue[1:]
		row := rows[i]
		if selected[row.PID] {
			continue
		}
		selected[row.PID] = true
		queue = append(queue, children[row.PID]...)
	}
	clear(known)
	var result []processReading
	for _, row := range rows {
		if selected[row.PID] {
			known[processIdentity{row.PID, row.Start}] = true
			result = append(result, row)
		}
	}
	return result
}

func processInventory(raw []byte) ([]processReading, error) {
	var rows []processReading
	for line := range strings.SplitSeq(string(raw), "\n") {
		fields := strings.Fields(line)
		if len(fields) < 6 {
			continue
		}
		pid, pErr := strconv.Atoi(fields[0])
		parent, ppErr := strconv.Atoi(fields[1])
		group, gErr := strconv.Atoi(fields[2])
		rss, rErr := strconv.Atoi(fields[3])
		cpu, tErr := psCPUSeconds(fields[4])
		if pErr != nil || ppErr != nil || gErr != nil || rErr != nil || tErr != nil {
			return nil, fmt.Errorf("invalid process inventory row %q", line)
		}
		rows = append(rows, processReading{
			PID: pid, ParentPID: parent, Group: group, RSSKiB: rss, CPUSeconds: cpu, Start: strings.Join(fields[5:], " "),
		})
	}
	return rows, nil
}

func (s treeSampler) read(ctx context.Context) (treeSample, error) {
	var sample treeSample
	out, err := exec.CommandContext(ctx, "ps", "-axo", "pid=,ppid=,pgid=,rss=,time=,lstart=").Output()
	if err != nil {
		return sample, fmt.Errorf("read process inventory: %w", err)
	}
	rows, err := processInventory(out)
	if err != nil {
		return sample, err
	}
	if s.cgroup != nil {
		sample.Cgroup, err = s.cgroup.read()
		if err != nil {
			return sample, err
		}
		owners, err := s.cgroup.processIDs()
		if err != nil {
			return sample, err
		}
		filtered := rows[:0]
		for _, row := range rows {
			if owners[row.PID] {
				filtered = append(filtered, row)
			}
		}
		rows = filtered
	} else {
		rows = selectDescendants(rows, s.group, s.known)
	}
	foundRoot, cpu := false, 0.0
	for _, row := range rows {
		if runtime.GOOS == "linux" {
			if err := s.linuxReading(&row); os.IsNotExist(err) {
				continue // Exited between the ps and /proc snapshots.
			} else if err != nil {
				return sample, err
			}
		}
		if hasDarwinRusage {
			if err := readDarwinProcessCPU(&row); errors.Is(err, syscall.ESRCH) {
				continue
			} else if err != nil {
				return sample, err
			}
		}
		foundRoot = foundRoot || row.PID == s.group
		cpu += row.CPUSeconds + row.WaitedCPU
		sample.Processes = append(sample.Processes, row)
	}
	if !foundRoot {
		return sample, fmt.Errorf("daemon process %d is no longer present", s.group)
	}
	if runtime.GOOS == "linux" || hasDarwinRusage {
		sample.CumulativeSeconds = &cpu
	}
	if sample.Cgroup != nil {
		seconds := float64(sample.Cgroup.UsageUsec) / 1e6
		sample.CumulativeSeconds = &seconds
	}
	return sample, nil
}

func (s treeSampler) linuxReading(reading *processReading) error {
	raw, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", reading.PID))
	if err != nil {
		return err
	}
	return readLinuxProcessStat(raw, s.tickHz, s.pageKiB, reading)
}

func readLinuxProcessStat(raw []byte, tickHz float64, pageKiB int, reading *processReading) error {
	// comm may contain spaces and closing parentheses. The remaining stat
	// positions are fixed, starting with state at index zero.
	end := strings.LastIndexByte(string(raw), ')')
	fields := strings.Fields(string(raw[end+1:]))
	if end < 0 || len(fields) < 22 {
		return fmt.Errorf("malformed /proc/%d/stat", reading.PID)
	}
	counters := [4]uint64{}
	for i := range counters {
		value, err := strconv.ParseUint(fields[11+i], 10, 64)
		if err != nil {
			return err
		}
		counters[i] = value
	}
	pages, err := strconv.Atoi(fields[21])
	if err != nil {
		return err
	}
	reading.Start = fields[19]
	reading.CPUSeconds = float64(counters[0]+counters[1]) / tickHz
	reading.WaitedCPU = float64(counters[2]+counters[3]) / tickHz
	reading.RSSKiB = pages * pageKiB
	return nil
}

func psCPUSeconds(value string) (float64, error) {
	var days float64
	if prefix, timeOfDay, ok := strings.Cut(value, "-"); ok {
		var err error
		days, err = strconv.ParseFloat(prefix, 64)
		if err != nil {
			return 0, fmt.Errorf("parse ps CPU days %q: %w", prefix, err)
		}
		value = timeOfDay
	}
	var seconds float64
	for _, part := range strings.Split(value, ":") {
		n, err := strconv.ParseFloat(part, 64)
		if err != nil {
			return 0, fmt.Errorf("parse ps CPU time %q: %w", value, err)
		}
		seconds = seconds*60 + n
	}
	return days*86400 + seconds, nil
}

type treeSample struct {
	AtMS              float64          `json:"at_ms"`
	Processes         []processReading `json:"processes"`
	CumulativeSeconds *float64         `json:"attributed_cpu_seconds_cumulative,omitempty"`
	Cgroup            *cgroupReading   `json:"cgroup_v2,omitempty"`
}

type phaseResult struct {
	WallMS                       float64      `json:"wall_ms"`
	CPUSeconds                   float64      `json:"cpu_seconds_observed"`
	MedianRSSKiB                 float64      `json:"median_rss_kib"`
	PeakRSSKiB                   float64      `json:"peak_rss_kib"`
	CPUUserSeconds               *float64     `json:"cpu_user_seconds,omitempty"`
	CPUSystemSeconds             *float64     `json:"cpu_system_seconds,omitempty"`
	MedianCgroupMemoryBytes      *float64     `json:"median_cgroup_memory_bytes,omitempty"`
	PeakSampledCgroupMemoryBytes *float64     `json:"peak_sampled_cgroup_memory_bytes,omitempty"`
	Samples                      []treeSample `json:"samples"`
}

func samplePhase(ctx context.Context, sampler treeSampler, interval time.Duration, work func(context.Context) error) (phaseResult, error) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	start := time.Now()
	take := func() (treeSample, error) {
		sample, err := sampler.read(ctx)
		sample.AtMS = milliseconds(time.Since(start))
		return sample, err
	}
	first, err := take()
	if err != nil {
		return phaseResult{}, err
	}
	samples := []treeSample{first}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	type outcome struct {
		elapsed time.Duration
		err     error
	}
	done := make(chan outcome, 1)
	go func() {
		startWork := time.Now()
		err := work(ctx)
		done <- outcome{time.Since(startWork), err}
	}()
	for {
		select {
		case <-ticker.C:
			sample, err := take()
			if err != nil {
				cancel()
				<-done
				return phaseResult{}, err
			}
			samples = append(samples, sample)
		case result := <-done:
			if result.err != nil {
				return phaseResult{}, result.err
			}
			last, err := take()
			if err != nil {
				return phaseResult{}, err
			}
			samples = append(samples, last)
			return summarizePhase(samples, result.elapsed), nil
		}
	}
}

func summarizePhase(samples []treeSample, elapsed time.Duration) phaseResult {
	result := phaseResult{WallMS: milliseconds(elapsed), Samples: samples}
	var rss, charged []float64
	for _, sample := range samples {
		sum := 0
		for _, process := range sample.Processes {
			sum += process.RSSKiB
		}
		rss = append(rss, float64(sum))
		if sample.Cgroup != nil && sample.Cgroup.MemoryCurrent != nil {
			charged = append(charged, float64(*sample.Cgroup.MemoryCurrent))
		}
	}
	slices.Sort(rss)
	result.MedianRSSKiB, result.PeakRSSKiB = percentile(rss, 50), rss[len(rss)-1]
	if len(charged) != 0 {
		slices.Sort(charged)
		median, peak := percentile(charged, 50), charged[len(charged)-1]
		result.MedianCgroupMemoryBytes, result.PeakSampledCgroupMemoryBytes = &median, &peak
	}
	first, last := samples[0], samples[len(samples)-1]
	if first.Cgroup != nil && last.Cgroup != nil {
		cpu := func(start, end uint64) float64 { return float64(end-start) / 1e6 }
		user := cpu(first.Cgroup.UserUsec, last.Cgroup.UserUsec)
		system := cpu(first.Cgroup.SystemUsec, last.Cgroup.SystemUsec)
		result.CPUSeconds = cpu(first.Cgroup.UsageUsec, last.Cgroup.UsageUsec)
		result.CPUUserSeconds, result.CPUSystemSeconds = &user, &system
		return result
	}
	if first.CumulativeSeconds != nil {
		baseline, peak := *first.CumulativeSeconds, *first.CumulativeSeconds
		for _, sample := range samples {
			if sample.CumulativeSeconds != nil {
				peak = max(peak, *sample.CumulativeSeconds)
			}
		}
		result.CPUSeconds = peak - baseline
		return result
	}
	initial, peak := map[processIdentity]float64{}, map[processIdentity]float64{}
	for i, sample := range samples {
		for _, process := range sample.Processes {
			key := processIdentity{process.PID, process.Start}
			if i == 0 {
				initial[key] = process.CPUSeconds
			}
			peak[key] = max(peak[key], process.CPUSeconds)
		}
	}
	for id, value := range peak {
		result.CPUSeconds += value - initial[id]
	}
	return result
}

func milliseconds(value time.Duration) float64 {
	return float64(value) / float64(time.Millisecond)
}
