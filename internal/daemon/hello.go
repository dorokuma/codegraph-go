package daemon

import (
	"bufio"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"os"
	"time"
)

// Hello is the one-shot line the daemon emits on every new connection.
type Hello struct {
	Codegraph  string `json:"codegraph"`
	PID        int    `json:"pid"`
	SocketPath string `json:"socketPath"`
	Protocol   int    `json:"protocol"`
}

// ClientHello is the optional reverse handshake from proxy → daemon.
type ClientHello struct {
	CodegraphClient int  `json:"codegraph_client"`
	PID             int  `json:"pid"`
	HostPID         *int `json:"hostPid"`
	// Token carries the optional socket-auth token (audit high): when the
	// daemon has CODEGRAPH_MCP_TOKEN set, a session without the matching
	// token is dropped before it can issue any tool call. Never logged.
	Token string `json:"token,omitempty"`
}

const (
	maxHelloLineBytes  = 4096
	clientHelloTimeout = 3 * time.Second
	handshakeProtocol  = 1
)

// WriteHello sends the daemon hello line.
func WriteHello(w io.Writer, socketPath string) error {
	h := Hello{
		Codegraph:  PackageVersion,
		PID:        os.Getpid(),
		SocketPath: socketPath,
		Protocol:   handshakeProtocol,
	}
	b, err := json.Marshal(h)
	if err != nil {
		return err
	}
	_, err = w.Write(append(b, '\n'))
	return err
}

// ReadHello reads one NDJSON line and parses it as Hello.
func ReadHello(r *bufio.Reader) (Hello, error) {
	line, err := readLineLimited(r, maxHelloLineBytes)
	if err != nil {
		return Hello{}, err
	}
	var h Hello
	if err := json.Unmarshal(line, &h); err != nil {
		return Hello{}, fmt.Errorf("bad daemon hello: %w", err)
	}
	if h.Codegraph == "" || h.Protocol != handshakeProtocol {
		return Hello{}, fmt.Errorf("unsupported daemon hello")
	}
	return h, nil
}

// WriteClientHello sends the optional proxy identity line.
func WriteClientHello(w io.Writer) error {
	ch := ClientHello{
		CodegraphClient: 1,
		PID:             os.Getpid(),
	}
	if tok := MCPToken(); tok != "" {
		ch.Token = tok
	}
	b, err := json.Marshal(ch)
	if err != nil {
		return err
	}
	_, err = w.Write(append(b, '\n'))
	return err
}

// constantTimeTokenEqual compares two socket tokens without leaking content
// through timing. Both sides are hashed first so even the length comparison
// is constant-time over fixed-size digests.
func constantTimeTokenEqual(a, b string) bool {
	ha := sha256.Sum256([]byte(a))
	hb := sha256.Sum256([]byte(b))
	return subtle.ConstantTimeCompare(ha[:], hb[:]) == 1
}

// TryReadClientHello waits briefly (via conn read deadline) for a client-hello.
// Non-hello first lines are returned as leftover so the MCP session can
// consume them. The handshake deadline is always cleared before returning,
// so no positive read deadline survives into the session. lineSeen reports
// whether ANY first line arrived — it is what separates a connection that
// never spoke (read timeout / EOF / read error, lineSeen=false) from one
// that sent a valid legacy-protocol first line that merely is not a hello
// (lineSeen=true, ok=false, leftover holds the replayed bytes). Callers
// must not treat the two the same: only the legacy path may proceed, the
// silent connection must be dropped.
func TryReadClientHello(conn net.Conn, r *bufio.Reader) (peers ClientHello, leftover []byte, lineSeen bool, ok bool) {
	_ = conn.SetReadDeadline(time.Now().Add(clientHelloTimeout))
	defer conn.SetReadDeadline(time.Time{}) // clear

	line, err := readLineFrameLimited(r, maxHelloLineBytes)
	if err != nil {
		return ClientHello{}, nil, false, false
	}
	var chlo ClientHello
	if err := json.Unmarshal(line, &chlo); err != nil || chlo.CodegraphClient != 1 {
		left := append(append([]byte{}, line...), '\n')
		return ClientHello{}, left, true, false
	}
	return chlo, nil, true, true
}

// readLineLimited reads one newline-terminated line bounded at max bytes,
// with baseline bufio.Reader.ReadLine semantics: a non-empty fragment at EOF
// (or any read error) is still returned as a valid line — ReadLine clears the
// error whenever len(line) > 0. This is the proxy-side contract used by
// ReadHello: a well-formed daemon hello whose trailing newline is missing
// because the connection closed early still parses, so version mismatches
// keep surfacing as version errors rather than plain read errors. The
// server-side inbound handshake must NOT use this — see readLineFrameLimited.
func readLineLimited(r *bufio.Reader, max int) ([]byte, error) {
	var buf []byte
	for {
		part, isPrefix, err := r.ReadLine()
		if err != nil {
			return nil, err
		}
		buf = append(buf, part...)
		if len(buf) > max {
			return nil, fmt.Errorf("hello line too long")
		}
		if !isPrefix {
			return buf, nil
		}
	}
}

// readLineFrameLimited reads one strictly newline-delimited frame, bounded at
// max bytes. It is built on ReadSlice('\n') — NOT ReadLine — because
// ReadLine swallows the underlying read error whenever it returns a non-empty
// fragment (bufio.Reader.ReadLine clears err for len(line) > 0): a peer that
// writes half a line without a newline and then goes silent would pass the
// handshake as a SUCCESS once the read deadline fires, and the truncated
// fragment would be replayed as if it were a complete first line. Here any
// read error (timeout, EOF, reset) or an over-limit fragment without its
// terminating newline is a hard failure — only a frame that actually ends
// with '\n' returns nil error. Line endings are normalized exactly like
// ReadLine (a trailing "\r\n" or "\n" is stripped) so the parsed payload is
// byte-identical to the pre-fix behavior for every complete line. Used only
// by the server-side inbound handshake (TryReadClientHello); the proxy side
// keeps baseline ReadLine semantics via readLineLimited.
func readLineFrameLimited(r *bufio.Reader, max int) ([]byte, error) {
	var buf []byte
	for {
		part, err := r.ReadSlice('\n')
		buf = append(buf, part...)
		if err == bufio.ErrBufferFull {
			// Fragment without a newline so far: keep accumulating, but the
			// same length bound applies (ErrBufferFull is not a success).
			if len(buf) > max {
				return nil, fmt.Errorf("hello line too long")
			}
			continue
		}
		if err != nil {
			// Timeout/EOF/reset — including with a non-empty newline-less
			// fragment in hand: NOT a complete first line, hard failure.
			return nil, err
		}
		// err == nil: the frame ends with '\n'. Strip it (plus a preceding
		// '\r') exactly like ReadLine would, without copying — buf is ours.
		line := buf[:len(buf)-1]
		if len(line) > 0 && line[len(line)-1] == '\r' {
			line = line[:len(line)-1]
		}
		// The bound applies to the payload without the terminator, matching
		// the pre-fix ReadLine accounting exactly.
		if len(line) > max {
			return nil, fmt.Errorf("hello line too long")
		}
		return line, nil
	}
}
