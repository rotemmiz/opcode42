//go:build bench && (darwin || linux)

package bench

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"time"
)

type processReading struct {
	PID        int     `json:"pid"`
	Start      string  `json:"start"`
	RSSKiB     int     `json:"rss_kib"`
	CPUSeconds float64 `json:"cpu_seconds"`
}

type treeSampler struct {
	group   int
	tickHz  float64
	pageKiB int
}

func newTreeSampler(group int) (treeSampler, error) {
	s := treeSampler{group: group, pageKiB: os.Getpagesize() / 1024}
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

// read attributes CPU and memory to the daemon's process group, which also
// contains inherited workers whose parent has exited.
func (s treeSampler) read(ctx context.Context) ([]processReading, error) {
	out, err := exec.CommandContext(ctx, "ps", "-axo", "pid=,pgid=,rss=,time=,lstart=").Output()
	if err != nil {
		return nil, fmt.Errorf("read process group: %w", err)
	}
	var readings []processReading
	for _, line := range strings.Split(string(out), "\n") {
		fields := strings.Fields(line)
		if len(fields) < 5 || fields[1] != strconv.Itoa(s.group) {
			continue
		}
		pid, err := strconv.Atoi(fields[0])
		if err != nil {
			return nil, err
		}
		reading := processReading{PID: pid, Start: strings.Join(fields[4:], " ")}
		if runtime.GOOS == "linux" {
			if err := s.linuxReading(&reading); os.IsNotExist(err) {
				continue // It exited between the ps and /proc snapshots.
			} else if err != nil {
				return nil, err
			}
		} else {
			reading.RSSKiB, err = strconv.Atoi(fields[2])
			if err != nil {
				return nil, err
			}
			reading.CPUSeconds, err = psCPUSeconds(fields[3])
			if err != nil {
				return nil, err
			}
		}
		readings = append(readings, reading)
	}
	for _, reading := range readings {
		if reading.PID == s.group {
			return readings, nil
		}
	}
	return nil, fmt.Errorf("daemon process %d is no longer present", s.group)
}

func (s treeSampler) linuxReading(reading *processReading) error {
	raw, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", reading.PID))
	if err != nil {
		return err
	}
	// comm is parenthesized and can contain spaces and closing parentheses.
	end := strings.LastIndexByte(string(raw), ')')
	fields := strings.Fields(string(raw[end+1:]))
	if end < 0 || len(fields) < 22 {
		return fmt.Errorf("malformed /proc/%d/stat", reading.PID)
	}
	user, err := strconv.ParseUint(fields[11], 10, 64)
	if err != nil {
		return err
	}
	system, err := strconv.ParseUint(fields[12], 10, 64)
	if err != nil {
		return err
	}
	pages, err := strconv.Atoi(fields[21])
	if err != nil {
		return err
	}
	reading.Start = fields[19]
	reading.CPUSeconds = float64(user+system) / s.tickHz
	reading.RSSKiB = pages * s.pageKiB
	return nil
}

func psCPUSeconds(value string) (float64, error) {
	var seconds float64
	for _, part := range strings.Split(value, ":") {
		n, err := strconv.ParseFloat(part, 64)
		if err != nil {
			return 0, fmt.Errorf("parse ps CPU time %q: %w", value, err)
		}
		seconds = seconds*60 + n
	}
	return seconds, nil
}

type treeSample struct {
	AtMS      float64          `json:"at_ms"`
	Processes []processReading `json:"processes"`
}

type phaseResult struct {
	WallMS       float64      `json:"wall_ms"`
	CPUSeconds   float64      `json:"cpu_seconds_observed"`
	MedianRSSKiB float64      `json:"median_rss_kib"`
	PeakRSSKiB   float64      `json:"peak_rss_kib"`
	Samples      []treeSample `json:"samples"`
}

func samplePhase(ctx context.Context, sampler treeSampler, interval time.Duration, work func(context.Context) error) (phaseResult, error) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	start := time.Now()
	take := func() (treeSample, error) {
		readings, err := sampler.read(ctx)
		return treeSample{AtMS: milliseconds(time.Since(start)), Processes: readings}, err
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
	type identity struct {
		pid   int
		start string
	}
	first := make(map[identity]float64)
	peakCPU := make(map[identity]float64)
	var rss []float64
	for i, sample := range samples {
		var sum int
		for _, process := range sample.Processes {
			key := identity{process.PID, process.Start}
			if i == 0 {
				first[key] = process.CPUSeconds
			}
			peakCPU[key] = max(peakCPU[key], process.CPUSeconds)
			sum += process.RSSKiB
		}
		rss = append(rss, float64(sum))
	}
	var cpu float64
	for key, peak := range peakCPU {
		cpu += peak - first[key]
	}
	slices.Sort(rss)
	return phaseResult{
		WallMS: milliseconds(elapsed), CPUSeconds: cpu,
		MedianRSSKiB: percentile(rss, 50), PeakRSSKiB: rss[len(rss)-1], Samples: samples,
	}
}

func milliseconds(value time.Duration) float64 {
	return float64(value) / float64(time.Millisecond)
}
