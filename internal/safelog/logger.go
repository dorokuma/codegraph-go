package safelog

import (
	"log"
	"log/slog"
	"os"
	"strings"
	"sync"
	"time"
)

// writerChCap is the number of log lines that can be buffered before dropping.
const writerChCap = 256

// w is the global non-blocking writer, kept so SetupLogger's cleanup can shut
// down the goroutine.  Package-level var avoids injecting the writer into every
// call site while keeping the API simple.
var (
	globalWriter *nonBlockWriter
	globalMu     sync.Mutex
)

// SetupLogger creates a non-blocking writer wrapping os.Stderr, configures the
// standard log package to use it (so legacy log.Printf calls are non-blocking),
// and returns a *slog.Logger (also set as the default via slog.SetDefault) and
// a cleanup function that drains and shuts down the background goroutine.
//
// level is a case-insensitive string: "debug", "info", "warn", "error".
// On unrecognised values "info" is used.
func SetupLogger(level string) (*slog.Logger, func()) {
	globalMu.Lock()

	prev := globalWriter
	w := newNonBlockWriter(os.Stderr, writerChCap)
	globalWriter = w

	// H1: every byte that reaches the writer passes through the scrubbing
	// writer, so legacy log.Printf / log.Fatalf calls in lower layers (db,
	// extraction, …) — which bypass the slog handler — are secret-scrubbed
	// too. The slog handler additionally blanks whole values under sensitive
	// keys via ReplaceAttr before formatting.
	scrub := &scrubbingWriter{w: w}

	// Route the standard log package through the non-blocking writer so all
	// existing log.Printf / log.Fatalf calls in lower layers (db, extraction,
	// …) are non-blocking without needing source changes.
	log.SetOutput(scrub)
	log.SetFlags(log.LstdFlags)

	// Build a slog.TextHandler that writes to the non-blocking writer.
	levelVar := new(slog.LevelVar)
	levelVar.Set(parseLevel(level))
	textHandler := slog.NewTextHandler(scrub, &slog.HandlerOptions{
		Level:       levelVar,
		ReplaceAttr: redactAttr,
	})
	logger := slog.New(textHandler)
	slog.SetDefault(logger)

	globalMu.Unlock()

	// Close any superseded writer outside globalMu so a slow/blocked previous
	// stderr cannot stall concurrent Flush or cleanup calls.
	if prev != nil {
		prev.Close()
	}

	var once sync.Once
	cleanup := func() {
		once.Do(func() {
			globalMu.Lock()
			if globalWriter == w {
				globalWriter = nil
			}
			globalMu.Unlock()
			w.Close()
		})
	}

	return logger, cleanup
}

// parseLevel converts a string to slog.Level. Defaults to LevelInfo.
func parseLevel(s string) slog.Level {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "debug":
		return slog.LevelDebug
	case "info":
		return slog.LevelInfo
	case "warn", "warning":
		return slog.LevelWarn
	case "error":
		return slog.LevelError
	default:
		return slog.LevelInfo
	}
}

// Flush waits, bounded by timeout, for log lines still queued in the global
// non-blocking writer (installed by SetupLogger) to reach stderr, and returns
// the number of entries left unwritten (0 = fully drained; see
// nonBlockWriter.Flush for the exact contract). timeout<=0 means
// DefaultFlushTimeout. It is a safe no-op returning 0 when SetupLogger has
// not been called or its cleanup already ran.
//
// Fatal exit paths in cmd/codegraph-go call this before os.Exit: without the
// flush, every line still sitting in the async buffer — including the fatal
// message itself — was silently dropped (red team: `codegraph init` on a
// symlinked .codegraph exited rc=1 with 0 bytes on stderr, the db.Open
// rejection entirely invisible).
func Flush(timeout time.Duration) int {
	globalMu.Lock()
	w := globalWriter
	globalMu.Unlock()
	if w == nil {
		return 0
	}
	return w.Flush(timeout)
}
