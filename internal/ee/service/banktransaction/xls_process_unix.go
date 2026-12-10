//go:build unix

package banktransaction

import (
	"os/exec"
	"syscall"
)

// isolateXLSChild starts the child in its own process group and kills the whole group on cancel, so nothing the
// child started outlives it.
func isolateXLSChild(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error {
		return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
	}
}
