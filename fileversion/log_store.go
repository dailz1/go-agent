package fileversion

import (
	"context"
	"os"
	"path/filepath"
)

func newStore(ctx context.Context, f fsys, root string, info storeInfo) (*Store, error) {
	s := &Store{fs: f, root: root, info: info}
	if err := s.registerHolder(ctx); err != nil {
		return nil, err
	}
	logFile, err := f.OpenFile(filepath.Join(root, logName), os.O_RDWR, 0)
	if err != nil {
		_ = s.Close()
		return nil, err
	}
	s.logFile = logFile
	s.refresh = s.refreshTail
	if err := s.withProject(ctx, func() error { return nil }); err != nil {
		_ = s.Close()
		return nil, err
	}
	return s, nil
}
