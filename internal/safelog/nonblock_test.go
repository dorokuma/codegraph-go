package safelog

import (
	"bytes"
	"fmt"
	"io"
	"log"
	"log/slog"
	"os"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"
)

// syncBuf is a mutex-guarded bytes.Buffer so the async drain goroutine and
// the test goroutine can safely share it (race-detector clean).
type syncBuf struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuf) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuf) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func TestNonBlockWriterDelivers(t *testing.T) {
	var buf syncBuf
	w := newNonBlockWriter(&buf, 16)
	if _, err := w.Write([]byte("hello\n")); err != nil {
		t.Fatalf("write: %v", err)
	}
	w.Close()
	// The background goroutine drains asynchronously — poll briefly.
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if buf.String() == "hello\n" {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("message not delivered; buf=%q", buf.String())
}

func TestWriteAfterCloseNoPanic(t *testing.T) {
	// B8: writes after Close must be dropped silently, never panic.
	var buf syncBuf
	w := newNonBlockWriter(&buf, 16)
	w.Close()
	if n, err := w.Write([]byte("late")); err != nil || n != 4 {
		t.Fatalf("write after close: n=%d err=%v", n, err)
	}
	// Close is idempotent.
	w.Close()
}

func TestConcurrentCloseWriteNoPanic(t *testing.T) {
	// B8: Close racing with Write must not panic (atomic flag + recover).
	var buf syncBuf
	w := newNonBlockWriter(&buf, 16)
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 2000; j++ {
				_, _ = w.Write([]byte("spam"))
			}
		}()
	}
	wg.Add(1)
	go func() {
		defer wg.Done()
		w.Close()
	}()
	wg.Wait()
	// Ensure the drain goroutine exits (channel closed).
	w.Close()
}

// gateWriter blocks every Write until the gate is opened, and signals the
// first entry, so tests can deterministically pin the drain goroutine inside
// a blocked dst.Write (slow-stderr worst case) before filling the buffer.
type gateWriter struct {
	entered     chan struct{}
	enteredOnce sync.Once
	open        chan struct{}
	openOnce    sync.Once
	mu          sync.Mutex
	lines       []string
}

func newGateWriter() *gateWriter {
	return &gateWriter{entered: make(chan struct{}), open: make(chan struct{})}
}

func (g *gateWriter) Write(p []byte) (int, error) {
	g.enteredOnce.Do(func() { close(g.entered) })
	<-g.open
	g.mu.Lock()
	g.lines = append(g.lines, string(p))
	g.mu.Unlock()
	return len(p), nil
}

func (g *gateWriter) openGate() { g.openOnce.Do(func() { close(g.open) }) }

func (g *gateWriter) waitEntered(t *testing.T) {
	t.Helper()
	select {
	case <-g.entered:
	case <-time.After(2 * time.Second):
		t.Fatal("drain goroutine never entered dst.Write")
	}
}

func (g *gateWriter) count() int {
	g.mu.Lock()
	defer g.mu.Unlock()
	return len(g.lines)
}

func (g *gateWriter) String() string {
	g.mu.Lock()
	defer g.mu.Unlock()
	return strings.Join(g.lines, "")
}

// TestFlushDrainsPending: N lines written and flushed back-to-back must all
// have reached dst by the time Flush returns — no sleep, no poll. This is
// the contract the fatal exit paths rely on.
func TestFlushDrainsPending(t *testing.T) {
	var buf syncBuf
	w := newNonBlockWriter(&buf, 64)
	const n = 50
	for i := 0; i < n; i++ {
		if _, err := w.Write([]byte(fmt.Sprintf("line-%d\n", i))); err != nil {
			t.Fatalf("write: %v", err)
		}
	}
	if got := w.Flush(2 * time.Second); got != 0 {
		t.Fatalf("Flush reported %d entries still pending, want 0", got)
	}
	if got := strings.Count(buf.String(), "\n"); got != n {
		t.Fatalf("dst has %d lines after Flush, want %d; buf=%q", got, n, buf.String())
	}
	w.Close()
}

// TestFlushEmptyWriter: flushing an idle writer returns 0 immediately.
func TestFlushEmptyWriter(t *testing.T) {
	var buf syncBuf
	w := newNonBlockWriter(&buf, 16)
	if got := w.Flush(0); got != 0 { // timeout<=0 → DefaultFlushTimeout, still instant
		t.Fatalf("Flush on empty writer = %d, want 0", got)
	}
	w.Close()
}

// TestDropWhenFullSemanticsUnchanged: with the drain goroutine pinned inside
// a blocked dst.Write, lines beyond the buffer capacity must still be
// dropped (the non-blocking contract must not turn into an unbounded queue),
// and after the gate opens Flush delivers exactly the queued lines.
func TestDropWhenFullSemanticsUnchanged(t *testing.T) {
	g := newGateWriter()
	w := newNonBlockWriter(g, 16)
	if _, err := w.Write([]byte("first\n")); err != nil { // consumed by the goroutine, now blocked in dst.Write
		t.Fatalf("write: %v", err)
	}
	g.waitEntered(t)
	const extra = 20 // 16 fit the buffer, 4 must drop
	for i := 0; i < extra; i++ {
		_, _ = w.Write([]byte(fmt.Sprintf("q%02d\n", i)))
	}
	// 1 line in-flight inside dst.Write + 16 queued; exactly 4 dropped.
	if p := w.pending.Load(); p != 17 {
		t.Fatalf("pending = %d, want 17 (1 in-flight + 16 queued) — drop semantics broken", p)
	}
	g.openGate()
	if got := w.Flush(2 * time.Second); got != 0 {
		t.Fatalf("Flush reported %d pending after gate open, want 0", got)
	}
	if got := g.count(); got != 17 {
		t.Fatalf("dst got %d lines, want 17 (1 in-flight + 16 queued)", got)
	}
	all := g.String()
	for _, want := range []string{"first\n", "q00\n", "q15\n"} {
		if !strings.Contains(all, want) {
			t.Fatalf("dst missing queued line %q; got %q", want, all)
		}
	}
	for _, dropped := range []string{"q16\n", "q19\n"} {
		if strings.Contains(all, dropped) {
			t.Fatalf("dropped line %q was delivered anyway; got %q", dropped, all)
		}
	}
	w.Close()
}

// TestFlushTimeoutReturnsShortfall: with dst stuck, Flush must give up after
// the timeout (never hang) and report the drain shortfall.
func TestFlushTimeoutReturnsShortfall(t *testing.T) {
	g := newGateWriter()
	w := newNonBlockWriter(g, 16)
	if _, err := w.Write([]byte("first\n")); err != nil {
		t.Fatalf("write: %v", err)
	}
	g.waitEntered(t)
	for i := 0; i < 16; i++ {
		_, _ = w.Write([]byte(fmt.Sprintf("s%02d\n", i)))
	}
	start := time.Now()
	got := w.Flush(100 * time.Millisecond)
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Fatalf("Flush blocked for %v, want roughly the 100ms timeout", elapsed)
	}
	if got != 17 {
		t.Fatalf("Flush shortfall = %d, want 17 (1 in-flight + 16 queued)", got)
	}
	g.openGate()
	if got := w.Flush(2 * time.Second); got != 0 {
		t.Fatalf("Flush shortfall after gate open = %d, want 0", got)
	}
	w.Close()
}

// TestCloseFlushesPending is the regression test for the red-team PPID
// watchdog log loss: the proxy path returns normally and its deferred
// cleanup closed the writer without waiting for the async drain, so the
// process could exit before buffered lines reached stderr. Close must
// deliver everything queued before it returns.
func TestCloseFlushesPending(t *testing.T) {
	var buf syncBuf
	w := newNonBlockWriter(&buf, 64)
	const n = 50
	for i := 0; i < n; i++ {
		if _, err := w.Write([]byte(fmt.Sprintf("late-%d\n", i))); err != nil {
			t.Fatalf("write: %v", err)
		}
	}
	w.Close() // must flush-and-wait, not just close the channel
	if got := strings.Count(buf.String(), "\n"); got != n {
		t.Fatalf("dst has %d lines right after Close, want %d; buf=%q", got, n, buf.String())
	}
}

// TestFlushAfterCloseWaitsForTail: Flush on a closed writer waits for the
// post-close tail drain and reports 0; late writes stay dropped-and-silent.
func TestFlushAfterCloseWaitsForTail(t *testing.T) {
	var buf syncBuf
	w := newNonBlockWriter(&buf, 32)
	for i := 0; i < 30; i++ {
		_, _ = w.Write([]byte(fmt.Sprintf("tail-%d\n", i)))
	}
	w.Close()
	if got := w.Flush(time.Second); got != 0 {
		t.Fatalf("Flush after Close = %d pending, want 0", got)
	}
	if n, err := w.Write([]byte("post-close\n")); err != nil || n != len("post-close\n") {
		t.Fatalf("write after close: n=%d err=%v", n, err)
	}
	if strings.Contains(buf.String(), "post-close") {
		t.Fatal("write after Close must be dropped")
	}
}

// TestSetupLoggerCleanupFlushes: SetupLogger's cleanup (the deferred
// safelogCleanup in cmd/codegraph-go) must flush queued lines to stderr
// before shutting down — the normal-return exit paths depend on it.
func TestSetupLoggerCleanupFlushes(t *testing.T) {
	r, wp, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	oldStderr := os.Stderr
	os.Stderr = wp
	_, cleanup := SetupLogger("info")
	log.Printf("cleanup-flush-me\n")
	cleanup()
	os.Stderr = oldStderr
	log.SetOutput(os.Stderr)
	wp.Close()

	out := make(chan string, 1)
	go func() {
		data, _ := io.ReadAll(r)
		out <- string(data)
	}()
	select {
	case got := <-out:
		if !strings.Contains(got, "cleanup-flush-me") {
			t.Fatalf("cleanup dropped the buffered line; got %q", got)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out reading flushed stderr")
	}
}

func TestCloseDrainsPromptlyWithoutSelfDeadlock(t *testing.T) {
	var buf syncBuf
	w := newNonBlockWriter(&buf, 32)
	for i := 0; i < 16; i++ {
		_, _ = w.Write([]byte(fmt.Sprintf("p-%02d\n", i)))
	}
	r, wp, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	oldStderr, oldSlog, oldOut, oldFlags := os.Stderr, slog.Default(), log.Writer(), log.Flags()
	os.Stderr = wp
	defer func() {
		os.Stderr = oldStderr
		slog.SetDefault(oldSlog)
		log.SetOutput(oldOut)
		log.SetFlags(oldFlags)
		_ = wp.Close()
	}()
	logger, cleanup := SetupLogger("info")
	logger.Info("prompt-cleanup")
	start := time.Now()
	w.Close()
	cleanup()
	elapsed := time.Since(start)
	_ = wp.Close()
	pipeOut, _ := io.ReadAll(r)
	if elapsed >= 200*time.Millisecond {
		t.Fatalf("Close + cleanup took %v, want < 200ms", elapsed)
	}
	if got := strings.Count(buf.String(), "\n"); got != 16 || w.pending.Load() != 0 {
		t.Fatalf("Close drained %d/16 lines (pending=%d)", got, w.pending.Load())
	}
	if !strings.Contains(string(pipeOut), "prompt-cleanup") {
		t.Fatalf("SetupLogger cleanup lost buffered line: %q", string(pipeOut))
	}

	g := newGateWriter()
	gw := newNonBlockWriter(g, 16)
	_, _ = gw.Write([]byte("head\n"))
	g.waitEntered(t)
	for i := 0; i < 16; i++ {
		_, _ = gw.Write([]byte(fmt.Sprintf("g-%02d\n", i)))
	}
	if rem := gw.Flush(15 * time.Millisecond); rem != 17 {
		t.Fatalf("timed-out Flush shortfall = %d, want 17", rem)
	}
	closedCh := make(chan struct{})
	start = time.Now()
	go func() {
		gw.Close()
		close(closedCh)
	}()
	for !gw.closed.Load() {
		runtime.Gosched()
	}
	g.openGate()
	<-closedCh
	if d := time.Since(start); d >= 200*time.Millisecond {
		t.Fatalf("Close after timed-out Flush took %v, want < 200ms", d)
	}
	if g.count() != 17 || gw.pending.Load() != 0 {
		t.Fatalf("drained %d/17 lines (pending=%d)", g.count(), gw.pending.Load())
	}
}

func TestSetupLoggerScopedCleanupPreservesActiveWriter(t *testing.T) {
	oldStderr, oldSlog, oldOut, oldFlags, oldPrefix := os.Stderr, slog.Default(), log.Writer(), log.Flags(), log.Prefix()
	defer func() {
		os.Stderr = oldStderr
		slog.SetDefault(oldSlog)
		log.SetOutput(oldOut)
		log.SetFlags(oldFlags)
		log.SetPrefix(oldPrefix)
	}()

	r1, wp1, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer r1.Close()
	defer wp1.Close()

	r2, wp2, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer r2.Close()
	defer wp2.Close()

	os.Stderr = wp1
	_, cleanup1 := SetupLogger("info")
	globalMu.Lock()
	w1 := globalWriter
	globalMu.Unlock()
	if w1 == nil {
		t.Fatal("first SetupLogger did not install globalWriter")
	}

	os.Stderr = wp2
	logger2, cleanup2 := SetupLogger("info")
	defer cleanup2()
	globalMu.Lock()
	w2 := globalWriter
	globalMu.Unlock()
	if w2 == nil || w2 == w1 {
		t.Fatalf("second SetupLogger did not install a distinct globalWriter (w1=%p, w2=%p)", w1, w2)
	}
	if !w1.closed.Load() {
		t.Fatal("second SetupLogger did not close superseded writer")
	}

	// Stale cleanup1 must not clear or close the active second writer.
	cleanup1()
	globalMu.Lock()
	gotAfterStale := globalWriter
	globalMu.Unlock()
	if gotAfterStale != w2 {
		t.Fatalf("stale cleanup1 modified globalWriter: got %p, want %p", gotAfterStale, w2)
	}
	if w2.closed.Load() {
		t.Fatal("stale cleanup1 closed active second writer")
	}

	logger2.Info("still-alive-after-stale-cleanup")
	if rem := Flush(2 * time.Second); rem != 0 {
		t.Fatalf("Flush after stale cleanup1 reported %d pending, want 0", rem)
	}

	cleanup2()
	globalMu.Lock()
	gotAfterActive := globalWriter
	globalMu.Unlock()
	if gotAfterActive != nil {
		t.Fatalf("active cleanup2 left globalWriter=%p, want nil", gotAfterActive)
	}
	if !w2.closed.Load() {
		t.Fatal("active cleanup2 did not close second writer")
	}

	_ = wp2.Close()
	out2, err := io.ReadAll(r2)
	if err != nil {
		t.Fatalf("read second pipe: %v", err)
	}
	if !strings.Contains(string(out2), "still-alive-after-stale-cleanup") {
		t.Fatalf("second writer lost log after stale cleanup1: %q", string(out2))
	}
}

func TestSetupLoggerCleanupConcurrentIdempotent(t *testing.T) {
	oldStderr, oldSlog, oldOut, oldFlags, oldPrefix := os.Stderr, slog.Default(), log.Writer(), log.Flags(), log.Prefix()
	defer func() {
		os.Stderr = oldStderr
		slog.SetDefault(oldSlog)
		log.SetOutput(oldOut)
		log.SetFlags(oldFlags)
		log.SetPrefix(oldPrefix)
	}()

	r, wp, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	defer wp.Close()

	os.Stderr = wp
	logger, cleanup := SetupLogger("info")
	globalMu.Lock()
	w := globalWriter
	globalMu.Unlock()
	if w == nil {
		t.Fatal("SetupLogger did not install globalWriter")
	}

	logger.Info("concurrent-cleanup-line")

	const goroutines = 8
	start := make(chan struct{})
	var wg sync.WaitGroup
	for i := 0; i < goroutines; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			cleanup()
		}()
	}
	close(start)
	wg.Wait()
	// Repeated sequential call must also remain a safe no-op.
	cleanup()

	globalMu.Lock()
	got := globalWriter
	globalMu.Unlock()
	if got != nil {
		t.Fatalf("globalWriter=%p after cleanup, want nil", got)
	}
	if !w.closed.Load() {
		t.Fatal("writer not closed after concurrent cleanup")
	}

	_ = wp.Close()
	out, err := io.ReadAll(r)
	if err != nil {
		t.Fatalf("read pipe: %v", err)
	}
	if !strings.Contains(string(out), "concurrent-cleanup-line") {
		t.Fatalf("concurrent cleanup lost buffered line: %q", string(out))
	}
}
