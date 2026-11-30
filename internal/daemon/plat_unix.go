//go:build !windows

package daemon

import (
	"errors"
	"os"
	"syscall"

	"golang.org/x/sys/unix"
)

// This file is the POSIX half of the platform shims declared here and
// implemented per-OS in plat_windows.go. Every helper keeps the exact
// semantics the Linux code had before the split — the Windows build must
// not change one byte of behaviour on unix.

// killProcess sends SIGTERM (hard=false) or SIGKILL (hard=true) to pid.
func killProcess(pid int, hard bool) error {
	if hard {
		return syscall.Kill(pid, syscall.SIGKILL)
	}
	return syscall.Kill(pid, syscall.SIGTERM)
}

// IsProcessAlive probes pid with kill(2) signal 0 — zero fd allocation;
// avoids Go 1.24+ os.FindProcess, which opens a pidfd per call on Linux and
// never releases it here, so the PPID watchdog (one probe per tick, default
// 5s) leaked one fd per tick per process (unbounded). Semantics: nil →
// alive; ESRCH → dead; EPERM → alive (a process we may not signal, e.g. not
// ours); any other error is treated conservatively as alive so a lock is
// never stolen on uncertainty.
func IsProcessAlive(pid int) bool {
	if pid <= 0 {
		return false
	}
	err := syscall.Kill(pid, syscall.Signal(0))
	if err == nil {
		return true
	}
	// ESRCH → dead; EPERM → alive but not ours
	var errno syscall.Errno
	if errors.As(err, &errno) {
		if errno == syscall.ESRCH {
			return false
		}
		if errno == syscall.EPERM {
			return true
		}
	}
	// Unknown error: be conservative (treat as alive) so we never steal a lock.
	return true
}

// openReadNoFollow opens path read-only, refusing a symlinked leaf
// (O_NOFOLLOW → ELOOP) and never blocking on a FIFO or device leaf
// (O_NONBLOCK). Callers verify the fd is bound to a regular file.
func openReadNoFollow(path string) (*os.File, error) {
	fd, err := unix.Open(path,
		unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, err
	}
	return os.NewFile(uintptr(fd), path), nil
}

// openAppendCreateNoFollow opens path for append, creating it at perm, and
// refuses a symlinked leaf the same way.
func openAppendCreateNoFollow(path string, perm os.FileMode) (*os.File, error) {
	fd, err := unix.Open(path,
		unix.O_RDWR|unix.O_APPEND|unix.O_CREAT|unix.O_NOFOLLOW|unix.O_CLOEXEC,
		uint32(perm.Perm()))
	if err != nil {
		return nil, err
	}
	return os.NewFile(uintptr(fd), path), nil
}

// detachedSysProcAttr puts the spawned daemon in its own session so it
// survives the client that started it.
func detachedSysProcAttr() *syscall.SysProcAttr {
	return &syscall.SysProcAttr{Setsid: true}
}
