//go:build bench && linux

package bench

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
)

func openPilotCgroup(parent string) (*pilotCgroup, error) {
	if parent == "" {
		return nil, errors.New("no delegated cgroup v2 parent configured")
	}
	parent, err := filepath.EvalSymlinks(parent)
	if err != nil {
		return nil, fmt.Errorf("resolve delegated cgroup parent: %w", err)
	}
	var filesystem syscall.Statfs_t
	if err := syscall.Statfs(parent, &filesystem); err != nil {
		return nil, fmt.Errorf("inspect delegated cgroup parent: %w", err)
	}
	const cgroup2Magic = 0x63677270
	if filesystem.Type != cgroup2Magic {
		return nil, errors.New("delegated parent is not on cgroup v2")
	}
	dir, err := os.MkdirTemp(parent, "opcode42-pilot-")
	if err != nil {
		return nil, fmt.Errorf("create private cgroup leaf: %w", err)
	}
	fd, err := os.Open(dir)
	if err != nil {
		return nil, errors.Join(err, os.Remove(dir))
	}
	cgroup := &pilotCgroup{dir: dir, fd: fd}
	abandon := func(err error) (*pilotCgroup, error) {
		return nil, errors.Join(err, fd.Close(), os.Remove(dir))
	}
	if _, err := cgroup.read(); err != nil {
		return abandon(fmt.Errorf("private cgroup CPU counters unavailable: %w", err))
	}
	// A writable kill control lets cleanup stop detached descendants as well
	// as the process group. No write is needed to validate this empty leaf.
	kill, err := os.OpenFile(filepath.Join(dir, "cgroup.kill"), os.O_WRONLY, 0)
	if err != nil {
		return abandon(fmt.Errorf("private cgroup cleanup control unavailable: %w", err))
	}
	if err := kill.Close(); err != nil {
		return abandon(err)
	}
	_, currentErr := cgroupCounter(filepath.Join(dir, "memory.current"))
	_, peakErr := cgroupCounter(filepath.Join(dir, "memory.peak"))
	cgroup.memory, cgroup.memoryPeak = currentErr == nil, peakErr == nil
	return cgroup, nil
}

func (c *pilotCgroup) configure(cmd *exec.Cmd) {
	cmd.SysProcAttr.UseCgroupFD = true
	cmd.SysProcAttr.CgroupFD = int(c.fd.Fd())
}
