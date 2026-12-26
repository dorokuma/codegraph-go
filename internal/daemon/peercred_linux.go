//go:build linux

package daemon

import (
	"fmt"
	"net"

	"golang.org/x/sys/unix"
)

// peerUIDFn extracts the kernel peer UID from a connected socket. A var so
// unit tests can deterministically exercise UID-mismatch refusal without
// requiring a second OS user.
var peerUIDFn = peerUIDUnix

// peerUIDUnix extracts the kernel peer UID of a *net.UnixConn via SO_PEERCRED.
func peerUIDUnix(conn net.Conn) (uint32, bool) {
	u, ok := conn.(*net.UnixConn)
	if !ok {
		return 0, false
	}
	raw, err := u.SyscallConn()
	if err != nil {
		return 0, false
	}
	var uid uint32
	var opErr error
	if err := raw.Control(func(fd uintptr) {
		var cred *unix.Ucred
		cred, opErr = unix.GetsockoptUcred(int(fd), unix.SOL_SOCKET, unix.SO_PEERCRED)
		if opErr == nil {
			uid = cred.Uid
		}
	}); err != nil {
		return 0, false
	}
	if opErr != nil {
		return 0, false
	}
	return uid, true
}

// verifyPeerUID verifies via SO_PEERCRED that the remote daemon process on
// conn runs as the same effective UID as this client, before any handshake
// response or CODEGRAPH_MCP_TOKEN is trusted/sent.
func verifyPeerUID(conn net.Conn) error {
	uid, ok := peerUIDFn(conn)
	if !ok {
		return fmt.Errorf("cannot verify daemon peer credentials")
	}
	want := uint32(selfEUIDFn())
	if uid != want {
		return fmt.Errorf("daemon peer uid %d does not match current euid %d", uid, want)
	}
	return nil
}
