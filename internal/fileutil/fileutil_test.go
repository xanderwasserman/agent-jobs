package fileutil

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestWriteAtomic(t *testing.T) {
	p := filepath.Join(t.TempDir(), "f")
	if err := WriteAtomic(p, []byte("one"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := WriteAtomic(p, []byte("two"), 0o640); err != nil {
		t.Fatal(err)
	}
	data, _ := os.ReadFile(p)
	st, _ := os.Stat(p)
	if string(data) != "two" || st.Mode().Perm() != 0o640 {
		t.Fatalf("got %q mode %o", data, st.Mode().Perm())
	}
	entries, _ := os.ReadDir(filepath.Dir(p))
	if len(entries) != 1 {
		t.Fatalf("temporary files left: %v", entries)
	}
}

func TestTryLock(t *testing.T) {
	p := filepath.Join(t.TempDir(), "x.lock")
	l, err := TryLockFile(p)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := TryLockFile(p); !errors.Is(err, ErrLocked) {
		t.Fatalf("second lock: %v", err)
	}
	l.Unlock()
	l2, err := TryLockFile(p)
	if err != nil {
		t.Fatal(err)
	}
	l2.Unlock()
	var nilLock *Lock
	nilLock.Unlock()
}

func TestExpandHome(t *testing.T) {
	t.Setenv("HOME", "/h")
	for in, want := range map[string]string{"~": "/h", "~/a/b": "/h/a/b", "/abs": "/abs", "rel/~": "rel/~", "~user/x": "~user/x"} {
		if got, err := ExpandHome(in); err != nil || got != want {
			t.Errorf("ExpandHome(%q) = %q, %v", in, got, err)
		}
	}
}

func TestFileGrowthTracker(t *testing.T) {
	p := filepath.Join(t.TempDir(), "log")
	now := time.Now()
	tr := NewFileGrowthTracker(p, now)
	if tr.Idle(now.Add(time.Minute)) != time.Minute {
		t.Fatal("idle not measured")
	}
	_ = os.WriteFile(p, []byte("x"), 0o600)
	if tr.Idle(now.Add(2*time.Minute)) != 0 {
		t.Fatal("growth not detected")
	}
}
