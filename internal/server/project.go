package server

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/dorokuma/codegraph-go/internal/db"
	"github.com/dorokuma/codegraph-go/internal/extraction"
)

// dbEntry wraps a cached project DB with a reference count so concurrent
// tool calls don't race with LRU eviction.
type dbEntry struct {
	db   *db.DB
	refs int32 // atomic: number of in-flight callers using this DB
}

// detectProject tries to find which project the user is asking about
// by matching query/args against project directory names under any workdir.
// Returns the full path to the detected project, or empty string.
// Results are cached to avoid repeated os.ReadDir + stat per workdir.
func (s *Server) detectProject(queries ...string) string {
	// Check if ANY workdir is broad (home-mode).
	anyBroad := false
	for _, wd := range s.Workdirs {
		if extraction.IsBroadWorkdir(wd) {
			anyBroad = true
			break
		}
	}
	if !anyBroad {
		return ""
	}

	dirs := s.detectedProjectDirs()

	// Exact match against the base name.
	for _, q := range queries {
		q = strings.ToLower(strings.TrimSpace(filepath.ToSlash(q)))
		q = strings.TrimPrefix(q, "./")
		q = strings.TrimRight(q, "/")
		if q == "" {
			continue
		}
		for _, fullPath := range dirs {
			base := strings.ToLower(filepath.Base(fullPath))
			if base == q {
				return fullPath
			}
		}
	}

	// Path prefix only: "myrepo/pkg" selects myrepo. A project name appearing
	// as a word in a sentence ("compare this with prism") must not switch DBs.
	for _, q := range queries {
		q = strings.ToLower(strings.TrimSpace(filepath.ToSlash(q)))
		q = strings.TrimPrefix(q, "./")
		q = strings.TrimRight(q, "/")
		if q == "" {
			continue
		}
		for _, fullPath := range dirs {
			base := strings.ToLower(filepath.Base(fullPath))
			if strings.HasPrefix(q, base+"/") {
				return fullPath
			}
		}
	}
	return ""
}

// detectedProjectDirs returns a snapshot of cached project directories under
// configured workdirs (the same list detectProject matches against). The
// cache is populated on first use. Callers must not mutate the returned slice.
func (s *Server) detectedProjectDirs() []string {
	s.DetectMu.Lock()
	if !s.DetectDone {
		for _, wd := range s.Workdirs {
			entries, err := os.ReadDir(wd)
			if err != nil {
				continue
			}
			for _, e := range entries {
				if !e.IsDir() || strings.HasPrefix(e.Name(), ".") {
					continue
				}
				projectDir := filepath.Join(wd, e.Name())
				// Honour the same skip rules the indexer uses: a top-level dir
				// excluded by exclude_dirs (or the built-in list) must not be
				// offered as a home-mode project selector — its index is empty.
				if extraction.ShouldSkipDirIn(wd, projectDir, e.Name()) {
					continue
				}
				if extraction.HasProjectMarker(projectDir) {
					s.DetectDirs = append(s.DetectDirs, projectDir)
				}
			}
		}
		s.DetectDone = true
	}
	// Snapshot the cache under the lock: resetDetect (triggered concurrently
	// by projectPath lookup failures) may clear or replace DetectDirs at any
	// time, so callers must never iterate the live slice (race).
	dirs := make([]string, len(s.DetectDirs))
	copy(dirs, s.DetectDirs)
	s.DetectMu.Unlock()
	return dirs
}

// stripDetectedProjectPrefix drops a leading project directory name from path
// after detectProject consumed it as a home-mode selector (path=myrepo or
// path=myrepo/pkg → "" / "pkg").
func stripDetectedProjectPrefix(path, projectDir string) string {
	path = strings.TrimSpace(path)
	if path == "" || projectDir == "" {
		return path
	}
	base := filepath.Base(projectDir)
	slash := strings.TrimPrefix(filepath.ToSlash(path), "./")
	slash = strings.TrimRight(slash, "/")
	if strings.EqualFold(slash, base) {
		return ""
	}
	pref := base + "/"
	if len(slash) > len(pref) && strings.EqualFold(slash[:len(pref)], pref) {
		return slash[len(pref):]
	}
	return path
}

// adoptDetectedProject sets projectPath from home-mode path/selectors, then
// strips the project name off any path-like fields so they are not re-parsed
// as a subdirectory of that project (path=myrepo must not become myrepo/myrepo).
func (s *Server) adoptDetectedProject(projectPath *string, strip []*string, extra ...string) {
	if projectPath == nil || strings.TrimSpace(*projectPath) != "" {
		return
	}
	var qs []string
	for _, p := range strip {
		if p != nil {
			qs = append(qs, *p)
		}
	}
	qs = append(qs, extra...)
	found := s.detectProject(qs...)
	if found == "" {
		return
	}
	*projectPath = found
	for _, p := range strip {
		if p != nil {
			*p = stripDetectedProjectPrefix(*p, found)
		}
	}
}

// resetDetect clears the detect cache so the next detectProject call rescans
// Workdir. Used when a projectPath lookup fails, indicating the cache may be stale.
func (s *Server) resetDetect() {
	s.DetectMu.Lock()
	s.DetectDone = false
	s.DetectDirs = nil
	s.DetectMu.Unlock()
}

// resolveProjectRoot locates and authorizes the nearest .codegraph root for
// projectPath. Empty projectPath resolves to the session default s.Workdir.
func (s *Server) resolveProjectRoot(projectPath string) (string, error) {
	if strings.TrimSpace(projectPath) == "" {
		return s.Workdir, nil
	}
	abs, err := filepath.Abs(projectPath)
	if err != nil {
		return "", fmt.Errorf("bad projectPath %q: %w", projectPath, err)
	}
	resolved := db.FindNearestCodeGraphRootBounded(abs, extraction.ShouldSkipDirIn)
	if resolved == "" {
		// Cache may be stale — allow detectProject to rescan on next call.
		s.resetDetect()
		return "", fmt.Errorf(
			"no .codegraph index found walking up from %s; pass a path inside an indexed project, or omit projectPath to use the session default",
			s.displayPath(abs),
		)
	}
	// B7/W9: the located project root must live inside a configured workdir
	// (symlink-resolved on both sides); otherwise a projectPath can point the
	// server at any indexed directory on disk.
	if !s.projectRootAllowed(resolved) {
		shown := make([]string, 0, len(s.Workdirs))
		for _, wd := range s.Workdirs {
			shown = append(shown, s.displayRoot(wd))
		}
		return "", fmt.Errorf("project %q outside configured workdirs %v", s.displayPath(abs), shown)
	}
	return resolved, nil
}

// resolveProject picks the DB + root for a read-only tool call.
// Empty projectPath → session default. Non-empty → walk up to nearest .codegraph/.
// Cross-project roots outside s.Workdir / s.ExtraDBs are opened via
// db.OpenReadOnly and cached in s.ProjectCache without holding codegraph.lock,
// avoiding bidirectional ErrIndexInUse deadlocks with subproject daemons.
func (s *Server) resolveProject(projectPath string) (root string, database *db.DB, err error) {
	resolved, err := s.resolveProjectRoot(projectPath)
	if err != nil {
		return "", nil, err
	}
	if resolved == s.Workdir {
		return s.Workdir, s.Database, nil
	}
	// Secondary configured workdirs already hold a long-lived DB for the
	// file watcher — reuse it (no second Open, no ProjectCache refcount).
	s.ExtraMu.Lock()
	if s.ExtraDBs != nil {
		if edb, ok := s.ExtraDBs[resolved]; ok && edb != nil {
			s.ExtraMu.Unlock()
			return resolved, edb, nil
		}
	}
	s.ExtraMu.Unlock()

	s.ProjectMu.Lock()
	defer s.ProjectMu.Unlock()
	if s.ProjectCache == nil {
		s.ProjectCache = map[string]*dbEntry{}
		s.ProjectPendingClose = map[string]*dbEntry{}
		if s.ProjectMaxLRU == 0 {
			s.ProjectMaxLRU = 10 // keep at most 10 cross-project DBs open
		}
	}
	if s.ProjectPendingClose == nil {
		s.ProjectPendingClose = map[string]*dbEntry{}
	}
	if cached, ok := s.ProjectCache[resolved]; ok {
		// Move to end of LRU list (most recently used).
		s.touchProjectLRU(resolved)
		atomic.AddInt32(&cached.refs, 1)
		return resolved, cached.db, nil
	}
	if pending, ok := s.ProjectPendingClose[resolved]; ok {
		delete(s.ProjectPendingClose, resolved)
		if s.ProjectMaxLRU > 0 && len(s.ProjectLRU) >= s.ProjectMaxLRU {
			evict := s.ProjectLRU[0]
			s.ProjectLRU = s.ProjectLRU[1:]
			if e, ok := s.ProjectCache[evict]; ok {
				delete(s.ProjectCache, evict)
				if atomic.LoadInt32(&e.refs) == 0 {
					_ = e.db.Close()
				} else {
					s.ProjectPendingClose[evict] = e
				}
			}
		}
		s.ProjectCache[resolved] = pending
		s.ProjectLRU = append(s.ProjectLRU, resolved)
		atomic.AddInt32(&pending.refs, 1)
		return resolved, pending.db, nil
	}

	var (
		evictedKey   string
		evictedEntry *dbEntry
		didEvict     bool
	)
	// Evict oldest if at capacity. For entries still in use (refs>0),
	// remove from cache+LRU but defer Close to releaseProject via
	// ProjectPendingClose so in-flight callers are not disrupted.
	if s.ProjectMaxLRU > 0 && len(s.ProjectLRU) >= s.ProjectMaxLRU {
		evictedKey = s.ProjectLRU[0]
		if e, ok := s.ProjectCache[evictedKey]; ok {
			s.ProjectLRU = s.ProjectLRU[1:]
			delete(s.ProjectCache, evictedKey)
			evictedEntry = e
			didEvict = true
			if atomic.LoadInt32(&e.refs) > 0 {
				s.ProjectPendingClose[evictedKey] = e
			}
		}
	}
	opened, err := db.OpenReadOnly(resolved)
	if err != nil {
		if didEvict {
			s.ProjectCache[evictedKey] = evictedEntry
			s.ProjectLRU = append([]string{evictedKey}, s.ProjectLRU...)
			delete(s.ProjectPendingClose, evictedKey)
		}
		return "", nil, fmt.Errorf("open index at %s: %w", resolved, err)
	}
	if didEvict && atomic.LoadInt32(&evictedEntry.refs) == 0 {
		_ = evictedEntry.db.Close()
	}
	entry := &dbEntry{db: opened, refs: 1}
	s.ProjectCache[resolved] = entry
	s.ProjectLRU = append(s.ProjectLRU, resolved)
	return resolved, opened, nil
}

// touchProjectLRU moves root to the end of the LRU list (must hold ProjectMu).
func (s *Server) touchProjectLRU(root string) {
	for i, r := range s.ProjectLRU {
		if r == root {
			s.ProjectLRU = append(s.ProjectLRU[:i], s.ProjectLRU[i+1:]...)
			s.ProjectLRU = append(s.ProjectLRU, root)
			return
		}
	}
}

// projectRootAllowed reports whether the resolved project root lies within one
// of the configured workdirs. Both sides are symlink-resolved so a link cannot
// smuggle a project root outside the configured roots (B7/W9).
func (s *Server) projectRootAllowed(root string) bool {
	real, err := filepath.EvalSymlinks(root)
	if err != nil || real == "" {
		real = filepath.Clean(root)
	}
	for _, wd := range s.Workdirs {
		if pathWithinRealRoot(s.realRoot(wd), real) {
			return true
		}
	}
	return false
}

// releaseProject decrements the refcount on a cross-project DB and closes
// it when the count reaches zero AND the entry has been evicted from the
// cache (pending-close). Session-default and Extra (watched secondary)
// roots are no-ops — those DBs are owned for the process lifetime.
func (s *Server) releaseProject(root string) {
	if root == s.Workdir {
		return
	}
	s.ExtraMu.Lock()
	if s.ExtraDBs != nil {
		if _, ok := s.ExtraDBs[root]; ok {
			s.ExtraMu.Unlock()
			return
		}
	}
	s.ExtraMu.Unlock()

	s.ProjectMu.Lock()
	defer s.ProjectMu.Unlock()
	if e, ok := s.ProjectPendingClose[root]; ok {
		if atomic.AddInt32(&e.refs, -1) == 0 {
			_ = e.db.Close()
			delete(s.ProjectPendingClose, root)
		}
		return
	}
	if e, ok := s.ProjectCache[root]; ok {
		atomic.AddInt32(&e.refs, -1)
	}
}

// removeProjectLRU drops root from the LRU list (must hold ProjectMu).
func (s *Server) removeProjectLRU(root string) {
	for i, r := range s.ProjectLRU {
		if r == root {
			s.ProjectLRU = append(s.ProjectLRU[:i], s.ProjectLRU[i+1:]...)
			return
		}
	}
}

// resolveProjectForWrite picks a writable DB + root for write tools
// (store_fact). Primary (s.Workdir) and watched secondary (s.ExtraDBs) roots
// reuse their long-lived writable handles. Any other cross-project root opens
// a short-lived writable handle via db.Open and immediately releases
// codegraph.lock when the returned release callback runs, so the parent daemon
// never holds a subproject's exclusive lock across calls.
func (s *Server) resolveProjectForWrite(projectPath string) (root string, database *db.DB, release func(), err error) {
	resolved, err := s.resolveProjectRoot(projectPath)
	if err != nil {
		return "", nil, func() {}, err
	}
	if resolved == s.Workdir {
		return s.Workdir, s.Database, func() {}, nil
	}
	s.ExtraMu.Lock()
	if s.ExtraDBs != nil {
		if edb, ok := s.ExtraDBs[resolved]; ok && edb != nil {
			s.ExtraMu.Unlock()
			return resolved, edb, func() {}, nil
		}
	}
	s.ExtraMu.Unlock()

	s.ProjectWriteMu.Lock()
	opened, err := db.Open(resolved)
	if err != nil {
		s.ProjectWriteMu.Unlock()
		return "", nil, func() {}, fmt.Errorf("open writable index at %s: %w", resolved, err)
	}
	var once sync.Once
	rel := func() {
		once.Do(func() {
			_ = opened.Close()
			s.ProjectWriteMu.Unlock()
		})
	}
	return resolved, opened, rel, nil
}
