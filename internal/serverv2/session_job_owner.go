package serverv2

import (
	"errors"
	"os"
	"sync"
	"syscall"
)

type shellJobOwner struct {
	pid     int
	started string
}

var currentShellJobOwner = sync.OnceValue(func() shellJobOwner {
	pid := os.Getpid()
	started, _ := shellJobProcessStart(pid)
	return shellJobOwner{pid: pid, started: started}
})

func (owner shellJobOwner) alive() bool {
	if owner.pid <= 0 {
		return false
	}
	started, err := shellJobProcessStart(owner.pid)
	if errors.Is(err, os.ErrProcessDone) {
		return false
	}
	if started != "" && owner.started != "" {
		return started == owner.started
	}
	process, err := os.FindProcess(owner.pid)
	if err == nil {
		err = process.Signal(syscall.Signal(0))
		_ = process.Release()
	}
	return !errors.Is(err, os.ErrProcessDone) && !errors.Is(err, syscall.ESRCH)
}
