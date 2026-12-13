package v2shell

import "os/exec"

// RunInProcessGroup runs a command whose context also owns its child processes.
func RunInProcessGroup(cmd *exec.Cmd) error {
	if err := configureProcessGroup(cmd); err != nil {
		return err
	}
	if cmd.Cancel != nil {
		cmd.Cancel = func() error {
			signalGroup(cmd.Process, true)
			return nil
		}
	}
	return cmd.Run()
}
