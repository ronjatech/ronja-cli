//go:build !windows

package outpost

import (
	"os/exec"
	"syscall"
	"time"
)

// stopChild asks the worker to end and kills it after 5 seconds; a kill after
// it exited is a no-op.
func stopChild(cmd *exec.Cmd) {
	_ = cmd.Process.Signal(syscall.SIGTERM)
	time.AfterFunc(5*time.Second, func() { _ = cmd.Process.Kill() })
}

func adoptChild(*exec.Cmd) error { return nil }
