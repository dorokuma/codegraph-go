//go:build !unix && !windows

package daemon

// Non-unix fallback: there is no syscall.Stat_t to fingerprint directories
// with, so identity verification degrades to "always matches" and every
// removal behaves exactly as before this change. The .codegraph symlink
// jail (cgdir.Ensure, run by Start and db.Open) remains the guard line.

// dev/ino stay present (always zero) so the fingerprint fields in LockInfo and
// the comparisons in lock.go compile unchanged on this platform. Two zero
// pairs always compare equal, which is exactly the intended degradation.
type dirIdentity struct {
	dev uint64
	ino uint64
}

func statDirIdentity(dir string) (*dirIdentity, error) { return &dirIdentity{}, nil }

func (id *dirIdentity) matches(dir string) bool { return true }
