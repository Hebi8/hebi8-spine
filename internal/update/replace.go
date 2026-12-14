package update

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
)

func (u *Updater) stageBinary(dir, archive, name string) (string, error) {
	f, err := os.CreateTemp(dir, ".h8s-update-*")
	if err != nil {
		return "", err
	}
	_, err = ExtractBinary(archive, name, BinaryName(u.GOOS), f, u.maxBinary)
	if err == nil {
		err = f.Chmod(0755)
	}
	if err == nil {
		err = f.Sync()
	}
	if closeErr := f.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		os.Remove(f.Name())
		return "", err
	}
	return f.Name(), nil
}

func (u *Updater) replaceBinary(path, staged string) error {
	if u.GOOS != "windows" {
		if err := os.Rename(staged, path); err != nil {
			return err
		}
		// The replacement is complete even on filesystems without directory sync.
		_ = syncDir(filepath.Dir(path))
		return nil
	}
	// Windows permits moving a running executable but not overwriting it.
	old := path + ".old"
	if err := os.Remove(old); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if err := os.Rename(path, old); err != nil {
		return err
	}
	if err := os.Rename(staged, path); err != nil {
		if rollback := os.Rename(old, path); rollback != nil {
			return fmt.Errorf("install failed: %w (rollback failed: %v)", err, rollback)
		}
		return err
	}
	_ = os.Remove(old) // May stay locked until the old process exits.
	return nil
}
