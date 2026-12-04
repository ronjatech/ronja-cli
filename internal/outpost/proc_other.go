//go:build !linux && !windows

package outpost

import "os/exec"

func prepareChild(*exec.Cmd) {}
