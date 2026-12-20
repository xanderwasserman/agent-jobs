package reaper

import (
	"syscall"
	"testing"
	"time"

	"github.com/xanderwasserman/agent-jobs/internal/config"
	"github.com/xanderwasserman/agent-jobs/internal/proc"
)

func TestSelectAndRun(t *testing.T) {
	patterns, err := Compile(config.DefaultReaperPatterns)
	if err != nil {
		t.Fatal(err)
	}
	old := 10 * time.Hour
	procs := []proc.Info{
		{PID: 101, Argv: []string{"/usr/bin/python3", "manage.py", "runserver", "0:8000"}, Age: old},
		{PID: 102, Argv: []string{"node", "/app/node_modules/.bin/vite"}, Age: old},
		{PID: 103, Argv: []string{"node", "node_modules/.bin/vite"}, Age: time.Minute},
		{PID: 104, Argv: []string{"bash", "-c", "npm run dev"}, Age: old},
		{PID: 105, Argv: []string{"tmux", "new", "gunicorn app"}, Age: old},
		{PID: 106, Argv: []string{"gunicorn", "app:wsgi"}, Age: old, Environ: []string{"AGENT_JOBS_JOB_ID=live"}},
		{PID: 107, Argv: []string{"gunicorn", "app:wsgi"}, Age: old, Cgroup: "0::/user.slice/agent-jobs-job-live-a1.service"},
		{PID: 108, Argv: []string{"gunicorn", "app:wsgi"}, Age: old, Environ: []string{"AGENT_JOBS_JOB_ID=finished"}},
		{PID: 109, Argv: []string{"esbuild", "src/main.ts", "--bundle", "--watch"}, Age: old},
		{PID: 110, Argv: []string{"vim", "vite.config.ts"}, Age: old},
	}
	var killed []int
	r := Reaper{
		Patterns: patterns, MaxAge: 6 * time.Hour, ActiveJobs: map[string]bool{"live": true},
		List: func(int) ([]proc.Info, error) { return procs, nil },
		Kill: func(pid int, sig syscall.Signal) error {
			if sig == syscall.SIGTERM {
				killed = append(killed, pid)
			}
			return nil
		},
	}
	res, err := r.Run(true)
	if err != nil {
		t.Fatal(err)
	}
	var pids []int
	for _, c := range res {
		pids = append(pids, c.PID)
		if c.Action != "would terminate" {
			t.Fatalf("dry run action %q", c.Action)
		}
	}
	want := []int{101, 102, 108, 109}
	if len(pids) != len(want) {
		t.Fatalf("selected %v, want %v", pids, want)
	}
	for i := range want {
		if pids[i] != want[i] {
			t.Fatalf("selected %v, want %v", pids, want)
		}
	}
	if len(killed) != 0 {
		t.Fatal("dry run killed processes")
	}
	if _, err := r.Run(false); err != nil {
		t.Fatal(err)
	}
	if len(killed) != 4 {
		t.Fatalf("killed %v", killed)
	}
}

func TestCompileRejectsBadPattern(t *testing.T) {
	if _, err := Compile([]string{"("}); err == nil {
		t.Fatal("bad pattern accepted")
	}
}
