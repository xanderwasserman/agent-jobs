package sched

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestSlotLimit(t *testing.T) {
	s := Scheduler{Dir: t.TempDir(), Slots: 2, Poll: 10 * time.Millisecond}
	ctx := context.Background()
	a, err := s.AcquireSlot(ctx)
	if err != nil {
		t.Fatal(err)
	}
	b, err := s.AcquireSlot(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if s.InUse() != 2 {
		t.Fatalf("in use %d", s.InUse())
	}
	short, cancel := context.WithTimeout(ctx, 100*time.Millisecond)
	defer cancel()
	if _, err := s.AcquireSlot(short); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("third slot: %v", err)
	}
	got := make(chan error, 1)
	go func() {
		l, err := s.AcquireSlot(ctx)
		if err == nil {
			l.Unlock()
		}
		got <- err
	}()
	time.Sleep(50 * time.Millisecond)
	a.Unlock()
	select {
	case err := <-got:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("waiter not woken after release")
	}
	b.Unlock()
}

func TestWorkdirLock(t *testing.T) {
	s := Scheduler{Dir: t.TempDir(), Slots: 1, Poll: 10 * time.Millisecond}
	ctx := context.Background()
	l, err := s.AcquireWorkdir(ctx, "/repo/a")
	if err != nil {
		t.Fatal(err)
	}
	other, err := s.AcquireWorkdir(ctx, "/repo/b")
	if err != nil {
		t.Fatal("different workdir blocked")
	}
	other.Unlock()
	short, cancel := context.WithTimeout(ctx, 80*time.Millisecond)
	defer cancel()
	if _, err := s.AcquireWorkdir(short, "/repo/a/"); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("same workdir not locked: %v", err)
	}
	l.Unlock()
	again, err := s.AcquireWorkdir(ctx, "/repo/a")
	if err != nil {
		t.Fatal(err)
	}
	again.Unlock()
}

func TestWorkdirLockPathResolvesSymlinks(t *testing.T) {
	dir := t.TempDir()
	real := filepath.Join(dir, "real")
	if err := os.Mkdir(real, 0o700); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(dir, "link")
	if err := os.Symlink(real, link); err != nil {
		t.Fatal(err)
	}
	s := Scheduler{Dir: dir}
	if s.WorkdirLockPath(link) != s.WorkdirLockPath(real) || s.WorkdirLockPath(real+"/") != s.WorkdirLockPath(real) {
		t.Fatal("paths to the same checkout use different locks")
	}
	if s.WorkdirLockPath(filepath.Join(dir, "missing")) == s.WorkdirLockPath(real) {
		t.Fatal("unresolvable path collided")
	}
}
