package cgdir

import (
	"fmt"
	"golang.org/x/sys/windows"
)

func statIdentity(dir string) (Identity, error) { return DirectoryIdentity(dir) }

// DirectoryIdentity fingerprints a directory without following a reparse point.
func DirectoryIdentity(dir string) (Identity, error) {
	path, err := windows.UTF16PtrFromString(dir)
	if err != nil {
		return Identity{}, err
	}
	h, err := windows.CreateFile(path, windows.FILE_READ_ATTRIBUTES, windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE, nil, windows.OPEN_EXISTING, windows.FILE_FLAG_OPEN_REPARSE_POINT|windows.FILE_FLAG_BACKUP_SEMANTICS, 0)
	if err != nil {
		return Identity{}, err
	}
	defer windows.CloseHandle(h)
	var info windows.ByHandleFileInformation
	if err := windows.GetFileInformationByHandle(h, &info); err != nil {
		return Identity{}, err
	}
	if info.FileAttributes&windows.FILE_ATTRIBUTE_REPARSE_POINT != 0 || info.FileAttributes&windows.FILE_ATTRIBUTE_DIRECTORY == 0 {
		return Identity{}, fmt.Errorf("unsafe index directory: %s", dir)
	}
	return Identity{Dev: uint64(info.VolumeSerialNumber), Ino: uint64(info.FileIndexHigh)<<32 | uint64(info.FileIndexLow)}, nil
}
