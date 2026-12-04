package outpost

import (
	"os/exec"
	"syscall"
)

// prepareChild has the kernel kill the worker if the supervisor dies, so a
// restarted service never runs two.
func prepareChild(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Pdeathsig: syscall.SIGKILL}
}
