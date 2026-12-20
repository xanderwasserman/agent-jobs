package doctor

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/xanderwasserman/agent-jobs/internal/engine"
)

func TestReportFailedAndPrint(t *testing.T) {
	r := &Report{}
	r.Add(engine.Pass, "git", "git version %d", 2)
	r.Add(engine.Warn, "gh", "not found")
	if r.Failed() {
		t.Fatal("warnings reported as failure")
	}
	r.Add(engine.Fail, "state dir", "broken")
	if !r.Failed() {
		t.Fatal("failure not reported")
	}
	var out bytes.Buffer
	r.Print(&out)
	for _, want := range []string{"PASS  git", "git version 2", "WARN  gh", "FAIL  state dir", "1 passed, 1 warnings, 1 failed"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("output lacks %q:\n%s", want, out.String())
		}
	}
}

func lastCheck(r *Report) Check { return r.Checks[len(r.Checks)-1] }

func TestCheckStateDir(t *testing.T) {
	root := t.TempDir()

	r := &Report{}
	dir := filepath.Join(root, "state")
	checkStateDir(r, dir)
	if c := lastCheck(r); c.Status != engine.Pass {
		t.Fatalf("new dir: %+v", c)
	}
	if st, err := os.Stat(dir); err != nil || st.Mode().Perm() != 0o700 {
		t.Fatalf("state dir not created private: %v", err)
	}
	if entries, _ := os.ReadDir(dir); len(entries) != 0 {
		t.Fatalf("probe left behind: %v", entries)
	}

	if err := os.Chmod(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	checkStateDir(r, dir)
	if c := lastCheck(r); c.Status != engine.Warn || !strings.Contains(c.Message, "chmod 700") {
		t.Fatalf("open dir: %+v", c)
	}

	file := filepath.Join(root, "file")
	if err := os.WriteFile(file, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	checkStateDir(r, filepath.Join(file, "state"))
	if c := lastCheck(r); c.Status != engine.Fail {
		t.Fatalf("unusable dir: %+v", c)
	}
}
