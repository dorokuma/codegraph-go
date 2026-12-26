package server

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"path/filepath"
	stdsync "sync"
	"sync/atomic"
	"time"

	"github.com/dorokuma/codegraph-go/internal/config"
	"github.com/dorokuma/codegraph-go/internal/daemon"
	"github.com/dorokuma/codegraph-go/internal/db"
	"github.com/dorokuma/codegraph-go/internal/extraction"
	"github.com/dorokuma/codegraph-go/internal/sync"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// Server holds the shared state for the MCP server: DB, orchestrator, watcher,
// and cross-project cache.
type Server struct {
	Workdir      string
	Workdirs     []string
	Database     *db.DB
	Orchestrator *extraction.Orchestrator
	// Watcher is set from the background index goroutine after auto-sync starts.
	Watcher atomic.Pointer[sync.Watcher]
	// WatcherStartFailed records that the primary watcher could not be started
	// even after the bounded backoff retries in backgroundIndexAndWatch:
	// auto-sync is OFF and file changes are NOT reindexed until the daemon is
	// restarted. The status tool surfaces it ("watcher_active: false") so the
	// blind state is observable instead of living only in the startup log.
	WatcherStartFailed atomic.Bool
	// ExtraWatcherStartFailed records extra workdirs whose watcher could not
	// be started even after the bounded backoff retries in
	// startWatcherWithRetry — the per-root counterpart of WatcherStartFailed
	// for secondary roots: auto-sync is OFF for that root and file changes
	// are NOT reindexed until the daemon is restarted. The status tool
	// surfaces each entry ("watcher_active: false" when the root is
	// resolved) so the blind state is observable instead of living only in
	// the startup log. Guarded by ExtraMu.
	ExtraWatcherStartFailed map[string]bool

	// BgDone signals the background index/watch goroutine to exit.
	BgDone chan struct{}
	BgWg   stdsync.WaitGroup

	// Cross-project cache: resolved .codegraph root → open DB with ref-counting
	// so concurrent tool calls don't race with LRU eviction (W-1).
	ProjectMu           stdsync.Mutex
	ProjectCache        map[string]*dbEntry // guarded by ProjectMu
	ProjectLRU          []string            // ordered by access time; oldest first
	ProjectMaxLRU       int                 // max cached project DBs (0 = unlimited)
	ProjectPendingClose map[string]*dbEntry // evicted but still in use; guarded by ProjectMu
	ProjectWriteMu      stdsync.Mutex       // serializes short-lived cross-project write opens (store_fact)

	// DefReCache avoids recompiling the caller-filter regex per toolCallers
	// invocation. Bounded FIFO (M6): an unbounded cache would leak one entry
	// per distinct symbol name over a long-lived daemon's lifetime.
	DefReCache defReCache

	// pathMu guards realRoots (B6: EvalSymlinks cache for resolvePathIn).
	pathMu    stdsync.Mutex
	realRoots map[string]string // workspace root → symlink-resolved real path

	// detectCache avoids repeated os.ReadDir+stat per tool call in home mode.
	DetectMu   stdsync.Mutex
	DetectDone bool
	DetectDirs []string // cached project directory names under Workdir

	// Extra workdirs: keep DB open + file watcher so secondary roots stay fresh
	// (primary uses Database / Watcher above). Keyed by absolute workdir path.
	// resolveProject reuses these handles so tools never open a second writer.
	ExtraMu       stdsync.Mutex
	ExtraDBs      map[string]*db.DB
	ExtraWatchers map[string]*sync.Watcher
}

// onceRWC closes the underlying ReadWriteCloser at most once.
type onceRWC struct {
	io.ReadWriteCloser
	once stdsync.Once
	err  error
}

func (o *onceRWC) Close() error {
	o.once.Do(func() { o.err = o.ReadWriteCloser.Close() })
	return o.err
}

// RunDirect starts a single-process MCP server (stdio) from config.
// It opens the server state and runs until the transport closes.
func RunDirect(cfg config.Config) error {
	s, cleanup, err := OpenServerState(cfg.Workdir, cfg.Workdirs, cfg.NoSync)
	if err != nil {
		// L4: OpenServerState no longer os.Exit's on DB failure — surface the
		// error so the caller controls the failure path (main logs and exits).
		return fmt.Errorf("open server state: %w", err)
	}
	defer cleanup()

	// Direct mode gets the same write-auth verdict as a daemon session —
	// CODEGRAPH_NO_DAEMON=1 must not be a store_fact backdoor: the process
	// verifies its own /proc ancestry (+ hc terminal when present) exactly
	// like a socket peer. No shared SchemaCache here (one server total).
	srv := NewMCPServerWithAuth(s, daemon.VerifyDirectWriteAuth(), nil)
	// PPID watchdog (B3): cancel the session context so srv.Run returns and
	// the deferred cleanup runs (WAL checkpoint stop, connection close) —
	// no os.Exit, so defers are honored.
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	stopWD := daemon.StartPPIDWatchdog(daemon.PPIDPollInterval(), func() {
		cancel()
	})
	defer stopWD()

	if err := srv.Run(ctx, &mcp.StdioTransport{}); err != nil {
		if errors.Is(err, context.Canceled) {
			// Parent died — graceful shutdown, not a server error.
			return nil
		}
		return fmt.Errorf("server exited: %w", err)
	}
	return nil
}

// RunDaemonProcess starts a daemon-mode MCP server that accepts
// connections via UNIX socket. It is the CODEGRAPH_DAEMON_INTERNAL entry point.
func RunDaemonProcess(cfg config.Config) error {
	var (
		stateOnce stdsync.Once
		s         *Server
		cleanup   func()
		stateErr  error
	)
	// One SchemaCache shared across every per-connection *mcp.Server: the
	// tool's InputSchema is the stable codegraphInputSchema pointer, so the
	// cache resolves it once total instead of once per connection (the old
	// inline literal minted a new pointer per NewMCPServer and defeated the
	// bySchema cache — a per-connection resolved-schema leak).
	schemaCache := mcp.NewSchemaCache()
	ensure := func() error {
		stateOnce.Do(func() {
			s, cleanup, stateErr = OpenServerState(cfg.Workdir, cfg.Workdirs, cfg.NoSync)
		})
		return stateErr
	}
	handler := func(ctx context.Context, rwc io.ReadWriteCloser, auth daemon.WriteAuth) error {
		if err := ensure(); err != nil {
			return err
		}
		// Each connection is one MCP session over the shared Server
		// (DB/watcher/project cache stay singleton). The per-connection
		// *mcp.Server carries THIS connection's write-auth verdict into the
		// store_fact handler, so concurrent sessions each see their own
		// verdict — a read-only client can never ride a writable one.
		mcpSrv := NewMCPServerWithAuth(s, auth, schemaCache)
		// IOTransport closes Reader and Writer separately — once-wrap so the
		// underlying conn is closed exactly once.
		oc := &onceRWC{ReadWriteCloser: rwc}
		ss, err := mcpSrv.Connect(ctx, &mcp.IOTransport{
			Reader: oc,
			Writer: oc,
		}, nil)
		if err != nil {
			return err
		}
		return ss.Wait()
	}
	onReady := func() error {
		return ensure()
	}
	if err := daemon.RunAsDaemonWithAuth(cfg.Workdir, handler, onReady); err != nil {
		if cleanup != nil {
			cleanup()
		}
		return fmt.Errorf("daemon: %w", err)
	}
	if cleanup != nil {
		cleanup()
	}
	return nil
}

// OpenServerState opens DB + orchestrator and kicks background index/watcher.
// workdir is the primary workspace root (first in the workdirs list) for
// backward compatibility; workdirs is the full list of workspace roots.
// Returns an error when the database cannot be opened (L4) instead of
// os.Exit'ing, so callers control the failure path.
func OpenServerState(workdir string, workdirs []string, noSync bool) (*Server, func(), error) {
	if workdirs == nil {
		workdirs = []string{workdir}
	}
	// Audit low: workdir=/ deliberately opens the whole filesystem as the
	// workspace (resolvePathIn's jail is a no-op then). Never silently: a
	// misconfigured daemon must at least say so in its log.
	if filepath.Clean(workdir) == string(filepath.Separator) {
		slog.Warn("workdir is the filesystem root ( / ): the entire disk is the workspace and path jailing is disabled — use a project directory unless full-disk indexing is intended")
	}
	database, err := db.Open(workdir)
	if err != nil {
		slog.Error("open database", "error", err)
		return nil, nil, err
	}

	// Start WAL checkpoint background loop (every 5 minutes).
	walCP := db.NewWALCheckpoint(database, 5*time.Minute)
	walCP.Start()

	orch := extraction.NewOrchestrator(database, workdir)
	s := &Server{
		Workdir:      workdir,
		Workdirs:     workdirs,
		Database:     database,
		Orchestrator: orch,
		BgDone:       make(chan struct{}),
	}
	// Shutdown interrupt for the index loops: when Stop closes BgDone the
	// in-flight IndexAll/RebuildAll/IndexChanges pass winds down within one
	// unit of work instead of blocking BgWg.Wait() for the whole workspace.
	orch.SetDone(s.BgDone)
	s.BgWg.Add(1)
	go backgroundIndexAndWatch(s, noSync)
	cleanup := func() {
		// Signal background goroutine to stop, then wait for it to finish
		// before closing the database.
		close(s.BgDone)
		s.BgWg.Wait()
		walCP.Stop()
		if w := s.Watcher.Load(); w != nil {
			w.Stop()
			// Stop's grace period may expire with a reindex pass still in
			// flight (a single-file reindex can exceed stopGracePeriod). The
			// pass winds down because BgDone is closed, but closing the DB
			// before it finishes would panic: the pass's next d.conn call
			// hits the nil conn Close left behind (use-after-close). Wait it
			// out — no timeout, there is no safe second chance after Close.
			w.WaitIdle()
		}
		s.ExtraMu.Lock()
		for _, w := range s.ExtraWatchers {
			if w != nil {
				w.Stop()
				// Same rule as the primary watcher: wait for the in-flight
				// pass before closing this workdir's DB below.
				w.WaitIdle()
			}
		}
		for _, edb := range s.ExtraDBs {
			if edb != nil {
				_ = edb.Close()
			}
		}
		s.ExtraWatchers = nil
		s.ExtraDBs = nil
		s.ExtraMu.Unlock()
		s.closeProjectCache()
		_ = database.Close()
	}
	return s, cleanup, nil
}

// watcherStartAttempts bounds how many times the background goroutine tries
// to start a watcher before giving up (auto-sync then stays off for the
// daemon's lifetime). watcherStartDelay computes the sleep after failed
// attempt N (N = 1..): exponential 1s/2s/4s/8s/16s. Vars so tests can inject
// a small attempt count and an instant backoff.
var (
	watcherStartAttempts = 5
	watcherStartDelay    = func(attempt int) time.Duration {
		return time.Duration(1<<uint(attempt-1)) * time.Second // 1s, 2s, 4s, 8s, 16s
	}
)

// newWatcher is sync.NewWatcher behind a var so tests can inject
// constructor failures; the retry loop must rebuild the Watcher on every
// attempt (see startWatcherWithRetry).
var newWatcher = sync.NewWatcher

// startWatcherWithRetry creates and starts a watcher for workdir, retrying
// with bounded backoff while Start keeps failing. The self-healing matters
// because Start fails hard exactly when the watch budget is exhausted
// (fs.inotify.max_user_watches, EMFILE) — a transient condition another
// process can cause and later release; without retries the daemon would
// serve a stale index until restart. Start closes its fsnotify handle on
// failure (watcher.go), so every attempt builds a fresh Watcher — a retry on
// the old object would run against a closed handle. Per-subtree add failures
// inside an otherwise successful Start are NOT retried: they degrade by
// design and are counted as blind spots on the watcher itself. Returns the
// running watcher, or nil when every attempt failed or shutdown was
// requested (check BgDone to tell the two apart).
func (s *Server) startWatcherWithRetry(orch *extraction.Orchestrator, workdir string) *sync.Watcher {
	var lastErr error
	for attempt := 1; attempt <= watcherStartAttempts; attempt++ {
		select {
		case <-s.BgDone:
			return nil
		default:
		}
		w, err := newWatcher(orch, workdir)
		if err != nil {
			lastErr = err
			slog.Warn("watcher warning", "workdir", workdir, "attempt", attempt, "error", err)
		} else if err = w.Start(); err != nil {
			// Start already released the fsnotify handle; the next attempt
			// must build a fresh Watcher.
			lastErr = err
			slog.Warn("watcher start warning", "workdir", workdir, "attempt", attempt, "error", err)
		} else {
			return w
		}
		if attempt < watcherStartAttempts {
			select {
			case <-s.BgDone:
				return nil
			case <-time.After(watcherStartDelay(attempt)):
			}
		}
	}
	slog.Warn("watcher start failed after retries; auto-sync stays off until restart", "workdir", workdir, "attempts", watcherStartAttempts, "error", lastErr)
	return nil
}

// indexPrimaryWorkdir runs the primary workdir's background index pass:
// schema-revision check, rebuild-or-index with revision marking, then the
// optional git-status assist for edits missed while nothing was watching.
// Returns false when BgDone fired — the caller exits without touching any
// further workdir or the watcher.
func indexPrimaryWorkdir(s *Server) bool {
	database := s.Database
	orch := s.Orchestrator
	workdir := s.Workdir

	select {
	case <-s.BgDone:
		return false
	default:
	}

	var files, nodes int
	var err error
	rebuild, oldVer, rebuildErr := database.NeedsRebuild()
	if rebuildErr != nil {
		// B2 (Critical#2 server side): schema state is unknown — e.g. the DB
		// is locked by another process or the meta table is unreadable.
		// Rebuilding or indexing now could double-write or corrupt the
		// index, so log the error and skip this round entirely: no
		// RebuildAll, no IndexAll, no SetSchemaRevision. The watcher below
		// still re-syncs on later changes.
		slog.Error("schema revision check failed; skipping index round", "error", rebuildErr)
		return true
	}

	// serr records a failed SetSchemaRevision; nil means the revision was
	// stored (or RebuildAll handled the marking internally). It gates the
	// success Info below: a failed SetSchemaRevision must not be logged
	// as "indexed … schema=<target>" (SchemaRevision() is the target
	// constant, not what the DB actually holds).
	var serr error
	if rebuild {
		slog.Info("full rebuild", "from", oldVer, "to", db.SchemaRevision())

		select {
		case <-s.BgDone:
			return false
		default:
		}
		func() {
			defer daemon.TrackBackgroundWork()()
			files, nodes, err = orch.RebuildAll()
		}()
		// RebuildAll marks the schema revision only on a complete pass.
		// An interrupted rebuild returns ErrIndexInterrupted and leaves
		// the revision at its old value: the next startup sees
		// NeedsRebuild()==true and re-runs the full rebuild, so a wiped
		// half index is never presented as current.
	} else {
		slog.Info("indexing project in background...")

		select {
		case <-s.BgDone:
			return false
		default:
		}
		func() {
			defer daemon.TrackBackgroundWork()()
			files, nodes, err = orch.IndexAll()
		}()
		if errors.Is(err, extraction.ErrIndexInterrupted) {
			// Shutdown interrupted the pass: do NOT mark the schema
			// revision — the half index must not masquerade as current.
			// Logged as an interruption below, not as success. No retry:
			// BgDone is closed, so every later step in this goroutine
			// bails on it.
		} else if err == nil {
			// Set the schema revision FIRST, then report partial failures:
			// "marked current" must only be logged after the revision is
			// actually stored — a shutdown between the log line and
			// SetSchemaRevision would claim current for an unmarked index.
			serr = database.SetSchemaRevision()
			if serr != nil {
				slog.Warn("set schema revision", "error", serr)
			} else if n := orch.PartialFailures(); n > 0 {
				// M7: extraction failures keep the old index and are retried on
				// the next pass (M2), so marking the revision is safe — but
				// surface the partial-failure count so operators see the index
				// is marked current with gaps. (Panics/H5 and hard errors set
				// err != nil and never reach here.)
				slog.Warn("index marked current with extraction failures; will retry", "failed_files", n)
			}
		}
	}
	if err != nil {
		if errors.Is(err, extraction.ErrIndexInterrupted) {
			slog.Warn("index pass interrupted by shutdown, revision not marked")
		} else {
			slog.Warn("index warning", "error", err)
		}
	} else if serr == nil {
		slog.Info("indexed primary", "files", files, "nodes", nodes, "schema", db.SchemaRevision())
	}

	// Do not start a git probe after shutdown; an already-started probe
	// retains its existing timeout and non-context API.
	select {
	case <-s.BgDone:
		return false
	default:
	}
	// Optional git-status assist: catch edits missed while nothing was watching.
	if dirty := sync.GitDirtySourceFiles(workdir); len(dirty) > 0 {
		select {
		case <-s.BgDone:
			return false
		default:
		}
		var c, n int
		var gerr error
		func() {
			defer daemon.TrackBackgroundWork()()
			c, n, gerr = orch.IndexChanges(dirty)
		}()
		if gerr != nil {
			if errors.Is(gerr, extraction.ErrIndexInterrupted) {
				slog.Warn("index pass interrupted by shutdown, revision not marked")
			} else {
				slog.Warn("git-assist sync", "error", gerr)
			}
		} else if c > 0 {
			slog.Info("git-assist sync", "files", c, "nodes", n)
		}
	}
	return true
}

// indexAndWatchExtraWorkdir indexes one additional (secondary) workdir:
// opens its own DB, runs the same rebuild-or-index revision dance as the
// primary, then either closes the DB (noSync) or keeps it open under
// ExtraDBs with a watcher registered — the same auto-sync parity the
// primary root gets. Returns false when BgDone fired: the caller exits
// without continuing the loop or starting the primary watcher.
func indexAndWatchExtraWorkdir(s *Server, wd string, noSync bool) bool {
	select {
	case <-s.BgDone:
		return false
	default:
	}

	otherDB, oerr := db.Open(wd)
	if oerr != nil {
		slog.Warn("open additional workdir DB", "workdir", wd, "error", oerr)
		return true
	}
	otherOrch := extraction.NewOrchestrator(otherDB, wd)
	otherOrch.SetDone(s.BgDone)
	rebuildNeeded, oldVer, rerr := otherDB.NeedsRebuild()
	if rerr != nil {
		slog.Warn("schema check", "workdir", wd, "error", rerr)
		otherDB.Close()
		return true
	}
	var f2, n2 int
	var err error
	// Same gate as the primary workdir: serr != nil means the revision
	// was NOT stored, so skip the success Info (the Warn above already
	// reported it; NeedsRebuild re-indexes on next startup).
	var serr error
	if rebuildNeeded {
		slog.Info("full rebuild", "workdir", wd, "from", oldVer, "to", db.SchemaRevision())
		func() {
			defer daemon.TrackBackgroundWork()()
			f2, n2, err = otherOrch.RebuildAll()
		}()
	} else {
		slog.Info("indexing", "workdir", wd)
		func() {
			defer daemon.TrackBackgroundWork()()
			f2, n2, err = otherOrch.IndexAll()
		}()
		if errors.Is(err, extraction.ErrIndexInterrupted) {
			// Same rule as the primary workdir: never mark the revision
			// on an interrupted pass — the next startup rebuilds it.
		} else if err == nil {
			// Same ordering as the primary workdir: mark the revision
			// first, log "marked current" only after it is stored (a
			// shutdown in between must not claim an unmarked index).
			serr = otherDB.SetSchemaRevision()
			if serr != nil {
				slog.Warn("set schema revision", "workdir", wd, "error", serr)
			} else if n := otherOrch.PartialFailures(); n > 0 {
				slog.Warn("index marked current with extraction failures; will retry", "workdir", wd, "failed_files", n)
			}
		}
	}
	if err != nil {
		if errors.Is(err, extraction.ErrIndexInterrupted) {
			slog.Warn("index pass interrupted by shutdown, revision not marked", "workdir", wd)
		} else {
			slog.Warn("index warning", "workdir", wd, "error", err)
		}
		_ = otherDB.Close()
		return true
	}
	if serr == nil {
		slog.Info("indexed", "workdir", wd, "files", f2, "nodes", n2)
	}

	// Keep secondary DB open and watch for changes (parity with primary).
	if noSync {
		_ = otherDB.Close()
		return true
	}
	select {
	case <-s.BgDone:
		_ = otherDB.Close()
		return false
	default:
	}
	w2 := s.startWatcherWithRetry(otherOrch, wd)
	if w2 == nil {
		select {
		case <-s.BgDone:
			_ = otherDB.Close()
			return false
		default:
		}
		// Retries exhausted: this secondary root keeps its (stale)
		// index without auto-sync; the DB handle must not leak.
		// Record the failure per root — the counterpart of the
		// primary's WatcherStartFailed below — so status can show
		// "watcher_active: false" for this root instead of leaving
		// the stale-index state in the startup log only.
		s.ExtraMu.Lock()
		if s.ExtraWatcherStartFailed == nil {
			s.ExtraWatcherStartFailed = map[string]bool{}
		}
		s.ExtraWatcherStartFailed[wd] = true
		s.ExtraMu.Unlock()
		_ = otherDB.Close()
		return true
	}
	s.ExtraMu.Lock()
	if s.ExtraDBs == nil {
		s.ExtraDBs = map[string]*db.DB{}
	}
	if s.ExtraWatchers == nil {
		s.ExtraWatchers = map[string]*sync.Watcher{}
	}
	// Drop any stale cross-project cache handle for this root so we
	// never keep two open connections to the same secondary index.
	s.ProjectMu.Lock()
	if e, ok := s.ProjectCache[wd]; ok {
		delete(s.ProjectCache, wd)
		s.removeProjectLRU(wd)
		if atomic.LoadInt32(&e.refs) == 0 {
			_ = e.db.Close()
		} else {
			if s.ProjectPendingClose == nil {
				s.ProjectPendingClose = map[string]*dbEntry{}
			}
			s.ProjectPendingClose[wd] = e
		}
	}
	s.ProjectMu.Unlock()
	s.ExtraDBs[wd] = otherDB
	s.ExtraWatchers[wd] = w2
	s.ExtraMu.Unlock()
	slog.Info("auto-sync enabled", "workdir", wd)
	return true
}

func backgroundIndexAndWatch(s *Server, noSync bool) {
	defer s.BgWg.Done()
	orch := s.Orchestrator
	workdir := s.Workdir

	// --- Primary workdir indexing ---
	if !indexPrimaryWorkdir(s) {
		return
	}

	// --- Additional workdirs indexing (open DB, index, close) ---
	for i, wd := range s.Workdirs {
		if i == 0 {
			continue // primary already indexed
		}
		if !indexAndWatchExtraWorkdir(s, wd, noSync) {
			return
		}
	}

	// --- Watcher (primary workdir) ---
	if noSync {
		return
	}

	select {
	case <-s.BgDone:
		return
	default:
	}
	watcher := s.startWatcherWithRetry(orch, workdir)
	if watcher == nil {
		select {
		case <-s.BgDone:
			return
		default:
		}
		// Observable via status ("watcher_active: false"): auto-sync is off
		// and the index goes stale silently until the daemon restarts.
		s.WatcherStartFailed.Store(true)
		return
	}
	s.Watcher.Store(watcher)
	slog.Info("auto-sync enabled", "workdir", workdir)
}

// closeProjectCache closes all cached cross-project DBs and pending-close
// entries at shutdown. Entries still in use (refs>0) are left for OS cleanup.
func (s *Server) closeProjectCache() {
	s.ProjectMu.Lock()
	defer s.ProjectMu.Unlock()
	for root, e := range s.ProjectCache {
		if atomic.LoadInt32(&e.refs) > 0 {
			continue
		}
		_ = e.db.Close()
		delete(s.ProjectCache, root)
	}
	for root, e := range s.ProjectPendingClose {
		if atomic.LoadInt32(&e.refs) > 0 {
			continue
		}
		_ = e.db.Close()
		delete(s.ProjectPendingClose, root)
	}
	s.ProjectLRU = nil
}
