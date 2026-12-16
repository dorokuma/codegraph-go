//go:build windows

package daemon

import (
	"errors"
	"os"
	"syscall"

	"golang.org/x/sys/windows"
)

const stillActive = 259 // STILL_ACTIVE from processthreadsapi.h

// killProcess terminates pid, matching the SIGTERM→SIGKILL shape of the unix
// path. Windows has no soft "ask nicely" signal for another process, so both
// modes terminate; hard exists only to keep the call sites identical.
func killProcess(pid int, hard bool) error {
	if pid <= 0 {
		return errors.New("killProcess: invalid pid")
	}
	h, err := windows.OpenProcess(windows.PROCESS_TERMINATE, false, uint32(pid))
	if err != nil {
		return err
	}
	defer windows.CloseHandle(h) //nolint:errcheck
	return windows.TerminateProcess(h, 1)
}

// IsProcessAlive reports whether pid exists and has not exited. A process we
// may not query (ACCESS_DENIED) counts as alive, mirroring the unix EPERM
// rule: never steal a lock on uncertainty.
func IsProcessAlive(pid int) bool {
	if pid <= 0 {
		return false
	}
	h, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION, false, uint32(pid))
	if err != nil {
		// ERROR_INVALID_PARAMETER is what an absent pid returns.
		if errors.Is(err, windows.ERROR_INVALID_PARAMETER) {
			return false
		}
		if errors.Is(err, windows.ERROR_ACCESS_DENIED) {
			return true
		}
		return true // conservative, same rule as unix
	}
	defer windows.CloseHandle(h) //nolint:errcheck
	var code uint32
	if err := windows.GetExitCodeProcess(h, &code); err != nil {
		return true
	}
	return code == stillActive
}

// openReadNoFollow opens path read-only. FILE_FLAG_OPEN_REPARSE_POINT is the
// Windows analogue of O_NOFOLLOW: a symlink or junction leaf opens as the link
// itself instead of being followed, so the caller's regular-file check
// refuses it (a followed link would otherwise reach outside the project).
func openReadNoFollow(path string) (*os.File, error) {
	p, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return nil, err
	}
	h, err := windows.CreateFile(p,
		windows.GENERIC_READ,
		windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE,
		nil,
		windows.OPEN_EXISTING,
		windows.FILE_ATTRIBUTE_NORMAL|windows.FILE_FLAG_OPEN_REPARSE_POINT,
		0)
	if err != nil {
		return nil, err
	}
	return os.NewFile(uintptr(h), path), nil
}

// openAppendCreateNoFollow opens path for append, creating it when missing,
// with the same reparse-point refusal as the read side.
func openAppendCreateNoFollow(path string, _ os.FileMode) (*os.File, error) {
	p, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return nil, err
	}
	h, err := windows.CreateFile(p,
		windows.GENERIC_READ|windows.FILE_APPEND_DATA,
		windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE,
		nil,
		windows.OPEN_ALWAYS,
		windows.FILE_ATTRIBUTE_NORMAL|windows.FILE_FLAG_OPEN_REPARSE_POINT,
		0)
	if err != nil {
		return nil, err
	}
	return os.NewFile(uintptr(h), path), nil
}

// detachedSysProcAttr: Windows spells "own session" as DETACHED_PROCESS (no
// console inherited from the client) plus a new process group.
func detachedSysProcAttr() *syscall.SysProcAttr {
	return &syscall.SysProcAttr{
		CreationFlags: windows.CREATE_NEW_PROCESS_GROUP | windows.DETACHED_PROCESS,
	}
}

// resolveUserSystemdRuntimeDir is unavailable on Windows: there is no
// systemd --user runtime directory and no cgroup v2 delegation, so the
// non-root CPU-quota spawn path is always refused and callers fall back to a
// plain spawn. Mirrors the ("", false) shape of the unix implementation.
func resolveUserSystemdRuntimeDir(euid int) (string, bool) {
	return "", false
}

// userSliceDelegatedCPU is always false on Windows (no cgroup v2); kept for
// call-site symmetry with the unix implementation.
func userSliceDelegatedCPU(uidStr string) bool {
	return false
}
