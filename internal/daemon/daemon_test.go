package daemon

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// Two clients attach to one daemon; both see the same hello pid (single writer).
func TestDaemonTwoClientsSamePID(t *testing.T) {
	requireUnixDaemon(t)
	root := t.TempDir()
	if err := os.MkdirAll(CodeGraphDir(root), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv(EnvIdleTimeoutMS, "2000")

	res, err := TryAcquireLock(root)
	if err != nil || res.Kind != "acquired" {
		t.Fatalf("lock: %+v err=%v", res, err)
	}
	defer os.Remove(res.PidPath)

	var sessions atomic.Int32
	handler := func(ctx context.Context, rwc io.ReadWriteCloser) error {
		sessions.Add(1)
		// Echo lines until EOF — stands in for an MCP session.
		br := bufio.NewReader(rwc)
		for {
			line, err := br.ReadBytes('\n')
			if len(line) > 0 {
				if _, werr := rwc.Write(line); werr != nil {
					return werr
				}
			}
			if err != nil {
				return nil
			}
		}
	}

	d := New(root, handler)
	if err := d.Start(); err != nil {
		t.Fatal(err)
	}
	defer d.Stop("test end")

	// Connect two clients, verify hello pid matches daemon.
	wantPID := os.Getpid()
	var wg sync.WaitGroup
	errs := make(chan error, 2)
	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			conn, br, hello, res := ConnectHello(d.SocketPath())
			if res.Outcome != "proxied" {
				errs <- fmt.Errorf("connect: %+v", res)
				return
			}
			defer conn.Close()
			if hello.PID != wantPID {
				errs <- fmt.Errorf("hello pid %d want %d", hello.PID, wantPID)
				return
			}
			if hello.Codegraph != PackageVersion {
				errs <- fmt.Errorf("version %q", hello.Codegraph)
				return
			}
			_ = WriteClientHello(conn)
			// Send a ping line and expect echo.
			if _, err := conn.Write([]byte("ping\n")); err != nil {
				errs <- err
				return
			}
			_ = conn.SetReadDeadline(time.Now().Add(2 * time.Second))
			line, err := br.ReadString('\n')
			if err != nil {
				errs <- err
				return
			}
			if line != "ping\n" {
				errs <- fmt.Errorf("echo %q", line)
			}
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatal(err)
		}
	}
	if sessions.Load() != 2 {
		t.Fatalf("sessions=%d want 2", sessions.Load())
	}
}

// Competing lock holders: only one acquires; the other sees taken.
func TestTwoWritersLockArbitration(t *testing.T) {
	root := t.TempDir()
	_ = os.MkdirAll(CodeGraphDir(root), 0o755)

	a, err := TryAcquireLock(root)
	if err != nil || a.Kind != "acquired" {
		t.Fatalf("a: %+v %v", a, err)
	}
	defer os.Remove(a.PidPath)

	// Simulate second process by just calling again (same pid is fine for "taken").
	b, err := TryAcquireLock(root)
	if err != nil {
		t.Fatal(err)
	}
	if b.Kind != "taken" {
		t.Fatalf("second writer got %q — would double-write", b.Kind)
	}
}

func TestDaemonIdleExit(t *testing.T) {
	requireUnixDaemon(t)
	root := t.TempDir()
	_ = os.MkdirAll(CodeGraphDir(root), 0o755)
	t.Setenv(EnvIdleTimeoutMS, "150")

	res, err := TryAcquireLock(root)
	if err != nil || res.Kind != "acquired" {
		t.Fatal(res, err)
	}
	// Don't remove pidpath ourselves — idle stop should clean it.

	handler := func(ctx context.Context, rwc io.ReadWriteCloser) error {
		<-ctx.Done()
		return nil
	}
	d := New(root, handler)
	// Rebuild idle from env after Setenv
	d.idleAfter = IdleTimeout()
	if err := d.Start(); err != nil {
		t.Fatal(err)
	}

	done := make(chan struct{})
	go func() {
		d.Wait()
		close(done)
	}()

	select {
	case <-done:
		// ok
	case <-time.After(3 * time.Second):
		d.Stop("test timeout")
		t.Fatal("daemon did not idle-exit")
	}

	// Lockfile should be gone after idle cleanup.
	if _, err := os.Stat(PidPath(root)); !os.IsNotExist(err) {
		t.Fatalf("lockfile still present: %v", err)
	}
	// Socket gone too
	if d.SocketPath() != "" {
		if _, err := os.Stat(d.SocketPath()); !os.IsNotExist(err) {
			t.Fatalf("socket still present")
		}
	}
}

// TestRunAsDaemonOnReadyFailureStopsAndReleasesLock (L4): a failing onReady
// (the daemon-mode equivalent of "DB cannot be opened") must END the daemon
// lifecycle instead of keeping a DB-less zombie alive. Afterwards the pidfile
// (daemon lock) and the socket must be gone, the lock must be re-acquirable
// (clients can fall back to direct / spawn a fresh daemon), and the error
// must reach the RunAsDaemon caller so the process exits non-zero.
func TestRunAsDaemonOnReadyFailureStopsAndReleasesLock(t *testing.T) {
	requireUnixDaemon(t)
	root := t.TempDir()
	if err := os.MkdirAll(CodeGraphDir(root), 0o755); err != nil {
		t.Fatal(err)
	}
	onReadyErr := errors.New("open database: injected failure")

	handler := func(ctx context.Context, rwc io.ReadWriteCloser) error { return nil }
	err := RunAsDaemon(root, handler, func() error { return onReadyErr })
	if err == nil {
		t.Fatal("RunAsDaemon must return the onReady error")
	}
	if !errors.Is(err, onReadyErr) {
		t.Fatalf("returned error %v does not wrap onReady error", err)
	}
	// Lock released: pidfile removed by Stop's cleanupArtifacts.
	if _, serr := os.Stat(PidPath(root)); !os.IsNotExist(serr) {
		t.Fatalf("pidfile still present after onReady failure: %v", serr)
	}
	// Socket removed: no client can attach to a DB-less daemon. Check every
	// candidate path — Start binds the first bindable candidate (preferred
	// in-project path, or the tmpdir fallback when that path is too long /
	// unusable, see SocketCandidates), so the preferred path alone could miss
	// the socket actually bound.
	for _, sock := range SocketCandidates(root) {
		if _, serr := os.Stat(sock); !os.IsNotExist(serr) {
			t.Fatalf("socket still present after onReady failure: %s: %v", sock, serr)
		}
	}
	// The lock is re-acquirable — direct-mode fallback / fresh spawn works.
	res, aerr := TryAcquireLock(root)
	if aerr != nil || res.Kind != "acquired" {
		t.Fatalf("lock not re-acquirable after onReady failure: %+v err=%v", res, aerr)
	}
	_ = os.Remove(res.PidPath)
}

func TestHelloVersionMismatch(t *testing.T) {
	// Stand up a fake listener that speaks a wrong version.
	dir := t.TempDir()
	if err := os.Chmod(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	sock := filepath.Join(dir, "t.sock")
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	go func() {
		c, err := ln.Accept()
		if err != nil {
			return
		}
		defer c.Close()
		_, _ = c.Write([]byte(`{"codegraph":"9.9.9","pid":1,"socketPath":"x","protocol":1}` + "\n"))
		time.Sleep(200 * time.Millisecond)
	}()

	_, _, _, res := ConnectHello(sock)
	if res.Outcome != "fallback-needed" {
		t.Fatalf("want fallback on mismatch, got %+v", res)
	}
}

// TestDaemonExitsWhenWorkdirRemoved is the regression for the stale narrow
// daemon: a session narrowed into a .wt/<repo>/<branch> worktree keeps
// serving that path, and when the dispatched agent deletes the worktree the
// daemon used to sit there holding the DB flock, the pidfile and the socket
// until the (five-minute) idle timeout — wasting the lock and blocking a
// fresh spawn under a recreated path. The workdir liveness watch must end it
// at the next tick, but never in the middle of a live session.
func TestDaemonExitsWhenWorkdirRemoved(t *testing.T) {
	requireUnixDaemon(t)
	oldInterval := rootLivenessInterval
	rootLivenessInterval = 20 * time.Millisecond
	t.Cleanup(func() { rootLivenessInterval = oldInterval })

	start := func(root string) *Daemon {
		t.Helper()
		if err := os.MkdirAll(CodeGraphDir(root), 0o755); err != nil {
			t.Fatal(err)
		}
		// Idle exit must not be what ends this daemon — long timeout, so only
		// the workdir watch can fire.
		t.Setenv(EnvIdleTimeoutMS, "3600000")
		handler := func(ctx context.Context, rwc io.ReadWriteCloser) error {
			<-ctx.Done()
			return nil
		}
		d := New(root, handler)
		d.idleAfter = IdleTimeout()
		if err := d.Start(); err != nil {
			t.Fatal(err)
		}
		return d
	}
	exitedWithin := func(d *Daemon, within time.Duration) bool {
		t.Helper()
		done := make(chan struct{})
		go func() { d.Wait(); close(done) }()
		select {
		case <-done:
			return true
		case <-time.After(within):
			return false
		}
	}

	// (a) workdir removed, no session → the daemon stops by itself.
	root := t.TempDir()
	d := start(root)
	select {
	case <-d.ctx.Done():
		d.Stop("test cleanup")
		t.Fatal("daemon exited while its workdir still existed")
	case <-time.After(200 * time.Millisecond): // several ticks, still alive
	}
	if err := os.RemoveAll(root); err != nil {
		t.Fatal(err)
	}
	if !exitedWithin(d, 5*time.Second) {
		d.Stop("test cleanup")
		t.Fatal("daemon did not exit after its workdir was removed")
	}
	if !d.stopping.Load() {
		t.Fatal("daemon must be marked stopping once the workdir is gone")
	}

	// (b) the same, but with a live session at the moment the workdir goes:
	// the session is never cut, the daemon leaves when the session does.
	root2 := t.TempDir()
	d2 := start(root2)
	client, served := net.Pipe()
	defer client.Close()
	d2.addClient(served)
	if err := os.RemoveAll(root2); err != nil {
		t.Fatal(err)
	}
	if exitedWithin(d2, 300*time.Millisecond) {
		served.Close()
		t.Fatal("daemon cut an in-flight session when its workdir vanished")
	}
	// The session ends the normal way (serveConn's defer): only then is the
	// daemon allowed to leave.
	d2.dropClient(served)
	served.Close()
	if !exitedWithin(d2, 5*time.Second) {
		d2.Stop("test cleanup")
		t.Fatal("daemon did not exit after the last session ended and the workdir was gone")
	}
}

// TestDaemonStopIfIdleDoesNotCutInFlightOrHandshakingSession is the
// concurrency regression for the accept→register race: a connection that
// has been Accept()ed but has not completed ClientHello (the handshake
// window before addClient) used to be invisible to ClientCount, so a
// "clients==0" idle/workdir stop could cut the listener out from under
// it. With the in-flight counter, stopIfIdle must refuse while the
// handshake is parked, must refuse while a session is live, and must
// succeed cleanly once everything has drained.
func TestDaemonStopIfIdleDoesNotCutInFlightOrHandshakingSession(t *testing.T) {
	requireUnixDaemon(t)
	root := t.TempDir()
	if err := os.MkdirAll(CodeGraphDir(root), 0o755); err != nil {
		t.Fatal(err)
	}
	// Idle exit must not be what ends this daemon — long timeout, so only
	// explicit stopIfIdle calls decide.
	t.Setenv(EnvIdleTimeoutMS, "3600000")

	var sessions atomic.Int32
	sessionStarted := make(chan struct{}, 8)
	sessionRelease := make(chan struct{})
	handler := func(ctx context.Context, rwc io.ReadWriteCloser) error {
		sessions.Add(1)
		sessionStarted <- struct{}{}
		select {
		case <-sessionRelease:
		case <-ctx.Done():
		}
		return nil
	}

	d := New(root, handler)
	d.idleAfter = IdleTimeout()
	res, err := TryAcquireLock(root)
	if err != nil || res.Kind != "acquired" {
		t.Fatalf("lock: %+v err=%v", res, err)
	}
	defer os.Remove(res.PidPath)
	if err := d.Start(); err != nil {
		t.Fatal(err)
	}

	// --- Phase 1: a connection parked INSIDE the handshake window ---
	// (accepted by the kernel backlog / serveConn between Accept and
	// addClient). It never sends ClientHello, so it stays in-flight
	// without ever registering as a client. To make the window
	// deterministic we check the internal counter rather than racing
	// Accept scheduling.
	raw, err := net.Dial("unix", d.SocketPath())
	if err != nil {
		t.Fatal(err)
	}
	defer raw.Close()
	// Read the server hello so we know serveConn is running and the conn
	// has been counted in-flight.
	br := bufio.NewReader(raw)
	if _, err := br.ReadBytes('\n'); err != nil {
		t.Fatalf("server hello: %v", err)
	}
	// Spin briefly until the accept loop's counter lands (the hello was
	// written AFTER inFlight++, but give the scheduler a beat anyway).
	deadline := time.Now().Add(2 * time.Second)
	for {
		d.mu.Lock()
		n := d.inFlight
		d.mu.Unlock()
		if n > 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("accepted connection never entered the in-flight window")
		}
		time.Sleep(5 * time.Millisecond)
	}
	// The connection is in-flight but NOT a client: stopIfIdle must
	// refuse instead of cutting it.
	if d.stopIfIdle("test: should refuse") {
		t.Fatal("stopIfIdle cut a connection still in the handshake window")
	}
	if d.stopping.Load() {
		t.Fatal("daemon must not be marked stopping while a conn is in-flight")
	}
	// The handshake completes now: the parked conn sends ClientHello and
	// becomes a real session.
	if err := WriteClientHello(raw); err != nil {
		t.Fatal(err)
	}
	<-sessionStarted
	// Now registered: stopIfIdle still refuses (a live session).
	if d.stopIfIdle("test: should refuse") {
		t.Fatal("stopIfIdle cut a live session")
	}
	// --- Phase 2: a second concurrent connection also survives ---
	raw2, err := net.Dial("unix", d.SocketPath())
	if err != nil {
		t.Fatal(err)
	}
	defer raw2.Close()
	br2 := bufio.NewReader(raw2)
	if _, err := br2.ReadBytes('\n'); err != nil {
		t.Fatalf("server hello (conn2): %v", err)
	}
	if err := WriteClientHello(raw2); err != nil {
		t.Fatal(err)
	}
	<-sessionStarted
	if d.stopIfIdle("test: should refuse") {
		t.Fatal("stopIfIdle cut concurrent live sessions")
	}
	if sessions.Load() != 2 {
		t.Fatalf("sessions=%d want 2", sessions.Load())
	}

	// --- Phase 3: sessions end; the NEXT stopIfIdle wins cleanly ---
	close(sessionRelease)
	raw.Close()
	raw2.Close()
	deadline = time.Now().Add(2 * time.Second)
	for {
		d.mu.Lock()
		idle := d.clients == 0 && d.inFlight == 0
		d.mu.Unlock()
		if idle {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("sessions never drained")
		}
		time.Sleep(5 * time.Millisecond)
	}
	if !d.stopIfIdle("test: drained") {
		t.Fatal("stopIfIdle refused after all sessions drained")
	}
	if !d.stopping.Load() {
		t.Fatal("daemon must be marked stopping after a successful stopIfIdle")
	}
	// Wait completes (stopIfIdle ran the full shutdown: listener closed,
	// conns drained, artifacts removed).
	done := make(chan struct{})
	go func() { d.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("daemon did not finish shutdown after stopIfIdle")
	}
	// A fresh dial must fail — the listener is gone, not half-stopped.
	if c, err := net.Dial("unix", d.SocketPath()); err == nil {
		c.Close()
		t.Fatal("listener still accepting after stopIfIdle")
	}
	// And a duplicate Stop is a no-op, not a double-close panic.
	d.Stop("test cleanup")
}

// deadlineRecorder wraps a net.Conn and records every deadline a transport
// tries to install, split by phase (handshake vs session). All three
// Set*Deadline variants are intercepted; a positive SetDeadline counts as
// both a read and a write deadline. Positive applications are counted per
// phase, AND the CURRENT deadline state is tracked — zero-time applications
// (deadline clears) are no longer ignored, so a positive deadline that
// survives into the session because its clear was dropped is observable
// (a regression the count-only version of this recorder could not catch).
// net.Conn exposes no deadline getter, so the only way to observe the
// deadline policy serveConn's production path actually applies is through
// a recording conn.
type deadlineRecorder struct {
	net.Conn
	mu     sync.Mutex
	phase  int // 0 = handshake (before the handler starts), 1 = session
	reads  [2]int
	writes [2]int
	// Positive deadline applications per phase.
	readDL  [2]int
	writeDL [2]int
	// Current deadline state: true while a positive deadline is installed
	// and not yet cleared. Read deadlines never change during the session
	// (session reads install none), so a snapshot at handler entry is
	// stable for the whole session; write deadlines are set and cleared
	// around each write, so after serveConn returns curWritePos reflects
	// the state at handler exit.
	curReadPos  bool
	curWritePos bool
}

func (r *deadlineRecorder) advance() {
	r.mu.Lock()
	r.phase = 1
	r.mu.Unlock()
}
func (r *deadlineRecorder) Read(p []byte) (int, error) {
	r.mu.Lock()
	r.reads[r.phase]++
	r.mu.Unlock()
	return r.Conn.Read(p)
}
func (r *deadlineRecorder) Write(p []byte) (int, error) {
	r.mu.Lock()
	r.writes[r.phase]++
	r.mu.Unlock()
	return r.Conn.Write(p)
}
func (r *deadlineRecorder) record(t time.Time, read bool) {
	r.mu.Lock()
	pos := !t.IsZero()
	if read {
		r.curReadPos = pos
		if pos {
			r.readDL[r.phase]++
		}
	} else {
		r.curWritePos = pos
		if pos {
			r.writeDL[r.phase]++
		}
	}
	r.mu.Unlock()
}
func (r *deadlineRecorder) SetDeadline(t time.Time) error {
	r.record(t, true)
	r.record(t, false)
	return r.Conn.SetDeadline(t)
}
func (r *deadlineRecorder) SetReadDeadline(t time.Time) error {
	r.record(t, true)
	return r.Conn.SetReadDeadline(t)
}
func (r *deadlineRecorder) SetWriteDeadline(t time.Time) error {
	r.record(t, false)
	return r.Conn.SetWriteDeadline(t)
}

// curReadPositive reports whether a positive read deadline is currently
// installed (i.e. was set and never cleared).
func (r *deadlineRecorder) curReadPositive() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.curReadPos
}
func (r *deadlineRecorder) stats() (reads, writes, readDL, writeDL [2]int, curWritePos bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.reads, r.writes, r.readDL, r.writeDL, r.curWritePos
}

// TestServeConnSessionDeadlinePolicy is the mechanism-level regression for
// the 30-minute session idle disconnect, driven through the REAL serveConn
// production path: the deadline recorder wraps the server end of a
// net.Pipe and is passed into serveConn itself (the same production entry
// acceptLoop uses), so no constructor fixture can drift from production.
// The test client completes the hello handshake, exchanges one echo round
// trip, then disconnects. Assertions, split by handshake vs session phase:
//
//   - handshake: a positive READ deadline must be observed (the 3s
//     handshake window — unchanged protection), and it must be cleared
//     before the session (TryReadClientHello's clearing defer).
//   - session reads: ZERO positive read deadlines — waiting quietly for
//     the next request must never be able to cut a silent-but-alive
//     client. On the pre-fix code this fails deterministically (session
//     Read armed a positive read deadline on every read).
//   - session writes: at least one positive WRITE deadline — the
//     progress deadline that keeps a non-draining client from wedging the
//     write path forever.
func TestServeConnSessionDeadlinePolicy(t *testing.T) {
	srv, cli := net.Pipe()
	defer cli.Close()
	rec := &deadlineRecorder{Conn: srv}

	// Drive the real production entry with no listener: New() provides the
	// handler/dispatch, wg.Add mirrors acceptLoop's accounting, and the
	// idle timer is disabled so finishConn never arms anything. The
	// recorder's phase flips at HANDLER ENTRY (not after the first echo):
	// everything before it — including TryReadClientHello's set-and-clear
	// of the handshake read deadline — is the handshake phase, so the
	// snapshot taken here proves the handshake deadline was cleared BEFORE
	// the session started (session reads never install a deadline, so a
	// positive curReadPos at entry can only be a surviving handshake
	// deadline whose clear was dropped — the exact regression the
	// count-only recorder could not catch).
	var readPosAtHandlerEntry atomic.Bool
	d := New("", func(ctx context.Context, rwc io.ReadWriteCloser) error {
		readPosAtHandlerEntry.Store(rec.curReadPositive())
		rec.advance()
		br := bufio.NewReader(rwc)
		for {
			line, err := br.ReadBytes('\n')
			if len(line) > 0 {
				if _, werr := rwc.Write(line); werr != nil {
					return werr
				}
			}
			if err != nil {
				return nil
			}
		}
	})
	d.idleAfter = 0
	d.wg.Add(1)
	done := make(chan struct{})
	go func() {
		d.serveConn(rec)
		close(done)
	}()

	// --- handshake phase ---
	br := bufio.NewReader(cli)
	if _, err := br.ReadBytes('\n'); err != nil { // server hello line
		t.Fatalf("server hello: %v", err)
	}
	if err := WriteClientHello(cli); err != nil {
		t.Fatal(err)
	}
	// Let the handshake land inside serveConn (it must finish
	// TryReadClientHello before reading the echo line — ordering guaranteed
	// by the pipe: the echo below cannot complete otherwise).
	if _, err := cli.Write([]byte("ping\n")); err != nil {
		t.Fatal(err)
	}
	line, err := br.ReadBytes('\n')
	if err != nil || string(line) != "ping\n" {
		t.Fatalf("echo: line=%q err=%v", line, err)
	}

	// --- session phase: one more read+write round trip on this conn ---
	if _, err := cli.Write([]byte("pong\n")); err != nil {
		t.Fatal(err)
	}
	line, err = br.ReadBytes('\n')
	if err != nil || string(line) != "pong\n" {
		t.Fatalf("echo 2: line=%q err=%v", line, err)
	}

	// Close the client; the handler sees EOF and serveConn returns.
	_ = cli.Close()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("serveConn did not return after client EOF")
	}

	reads, writes, readDL, writeDL, curWritePos := rec.stats()
	if reads[0]+reads[1] == 0 || writes[0]+writes[1] == 0 {
		t.Fatalf("recorder never exercised (reads=%v writes=%v) — test is vacuous", reads, writes)
	}
	// Handshake protection must still be there (positive read deadline
	// during the handshake window).
	if readDL[0] == 0 {
		t.Fatal("no positive read deadline observed during the handshake — the 3s handshake protection regressed")
	}
	// ...and it must have been CLEARED before the session started: a
	// positive read deadline at handler entry can only be the handshake
	// deadline surviving past its clear (session reads install none), so
	// the connection would be cut 3s in regardless of traffic.
	if readPosAtHandlerEntry.Load() {
		t.Fatal("positive READ deadline still installed at handler entry — the handshake deadline was never cleared and cuts the session 3s in")
	}
	// THE regression: no positive read deadline may be armed once the
	// session phase started (pre-fix code armed one per read — deterministic
	// failure there).
	if readDL[1] != 0 {
		t.Fatalf("session phase applied %d positive READ deadlines — a silent-but-alive client can be cut again", readDL[1])
	}
	// Writes must carry a progress deadline during the session (backpressure
	// protection against a non-draining client).
	if writeDL[1] == 0 {
		t.Fatal("no positive write deadline observed during the session — a non-draining client can wedge the write path forever")
	}
	// ...and it must have been CLEARED after each write: serveConn has
	// returned here (the handler exited on EOF), so a still-positive write
	// deadline means the post-write clear never ran and the leftover
	// deadline would surface as a spurious failure on the next write.
	if curWritePos {
		t.Fatal("positive WRITE deadline still installed after the last write — the post-write clear regressed, the next write can fail spuriously")
	}
}

// TestDaemonSilentConnNeverRegisters is the regression for the
// handshake-window slot leak: a connection that accepts the daemon hello
// but NEVER speaks a first line used to pass TryReadClientHello with
// (ok=false, leftover=nil) and — in the default no-token mode — was
// registered as a session anyway. With no session idle deadline left to
// reap it, such an empty connection would occupy a session slot forever
// and block the daemon's idle exit. The fix drops it before registration.
// Three deterministic shapes of "no COMPLETE first line" are covered, all
// ending in lineSeen=false inside TryReadClientHello:
//
//   - eof-before-timeout: the peer disconnects immediately — the first
//     read in the handshake fails with EOF at once (no timer needed).
//   - silent-until-timeout: the peer stays connected but silent — the
//     real 3s handshake read deadline fires.
//   - fragment-until-timeout: the peer writes HALF a line without a
//     newline and then stays connected and silent — the read deadline
//     fires with a newline-less fragment in hand. This is the shape the
//     ReadLine-based handshake mis-accepted: ReadLine swallows the
//     underlying error for non-empty fragments, so the fragment used to
//     count as a first line (lineSeen=true, occupying a session slot and
//     potentially being replayed truncated). The newline-framed reader
//     treats it as a failed handshake.
//
// In all cases: clients stays 0 throughout, the handler is never entered
// (counted exactly, not sampled), inFlight returns to 0 without ever
// having counted a session, and afterwards the daemon considers itself
// fully idle (stopIfIdle succeeds). On the pre-fix code the silent shapes
// fail deterministically: the connection registered as a session and
// stayed stuck forever.
func TestDaemonSilentConnNeverRegisters(t *testing.T) {
	requireUnixDaemon(t)
	// Socket token auth must not interfere: the silent-drop precedes token
	// auth, and an ambient CODEGRAPH_MCP_TOKEN would otherwise mask an
	// accidental registration regression with a token rejection.
	t.Setenv(EnvMCPToken, "")
	run := func(t *testing.T, mode string) {
		t.Helper()
		root := t.TempDir()
		if err := os.MkdirAll(CodeGraphDir(root), 0o755); err != nil {
			t.Fatal(err)
		}
		t.Setenv(EnvIdleTimeoutMS, "3600000") // process idle exit must not interfere

		res, err := TryAcquireLock(root)
		if err != nil || res.Kind != "acquired" {
			t.Fatalf("lock: %+v err=%v", res, err)
		}
		defer os.Remove(res.PidPath)

		var handlerCalls atomic.Int32
		handler := func(ctx context.Context, rwc io.ReadWriteCloser) error {
			handlerCalls.Add(1)
			_, _ = io.Copy(io.Discard, rwc)
			return nil
		}
		d := New(root, handler)
		d.idleAfter = IdleTimeout()
		if err := d.Start(); err != nil {
			t.Fatal(err)
		}
		defer d.Stop("test end")

		silent, err := net.Dial("unix", d.SocketPath())
		if err != nil {
			t.Fatal(err)
		}
		defer silent.Close()
		// Consume the daemon hello so the handshake window is open.
		if _, err := bufio.NewReader(silent).ReadBytes('\n'); err != nil {
			t.Fatalf("server hello: %v", err)
		}
		switch mode {
		case "eof":
			// EOF before the timeout elapses: the very first handshake read
			// fails. We close and never reopen — the daemon observes EOF.
			_ = silent.Close()
		case "fragment":
			// Half a line, NO terminating newline, then silence: the 3s read
			// deadline fires with a newline-less fragment buffered.
			if _, err := silent.Write([]byte(`{"jsonrpc":"2.0","id":1`)); err != nil {
				t.Fatal(err)
			}
		}
		// "silent": stay connected but silent — the 3s handshake read
		// deadline must fire.

		// Poll: clients must NEVER become non-zero, and inFlight must return
		// to 0 — the connection is dropped before registration.
		pollFor := clientHelloTimeout + 2*time.Second
		deadline := time.Now().Add(pollFor)
		for {
			d.mu.Lock()
			inFlight := d.inFlight
			clients := d.clients
			d.mu.Unlock()
			if clients != 0 {
				t.Fatal("silent connection was registered as a session — it must be dropped before addClient")
			}
			if inFlight == 0 {
				break // handshake ended, conn torn down
			}
			if time.Now().After(deadline) {
				t.Fatal("silent connection still stuck in the handshake window — it was never dropped")
			}
			time.Sleep(5 * time.Millisecond)
		}
		// inFlight reaches zero only in serveConn's LAST defer — after the
		// handler (if any) has fully returned — so this is exact, not a
		// sampling guess: a dropped connection must never have entered one.
		if got := handlerCalls.Load(); got != 0 {
			t.Fatalf("handler entered %d times for a dropped connection, want 0", got)
		}
		// Afterwards the daemon considers itself fully idle: stopIfIdle
		// succeeds (the dropped conn must not block idle exit either).
		if !d.stopIfIdle("test: silent conn drained") {
			t.Fatal("daemon still considers itself busy after the silent connection was dropped")
		}
		done := make(chan struct{})
		go func() { d.Wait(); close(done) }()
		select {
		case <-done:
		case <-time.After(3 * time.Second):
			t.Fatal("daemon did not finish shutdown after the silent connection was dropped")
		}
	}

	t.Run("eof-before-timeout", func(t *testing.T) { run(t, "eof") })
	t.Run("silent-until-timeout", func(t *testing.T) { run(t, "silent") })
	t.Run("fragment-until-timeout", func(t *testing.T) { run(t, "fragment") })
}

// TestDaemonLegacyFirstLineStillReplayed is the positive control for the
// silent-connection drop: a legacy client that speaks a valid NON-hello
// first line (e.g. a raw JSON-RPC request from an older proxy) must still
// be registered as a session and served with its first line replayed into
// the handler — the exact compatibility path the silent-drop must not
// break. Token and write-auth behavior on this path are unchanged and not
// re-tested here (they have their own coverage).
func TestDaemonLegacyFirstLineStillReplayed(t *testing.T) {
	requireUnixDaemon(t)
	root := t.TempDir()
	if err := os.MkdirAll(CodeGraphDir(root), 0o755); err != nil {
		t.Fatal(err)
	}
	// Isolate the auth branch under test: with an ambient token set, a
	// legacy session (no client hello) would be rejected for missing the
	// token and this positive control could never pass — or worse, the
	// rejection could mask a replay regression in reverse.
	t.Setenv(EnvMCPToken, "")
	t.Setenv(EnvIdleTimeoutMS, "3600000")

	res, err := TryAcquireLock(root)
	if err != nil || res.Kind != "acquired" {
		t.Fatalf("lock: %+v err=%v", res, err)
	}
	defer os.Remove(res.PidPath)

	handler := func(ctx context.Context, rwc io.ReadWriteCloser) error {
		br := bufio.NewReader(rwc)
		for {
			line, err := br.ReadBytes('\n')
			if len(line) > 0 {
				if _, werr := rwc.Write(line); werr != nil {
					return werr
				}
			}
			if err != nil {
				return nil
			}
		}
	}
	d := New(root, handler)
	d.idleAfter = IdleTimeout()
	if err := d.Start(); err != nil {
		t.Fatal(err)
	}
	defer d.Stop("test end")

	legacy, err := net.Dial("unix", d.SocketPath())
	if err != nil {
		t.Fatal(err)
	}
	defer legacy.Close()
	br := bufio.NewReader(legacy)
	if _, err := br.ReadBytes('\n'); err != nil {
		t.Fatalf("server hello (legacy): %v", err)
	}
	// Legacy protocol first line: not a client hello — must be replayed
	// into the session (the echo proves it reached the handler).
	if _, err := legacy.Write([]byte(`{"jsonrpc":"2.0","id":1,"method":"initialize"}` + "\n")); err != nil {
		t.Fatal(err)
	}
	_ = legacy.SetReadDeadline(time.Now().Add(2 * time.Second))
	line, err := br.ReadBytes('\n')
	if err != nil || !strings.Contains(string(line), "initialize") {
		t.Fatalf("legacy first line was not replayed/served: line=%q err=%v", line, err)
	}
	// It IS a registered session (exactly one).
	deadline := time.Now().Add(2 * time.Second)
	for d.ClientCount() != 1 {
		if time.Now().After(deadline) {
			t.Fatal("legacy connection never registered as a session")
		}
		time.Sleep(5 * time.Millisecond)
	}
	// And it releases on EOF as usual.
	_ = legacy.Close()
	deadline = time.Now().Add(2 * time.Second)
	for d.ClientCount() != 0 {
		if time.Now().After(deadline) {
			t.Fatal("legacy session never released after EOF")
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// TestDaemonSessionCapIsAtomic is the regression for the registration
// race: the pre-fix code checked ClientCount() >= maxSessions and then
// registered under a SECOND, separate lock acquisition, so two concurrent
// serveConn goroutines could both observe a free slot and both increment —
// and with no session idle deadline left, the excess silent sessions were
// never reaped. The check must be atomic with the registration inside
// addClient. The test races maxSessions+8 concurrent addClient calls
// against a daemon that has exactly ONE slot left (maxSessions-1 seats
// pre-filled): with every goroutine's addClient returned (wg.Wait —
// deterministic, no scheduler-dependent sleep), exactly ONE may have
// succeeded and ClientCount must be exactly maxSessions. The excess
// losers are the same fast-reject the production path keeps.
func TestDaemonSessionCapIsAtomic(t *testing.T) {
	d := New("", func(ctx context.Context, rwc io.ReadWriteCloser) error { return nil })
	d.idleAfter = 0 // no idle timer: registration bookkeeping only

	// Pre-fill all but one slot.
	fill := make([]net.Conn, 0, maxSessions-1)
	for i := 0; i < maxSessions-1; i++ {
		c1, c2 := net.Pipe()
		defer c1.Close()
		if !d.addClient(c2) {
			c2.Close()
			t.Fatalf("pre-fill slot %d refused — cap accounting broken before the race", i)
		}
		fill = append(fill, c2)
	}
	defer func() {
		for _, c := range fill {
			c.Close()
		}
	}()

	// Race maxSessions+8 concurrent registrations for the single free slot.
	const racers = maxSessions + 8
	var wg sync.WaitGroup
	var succeeded atomic.Int32
	spawned := make([]net.Conn, racers)
	for i := 0; i < racers; i++ {
		c1, c2 := net.Pipe()
		defer c1.Close()
		spawned[i] = c2
	}
	defer func() {
		for _, c := range spawned {
			c.Close()
		}
	}()
	for i := 0; i < racers; i++ {
		wg.Add(1)
		go func(conn net.Conn) {
			defer wg.Done()
			if d.addClient(conn) {
				succeeded.Add(1)
			}
		}(spawned[i])
	}
	// Deterministic: every addClient has RETURNED — no sleep guessing
	// whether late losers are still in flight.
	wg.Wait()

	if got := succeeded.Load(); got != 1 {
		t.Fatalf("addClient succeeded %d times racing for one free slot, want exactly 1 — the cap check is not atomic with registration", got)
	}
	if got := d.ClientCount(); got != maxSessions {
		t.Fatalf("ClientCount=%d after the race, want exactly %d — excess registrations slipped past the cap", got, maxSessions)
	}
	// And once full, even a single further registration is refused — the
	// production fast-reject in serveConn relies on the same invariant.
	c1, c2 := net.Pipe()
	defer c1.Close()
	defer c2.Close()
	if d.addClient(c2) {
		t.Fatal("addClient accepted a session past maxSessions — the cap is not a hard invariant")
	}
}

// TestDaemonSilentSessionStaysConnectedAndServes is the end-to-end
// regression for the production disconnect: a fully handshaken MCP client
// that goes completely silent (no traffic at all — a long-thinking
// claude-code subagent) must still be connected afterwards, must still be
// counted as a live session, and its next request must be answered. The
// pre-fix mechanism was a per-session read deadline — a constant 30
// minutes, with no test knob, so a finite test could only ever pass
// trivially; what this test pins end-to-end is the replacement contract
// (silence never disconnects, service resumes on the next byte), while
// TestSessionRWCNeverSetsDeadlines pins the mechanism that broke it. The
// two windows total 500ms ≈ 1.7× the daemon's process idle timeout, so a
// regression that conflated session silence with daemon idleness is also
// caught (the daemon must stay up because a client is attached).
func TestDaemonSilentSessionStaysConnectedAndServes(t *testing.T) {
	requireUnixDaemon(t)
	root := t.TempDir()
	if err := os.MkdirAll(CodeGraphDir(root), 0o755); err != nil {
		t.Fatal(err)
	}
	// Process idle timeout irrelevant here (a client is attached); keep it
	// long so only session logic is under test.
	t.Setenv(EnvIdleTimeoutMS, "300")

	res, err := TryAcquireLock(root)
	if err != nil || res.Kind != "acquired" {
		t.Fatalf("lock: %+v err=%v", res, err)
	}
	defer os.Remove(res.PidPath)

	handler := func(ctx context.Context, rwc io.ReadWriteCloser) error {
		br := bufio.NewReader(rwc)
		for {
			line, err := br.ReadBytes('\n')
			if len(line) > 0 {
				if _, werr := rwc.Write(line); werr != nil {
					return werr
				}
			}
			if err != nil {
				return nil
			}
		}
	}
	d := New(root, handler)
	d.idleAfter = IdleTimeout()
	if err := d.Start(); err != nil {
		t.Fatal(err)
	}
	defer d.Stop("test end")

	conn, br, _, pr := ConnectHello(d.SocketPath())
	if pr.Outcome != "proxied" {
		t.Fatalf("connect: %+v", pr)
	}
	defer conn.Close()
	if err := WriteClientHello(conn); err != nil {
		t.Fatal(err)
	}

	// Session established (one exchange so the daemon has fully accepted
	// and counted it), then total silence.
	if _, err := conn.Write([]byte("hello\n")); err != nil {
		t.Fatal(err)
	}
	_ = conn.SetReadDeadline(time.Now().Add(2 * time.Second))
	if line, err := br.ReadString('\n'); err != nil || line != "hello\n" {
		t.Fatalf("first echo: line=%q err=%v", line, err)
	}

	// Two silent windows. Total ≈ 1.7× the daemon idle timeout: long
	// enough that ANY finite session idle deadline of that order would
	// have fired twice over, and long enough that a daemon conflating
	// session silence with process idleness would have exited.
	time.Sleep(500 * time.Millisecond)

	// Still counted as a live session — silence must not drop it.
	if got := d.ClientCount(); got != 1 {
		t.Fatalf("ClientCount=%d after silence, want 1 (silent-but-alive session must survive)", got)
	}
	// The daemon must not have idle-exited with a client attached.
	select {
	case <-d.ctx.Done():
		t.Fatal("daemon exited while a silent session was still connected")
	default:
	}
	// A request after the silence is answered — the connection was never cut.
	if _, err := conn.Write([]byte("awake\n")); err != nil {
		t.Fatalf("write after silence: %v (daemon dropped the silent session)", err)
	}
	_ = conn.SetReadDeadline(time.Now().Add(2 * time.Second))
	if line, err := br.ReadString('\n'); err != nil || line != "awake\n" {
		t.Fatalf("echo after silence: line=%q err=%v (daemon dropped the silent session)", line, err)
	}
}

// TestDaemonClientEOFReleasesSessionImmediately is the companion half of
// the contract: dropping the idle deadline must NOT degrade dead-peer
// reaping — on a Unix socket the kernel reports a dead peer as EOF
// immediately, without any timer. A client that exits mid-session must
// release its session count at once (no leak past maxSessions) and, once
// it was the last client, the daemon must idle-exit on the normal process
// idle timer.
func TestDaemonClientEOFReleasesSessionImmediately(t *testing.T) {
	requireUnixDaemon(t)
	root := t.TempDir()
	if err := os.MkdirAll(CodeGraphDir(root), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv(EnvIdleTimeoutMS, "200")

	res, err := TryAcquireLock(root)
	if err != nil || res.Kind != "acquired" {
		t.Fatalf("lock: %+v err=%v", res, err)
	}
	defer os.Remove(res.PidPath)

	var ended atomic.Int32
	var readErrs atomic.Int32
	handler := func(ctx context.Context, rwc io.ReadWriteCloser) error {
		// Read until the peer's end-of-stream, distinguishing a clean EOF
		// (the normal client-exit path under test) from any other read
		// error — neither may be silently swallowed: an unexpected non-EOF
		// error is evidence the release happened for the wrong reason.
		buf := make([]byte, 512)
		for {
			_, err := rwc.Read(buf)
			if err == nil {
				continue
			}
			if !errors.Is(err, io.EOF) {
				readErrs.Add(1)
			}
			ended.Add(1)
			return nil
		}
	}
	d := New(root, handler)
	d.idleAfter = IdleTimeout()
	if err := d.Start(); err != nil {
		t.Fatal(err)
	}

	conn, _, _, pr := ConnectHello(d.SocketPath())
	if pr.Outcome != "proxied" {
		t.Fatalf("connect: %+v", pr)
	}
	if err := WriteClientHello(conn); err != nil {
		t.Fatal(err)
	}
	// Wait for registration.
	deadline := time.Now().Add(2 * time.Second)
	for d.ClientCount() != 1 {
		if time.Now().After(deadline) {
			t.Fatal("session never registered")
		}
		time.Sleep(5 * time.Millisecond)
	}

	// Client dies (process exit ≈ socket close without a goodbye). The EOF
	// must be observed immediately — no idle timer involved.
	if err := conn.Close(); err != nil {
		t.Fatal(err)
	}
	deadline = time.Now().Add(2 * time.Second)
	for d.ClientCount() != 0 {
		if time.Now().After(deadline) {
			t.Fatalf("ClientCount=%d 2s after EOF — dead session leaked", d.ClientCount())
		}
		time.Sleep(5 * time.Millisecond)
	}
	if got := ended.Load(); got != 1 {
		t.Fatalf("handler ended %d times, want exactly 1 (EOF observed once, not leaked)", got)
	}
	if got := readErrs.Load(); got != 0 {
		t.Fatalf("handler saw %d non-EOF read errors — the release must come from the client's clean EOF, not a read failure", got)
	}

	// Last client gone: the process idle timer takes over and the daemon
	// exits on the normal path (artifacts cleaned).
	done := make(chan struct{})
	go func() { d.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		d.Stop("test timeout")
		t.Fatal("daemon did not idle-exit after the last client disconnected")
	}
	if _, err := os.Stat(PidPath(root)); !os.IsNotExist(err) {
		t.Fatalf("pidfile still present after idle exit: %v", err)
	}
}

// TestDaemonIdleDefersDuringBackgroundWork is the regression for the idle
// suicide that used to cancel in-flight index passes: with background work
// tracked, the idle timer must defer until the work releases, while an
// explicit Stop still cuts immediately. Without the stopIfIdle busy check
// this test fails at the "still alive" assertion (daemon exits on the
// first idle window).
func TestDaemonIdleDefersDuringBackgroundWork(t *testing.T) {
	requireUnixDaemon(t)
	root := t.TempDir()
	if err := os.MkdirAll(CodeGraphDir(root), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv(EnvIdleTimeoutMS, "150")

	handler := func(ctx context.Context, rwc io.ReadWriteCloser) error {
		<-ctx.Done()
		return nil
	}
	d := New(root, handler)
	d.idleAfter = IdleTimeout()
	if err := d.Start(); err != nil {
		t.Fatal(err)
	}

	release := daemon_TrackBackgroundWorkForTest(t)

	// >2× idle window: without the busy check the daemon would already be
	// gone. It must still be alive.
	time.Sleep(400 * time.Millisecond)
	select {
	case <-d.ctx.Done():
		t.Fatal("idle timeout fired while background work was in flight")
	default:
	}

	release()

	// After release the next idle window must stop the daemon.
	done := make(chan struct{})
	go func() { d.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		d.Stop("test timeout")
		t.Fatal("daemon did not idle-exit after background work released")
	}
}

// daemon_TrackBackgroundWorkForTest wraps TrackBackgroundWork so the test
// reads one call site; t.Cleanup releases it even on failure (the counter
// is a package-level atomic shared across tests in this package).
func daemon_TrackBackgroundWorkForTest(t *testing.T) func() {
	t.Helper()
	release := TrackBackgroundWork()
	var once atomic.Bool
	t.Cleanup(func() {
		if once.CompareAndSwap(false, true) {
			release()
		}
	})
	return func() {
		if once.CompareAndSwap(false, true) {
			release()
		}
	}
}

// TestApplyProcessLimitsMaxProcs: GOMAXPROCS capping honours the env-var
// precedence rule — an explicit GOMAXPROCS always wins over max_procs.
func TestApplyProcessLimitsMaxProcs(t *testing.T) {
	prev := runtime.GOMAXPROCS(-1)
	t.Cleanup(func() { runtime.GOMAXPROCS(prev) })

	ApplyProcessLimits(0, 1)
	if got := runtime.GOMAXPROCS(-1); got != 1 {
		t.Fatalf("GOMAXPROCS = %d, want 1 after ApplyProcessLimits(0,1)", got)
	}

	t.Setenv("GOMAXPROCS", "7")
	ApplyProcessLimits(0, 2)
	if got := runtime.GOMAXPROCS(-1); got != 1 {
		t.Fatalf("explicit GOMAXPROCS env must not be overridden, got %d", got)
	}

	// nice=0 / maxProcs=0 are pure no-ops (also exercises the non-error
	// path of a setpriority that may fail without CAP_SYS_NICE).
	// Non-zero nice levels are verified only in limits_linux_test.go's
	// re-executed child process — calling ApplyProcessLimits(19, 0) here
	// would renice the go test process itself, and a non-root user
	// running -count=3 could no longer raise the priority back in later
	// rounds (nice can only be lowered without CAP_SYS_NICE), making the
	// isolated child's nice=12 setpriority fail.
	ApplyProcessLimits(0, 0)
}

// TestReadHelloParsesEOFWithoutTrailingNewline pins the proxy-side contract:
// baseline bufio.Reader.ReadLine semantics return a non-empty newline-less
// fragment at EOF as a valid line (ReadLine clears the error whenever the
// fragment is non-empty), so a well-formed hello whose trailing '\n' never
// arrived still parses. This matters because ConnectHello uses a parsed-but-
// mismatched hello to report "version mismatch"; with strict newline framing
// the very same payload would surface as a plain EOF read error instead,
// silently changing which branch the proxy takes. The strict framing belongs
// only to the server-side inbound handshake (TryReadClientHello), never to
// the proxy side. Baseline ReadLine semantics make this pass; strict framing
// makes it fail at the first ReadHello error check.
func TestReadHelloParsesEOFWithoutTrailingNewline(t *testing.T) {
	payload := fmt.Sprintf(
		`{"codegraph":%q,"pid":%d,"socketPath":"/tmp/x.sock","protocol":%d}`,
		PackageVersion, os.Getpid(), handshakeProtocol,
	)
	// No trailing newline: the daemon wrote a complete JSON line and then
	// EOF'd before the LF (early close / truncated pipe).
	h, err := ReadHello(bufio.NewReader(strings.NewReader(payload)))
	if err != nil {
		t.Fatalf("ReadHello on newline-less EOF fragment: %v — baseline ReadLine semantics must still parse it", err)
	}
	if h.Codegraph != PackageVersion {
		t.Fatalf("Codegraph=%q, want %q", h.Codegraph, PackageVersion)
	}
	if h.Protocol != handshakeProtocol {
		t.Fatalf("Protocol=%d, want %d", h.Protocol, handshakeProtocol)
	}
	if h.SocketPath != "/tmp/x.sock" || h.PID != os.Getpid() {
		t.Fatalf("unexpected hello fields: %+v", h)
	}
}

func TestDaemonStartStopRootLivenessIntervalNoRace(t *testing.T) {
	requireUnixDaemon(t)
	orig := rootLivenessInterval
	t.Cleanup(func() { rootLivenessInterval = orig })
	nop := func(context.Context, io.ReadWriteCloser) error { return nil }
	for i := 0; i < 16; i++ {
		rootLivenessInterval = time.Duration(i+1) * 5 * time.Millisecond
		d := New(t.TempDir(), nop)
		d.idleAfter = 0
		if err := d.Start(); err != nil {
			t.Fatal(err)
		}
		d.Stop("cycle")
		rootLivenessInterval = time.Duration(i+2) * 5 * time.Millisecond
	}
}

func TestDaemonStopWaitsForInFlightWatchdogShutdown(t *testing.T) {
	requireUnixDaemon(t)
	orig := rootLivenessInterval
	rootLivenessInterval = 5 * time.Millisecond
	t.Cleanup(func() { rootLivenessInterval = orig })

	root := filepath.Join(t.TempDir(), "wt")
	if err := os.MkdirAll(root, 0o755); err != nil {
		t.Fatal(err)
	}
	d := New(root, func(context.Context, io.ReadWriteCloser) error { return nil })
	d.idleAfter = 0
	if err := d.Start(); err != nil {
		t.Fatal(err)
	}

	var gateOnce sync.Once
	d.wg.Add(1)
	releaseGate := func() { gateOnce.Do(d.wg.Done) }
	t.Cleanup(releaseGate)

	if err := os.RemoveAll(root); err != nil {
		t.Fatal(err)
	}
	select {
	case <-d.ctx.Done():
	case <-time.After(2 * time.Second):
		t.Fatal("watchRootLiveness did not enter finishShutdown")
	}

	var stoppedOnReturn atomic.Bool
	stopDone := make(chan struct{})
	go func() {
		d.Stop("concurrent-stop")
		select {
		case <-d.stopped:
			stoppedOnReturn.Store(true)
		default:
		}
		close(stopDone)
	}()

	select {
	case <-stopDone:
		t.Fatal("Stop returned before finishShutdown drained and closed d.stopped")
	case <-time.After(30 * time.Millisecond):
	}

	releaseGate()
	select {
	case <-stopDone:
	case <-time.After(2 * time.Second):
		t.Fatal("Stop did not return after drain completed")
	}
	if !stoppedOnReturn.Load() {
		t.Fatal("d.stopped was not closed when Stop returned")
	}
}

type permErrListener struct{ calls atomic.Int32 }

func (l *permErrListener) Accept() (net.Conn, error) {
	l.calls.Add(1)
	return nil, errors.New("injected permanent accept error")
}
func (l *permErrListener) Close() error   { return nil }
func (l *permErrListener) Addr() net.Addr { return &net.UnixAddr{Name: "perm-err", Net: "unix"} }

// TestRunAsDaemonIdleExitStopsSignalWatcher is the end-to-end regression for
// the signal-watcher leak: each RunAsDaemon spawns a watchSignals goroutine
// that used to outlive the daemon, piling up one stuck goroutine per start.
// Three consecutive idle exits in one process must each bring the watcher
// count back to zero — the watcher exits via ctx.Done when the daemon shuts
// down. No OS signal is sent on this path.
func TestRunAsDaemonIdleExitStopsSignalWatcher(t *testing.T) {
	requireUnixDaemon(t)
	t.Setenv(EnvIdleTimeoutMS, "50")
	root := t.TempDir()
	watcherCount := func() int {
		buf := make([]byte, 1<<20)
		n := runtime.Stack(buf, true)
		if n == len(buf) {
			t.Fatal("goroutine stack snapshot truncated")
		}
		return strings.Count(string(buf[:n]), ".watchSignals(")
	}
	before := watcherCount()

	for i := 0; i < 3; i++ {
		if err := RunAsDaemon(root, func(context.Context, io.ReadWriteCloser) error { return nil }, nil); err != nil {
			t.Fatal(err)
		}
		if got := watcherCount(); got != before {
			t.Fatalf("run %d: signal watchers after daemon exit = %d, want %d (no OS signal sent)", i, got, before)
		}
	}
}

func TestAcceptLoopPermanentErrorsNoSelfDeadlock(t *testing.T) {
	d := New("", func(context.Context, io.ReadWriteCloser) error { return nil })
	d.idleAfter = 0
	ln := &permErrListener{}
	d.listener = ln
	d.wg.Add(1)
	go d.acceptLoop()

	select {
	case <-d.stopped:
	case <-time.After(3 * time.Second):
		t.Fatal("acceptLoop deadlocked shutting down after 5 permanent Accept errors")
	}
	if got := ln.calls.Load(); got != 5 {
		t.Fatalf("Accept calls = %d, want 5", got)
	}
}
