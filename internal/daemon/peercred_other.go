//go:build !linux

package daemon

import "net"

// verifyPeerUID is a no-op on platforms without Linux SO_PEERCRED; socket and
// parent-directory ownership checks in verifySocketForDial still guard Unix
// platforms.
func verifyPeerUID(net.Conn) error { return nil }
