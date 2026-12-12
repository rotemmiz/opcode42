//go:build !unix

package v2shell

import (
	"errors"
	"os"
	"os/exec"
)

func configureProcessGroup(*exec.Cmd) error {
	return errors.New("native shell process groups are unavailable on this platform")
}

func signalGroup(*os.Process, bool) {}

func processOutcome(*os.ProcessState) (*int, string) { return nil, "" }

// SignalExitCode is unavailable on platforms without POSIX shell support.
func SignalExitCode(string) (int, bool) { return 0, false }

const outputReadFlags = os.O_RDONLY
