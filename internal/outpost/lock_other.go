//go:build !windows

package outpost

import (
	"errors"
	"os"
	"syscall"
)

// lockFile holds an exclusive lock on path until unlock, or answers
// errLocked while another process, or another open of it, holds it. The
// kernel drops the lock with the process, so a crash leaves none behind.
func lockFile(path string) (unlock func(), err error) {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		f.Close()
		if errors.Is(err, syscall.EWOULDBLOCK) {
			return nil, errLocked
		}
		return nil, err
	}
	return func() { f.Close() }, nil
}
