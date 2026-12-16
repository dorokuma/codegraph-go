//go:build !windows

package filelock

import (
	"errors"
	"os"
	"syscall"
)

// Try takes the daemon/db single-writer lock without blocking.
func Try(f *os.File) error {
	return syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
}

// Unlock releases it.
func Unlock(f *os.File) error {
	return syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
}

// Held reports whether a Try error means "someone else holds
// it" rather than a real failure.
func Held(err error) bool {
	return errors.Is(err, syscall.EWOULDBLOCK) || errors.Is(err, syscall.EAGAIN)
}
