package daemon

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func requireUnixDaemon(t *testing.T) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("Windows uses direct stdio without a daemon socket")
	}
}

func TestSocketCandidatesInProject(t *testing.T) {
	requireUnixDaemon(t)
	root := "/tmp/cg-short-root"
	c := SocketCandidates(root)
	if len(c) < 1 {
		t.Fatal("expected at least one candidate")
	}
	if !strings.HasSuffix(c[0], filepath.Join(".codegraph", "daemon.sock")) &&
		!strings.Contains(c[0], "daemon.sock") {
		// first should be in-project when path is short
		if !strings.Contains(c[0], ".codegraph") {
			t.Fatalf("preferred candidate = %q, want in-project", c[0])
		}
	}
	if PreferredSocket(root) != c[0] {
		t.Fatalf("PreferredSocket != candidates[0]")
	}
}

func TestSocketCandidatesLongPathFallsToTmp(t *testing.T) {
	requireUnixDaemon(t)
	// With XDG_RUNTIME_DIR unset, long paths fall back to <TMPDIR>/codegraph-go-<euid>/<hash>.sock.
	t.Setenv("XDG_RUNTIME_DIR", "")
	long := strings.Repeat("a", 120)
	root := filepath.Join("/tmp", long, "proj")
	c := SocketCandidates(root)
	if len(c) != 1 {
		t.Fatalf("long path candidates=%v want single private fallback", c)
	}
	parent := filepath.Dir(c[0])
	if filepath.Dir(parent) != filepath.Clean(os.TempDir()) && filepath.Dir(parent) != "/tmp" {
		t.Fatalf("want socket inside user-private tmpdir subdir, got %q", c[0])
	}
	if !strings.HasPrefix(filepath.Base(parent), "codegraph-go-") {
		t.Fatalf("want user-private subdir codegraph-go-<euid>, got %q", parent)
	}
}

func TestSocketCandidatesPrefersPrivateXDGRuntimeDir(t *testing.T) {
	requireUnixDaemon(t)
	xdg, err := os.MkdirTemp("", "cgx-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(xdg) })
	if err := os.Chmod(xdg, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("XDG_RUNTIME_DIR", xdg)
	long := strings.Repeat("a", 120)
	root := filepath.Join("/tmp", long, "proj")
	c := SocketCandidates(root)
	if len(c) != 1 {
		t.Fatalf("candidates=%v want single XDG fallback", c)
	}
	wantDir := filepath.Join(xdg, "codegraph-go")
	if filepath.Dir(c[0]) != wantDir {
		t.Fatalf("fallback dir = %q, want %q", filepath.Dir(c[0]), wantDir)
	}

	// Over-permissive XDG_RUNTIME_DIR (0755) must be ignored in favor of private tmp subdir.
	if err := os.Chmod(xdg, 0o755); err != nil {
		t.Fatal(err)
	}
	c2 := SocketCandidates(root)
	if len(c2) != 1 || filepath.Dir(c2[0]) == wantDir {
		t.Fatalf("insecure XDG_RUNTIME_DIR must not be used, got %v", c2)
	}
}

func TestEncodeDecodeLock(t *testing.T) {
	info := LockInfo{PID: 42, Version: "0.7.0", SocketPath: "/tmp/x.sock", StartedAt: 99}
	raw := EncodeLock(info)
	got := DecodeLock(raw)
	if got == nil || got.PID != 42 || got.Version != "0.7.0" || got.SocketPath != "/tmp/x.sock" {
		t.Fatalf("roundtrip got %+v", got)
	}
	// legacy plain pid
	leg := DecodeLock([]byte("1234\n"))
	if leg == nil || leg.PID != 1234 || leg.Version != "unknown" {
		t.Fatalf("legacy decode %+v", leg)
	}
}

func TestPidPath(t *testing.T) {
	p := PidPath("/proj")
	if p != filepath.Join("/proj", ".codegraph", "daemon.pid") {
		t.Fatalf("pid path %q", p)
	}
}
