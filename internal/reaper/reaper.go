// Package reaper finds and stops leaked dev servers and file watchers that
// outlived the jobs that started them.
package reaper

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/xanderwasserman/agent-jobs/internal/proc"
)

// Shells and multiplexers whose command lines may quote a dev server command
// without being one.
var wrappers = []string{"sh", "bash", "dash", "zsh", "fish", "ksh", "tmux", "screen", "ssh", "sudo",
	"su", "env", "nohup", "timeout", "watch", "script", "systemd-run", "agent-jobs", "claude", "agy", "codex", "gemini"}

// Candidate is a process selected for reaping.
type Candidate struct {
	PID     int           `json:"pid"`
	Age     time.Duration `json:"age_ns"`
	Command string        `json:"command"`
	Action  string        `json:"action"`
}

// Reaper selects and stops stale processes owned by the current user.
type Reaper struct {
	Patterns []*regexp.Regexp
	MaxAge   time.Duration
	Grace    time.Duration
	// ActiveJobs holds ids of running jobs whose processes must be kept.
	ActiveJobs map[string]bool
	List       func(uid int) ([]proc.Info, error)
	Kill       func(pid int, sig syscall.Signal) error
	// Alive reports whether pid still is the process that started at start.
	Alive func(pid int, start uint64) bool
}

// Compile turns pattern strings into regular expressions.
func Compile(patterns []string) ([]*regexp.Regexp, error) {
	out := make([]*regexp.Regexp, 0, len(patterns))
	for _, p := range patterns {
		re, err := regexp.Compile(p)
		if err != nil {
			return nil, fmt.Errorf("reaper pattern %q: %w", p, err)
		}
		out = append(out, re)
	}
	return out, nil
}

// jobMarker returns the AGENT_JOBS_JOB_ID a process inherited from a job's
// engine, or "".
func jobMarker(p proc.Info) string {
	for _, kv := range p.Environ {
		if id, ok := strings.CutPrefix(kv, "AGENT_JOBS_JOB_ID="); ok {
			return id
		}
	}
	return ""
}

// Select returns leftovers of finished jobs: processes that carry the job
// marker of a job that is no longer active, have no controlling terminal,
// match a pattern and are older than MaxAge. Processes a person started
// outside agent-jobs carry no marker and are never selected.
func (r Reaper) Select() ([]proc.Info, error) {
	list := r.List
	if list == nil {
		list = proc.List
	}
	procs, err := list(os.Getuid())
	if err != nil {
		return nil, err
	}
	self := os.Getpid()
	var out []proc.Info
	for _, p := range procs {
		if p.PID == self || len(p.Argv) == 0 || p.Start == 0 || p.TTY != 0 || p.Age < r.MaxAge {
			continue
		}
		if slices.Contains(wrappers, filepath.Base(p.Argv[0])) {
			continue
		}
		if jobMarker(p) == "" || r.inActiveJob(p) {
			continue
		}
		cmdline := strings.Join(p.Argv, " ")
		for _, re := range r.Patterns {
			if re.MatchString(cmdline) {
				out = append(out, p)
				break
			}
		}
	}
	return out, nil
}

func (r Reaper) inActiveJob(p proc.Info) bool {
	if r.ActiveJobs[jobMarker(p)] {
		return true
	}
	for id := range r.ActiveJobs {
		if strings.Contains(p.Cgroup, "agent-jobs-job-"+id+"-") {
			return true
		}
	}
	return false
}

// Run selects stale processes and, unless dryRun, sends SIGTERM and then
// SIGKILL to any that survive the grace period. Each signal is sent only
// after checking that the pid still belongs to the selected process.
func (r Reaper) Run(dryRun bool) ([]Candidate, error) {
	procs, err := r.Select()
	if err != nil {
		return nil, err
	}
	kill := r.Kill
	if kill == nil {
		kill = syscall.Kill
	}
	alive := r.Alive
	if alive == nil {
		alive = proc.Alive
	}
	out := make([]Candidate, 0, len(procs))
	signalled := make([]bool, len(procs))
	for i, p := range procs {
		c := Candidate{PID: p.PID, Age: p.Age, Command: strings.Join(p.Argv, " "), Action: "would terminate"}
		switch {
		case dryRun:
		case !alive(p.PID, p.Start):
			c.Action = "skipped (process exited)"
		default:
			c.Action = "terminated"
			if err := kill(p.PID, syscall.SIGTERM); err != nil {
				c.Action = "error: " + err.Error()
			} else {
				signalled[i] = true
			}
		}
		out = append(out, c)
	}
	if dryRun || !slices.Contains(signalled, true) {
		return out, nil
	}
	time.Sleep(r.Grace)
	for i, p := range procs {
		if signalled[i] && alive(p.PID, p.Start) && kill(p.PID, syscall.SIGKILL) == nil {
			out[i].Action = "killed"
		}
	}
	return out, nil
}
