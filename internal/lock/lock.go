package lock

import (
	"fmt"
	"os"
	"path/filepath"
)

// FileLock holds an exclusive advisory lock.
type FileLock struct {
	file *os.File
}

func AcquireExclusive(path string) (*FileLock, error) {
	return acquire(path, false)
}

// TryAcquireExclusive returns (nil, false, nil) when the lock is held.
func TryAcquireExclusive(path string) (*FileLock, bool, error) {
	l, err := acquire(path, true)
	if wouldBlock(err) {
		return nil, false, nil
	}
	return l, err == nil, err
}

func acquire(path string, nonblocking bool) (*FileLock, error) {
	f, err := openLockFile(path)
	if err != nil {
		return nil, err
	}
	if err := lockFile(f, nonblocking); err != nil {
		_ = f.Close()
		return nil, fmt.Errorf("lock %s: %w", path, err)
	}
	return &FileLock{file: f}, nil
}

// Close releases the lock and closes the underlying file descriptor.
func (l *FileLock) Close() error {
	if l == nil || l.file == nil {
		return nil
	}
	f := l.file
	l.file = nil
	unlockErr := unlockFile(f)
	closeErr := f.Close()
	if unlockErr != nil {
		return unlockErr
	}
	return closeErr
}

func openLockFile(path string) (*os.File, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, fmt.Errorf("mkdir lock parent %s: %w", filepath.Dir(path), err)
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, fmt.Errorf("open lock file %s: %w", path, err)
	}
	return f, nil
}
