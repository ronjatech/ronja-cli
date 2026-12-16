package outpost

import (
	"errors"
	"os"

	"golang.org/x/sys/windows"
)

// lockFile holds an exclusive lock on path until unlock, or answers
// errLocked while another process, or another open of it, holds it. Windows
// drops the lock with the process, so a crash leaves none behind, but only
// when it gets to it: unlock lets go at once, so a run started right after
// another ends is not refused.
func lockFile(path string) (unlock func(), err error) {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	ol := new(windows.Overlapped)
	if err := windows.LockFileEx(windows.Handle(f.Fd()), windows.LOCKFILE_EXCLUSIVE_LOCK|windows.LOCKFILE_FAIL_IMMEDIATELY, 0, 1, 0, ol); err != nil {
		f.Close()
		if errors.Is(err, windows.ERROR_LOCK_VIOLATION) {
			return nil, errLocked
		}
		return nil, err
	}
	return func() {
		_ = windows.UnlockFileEx(windows.Handle(f.Fd()), 0, 1, 0, ol)
		f.Close()
	}, nil
}
