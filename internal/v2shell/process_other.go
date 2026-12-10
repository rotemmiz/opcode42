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

const outputReadFlags = os.O_RDONLY
