//go:build unix

package v2shell

import (
	"os"
	"os/exec"
	"syscall"

	"golang.org/x/sys/unix"
)

func configureProcessGroup(cmd *exec.Cmd) error {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	return nil
}

func signalGroup(process *os.Process, hard bool) {
	signal := unix.SIGTERM
	if hard {
		signal = unix.SIGKILL
	}
	_ = unix.Kill(-process.Pid, signal)
}

func processOutcome(state *os.ProcessState) (*int, string) {
	if state == nil {
		return nil, ""
	}
	if status, ok := state.Sys().(syscall.WaitStatus); ok && status.Signaled() {
		return nil, unix.SignalName(status.Signal())
	}
	exit := state.ExitCode()
	return &exit, ""
}

// SignalExitCode converts an observed signal name to the shell's process code.
func SignalExitCode(signal string) (int, bool) {
	if number := unix.SignalNum(signal); number > 0 {
		return 128 + int(number), true
	}
	return 0, false
}

const outputReadFlags = os.O_RDONLY | unix.O_NOFOLLOW | unix.O_NONBLOCK
