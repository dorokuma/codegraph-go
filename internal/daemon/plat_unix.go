//go:build !windows

package daemon

import (
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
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

// The two helpers below moved out of spawn.go: they touch syscall.Stat_t and
// Linux-only /proc and cgroup paths, which do not exist on Windows, so they
// live behind this !windows build tag. plat_windows.go provides no-op stubs
// with the same signatures; Linux behaviour is byte-for-byte unchanged.

// resolveUserSystemdRuntimeDir validates that euid > 0 owns a mode-0700
// runtime directory with an AF_UNIX socket at systemd/private, runs inside
// 0::/user.slice/user-<euid>.slice/, and has the cgroup v2 "cpu" controller
// delegated to user@<euid>.service.
func resolveUserSystemdRuntimeDir(euid int) (string, bool) {
	if euid <= 0 {
		return "", false
	}
	uidStr := strconv.Itoa(euid)
	runtimeDir := filepath.Join(runUserDir, uidStr)
	if xdg := strings.TrimSpace(os.Getenv("XDG_RUNTIME_DIR")); xdg != "" {
		if !filepath.IsAbs(xdg) {
			return "", false
		}
		runtimeDir = filepath.Clean(xdg)
	}
	fi, err := os.Lstat(runtimeDir)
	if err != nil || !fi.IsDir() || fi.Mode().Perm()&0o077 != 0 {
		return "", false
	}
	if st, ok := fi.Sys().(*syscall.Stat_t); !ok || st.Uid != uint32(euid) {
		return "", false
	}
	if dfi, err := os.Lstat(filepath.Join(runtimeDir, "systemd")); err != nil || !dfi.IsDir() {
		return "", false
	}
	sfi, err := os.Lstat(filepath.Join(runtimeDir, "systemd", "private"))
	if err != nil || sfi.Mode()&os.ModeSocket == 0 {
		return "", false
	}
	if !userSliceDelegatedCPU(uidStr) {
		return "", false
	}
	return runtimeDir, true
}

// userSliceDelegatedCPU checks that /proc/self/cgroup places the caller under
// 0::/user.slice/user-<uid>.slice/ and that user@<uid>.service exposes "cpu"
// in cgroup.controllers so systemd-run --user --scope can enforce CPUQuota.
func userSliceDelegatedCPU(uidStr string) bool {
	cgRaw, err := os.ReadFile(procSelfCgroup)
	if err != nil {
		return false
	}
	wantPrefix := "0::/user.slice/user-" + uidStr + ".slice/"
	inUserSlice := false
	for _, line := range strings.Split(string(cgRaw), "\n") {
		if strings.HasPrefix(line, wantPrefix) {
			inUserSlice = true
			break
		}
	}
	if !inUserSlice {
		return false
	}
	ctrlPath := filepath.Join(sysFsCgroupRoot, "user.slice", "user-"+uidStr+".slice", "user@"+uidStr+".service", "cgroup.controllers")
	ctrlRaw, err := os.ReadFile(ctrlPath)
	if err != nil {
		return false
	}
	for _, c := range strings.Fields(string(ctrlRaw)) {
		if c == "cpu" {
			return true
		}
	}
	return false
}
