package job

import (
	"os"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestStoreCreateUpdateConcurrent(t *testing.T) {
	s, err := NewStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	j := &Job{ID: NewID(time.Now()), Status: Queued, Attempt: 1, CreatedAt: time.Now()}
	if err := s.Create(j); err != nil {
		t.Fatal(err)
	}
	if err := s.Create(j); err == nil {
		t.Fatal("duplicate create accepted")
	}
	var wg sync.WaitGroup
	for i := 0; i < 20; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, err := s.Update(j.ID, func(j *Job) error {
				j.Notifications = append(j.Notifications, Notification{Event: "x"})
				return nil
			}); err != nil {
				t.Error(err)
			}
		}()
	}
	wg.Wait()
	got, err := s.Load(j.ID)
	if err != nil || len(got.Notifications) != 20 {
		t.Fatalf("lost updates: %v %d", err, len(got.Notifications))
	}
	for _, p := range []string{s.Dir(j.ID), s.Path(j.ID, FileJob)} {
		st, _ := os.Stat(p)
		if st.Mode().Perm()&0o077 != 0 {
			t.Fatalf("%s mode %o", p, st.Mode().Perm())
		}
	}
	if err := s.WriteWebhookKey(j.ID, []byte("k")); err != nil {
		t.Fatal(err)
	}
	if st, _ := os.Stat(s.Path(j.ID, FileWebhookKey)); st.Mode().Perm() != 0o600 {
		t.Fatalf("key mode %o", st.Mode().Perm())
	}
	if data, _ := os.ReadFile(s.Path(j.ID, FileJob)); strings.Contains(string(data), `"k"`) {
		t.Fatal("key in job.json")
	}
}

func TestStoreRejectsBadIDs(t *testing.T) {
	s, _ := NewStore(t.TempDir())
	for _, id := range []string{"", "../x", "a/b", strings.Repeat("a", 65)} {
		if _, err := s.Load(id); err == nil {
			t.Errorf("Load(%q) accepted", id)
		}
	}
	if _, err := s.Load("missing"); err == nil || !strings.Contains(err.Error(), "not found") {
		t.Fatalf("missing: %v", err)
	}
}

func TestNewUUID(t *testing.T) {
	u := NewUUID()
	if len(u) != 36 || u[14] != '4' || u == NewUUID() {
		t.Fatalf("uuid %q", u)
	}
}
