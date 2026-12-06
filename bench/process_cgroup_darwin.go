//go:build bench && darwin

package bench

import (
	"errors"
	"os/exec"
)

func openPilotCgroup(_ string) (*pilotCgroup, error) {
	return nil, errors.New("cgroup v2 is Linux-only")
}

func (c *pilotCgroup) configure(_ *exec.Cmd) {}
