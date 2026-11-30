//go:build windows

package filelock

import (
	"errors"
	"golang.org/x/sys/windows"
	"os"
)

// Try takes the single-writer lock over the whole file, failing
// immediately when another handle holds it (LockFileEx is the Windows
// equivalent of flock(LOCK_EX|LOCK_NB)).
func Try(f *os.File) error {
	ol := new(windows.Overlapped)
	return windows.LockFileEx(windows.Handle(f.Fd()),
		windows.LOCKFILE_EXCLUSIVE_LOCK|windows.LOCKFILE_FAIL_IMMEDIATELY,
		0, ^uint32(0), ^uint32(0), ol)
}

// Unlock releases it.
func Unlock(f *os.File) error {
	ol := new(windows.Overlapped)
	return windows.UnlockFileEx(windows.Handle(f.Fd()), 0, ^uint32(0), ^uint32(0), ol)
}

// Held: LockFileEx reports contention as ERROR_LOCK_VIOLATION, the
// Windows spelling of EWOULDBLOCK.
func Held(err error) bool {
	return errors.Is(err, windows.ERROR_LOCK_VIOLATION)
}
