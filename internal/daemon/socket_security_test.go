//go:build !windows

package daemon

import (
	"context"
	"io"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

func shortPrivateDir(t *testing.T) string {
	t.Helper()
	dir, err := os.MkdirTemp("", "cgs-")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(dir, 0o700); err != nil {
		_ = os.RemoveAll(dir)
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	return dir
}

func TestFallbackSocketDirBindRefusesInsecureParent(t *testing.T) {
	requireUnixDaemon(t)

	// Case 1: Pre-existing 0755 fallback directory must be refused by Daemon.Start.
	t.Run("over_permissive_dir", func(t *testing.T) {
		root := shortPrivateDir(t)
		badDir := filepath.Join(shortPrivateDir(t), "bad")
		if err := os.Mkdir(badDir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(badDir, 0o755); err != nil {
			t.Fatal(err)
		}
		sock := filepath.Join(badDir, "t.sock")

		old := startSocketCandidates
		startSocketCandidates = func(string) []string { return []string{sock} }
		t.Cleanup(func() { startSocketCandidates = old })

		d := New(root, func(context.Context, io.ReadWriteCloser) error { return nil })
		err := d.Start()
		if err == nil {
			d.Stop("cleanup")
			t.Fatal("Start must refuse binding inside an over-permissive (0755) fallback dir")
		}
		if _, statErr := os.Lstat(sock); !os.IsNotExist(statErr) {
			t.Fatalf("socket must not be created in insecure dir, stat=%v", statErr)
		}
	})

	// Case 2: Symlinked fallback directory must be refused without deleting target files.
	t.Run("symlink_dir", func(t *testing.T) {
		root := shortPrivateDir(t)
		victim := shortPrivateDir(t)
		victimFile := filepath.Join(victim, "t.sock")
		if err := os.WriteFile(victimFile, []byte("precious"), 0o600); err != nil {
			t.Fatal(err)
		}
		linkDir := filepath.Join(shortPrivateDir(t), "lnk")
		if err := os.Symlink(victim, linkDir); err != nil {
			t.Skipf("symlink unsupported: %v", err)
		}
		sock := filepath.Join(linkDir, "t.sock")

		old := startSocketCandidates
		startSocketCandidates = func(string) []string { return []string{sock} }
		t.Cleanup(func() { startSocketCandidates = old })

		d := New(root, func(context.Context, io.ReadWriteCloser) error { return nil })
		err := d.Start()
		if err == nil {
			d.Stop("cleanup")
			t.Fatal("Start must refuse binding inside a symlinked fallback dir")
		}
		if _, statErr := os.Stat(victimFile); statErr != nil {
			t.Fatalf("victim file in symlink target was harmed: %v", statErr)
		}
	})

	// Case 3: Missing fallback directory is created with 0700 and binds cleanly.
	t.Run("creates_0700_private_dir", func(t *testing.T) {
		root := shortPrivateDir(t)
		privDir := filepath.Join(shortPrivateDir(t), "priv")
		sock := filepath.Join(privDir, "t.sock")

		old := startSocketCandidates
		startSocketCandidates = func(string) []string { return []string{sock} }
		t.Cleanup(func() { startSocketCandidates = old })

		d := New(root, func(context.Context, io.ReadWriteCloser) error { return nil })
		if err := d.Start(); err != nil {
			t.Fatalf("Start in new private fallback dir failed: %v", err)
		}
		defer d.Stop("test end")

		fi, err := os.Lstat(privDir)
		if err != nil {
			t.Fatal(err)
		}
		if fi.Mode().Perm() != 0o700 {
			t.Fatalf("private socket dir perm = %#o, want 0700", fi.Mode().Perm())
		}
		conn, _, hello, res := ConnectHello(sock)
		if res.Outcome != "proxied" || hello.Codegraph != PackageVersion {
			t.Fatalf("ConnectHello to private fallback dir failed: res=%+v hello=%+v", res, hello)
		}
		_ = conn.Close()
	})
}

func TestConnectHelloRejectsInsecureDirSymlinkAndPeerUIDMismatch(t *testing.T) {
	requireUnixDaemon(t)

	startFakeHelloServer := func(t *testing.T, sock string) (gotData chan string) {
		t.Helper()
		ln, err := net.Listen("unix", sock)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = ln.Close() })
		gotData = make(chan string, 1)
		go func() {
			for {
				c, err := ln.Accept()
				if err != nil {
					return
				}
				go func(conn net.Conn) {
					defer conn.Close()
					_ = WriteHello(conn, sock)
					_ = conn.SetReadDeadline(time.Now().Add(200 * time.Millisecond))
					buf := make([]byte, 512)
					n, _ := conn.Read(buf)
					if n > 0 {
						select {
						case gotData <- string(buf[:n]):
						default:
						}
					}
				}(c)
			}
		}()
		return gotData
	}

	// 1. Over-permissive parent dir (0755) refused BEFORE dial.
	t.Run("rejects_0755_parent", func(t *testing.T) {
		dir := filepath.Join(shortPrivateDir(t), "wide")
		if err := os.Mkdir(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		sock := filepath.Join(dir, "f.sock")
		startFakeHelloServer(t, sock)

		conn, _, _, res := ConnectHello(sock)
		if conn != nil || res.Outcome != "fallback-needed" {
			if conn != nil {
				_ = conn.Close()
			}
			t.Fatalf("ConnectHello must reject 0755 parent dir, got %+v", res)
		}
		if !strings.Contains(res.Reason, "group/other") {
			t.Fatalf("unexpected reason: %q", res.Reason)
		}
	})

	// 2. Symlinked socket path refused BEFORE dial.
	t.Run("rejects_symlink_socket", func(t *testing.T) {
		realDir := shortPrivateDir(t)
		realSock := filepath.Join(realDir, "r.sock")
		startFakeHelloServer(t, realSock)

		linkDir := shortPrivateDir(t)
		linkSock := filepath.Join(linkDir, "l.sock")
		if err := os.Symlink(realSock, linkSock); err != nil {
			t.Skipf("symlink unsupported: %v", err)
		}
		conn, _, _, res := ConnectHello(linkSock)
		if conn != nil || res.Outcome != "fallback-needed" {
			if conn != nil {
				_ = conn.Close()
			}
			t.Fatalf("ConnectHello must reject symlinked socket, got %+v", res)
		}
		if !strings.Contains(res.Reason, "symlink") {
			t.Fatalf("unexpected reason: %q", res.Reason)
		}
	})

	// 3. Wrong owner directory/socket refused via euid check.
	t.Run("rejects_wrong_owner_dir", func(t *testing.T) {
		dir := shortPrivateDir(t)
		sock := filepath.Join(dir, "s.sock")
		startFakeHelloServer(t, sock)

		oldEUID := selfEUIDFn
		selfEUIDFn = func() int { return os.Geteuid() + 1 }
		t.Cleanup(func() { selfEUIDFn = oldEUID })

		conn, _, _, res := ConnectHello(sock)
		if conn != nil || res.Outcome != "fallback-needed" {
			if conn != nil {
				_ = conn.Close()
			}
			t.Fatalf("ConnectHello must reject wrong-owner dir, got %+v", res)
		}
		if !strings.Contains(res.Reason, "owned by uid") {
			t.Fatalf("unexpected reason: %q", res.Reason)
		}
	})

	// 4. Linux SO_PEERCRED UID mismatch rejected before returning proxied / sending token.
	if runtime.GOOS == "linux" {
		t.Run("rejects_peer_uid_mismatch", func(t *testing.T) {
			t.Setenv(EnvMCPToken, "secret-token-must-not-leak")
			dir := shortPrivateDir(t)
			sock := filepath.Join(dir, "sp.sock")
			gotData := startFakeHelloServer(t, sock)

			oldPeer := peerUIDFn
			peerUIDFn = func(net.Conn) (uint32, bool) { return uint32(os.Geteuid()) + 1234, true }
			t.Cleanup(func() { peerUIDFn = oldPeer })

			conn, _, _, res := ConnectHello(sock)
			if conn != nil || res.Outcome != "fallback-needed" {
				if conn != nil {
					_ = conn.Close()
				}
				t.Fatalf("ConnectHello must reject SO_PEERCRED UID mismatch, got %+v", res)
			}
			if !strings.Contains(res.Reason, "peer uid") {
				t.Fatalf("unexpected reason: %q", res.Reason)
			}
			select {
			case data := <-gotData:
				t.Fatalf("client sent bytes (%q) to mismatched peer!", data)
			case <-time.After(100 * time.Millisecond):
			}
		})
	}
}

// TestConnectHelloReadDeadlinePreventsHang verifies Fix #2:
//  1. A silent/hung listener whose kernel backlog accepts connect(2) without
//     writing Hello times out within daemonHelloTimeout instead of hanging forever.
//  2. A healthy listener returns a live conn with its ReadDeadline cleared so
//     subsequent idle reads longer than daemonHelloTimeout do not time out.
func TestConnectHelloReadDeadlinePreventsHang(t *testing.T) {
	requireUnixDaemon(t)

	oldTimeout := daemonHelloTimeout
	daemonHelloTimeout = 150 * time.Millisecond
	t.Cleanup(func() { daemonHelloTimeout = oldTimeout })

	t.Run("silent_server_times_out", func(t *testing.T) {
		dir := shortPrivateDir(t)
		sock := filepath.Join(dir, "h.sock")
		ln, err := net.Listen("unix", sock)
		if err != nil {
			t.Fatal(err)
		}
		defer ln.Close()

		start := time.Now()
		conn, _, _, res := ConnectHello(sock)
		elapsed := time.Since(start)
		if conn != nil || res.Outcome != "fallback-needed" {
			if conn != nil {
				_ = conn.Close()
			}
			t.Fatalf("expected fallback-needed on silent daemon, got %+v", res)
		}
		if !strings.Contains(res.Reason, "timeout") && !strings.Contains(res.Reason, "deadline") {
			t.Fatalf("expected timeout reason, got %q", res.Reason)
		}
		if elapsed > 2*time.Second {
			t.Fatalf("ConnectHello blocked too long (%v) on silent daemon", elapsed)
		}
	})

	t.Run("healthy_hello_clears_read_deadline", func(t *testing.T) {
		dir := shortPrivateDir(t)
		sock := filepath.Join(dir, "ok.sock")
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
			_ = WriteHello(c, sock)
			time.Sleep(300 * time.Millisecond)
			_, _ = c.Write([]byte("after-idle\n"))
		}()

		conn, br, hello, res := ConnectHello(sock)
		if res.Outcome != "proxied" || hello.Codegraph != PackageVersion {
			t.Fatalf("ConnectHello failed: res=%+v hello=%+v", res, hello)
		}
		defer conn.Close()

		line, err := br.ReadString('\n')
		if err != nil {
			t.Fatalf("post-hello read failed (lingering ReadDeadline?): %v", err)
		}
		if line != "after-idle\n" {
			t.Fatalf("got %q, want %q", line, "after-idle\n")
		}
	})
}
