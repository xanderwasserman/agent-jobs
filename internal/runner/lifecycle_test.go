package runner

import (
	"context"
	"errors"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/xanderwasserman/agent-jobs/internal/engine"
	"github.com/xanderwasserman/agent-jobs/internal/job"
	"github.com/xanderwasserman/agent-jobs/internal/launch"
)

func TestClassify(t *testing.T) {
	success := engine.Result{Found: true, Success: true}
	failure := engine.Result{Found: true, Error: "tests killed"}
	cases := []struct {
		name   string
		o      outcome
		status job.Status
		note   string
	}{
		{"engine OOM-killed while the worker is stopped",
			outcome{stopped: true, killedByUs: true, exitCode: 137, signal: syscall.SIGKILL, oomBefore: 0, oomAfter: 1},
			job.OOM, "engine was killed by the out-of-memory killer (cgroup oom_kill counter rose from 0 to 1)"},
		{"child OOM, engine succeeds", outcome{result: success, oomBefore: 2, oomAfter: 3}, job.Succeeded, ""},
		{"child OOM, engine reports failure", outcome{result: failure, exitCode: 1, oomBefore: 0, oomAfter: 1},
			job.OOM, "engine was killed by the out-of-memory killer"},
		{"explicit cancel wins over OOM",
			outcome{stopped: true, cancelRequested: true, killedByUs: true, exitCode: 137, oomBefore: 0, oomAfter: 1},
			job.Cancelled, "cancelled by request"},
		{"reported success wins over an explicit cancel",
			outcome{result: success, cancelRequested: true, stopped: true, killedByUs: true},
			job.Succeeded, ""},
		{"success wins over a concurrent stop", outcome{result: success, stopped: true, killedByUs: true}, job.Succeeded, ""},
		{"stop without OOM", outcome{stopped: true, killedByUs: true, exitCode: 137, oomBefore: 0, oomAfter: 0},
			job.Interrupted, "worker was stopped"},
		{"unknown counter", outcome{stopped: true, killedByUs: true, oomBefore: -1, oomAfter: 5}, job.Interrupted, "worker was stopped"},
		{"exit 137 without our kill", outcome{exitCode: 137, signal: syscall.SIGKILL, oomBefore: -1, oomAfter: -1},
			job.OOM, "engine was killed by the out-of-memory killer (exit code 137)"},
		{"reported failure", outcome{result: failure, exitCode: 1, oomBefore: -1, oomAfter: -1}, job.Failed, "engine reported failure: tests killed"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			tc.o.jobID = "j1"
			status, note, _ := classify(tc.o)
			if status != tc.status || !strings.HasPrefix(note, tc.note) {
				t.Fatalf("got %s %q, want %s %q", status, note, tc.status, tc.note)
			}
			if resumable := status == job.OOM || status == job.Interrupted; resumable != strings.HasSuffix(note, job.ResumeNote("j1")) {
				t.Fatalf("%s note %q: resume note present %v", status, note, !resumable)
			}
		})
	}
}

// oomAfterTrigger returns an OOMKills stub that reports 0 until trigger is
// called and 1 afterwards.
func oomAfterTrigger() (func(*job.Job) int, func()) {
	var fired atomic.Bool
	return func(*job.Job) int {
		if fired.Load() {
			return 1
		}
		return 0
	}, func() { fired.Store(true) }
}

func TestOOMNotMaskedByWorkerStop(t *testing.T) {
	h := newHarness(t, nil)
	oom, trigger := oomAfterTrigger()
	h.svc.OOMKills = oom
	t.Setenv("STUB_MODE", "sleep")
	j := h.start(StartOptions{})
	h.waitStatus(j.ID, job.Running)
	trigger()
	h.inline.stop(j)
	if j = h.wait(j.ID); j.Status != job.OOM || !strings.Contains(j.Note, "oom_kill counter rose from 0 to 1") {
		t.Fatalf("job %s: %q", j.Status, j.Note)
	}
}

func TestOOMOfChildProcess(t *testing.T) {
	for result, want := range map[string]job.Status{"success": job.Succeeded, "failure": job.OOM} {
		t.Run(result, func(t *testing.T) {
			h := newHarness(t, nil)
			calls := atomic.Int32{}
			h.svc.OOMKills = func(*job.Job) int {
				if calls.Add(1) > 1 {
					return 1
				}
				return 0
			}
			t.Setenv("STUB_MODE", "childoom")
			t.Setenv("STUB_CHILD_OOM_RESULT", result)
			if j := h.wait(h.start(StartOptions{}).ID); j.Status != want {
				t.Fatalf("got %s %q, want %s", j.Status, j.Note, want)
			}
		})
	}
}

func TestExplicitCancelWithOOM(t *testing.T) {
	h := newHarness(t, nil)
	oom, trigger := oomAfterTrigger()
	h.svc.OOMKills = oom
	t.Setenv("STUB_MODE", "sleep")
	j := h.start(StartOptions{})
	h.waitStatus(j.ID, job.Running)
	trigger()
	if _, err := h.svc.Cancel(context.Background(), j.ID); err != nil {
		t.Fatal(err)
	}
	if j = h.wait(j.ID); j.Status != job.Cancelled {
		t.Fatalf("job %s: %q", j.Status, j.Note)
	}
}

// idleLauncher records launches without starting a worker.
type idleLauncher struct{ launched atomic.Int32 }

func (l *idleLauncher) Name() string                              { return "idle" }
func (l *idleLauncher) Launch(context.Context, launch.Spec) error { l.launched.Add(1); return nil }
func (l *idleLauncher) Active(context.Context, *job.Job) bool     { return false }
func (l *idleLauncher) Stop(context.Context, *job.Job) error      { return nil }
func useIdleLauncher(h *harness) *idleLauncher {
	l := &idleLauncher{}
	h.svc.Launcher = l
	h.svc.LauncherFor = func(string) launch.Launcher { return l }
	h.svc.StopWorker = func(*job.Job) bool { return false }
	return l
}

func TestSweepSparesJustResumedJob(t *testing.T) {
	h := newHarness(t, nil)
	j := h.wait(h.start(StartOptions{}).ID)
	if _, err := h.svc.Store.Update(j.ID, func(j *job.Job) error {
		old := time.Now().Add(-time.Hour).UTC()
		j.CreatedAt, j.QueuedAt = old, old
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	useIdleLauncher(h)
	if _, err := h.svc.Resume(context.Background(), j.ID, ResumeOptions{}); err != nil {
		t.Fatal(err)
	}
	res, err := h.svc.Sweep(context.Background(), false)
	if err != nil || len(res) != 0 {
		t.Fatalf("sweep %v %+v", err, res)
	}
	if cur, _ := h.svc.Store.Load(j.ID); cur.Status != job.Queued || cur.Attempt != 2 {
		t.Fatalf("resumed job %s attempt %d", cur.Status, cur.Attempt)
	}

	h.svc.Now = func() time.Time { return time.Now().Add(2 * SweepGrace) }
	if res, err := h.svc.Sweep(context.Background(), false); err != nil || len(res) != 1 || !res[0].Marked {
		t.Fatalf("sweep after grace %v %+v", err, res)
	}
}

func TestFinishAtMostOnce(t *testing.T) {
	h := newHarness(t, nil)
	useIdleLauncher(h)
	j := h.start(StartOptions{WebhookURL: h.hook.srv.URL})
	mark := func(status job.Status) func(*job.Job) {
		return func(j *job.Job) { j.Status, j.Note = status, string(status) }
	}
	if _, err := h.svc.finish(context.Background(), j.ID, mark(job.Cancelled)); err != nil {
		t.Fatal(err)
	}
	if _, err := h.svc.finish(context.Background(), j.ID, mark(job.Succeeded)); !errors.Is(err, ErrNotActive) {
		t.Fatalf("second finish: %v", err)
	}
	cur, _ := h.svc.Store.Load(j.ID)
	if cur.Status != job.Cancelled || len(cur.Attempts) != 1 || len(cur.Notifications) != 1 || len(h.hook.all()) != 1 {
		t.Fatalf("job %+v, %d webhooks", cur, len(h.hook.all()))
	}
}

func TestForcedCancelRacingWorkerFinishesOnce(t *testing.T) {
	h := newHarness(t, nil)
	t.Setenv("STUB_MODE", "sleep")
	j := h.start(StartOptions{WebhookURL: h.hook.srv.URL})
	h.waitStatus(j.ID, job.Running)
	// The worker is alive but cannot be signalled, so cancel stops the unit
	// and finishes the job while the worker is still cleaning up.
	h.svc.StopWorker = func(*job.Job) bool { return false }
	c, err := h.svc.Cancel(context.Background(), j.ID)
	if err != nil || c.Status != job.Cancelled {
		t.Fatalf("cancel %v %+v", err, c)
	}
	j = h.wait(j.ID)
	if j.Status != job.Cancelled || len(j.Attempts) != 1 || len(j.Notifications) != 1 {
		t.Fatalf("job %s attempts %d notifications %d", j.Status, len(j.Attempts), len(j.Notifications))
	}
	if n := len(h.hook.all()); n != 1 {
		t.Fatalf("%d job.finished webhooks", n)
	}
}

func TestCancelSendsOneFinished(t *testing.T) {
	h := newHarness(t, nil)
	t.Setenv("STUB_MODE", "sleep")
	j := h.start(StartOptions{WebhookURL: h.hook.srv.URL})
	h.waitStatus(j.ID, job.Running)
	if _, err := h.svc.Cancel(context.Background(), j.ID); err != nil {
		t.Fatal(err)
	}
	j = h.wait(j.ID)
	if j.Status != job.Cancelled || len(j.Attempts) != 1 || len(h.hook.all()) != 1 {
		t.Fatalf("job %s attempts %d webhooks %d", j.Status, len(j.Attempts), len(h.hook.all()))
	}
}

func TestStartRequestIDIsIdempotent(t *testing.T) {
	h := newHarness(t, nil)
	l := useIdleLauncher(h)
	o := StartOptions{RequestID: "0f8e6c1a-2b3d-4e5f-8a9b-0c1d2e3f4a5b"}
	a := h.start(o)
	b := h.start(o)
	c := h.start(StartOptions{RequestID: "another-request"})
	if a.ID != b.ID || a.ID == c.ID || l.launched.Load() != 2 {
		t.Fatalf("ids %s %s %s, %d launches", a.ID, b.ID, c.ID, l.launched.Load())
	}
	if jobs, _ := h.svc.Store.List(); len(jobs) != 2 {
		t.Fatalf("%d jobs", len(jobs))
	}
	if _, err := h.svc.Start(context.Background(), StartOptions{RequestID: "../x"}); err == nil {
		t.Fatal("invalid request id accepted")
	}
}

func TestResumeRequestIDIsIdempotent(t *testing.T) {
	h := newHarness(t, nil)
	j := h.wait(h.start(StartOptions{}).ID)
	l := useIdleLauncher(h)
	o := ResumeOptions{RequestID: "resume-1"}
	for i := 0; i < 2; i++ {
		r, err := h.svc.Resume(context.Background(), j.ID, o)
		if err != nil || r.Attempt != 2 {
			t.Fatalf("resume %d: %v %+v", i, err, r)
		}
	}
	if l.launched.Load() != 1 {
		t.Fatalf("%d launches", l.launched.Load())
	}
}
