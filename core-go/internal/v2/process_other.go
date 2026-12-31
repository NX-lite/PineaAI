//go:build !linux

package v2

import (
	"os/exec"
	"time"
)

func configureManagedProcess(_ *exec.Cmd) {}

func TerminateProcessGroup(cmd *exec.Cmd, _ time.Duration) {
	if cmd == nil || cmd.Process == nil {
		return
	}
	_ = cmd.Process.Kill()
}
