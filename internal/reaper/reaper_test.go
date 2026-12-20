package reaper

import (
	"slices"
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
	done := []string{"AGENT_JOBS_JOB_ID=finished"}
	procs := []proc.Info{
		{PID: 101, Argv: []string{"/usr/bin/python3", "manage.py", "runserver", "0:8000"}, Age: old, Environ: done},
		{PID: 102, Argv: []string{"node", "/app/node_modules/.bin/vite"}, Age: old, Environ: done},
		{PID: 103, Argv: []string{"node", "node_modules/.bin/vite"}, Age: time.Minute, Environ: done},
		{PID: 104, Argv: []string{"bash", "-c", "npm run dev"}, Age: old, Environ: done},
		{PID: 105, Argv: []string{"tmux", "new", "gunicorn app"}, Age: old, Environ: done},
		{PID: 106, Argv: []string{"gunicorn", "app:wsgi"}, Age: old, Environ: []string{"AGENT_JOBS_JOB_ID=live"}},
		{PID: 107, Argv: []string{"gunicorn", "app:wsgi"}, Age: old, Environ: done, Cgroup: "0::/user.slice/agent-jobs-job-live-a1.service"},
		{PID: 108, Argv: []string{"gunicorn", "app:wsgi"}, Age: old, Environ: done},
		{PID: 109, Argv: []string{"esbuild", "src/main.ts", "--bundle", "--watch"}, Age: old, Environ: done},
		{PID: 110, Argv: []string{"vim", "vite.config.ts"}, Age: old, Environ: done},
		{PID: 111, Argv: []string{"npm", "run", "dev"}, Age: old},
		{PID: 112, Argv: []string{"npm", "run", "dev"}, Age: old, Environ: done, TTY: 34817},
		{PID: 113, Argv: []string{"npm", "run", "dev"}, Age: old, Environ: done},
		{PID: 114, Argv: []string{"npm", "run", "dev"}, Age: old, Environ: done},
	}
	for i := range procs {
		if procs[i].PID != 113 {
			procs[i].Start = uint64(1000 + procs[i].PID)
		}
	}
	var terms, kills []int
	r := Reaper{
		Patterns: patterns, MaxAge: 6 * time.Hour, ActiveJobs: map[string]bool{"live": true},
		List: func(int) ([]proc.Info, error) { return procs, nil },
		Kill: func(pid int, sig syscall.Signal) error {
			if sig == syscall.SIGTERM {
				terms = append(terms, pid)
			} else {
				kills = append(kills, pid)
			}
			return nil
		},
		Alive: func(pid int, start uint64) bool { return pid != 114 && start == uint64(1000+pid) },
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
	if want := []int{101, 102, 108, 109, 114}; !slices.Equal(pids, want) {
		t.Fatalf("selected %v, want %v", pids, want)
	}
	if len(terms)+len(kills) != 0 {
		t.Fatal("dry run signalled processes")
	}
	res, err = r.Run(false)
	if err != nil {
		t.Fatal(err)
	}
	if want := []int{101, 102, 108, 109}; !slices.Equal(terms, want) || !slices.Equal(kills, want) {
		t.Fatalf("SIGTERM %v SIGKILL %v, want %v", terms, kills, want)
	}
	if res[4].Action != "skipped (process exited)" {
		t.Fatalf("exited process action %q", res[4].Action)
	}
}

func TestCompileRejectsBadPattern(t *testing.T) {
	if _, err := Compile([]string{"("}); err == nil {
		t.Fatal("bad pattern accepted")
	}
}
