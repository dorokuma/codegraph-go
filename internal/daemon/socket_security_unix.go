//go:build !windows

package daemon

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"
)

// selfEUIDFn returns the effective UID of the current process. A var so tests
// running as root can deterministically exercise UID-mismatch refusal paths.
var selfEUIDFn = os.Geteuid

// fallbackSocketBaseDir chooses a user-private directory for fallback Unix
// sockets when <root>/.codegraph/daemon.sock is too long or unusable.
//
// Preference order:
//  1. $XDG_RUNTIME_DIR/codegraph-go when XDG_RUNTIME_DIR is an existing,
//     non-symlink directory owned by our euid with no group/other bits and
//     leaves enough room for "<16hex>.sock" within posixSocketPathLimit.
//  2. <os.TempDir()>/codegraph-go-<euid> when it fits posixSocketPathLimit.
//  3. /tmp/codegraph-go-<euid> as final short-path fallback.
func fallbackSocketBaseDir() string {
	const sampleSockName = "0123456789abcdef.sock"
	if xdg := strings.TrimSpace(os.Getenv("XDG_RUNTIME_DIR")); xdg != "" && filepath.IsAbs(xdg) {
		xdgClean := filepath.Clean(xdg)
		if verifyPrivateDir(xdgClean) == nil {
			cand := filepath.Join(xdgClean, "codegraph-go")
			if len(filepath.Join(cand, sampleSockName)) <= posixSocketPathLimit {
				return cand
			}
		}
	}
	sub := fmt.Sprintf("codegraph-go-%d", selfEUIDFn())
	cand := filepath.Join(os.TempDir(), sub)
	if len(filepath.Join(cand, sampleSockName)) <= posixSocketPathLimit {
		return cand
	}
	return filepath.Join("/tmp", sub)
}

// verifyPrivateDir validates via Lstat that dir exists, is a real non-symlink
// directory owned by the current effective UID, and grants no group/other
// permissions (Perm()&0o077 == 0).
func verifyPrivateDir(dir string) error {
	fi, err := os.Lstat(dir)
	if err != nil {
		return fmt.Errorf("lstat %s: %w", dir, err)
	}
	if fi.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("socket directory %s is a symlink", dir)
	}
	if !fi.IsDir() {
		return fmt.Errorf("socket directory %s is not a directory", dir)
	}
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok {
		return fmt.Errorf("cannot verify ownership of %s", dir)
	}
	wantUID := uint32(selfEUIDFn())
	if st.Uid != wantUID {
		return fmt.Errorf("socket directory %s owned by uid %d, want %d", dir, st.Uid, wantUID)
	}
	if perm := fi.Mode().Perm(); perm&0o077 != 0 {
		return fmt.Errorf("socket directory %s permissions %#o allow group/other access", dir, perm)
	}
	return nil
}

// ensurePrivateSocketDir creates dir with mode 0700 (under 0077 umask) if
// missing, then strictly validates it via verifyPrivateDir. Fails closed if an
// attacker pre-created dir as a symlink, wrong owner, or over-permissive mode.
func ensurePrivateSocketDir(dir string) error {
	_, err := os.Lstat(dir)
	if os.IsNotExist(err) {
		umaskMu.Lock()
		oldMask := syscall.Umask(0o077)
		mkErr := os.Mkdir(dir, 0o700)
		syscall.Umask(oldMask)
		umaskMu.Unlock()
		if mkErr != nil && !os.IsExist(mkErr) {
			return fmt.Errorf("create private socket dir %s: %w", dir, mkErr)
		}
	} else if err != nil {
		return fmt.Errorf("lstat %s: %w", dir, err)
	}
	return verifyPrivateDir(dir)
}

// verifyCodeGraphSocketDir checks an in-project .codegraph directory before
// dialing daemon.sock: must be a real non-symlink directory owned by our euid
// and not group/other writable.
func verifyCodeGraphSocketDir(dir string) error {
	fi, err := os.Lstat(dir)
	if err != nil {
		return fmt.Errorf("lstat %s: %w", dir, err)
	}
	if fi.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("socket directory %s is a symlink", dir)
	}
	if !fi.IsDir() {
		return fmt.Errorf("socket directory %s is not a directory", dir)
	}
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok {
		return fmt.Errorf("cannot verify ownership of %s", dir)
	}
	wantUID := uint32(selfEUIDFn())
	if st.Uid != wantUID {
		return fmt.Errorf("socket directory %s owned by uid %d, want %d", dir, st.Uid, wantUID)
	}
	if perm := fi.Mode().Perm(); perm&0o022 != 0 {
		return fmt.Errorf("socket directory %s permissions %#o allow group/other write", dir, perm)
	}
	return nil
}

// verifySocketForDial validates both the socket inode and its parent directory
// via Lstat before dialing:
//   - socketPath must exist, not be a symlink, be a Unix socket, and be owned
//     by our euid.
//   - Parent directory must not be a symlink and must be owned by our euid;
//     for non-.codegraph (fallback) directories it must also satisfy
//     Perm()&0o077 == 0 (strict 0700).
func verifySocketForDial(socketPath string) error {
	parent := filepath.Dir(socketPath)
	if filepath.Base(parent) == ".codegraph" {
		if err := verifyCodeGraphSocketDir(parent); err != nil {
			return err
		}
	} else {
		if err := verifyPrivateDir(parent); err != nil {
			return err
		}
	}
	fi, err := os.Lstat(socketPath)
	if err != nil {
		return err
	}
	if fi.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("socket path %s is a symlink", socketPath)
	}
	if fi.Mode()&os.ModeSocket == 0 {
		return fmt.Errorf("socket path %s is not a unix socket", socketPath)
	}
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok {
		return fmt.Errorf("cannot verify ownership of socket %s", socketPath)
	}
	wantUID := uint32(selfEUIDFn())
	if st.Uid != wantUID {
		return fmt.Errorf("socket %s owned by uid %d, want %d", socketPath, st.Uid, wantUID)
	}
	return nil
}
