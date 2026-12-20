// Package sched enforces the global slot limit and one job per workdir using
// OS-level file locks that hold across processes and are released on exit.
package sched

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"path/filepath"
	"time"

	"github.com/xanderwasserman/agent-jobs/internal/fileutil"
)

// Scheduler hands out workdir locks and run slots.
type Scheduler struct {
	Dir   string
	Slots int
	Poll  time.Duration
}

// WorkdirLockPath returns the lock file guarding a checkout. Symlinks are
// resolved so every path to the same directory shares one lock.
func (s Scheduler) WorkdirLockPath(workdir string) string {
	key := filepath.Clean(workdir)
	if resolved, err := filepath.EvalSymlinks(key); err == nil {
		key = resolved
	}
	sum := sha256.Sum256([]byte(key))
	return filepath.Join(s.Dir, "workdir-"+hex.EncodeToString(sum[:8])+".lock")
}

// AcquireWorkdir waits until no other job holds workdir.
func (s Scheduler) AcquireWorkdir(ctx context.Context, workdir string) (*fileutil.Lock, error) {
	path := s.WorkdirLockPath(workdir)
	return s.poll(ctx, func() (*fileutil.Lock, error) { return fileutil.TryLockFile(path) })
}

// AcquireSlot waits until one of the configured run slots is free and holds it.
func (s Scheduler) AcquireSlot(ctx context.Context) (*fileutil.Lock, error) {
	if s.Slots < 1 {
		return nil, errors.New("slots must be at least 1")
	}
	return s.poll(ctx, func() (*fileutil.Lock, error) {
		for i := 0; i < s.Slots; i++ {
			l, err := fileutil.TryLockFile(filepath.Join(s.Dir, fmt.Sprintf("slot-%d.lock", i)))
			if err == nil {
				return l, nil
			}
			if !errors.Is(err, fileutil.ErrLocked) {
				return nil, err
			}
		}
		return nil, fileutil.ErrLocked
	})
}

// InUse counts slots currently held.
func (s Scheduler) InUse() int {
	n := 0
	for i := 0; i < s.Slots; i++ {
		l, err := fileutil.TryLockFile(filepath.Join(s.Dir, fmt.Sprintf("slot-%d.lock", i)))
		if err != nil {
			n++
			continue
		}
		l.Unlock()
	}
	return n
}

func (s Scheduler) poll(ctx context.Context, try func() (*fileutil.Lock, error)) (*fileutil.Lock, error) {
	interval := s.Poll
	if interval <= 0 {
		interval = time.Second
	}
	for {
		l, err := try()
		if err == nil {
			return l, nil
		}
		if !errors.Is(err, fileutil.ErrLocked) {
			return nil, err
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(interval):
		}
	}
}
