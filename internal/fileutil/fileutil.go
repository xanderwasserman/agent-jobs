// Package fileutil provides atomic file writes, advisory file locks and path helpers.
package fileutil

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"
)

// WriteAtomic writes data to path through a temporary file in the same directory
// followed by a rename, so readers never observe a partial file.
func WriteAtomic(path string, data []byte, perm os.FileMode) error {
	dir := filepath.Dir(path)
	tmp, err := os.CreateTemp(dir, "."+filepath.Base(path)+".tmp-*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	cleanup := func() { _ = os.Remove(tmpName) }
	if err := tmp.Chmod(perm); err != nil {
		_ = tmp.Close()
		cleanup()
		return err
	}
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		cleanup()
		return err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		cleanup()
		return err
	}
	if err := tmp.Close(); err != nil {
		cleanup()
		return err
	}
	if err := os.Rename(tmpName, path); err != nil {
		cleanup()
		return err
	}
	return nil
}

// Lock is an exclusive advisory lock held on an open file.
type Lock struct {
	f *os.File
}

// ErrLocked reports that a non-blocking lock attempt found the lock held.
var ErrLocked = errors.New("lock is held by another process")

func openLockFile(path string) (*os.File, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, err
	}
	return os.OpenFile(path, os.O_RDWR|os.O_CREATE, 0o600)
}

// LockFile blocks until an exclusive lock on path is acquired.
func LockFile(path string) (*Lock, error) {
	f, err := openLockFile(path)
	if err != nil {
		return nil, err
	}
	for {
		err = syscall.Flock(int(f.Fd()), syscall.LOCK_EX)
		if err != syscall.EINTR {
			break
		}
	}
	if err != nil {
		_ = f.Close()
		return nil, fmt.Errorf("lock %s: %w", path, err)
	}
	return &Lock{f: f}, nil
}

// TryLockFile acquires an exclusive lock on path without blocking. It returns
// ErrLocked when another holder owns the lock.
func TryLockFile(path string) (*Lock, error) {
	f, err := openLockFile(path)
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		_ = f.Close()
		if errors.Is(err, syscall.EWOULDBLOCK) {
			return nil, ErrLocked
		}
		return nil, fmt.Errorf("lock %s: %w", path, err)
	}
	return &Lock{f: f}, nil
}

// Unlock releases the lock. It is safe to call on a nil lock.
func (l *Lock) Unlock() {
	if l == nil || l.f == nil {
		return
	}
	_ = syscall.Flock(int(l.f.Fd()), syscall.LOCK_UN)
	_ = l.f.Close()
	l.f = nil
}

// ExpandHome replaces a leading "~" or "~/" with the current user's home directory.
func ExpandHome(p string) (string, error) {
	if p != "~" && !strings.HasPrefix(p, "~/") {
		return p, nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("expand %q: %w", p, err)
	}
	if p == "~" {
		return home, nil
	}
	return filepath.Join(home, p[2:]), nil
}

// FileGrowthTracker reports how long ago a file last changed size.
type FileGrowthTracker struct {
	path     string
	lastSize int64
	lastGrow time.Time
}

// NewFileGrowthTracker starts tracking path from now.
func NewFileGrowthTracker(path string, now time.Time) *FileGrowthTracker {
	t := &FileGrowthTracker{path: path, lastGrow: now, lastSize: -1}
	if st, err := os.Stat(path); err == nil {
		t.lastSize = st.Size()
	}
	return t
}

// Idle returns the duration since the file last grew, observed at now.
func (t *FileGrowthTracker) Idle(now time.Time) time.Duration {
	size := int64(-1)
	if st, err := os.Stat(t.path); err == nil {
		size = st.Size()
	}
	if size != t.lastSize {
		t.lastSize = size
		t.lastGrow = now
	}
	return now.Sub(t.lastGrow)
}
