package daemon

import "github.com/dorokuma/codegraph-go/internal/cgdir"

type dirIdentity struct{ dev, ino uint64 }

func statDirIdentity(dir string) (*dirIdentity, error) {
	id, err := cgdir.DirectoryIdentity(dir)
	if err != nil {
		return nil, err
	}
	return &dirIdentity{id.Dev, id.Ino}, nil
}
func (id *dirIdentity) matches(dir string) bool {
	cur, err := statDirIdentity(dir)
	return err == nil && *cur == *id
}
