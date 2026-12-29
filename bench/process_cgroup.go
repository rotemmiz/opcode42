//go:build bench && (darwin || linux)

package bench

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"time"
)

type processAccounting struct {
	Backend      string `json:"backend"`
	CPU          string `json:"cpu"`
	RSS          string `json:"rss"`
	CgroupMemory string `json:"cgroup_memory,omitempty"`
	Fallback     string `json:"fallback_reason,omitempty"`
	Driver       string `json:"driver_and_provider"`
	LifetimePeak bool   `json:"kernel_cgroup_lifetime_peak"`
}

type pilotCgroup struct {
	dir        string
	fd         *os.File
	memory     bool
	memoryPeak bool
}

type cgroupReading struct {
	UsageUsec     uint64            `json:"usage_usec"`
	UserUsec      uint64            `json:"user_usec"`
	SystemUsec    uint64            `json:"system_usec"`
	MemoryCurrent *uint64           `json:"memory_current_bytes,omitempty"`
	MemoryPeak    *uint64           `json:"memory_lifetime_peak_bytes,omitempty"`
	MemoryStat    map[string]uint64 `json:"memory_stat_bytes,omitempty"`
}

func startMeasuredDaemon(newCommand func() *exec.Cmd, parent string) (*exec.Cmd, *pilotCgroup, processAccounting, error) {
	accounting := processAccounting{
		Backend: "process-tree-snapshot",
		CPU:     "peak sampled cumulative CPU of observed processes and their waited children, less the first sample; lower bound",
		RSS:     "sampled sum of observed resident process sizes, including shared pages",
		Driver:  "outside the daemon process group and cgroup",
	}
	switch {
	case hasDarwinRusage:
		accounting.CPU += " (Darwin proc_pid_rusage)"
	case runtime.GOOS == "linux":
		accounting.CPU += " (/proc stat)"
	default:
		accounting.CPU = "sampled per-process user+system CPU only; Darwin libproc requires cgo"
	}
	cgroup, err := openPilotCgroup(parent)
	if err != nil {
		accounting.Fallback = err.Error()
	}
	if cgroup != nil {
		cmd := newCommand()
		cgroup.configure(cmd)
		err := cmd.Start()
		if err == nil {
			accounting.Backend = "linux-cgroup-v2"
			accounting.CPU = "hierarchical cpu.stat user+system deltas, including departed tasks"
			accounting.RSS = "sampled sum of cgroup-member RSS, including shared pages"
			if cgroup.memory {
				accounting.CgroupMemory = "memory.current sampled separately; kernel-charged memory includes cache"
			} else {
				accounting.CgroupMemory = "memory.current unavailable in the delegated leaf"
			}
			accounting.LifetimePeak = cgroup.memoryPeak
			return cmd, cgroup, accounting, nil
		}
		if cleanup := cgroup.close(); cleanup != nil {
			return nil, nil, accounting, errors.Join(err, cleanup)
		}
		if !errors.Is(err, syscall.EPERM) && !errors.Is(err, syscall.EACCES) &&
			!errors.Is(err, syscall.ENOSYS) && !errors.Is(err, syscall.EOPNOTSUPP) &&
			!errors.Is(err, syscall.EINVAL) && !errors.Is(err, syscall.EBUSY) {
			return nil, nil, accounting, err
		}
		accounting.Fallback = "atomic launch into delegated cgroup unavailable: " + err.Error()
	}
	cmd := newCommand()
	if err := cmd.Start(); err != nil {
		return nil, nil, accounting, err
	}
	return cmd, nil, accounting, nil
}

func parseCgroupCPU(data []byte) (cgroupReading, error) {
	var result cgroupReading
	counters := map[string]*uint64{
		"usage_usec": &result.UsageUsec, "user_usec": &result.UserUsec, "system_usec": &result.SystemUsec,
	}
	for line := range strings.SplitSeq(string(data), "\n") {
		fields := strings.Fields(line)
		if len(fields) != 2 {
			continue
		}
		if destination, ok := counters[fields[0]]; ok {
			value, err := strconv.ParseUint(fields[1], 10, 64)
			if err != nil {
				return result, fmt.Errorf("invalid cgroup CPU counter %q: %w", fields[0], err)
			}
			*destination = value
			delete(counters, fields[0])
		}
	}
	if len(counters) != 0 {
		return result, fmt.Errorf("cgroup cpu.stat missing required counters")
	}
	return result, nil
}

func cgroupCounter(path string) (*uint64, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	value, err := strconv.ParseUint(strings.TrimSpace(string(raw)), 10, 64)
	if err != nil {
		return nil, fmt.Errorf("parse %s: %w", path, err)
	}
	return &value, nil
}

func cgroupMemoryStat(path string) map[string]uint64 {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil
	}
	stats := make(map[string]uint64, 4)
	for line := range strings.SplitSeq(string(raw), "\n") {
		name, text, _ := strings.Cut(line, " ")
		switch name {
		case "anon", "file", "kernel", "shmem":
			if value, err := strconv.ParseUint(strings.TrimSpace(text), 10, 64); err == nil {
				stats[name] = value
			}
		}
	}
	return stats
}

func (c pilotCgroup) read() (*cgroupReading, error) {
	raw, err := os.ReadFile(filepath.Join(c.dir, "cpu.stat"))
	if err != nil {
		return nil, err
	}
	row, err := parseCgroupCPU(raw)
	if err != nil {
		return nil, err
	}
	if c.memory {
		row.MemoryCurrent, err = cgroupCounter(filepath.Join(c.dir, "memory.current"))
		if err != nil {
			return nil, err
		}
		row.MemoryStat = cgroupMemoryStat(filepath.Join(c.dir, "memory.stat"))
	}
	if c.memoryPeak {
		row.MemoryPeak, err = cgroupCounter(filepath.Join(c.dir, "memory.peak"))
		if err != nil {
			return nil, err
		}
	}
	return &row, nil
}

func (c pilotCgroup) processIDs() (map[int]bool, error) {
	pids := make(map[int]bool)
	err := filepath.WalkDir(c.dir, func(path string, entry fs.DirEntry, err error) error {
		if errors.Is(err, fs.ErrNotExist) {
			return nil // A nested group can disappear during the snapshot.
		}
		if err != nil || !entry.IsDir() {
			return err
		}
		raw, err := os.ReadFile(filepath.Join(path, "cgroup.procs"))
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		if err != nil {
			return err
		}
		for _, text := range strings.Fields(string(raw)) {
			pid, err := strconv.Atoi(text)
			if err != nil {
				return err
			}
			pids[pid] = true
		}
		return nil
	})
	return pids, err
}

func (c *pilotCgroup) close() error {
	var cleanup error
	kill, err := os.OpenFile(filepath.Join(c.dir, "cgroup.kill"), os.O_WRONLY, 0)
	if err == nil {
		_, err = kill.WriteString("1")
		cleanup = errors.Join(err, kill.Close())
	} else {
		cleanup = err
	}
	if c.fd != nil {
		cleanup = errors.Join(cleanup, c.fd.Close())
	}
	deadline := time.Now().Add(time.Second)
	for {
		var dirs []string
		err := filepath.WalkDir(c.dir, func(path string, entry fs.DirEntry, err error) error {
			if err == nil && entry.IsDir() {
				dirs = append(dirs, path)
			}
			return err
		})
		if err == nil {
			for i := len(dirs) - 1; i >= 0; i-- {
				if err = os.Remove(dirs[i]); err != nil {
					break
				}
			}
		}
		if err == nil || time.Now().After(deadline) || os.IsNotExist(err) && len(dirs) == 0 {
			return errors.Join(err, cleanup)
		}
		time.Sleep(25 * time.Millisecond)
	}
}
