package db

import (
	"fmt"
	"os"
	"path/filepath"

	"golang.org/x/sys/windows"
)

// Omit FILE_SHARE_DELETE while the DB is open so a competing writer cannot
// rename the validated directory or replace the lock file beneath the owner.
type pinnedDir struct {
	file     *os.File
	database *os.File
}

func openPinned(path string, access, disposition uint32, directory bool) (*os.File, error) {
	name, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return nil, err
	}
	flags := uint32(windows.FILE_FLAG_OPEN_REPARSE_POINT)
	share := uint32(windows.FILE_SHARE_READ | windows.FILE_SHARE_WRITE)
	if directory {
		share = windows.FILE_SHARE_READ
		flags |= windows.FILE_FLAG_BACKUP_SEMANTICS
	}
	h, err := windows.CreateFile(name, access, share, nil, disposition, flags, 0)
	if err != nil {
		return nil, err
	}
	var info windows.ByHandleFileInformation
	if err = windows.GetFileInformationByHandle(h, &info); err != nil || info.FileAttributes&windows.FILE_ATTRIBUTE_REPARSE_POINT != 0 || (info.FileAttributes&windows.FILE_ATTRIBUTE_DIRECTORY != 0) != directory || (!directory && info.NumberOfLinks != 1) {
		windows.CloseHandle(h)
		if err != nil {
			return nil, err
		}
		return nil, fmt.Errorf("unsafe index path: %s", path)
	}
	return os.NewFile(uintptr(h), path), nil
}

func pinDir(dir string) (*pinnedDir, error) {
	f, err := openPinned(dir, windows.FILE_READ_ATTRIBUTES, windows.OPEN_EXISTING, true)
	if err != nil {
		return nil, err
	}
	return &pinnedDir{file: f}, nil
}
func (p *pinnedDir) close() error {
	if p.database != nil {
		_ = p.database.Close()
	}
	return p.file.Close()
}
func (p *pinnedDir) openLockFile(dir, name string) (*os.File, error) {
	return openPinned(filepath.Join(dir, name), windows.GENERIC_READ|windows.GENERIC_WRITE, windows.OPEN_ALWAYS, false)
}
func (p *pinnedDir) recheckDir(dir string) error {
	for _, name := range []string{"codegraph.db-wal", "codegraph.db-shm", "codegraph.db-journal"} {
		path := filepath.Join(dir, name)
		f, err := openPinned(path, windows.FILE_READ_ATTRIBUTES, windows.OPEN_EXISTING, false)
		if os.IsNotExist(err) {
			continue
		}
		if err != nil {
			return err
		}
		if err = f.Close(); err != nil {
			return err
		}
	}
	// Keep the validated database leaf bound until SQLite has closed.
	f, err := openPinned(filepath.Join(dir, "codegraph.db"), windows.FILE_READ_ATTRIBUTES, windows.OPEN_ALWAYS, false)
	p.database = f
	return err
}
func (p *pinnedDir) recheckChild(dir, name, path string) error {
	f, err := openPinned(path, windows.FILE_READ_ATTRIBUTES, windows.OPEN_EXISTING, false)
	if err != nil {
		return err
	}
	return f.Close()
}
