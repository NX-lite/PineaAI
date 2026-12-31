//go:build linux

package crush

import (
	"os/exec"
	"syscall"
)

func setCrushSysProcAttr(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{
		Setpgid:   true,
		Pdeathsig: syscall.SIGKILL,
	}
}
