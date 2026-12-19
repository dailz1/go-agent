package engine

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

func (a *article) claimOutput(root string) error {
	if strings.TrimSpace(root) == "" {
		return errors.New("writer: output directory is empty")
	}
	root, err := filepath.Abs(root)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(root, 0o700); err != nil {
		return err
	}
	root, err = filepath.EvalSymlinks(root)
	if err != nil {
		return err
	}
	delivery := filepath.Join(root, a.state.Slug)
	path := filepath.Join(a.dir, "delivery")
	prior, err := os.ReadFile(path)
	switch {
	case err == nil:
		if string(prior) == delivery {
			return nil
		}
		return fmt.Errorf("writer: delivery directory already claimed at %q", prior)
	case !errors.Is(err, os.ErrNotExist):
		return err
	}
	if delivery != a.dir {
		if err := os.Mkdir(delivery, 0o700); err != nil {
			return fmt.Errorf("claim delivery directory %q: %w", delivery, err)
		}
		if err := syncDirectory(root); err != nil {
			return err
		}
	}
	if err := writeFile(path, []byte(delivery)); err != nil {
		return fmt.Errorf("record delivery directory: %w", err)
	}
	return nil
}

func writeFile(path string, data []byte) error {
	return writeFileChecked(path, data, nil)
}

func writeFileChecked(path string, data []byte, check func() error) (err error) {
	dir := filepath.Dir(path)
	f, err := os.CreateTemp(dir, ".writer-*")
	if err != nil {
		return err
	}
	name := f.Name()
	defer func() {
		if err != nil {
			if rm := os.Remove(name); rm != nil && !errors.Is(rm, os.ErrNotExist) {
				err = errors.Join(err, rm)
			}
		}
	}()
	_, err = f.Write(data)
	if err == nil {
		err = f.Sync()
	}
	err = errors.Join(err, f.Close())
	if err != nil {
		return err
	}
	if check != nil {
		if err := check(); err != nil {
			return err
		}
	}
	if err := os.Rename(name, path); err != nil {
		return err
	}
	return syncDirectory(dir)
}

func syncDirectory(path string) error {
	d, err := os.Open(path)
	if err != nil {
		return err
	}
	return errors.Join(d.Sync(), d.Close())
}
