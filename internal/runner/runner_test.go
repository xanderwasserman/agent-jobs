package runner

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/xanderwasserman/agent-jobs/internal/codecheck"
	"github.com/xanderwasserman/agent-jobs/internal/config"
	"github.com/xanderwasserman/agent-jobs/internal/job"
	"github.com/xanderwasserman/agent-jobs/internal/webhook"
)

const secretKey = "wh-secret-0123456789"

func TestWritingJobWebhookAndKeyHandling(t *testing.T) {
	h := newHarness(t, nil)
	argvFile := filepath.Join(h.tmp, "argv")
	stdinFile := filepath.Join(h.tmp, "stdin")
	t.Setenv("STUB_ARGV_FILE", argvFile)
	t.Setenv("STUB_STDIN_FILE", stdinFile)

	j := h.start(StartOptions{Caller: "tester", CallerID: "c-42", WebhookURL: h.hook.srv.URL + "/hook",
		WebhookKey: []byte(secretKey), WebhookScheme: "Bearer", PromptFile: h.prompt("write the report")})
	if j.Status != job.Queued || j.Attempt != 1 || j.SessionID == "" {
		t.Fatalf("initial job %+v", j)
	}
	j = h.wait(j.ID)
	if j.Status != job.Succeeded || *j.ExitCode != 0 || j.ResultSummary != "done: write the report" || *j.CostUSD != 0.5 {
		t.Fatalf("final job %+v", j)
	}

	st, err := os.Stat(h.svc.Store.Path(j.ID, job.FileWebhookKey))
	if err != nil || st.Mode().Perm() != 0o600 {
		t.Fatalf("webhook.key: %v mode %o", err, st.Mode().Perm())
	}
	reqs := h.hook.all()
	if len(reqs) != 1 || reqs[0].Header.Get("Authorization") != "Bearer "+secretKey {
		t.Fatalf("webhook requests %+v", reqs)
	}
	var p map[string]any
	if err := json.Unmarshal([]byte(reqs[0].Body), &p); err != nil {
		t.Fatal(err)
	}
	if p["event"] != "job.finished" || p["status"] != "succeeded" || p["caller"] != "tester" || p["caller_id"] != "c-42" ||
		p["job_id"] != j.ID || p["session_id"] != j.SessionID {
		t.Fatalf("payload %v", p)
	}
	if strings.Contains(reqs[0].Body, secretKey) {
		t.Fatal("key leaked into the payload")
	}

	hits := grepTree(t, h.svc.Store.Dir(j.ID), secretKey)
	if len(hits) != 1 || filepath.Base(hits[0]) != job.FileWebhookKey {
		t.Fatalf("key found outside webhook.key: %v", hits)
	}
	argv, _ := os.ReadFile(argvFile)
	if strings.Contains(string(argv), secretKey) || strings.Contains(string(argv), "write the report") {
		t.Fatalf("secret or prompt in engine argv: %s", argv)
	}
	if stdin, _ := os.ReadFile(stdinFile); !strings.Contains(string(stdin), "write the report") {
		t.Fatalf("prompt not on stdin: %q", stdin)
	}
	if len(j.Notifications) != 1 || !j.Notifications[0].Delivered {
		t.Fatalf("notifications %+v", j.Notifications)
	}
}

func TestCustomWebhookHeaderAndRawKey(t *testing.T) {
	h := newHarness(t, nil)
	j := h.start(StartOptions{WebhookURL: h.hook.srv.URL, WebhookKey: []byte(secretKey), WebhookHeader: "X-Hook-Token"})
	h.wait(j.ID)
	reqs := h.hook.all()
	if len(reqs) != 1 || reqs[0].Header.Get("X-Hook-Token") != secretKey || reqs[0].Header.Get("Authorization") != "" {
		t.Fatalf("requests %+v", reqs)
	}
}

func TestNoWebhookConfigured(t *testing.T) {
	h := newHarness(t, nil)
	j := h.wait(h.start(StartOptions{}).ID)
	if j.Webhook != nil || len(h.hook.all()) != 0 {
		t.Fatal("webhook sent without configuration")
	}
	if len(j.Notifications) != 1 || !j.Notifications[0].Skipped || j.Notifications[0].Delivered {
		t.Fatalf("notifications %+v", j.Notifications)
	}
	if _, err := os.Stat(h.svc.Store.Path(j.ID, job.FileWebhookKey)); !os.IsNotExist(err) {
		t.Fatal("webhook.key written without a key")
	}
}

func TestResumeKeepsWebhookAndSession(t *testing.T) {
	h := newHarness(t, nil)
	argvFile := filepath.Join(h.tmp, "argv")
	t.Setenv("STUB_ARGV_FILE", argvFile)
	t.Setenv("STUB_MODE", "fail")
	t.Setenv("STUB_MODE_RESUME", "success")
	j := h.wait(h.start(StartOptions{WebhookURL: h.hook.srv.URL, WebhookKey: []byte(secretKey), WebhookScheme: "Bearer"}).ID)
	if j.Status != job.Failed || *j.ExitCode != 1 || !strings.Contains(j.Note, "engine reported failure") {
		t.Fatalf("first attempt %+v", j)
	}
	sid := j.SessionID

	r, err := h.svc.Resume(context.Background(), j.ID, ResumeOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if r.Attempt != 2 || r.Status != job.Queued {
		t.Fatalf("resumed %+v", r)
	}
	j = h.wait(j.ID)
	if j.Status != job.Succeeded || j.SessionID != sid || j.Attempt != 2 || len(j.Attempts) != 2 {
		t.Fatalf("second attempt %+v", j)
	}
	reqs := h.hook.all()
	if len(reqs) != 2 || reqs[1].Header.Get("Authorization") != "Bearer "+secretKey {
		t.Fatalf("requests %+v", reqs)
	}
	argv, _ := os.ReadFile(argvFile)
	lines := strings.Split(strings.TrimSpace(string(argv)), "\n")
	if len(lines) != 2 || !strings.Contains(lines[0], "--session-id "+sid) || !strings.Contains(lines[1], "--resume "+sid) {
		t.Fatalf("argv lines %q", lines)
	}
	if prompt, _ := os.ReadFile(j.PromptPath); !strings.Contains(string(prompt), "Continue the previous task") {
		t.Fatalf("default resume prompt %q", prompt)
	}
}

func TestResumeRefusesActiveJob(t *testing.T) {
	h := newHarness(t, nil)
	t.Setenv("STUB_MODE", "sleep")
	j := h.start(StartOptions{})
	h.waitStatus(j.ID, job.Running)
	if _, err := h.svc.Resume(context.Background(), j.ID, ResumeOptions{}); err == nil || !strings.Contains(err.Error(), "still running") {
		t.Fatalf("resume of running job: %v", err)
	}
	c, err := h.svc.Cancel(context.Background(), j.ID)
	if err != nil || c.Status != job.Cancelled {
		t.Fatalf("cancel: %v %+v", err, c)
	}
	j = h.wait(j.ID)
	if j.Status != job.Cancelled || j.Note != "cancelled by request" {
		t.Fatalf("after cancel %+v", j)
	}
	again, err := h.svc.Cancel(context.Background(), j.ID)
	if err != nil || again.Status != job.Cancelled || len(again.Attempts) != 1 || len(again.Notifications) != 1 {
		t.Fatalf("repeated cancel: %v %+v", err, again)
	}
	t.Setenv("STUB_MODE", "success")
	done := h.wait(h.start(StartOptions{}).ID)
	if _, err := h.svc.Cancel(context.Background(), done.ID); err == nil || !strings.Contains(err.Error(), "not active") {
		t.Fatalf("cancel of succeeded job: %v", err)
	}
}

func TestCodeJobFailsThenResumeSucceeds(t *testing.T) {
	h := newHarness(t, nil)
	repo := gitRepo(t, h.tmp)
	t.Setenv("STUB_MODE", "success")
	t.Setenv("STUB_MODE_RESUME", "push")
	j := h.wait(h.start(StartOptions{Kind: job.KindCode, Workdir: repo, WebhookURL: h.hook.srv.URL}).ID)
	if j.Status != job.Failed || *j.ExitCode != job.ExitCodeCheckFailed {
		t.Fatalf("first attempt %+v", j)
	}
	if !strings.HasPrefix(j.ResultSummary, "CODE JOB NOT COMPLETE (marked failed, exit 3): no PR for branch 'main'") ||
		j.CodeCheck == nil || j.CodeCheck.OK || j.Note != j.CodeCheck.Reason {
		t.Fatalf("summary %q note %q", j.ResultSummary, j.Note)
	}

	h.svc.Checker.LookupAttempts = 20
	h.svc.Checker.LookupDelay = 50 * time.Millisecond
	if _, err := h.svc.Resume(context.Background(), j.ID, ResumeOptions{}); err != nil {
		t.Fatal(err)
	}
	prompt, _ := os.ReadFile(h.svc.Store.Path(j.ID, "prompt-2.md"))
	if !strings.Contains(string(prompt), "pull request") || !strings.Contains(string(prompt), "no PR for branch 'main'") {
		t.Fatalf("code resume prompt %q", prompt)
	}
	// The stub pushes branch feat during attempt 2; the forge reports its PR
	// once the push has happened, mimicking GitHub.
	go func() {
		for i := 0; i < 500; i++ {
			out, err := exec.Command("git", "-C", repo, "ls-remote", "origin", "refs/heads/feat").Output()
			if err == nil && len(out) > 0 {
				sha := strings.Fields(string(out))[0]
				h.forge.mu.Lock()
				h.forge.prs["feat"] = &codecheck.PR{Number: 5, URL: "https://forge.test/pr/5", State: "OPEN", HeadSHA: sha}
				h.forge.mu.Unlock()
				return
			}
			time.Sleep(5 * time.Millisecond)
		}
	}()
	j = h.wait(j.ID)
	head := gitHead(t, repo)
	want := "CODE JOB COMPLETE: PR https://forge.test/pr/5 (OPEN) head " + head + " on branch feat"
	if j.Status != job.Succeeded || *j.ExitCode != 0 || !strings.HasPrefix(j.ResultSummary, want) || !j.CodeCheck.OK {
		t.Fatalf("second attempt status=%s summary=%q", j.Status, j.ResultSummary)
	}
	reqs := h.hook.all()
	var p webhook.Payload
	if err := json.Unmarshal([]byte(reqs[len(reqs)-1].Body), &p); err != nil {
		t.Fatal(err)
	}
	if p.PRURL == nil || *p.PRURL != "https://forge.test/pr/5" || *p.HeadSHA != head || *p.PRState != "OPEN" || p.Kind != "code" {
		t.Fatalf("payload %+v", p)
	}
}

func TestFailureClassification(t *testing.T) {
	cases := []struct {
		mode   string
		oom    bool
		status job.Status
		note   string
	}{
		{"noresult", false, job.Failed, "engine exited with code 2 without reporting a result: boom: engine crashed"},
		{"oom", false, job.OOM, "engine was killed by the out-of-memory killer (exit code 137)"},
		{"noresult", true, job.OOM, "engine was killed by the out-of-memory killer (cgroup oom_kill counter rose from 0 to 1)"},
		{"fail", false, job.Failed, "engine reported failure: error_during_execution"},
	}
	for _, tc := range cases {
		t.Run(tc.mode, func(t *testing.T) {
			h := newHarness(t, nil)
			if tc.oom {
				calls := 0
				h.svc.OOMKills = func(*job.Job) int {
					calls++
					if calls > 1 {
						return 1
					}
					return 0
				}
			}
			t.Setenv("STUB_MODE", tc.mode)
			j := h.wait(h.start(StartOptions{}).ID)
			if j.Status != tc.status || !strings.HasPrefix(j.Note, tc.note) {
				t.Fatalf("status=%s note=%q", j.Status, j.Note)
			}
		})
	}
}

func TestResultGraceStopsHungEngine(t *testing.T) {
	h := newHarness(t, nil)
	t.Setenv("STUB_MODE", "hang")
	start := time.Now()
	j := h.wait(h.start(StartOptions{}).ID)
	if j.Status != job.Succeeded || *j.ExitCode != 0 || !strings.Contains(j.Note, "grace period") {
		t.Fatalf("job %+v", j)
	}
	if time.Since(start) > 15*time.Second {
		t.Fatal("hung engine was not stopped promptly")
	}
}

func TestStallNotification(t *testing.T) {
	h := newHarness(t, func(c *config.Runner) { c.StallTimeout.Duration = 200 * time.Millisecond })
	t.Setenv("STUB_MODE", "silent")
	t.Setenv("STUB_SLEEP", "1.2")
	j := h.wait(h.start(StartOptions{WebhookURL: h.hook.srv.URL}).ID)
	if j.Status != job.Succeeded || j.StalledAt == nil {
		t.Fatalf("job %+v", j)
	}
	var events []string
	for _, r := range h.hook.all() {
		var p map[string]any
		_ = json.Unmarshal([]byte(r.Body), &p)
		events = append(events, p["event"].(string))
	}
	if strings.Join(events, ",") != "job.stalled,job.finished" {
		t.Fatalf("events %v", events)
	}
}

func TestSlotLimit(t *testing.T) {
	h := newHarness(t, func(c *config.Runner) { c.Slots = 1 })
	events := filepath.Join(h.tmp, "events")
	t.Setenv("STUB_EVENTS_FILE", events)
	t.Setenv("STUB_SLEEP", "0.3")
	a := h.start(StartOptions{})
	b := h.start(StartOptions{})
	c := h.start(StartOptions{})
	for _, j := range []*job.Job{a, b, c} {
		if got := h.wait(j.ID); got.Status != job.Succeeded {
			t.Fatalf("job %s: %s %s", j.ID, got.Status, got.Note)
		}
	}
	assertSerial(t, events, 3)
}

func TestPerWorkdirLock(t *testing.T) {
	h := newHarness(t, func(c *config.Runner) { c.Slots = 4 })
	events := filepath.Join(h.tmp, "events")
	t.Setenv("STUB_EVENTS_FILE", events)
	t.Setenv("STUB_SLEEP", "0.3")
	shared := h.workdir()
	a := h.start(StartOptions{Workdir: shared})
	b := h.start(StartOptions{Workdir: shared})
	h.wait(a.ID)
	h.wait(b.ID)
	assertSerial(t, events, 2)

	// Different workdirs with free slots run concurrently.
	os.Remove(events)
	c := h.start(StartOptions{})
	d := h.start(StartOptions{})
	h.wait(c.ID)
	h.wait(d.ID)
	data, _ := os.ReadFile(events)
	if lines := strings.Fields(string(data)); len(lines) != 8 || lines[0] != "start" || lines[2] != "start" {
		t.Fatalf("expected overlapping runs, got %q", data)
	}
}

// assertSerial checks that start/end events never interleave.
func assertSerial(t *testing.T, path string, n int) {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(string(data)), "\n")
	if len(lines) != 2*n {
		t.Fatalf("events %q", lines)
	}
	for i := 0; i < len(lines); i += 2 {
		s, e := strings.Fields(lines[i]), strings.Fields(lines[i+1])
		if s[0] != "start" || e[0] != "end" || s[1] != e[1] {
			t.Fatalf("overlapping runs: %q", lines)
		}
	}
}

func TestSweepMarksOrphansInterrupted(t *testing.T) {
	h := newHarness(t, nil)
	dead := exec.Command("true")
	if err := dead.Run(); err != nil {
		t.Fatal(err)
	}
	deadPID := dead.ProcessState.Pid()
	old := time.Now().Add(-time.Hour).UTC()
	mk := func(status job.Status, pid int, created time.Time) *job.Job {
		j := &job.Job{ID: job.NewID(time.Now()), Status: status, Kind: job.KindWriting, Engine: "claude", Attempt: 1,
			CreatedAt: created, WorkerPID: pid, EnginePID: pid, Launcher: "inline",
			Webhook: &job.Webhook{URL: h.hook.srv.URL, AuthHeader: "Authorization", AuthScheme: "Bearer", HasKey: true}}
		if err := h.svc.Store.Create(j); err != nil {
			t.Fatal(err)
		}
		if err := h.svc.Store.WriteWebhookKey(j.ID, []byte(secretKey)); err != nil {
			t.Fatal(err)
		}
		return j
	}
	orphanRunning := mk(job.Running, deadPID, old)
	orphanQueued := mk(job.Queued, 0, old)
	alive := mk(job.Running, os.Getpid(), old)
	fresh := mk(job.Queued, 0, time.Now().UTC())
	done := mk(job.Succeeded, deadPID, old)

	dry, err := h.svc.Sweep(context.Background(), true)
	if err != nil || len(dry) != 2 {
		t.Fatalf("dry run %v %+v", err, dry)
	}
	if j, _ := h.svc.Store.Load(orphanRunning.ID); j.Status != job.Running {
		t.Fatal("dry run changed state")
	}
	res, err := h.svc.Sweep(context.Background(), false)
	if err != nil || len(res) != 2 || !res[0].Marked || !res[1].Marked {
		t.Fatalf("sweep %v %+v", err, res)
	}
	for _, id := range []string{orphanRunning.ID, orphanQueued.ID} {
		j, _ := h.svc.Store.Load(id)
		if j.Status != job.Interrupted || !strings.HasSuffix(j.Note, job.ResumeNote(id)) || j.FinishedAt == nil {
			t.Fatalf("orphan %+v", j)
		}
	}
	for id, want := range map[string]job.Status{alive.ID: job.Running, fresh.ID: job.Queued, done.ID: job.Succeeded} {
		if j, _ := h.svc.Store.Load(id); j.Status != want {
			t.Fatalf("job %s changed to %s", id, j.Status)
		}
	}
	reqs := h.hook.all()
	if len(reqs) != 2 || reqs[0].Header.Get("Authorization") != "Bearer "+secretKey ||
		!strings.Contains(reqs[0].Body, `"status":"interrupted"`) {
		t.Fatalf("requests %+v", reqs)
	}
}

func TestWorkerStoppedWithoutCancelIsInterrupted(t *testing.T) {
	h := newHarness(t, nil)
	t.Setenv("STUB_MODE", "sleep")
	j := h.start(StartOptions{})
	h.waitStatus(j.ID, job.Running)
	h.inline.stop(j)
	j = h.wait(j.ID)
	if j.Status != job.Interrupted || !strings.Contains(j.Note, "agent-jobs client resume "+j.ID) {
		t.Fatalf("job %+v", j)
	}
}

func TestAgyResumeWithoutConversationID(t *testing.T) {
	h := newHarness(t, nil)
	agy := filepath.Join(h.tmp, "agy")
	if err := os.WriteFile(agy, []byte("#!/bin/sh\necho 'auth failed' >&2\nexit 1\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	h.svc.Cfg.Engines["agy"] = config.Engine{Binary: agy, SettingsPath: filepath.Join(h.tmp, "agy-settings.json")}
	h.svc.Engines = newRegistry(h.svc.Cfg)
	j := h.wait(h.start(StartOptions{Engine: "agy"}).ID)
	if j.Status != job.Failed || j.SessionID != "" || j.Model != "" || j.Effort != "medium" {
		t.Fatalf("job %+v", j)
	}
	_, err := h.svc.Resume(context.Background(), j.ID, ResumeOptions{})
	if err == nil || !strings.Contains(err.Error(), "cannot resume") || !strings.Contains(err.Error(), "agy") {
		t.Fatalf("resume: %v", err)
	}
	if data, _ := os.ReadFile(filepath.Join(h.tmp, "agy-settings.json")); !strings.Contains(string(data), j.Workdir) {
		t.Fatalf("workdir not trusted: %s", data)
	}
}

func TestCustomAdapterJob(t *testing.T) {
	h := newHarness(t, nil)
	src, err := os.ReadFile(filepath.Join("..", "..", "examples", "engines", "template"))
	if err != nil {
		t.Fatal(err)
	}
	enginesDir := filepath.Join(h.svc.Cfg.ConfigDir, "engines")
	if err := os.MkdirAll(enginesDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(enginesDir, "mine"), src, 0o755); err != nil {
		t.Fatal(err)
	}
	cli := filepath.Join(h.tmp, "mycli")
	if err := os.WriteFile(cli, []byte("#!/bin/sh\necho \"answer from $2\"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("TEMPLATE_CLI", cli)
	j := h.wait(h.start(StartOptions{Engine: "mine", Model: "m1"}).ID)
	if j.Status != job.Succeeded || j.ResultSummary != "answer from m1" {
		t.Fatalf("job status=%s note=%q summary=%q", j.Status, j.Note, j.ResultSummary)
	}
}

func TestStartValidation(t *testing.T) {
	h := newHarness(t, nil)
	wd := h.workdir()
	p := h.prompt("x")
	empty := h.prompt("  \n")
	budget := 1.0
	cases := []struct {
		name string
		o    StartOptions
		want string
	}{
		{"missing workdir", StartOptions{Model: "m", PromptFile: p}, "--workdir is required"},
		{"bad workdir", StartOptions{Model: "m", PromptFile: p, Workdir: filepath.Join(wd, "nope")}, "is not a directory"},
		{"missing prompt", StartOptions{Model: "m", Workdir: wd}, "--prompt-file is required"},
		{"empty prompt", StartOptions{Model: "m", Workdir: wd, PromptFile: empty}, "prompt file is empty"},
		{"bad kind", StartOptions{Model: "m", Workdir: wd, PromptFile: p, Kind: "poetry"}, "invalid --kind"},
		{"code flags on writing", StartOptions{Model: "m", Workdir: wd, PromptFile: p, Code: job.CodeOptions{Branch: "x"}}, "require --kind code"},
		{"bad repo", StartOptions{Model: "m", Workdir: wd, PromptFile: p, Kind: job.KindCode, Code: job.CodeOptions{Repo: "x"}}, "OWNER/NAME"},
		{"unknown engine", StartOptions{Engine: "nope", Workdir: wd, PromptFile: p}, "unknown engine"},
		{"claude without model", StartOptions{Workdir: wd, PromptFile: p}, "requires --model"},
		{"agy budget", StartOptions{Engine: "agy", Workdir: wd, PromptFile: p, Budget: &budget}, "does not support --budget-usd"},
		{"bad webhook url", StartOptions{Model: "m", Workdir: wd, PromptFile: p, WebhookURL: "ftp://x"}, "http or https"},
		{"bad header", StartOptions{Model: "m", Workdir: wd, PromptFile: p, WebhookURL: "https://x.test", WebhookHeader: "Bad Header"}, "invalid webhook auth header"},
		{"key without url", StartOptions{Model: "m", Workdir: wd, PromptFile: p, WebhookKey: []byte("k")}, "without --webhook-url"},
		{"control chars in caller", StartOptions{Model: "m", Workdir: wd, PromptFile: p, Caller: "a\nb"}, "control characters"},
	}
	for _, tc := range cases {
		if _, err := h.svc.Start(context.Background(), tc.o); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: err %v, want %q", tc.name, err, tc.want)
		}
	}
	if jobs, _ := h.svc.Store.List(); len(jobs) != 0 {
		t.Fatalf("invalid starts created %d jobs", len(jobs))
	}
}

func TestWorkdirTildeExpansion(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	if err := os.MkdirAll(filepath.Join(home, "work", "repo"), 0o700); err != nil {
		t.Fatal(err)
	}
	got, err := ResolveWorkdir("~/work/repo")
	if err != nil || got != filepath.Join(home, "work", "repo") {
		t.Fatalf("got %q %v", got, err)
	}
}

func TestListFilterAndTail(t *testing.T) {
	h := newHarness(t, nil)
	a := h.wait(h.start(StartOptions{Caller: "alpha"}).ID)
	h.wait(h.start(StartOptions{Caller: "beta"}).ID)
	jobs, err := h.svc.List(ListFilter{Caller: "alpha"})
	if err != nil || len(jobs) != 1 || jobs[0].ID != a.ID {
		t.Fatalf("list %v %v", err, jobs)
	}
	var out strings.Builder
	if err := h.svc.Tail(a.ID, 10, false, &out); err != nil || !strings.Contains(out.String(), "[result] success") {
		t.Fatalf("tail %v %q", err, out.String())
	}
	p, err := h.svc.Result(a.ID)
	if err != nil || p.Status != job.Succeeded || p.Event != "job.result" {
		t.Fatalf("result %v %+v", err, p)
	}
}

func TestPayloadHost(t *testing.T) {
	machine, err := os.Hostname()
	if err != nil || machine == "" {
		t.Skip("hostname unavailable")
	}
	tests := []struct {
		name  string
		label string
		want  string
	}{
		{"default to hostname", "", machine},
		{"explicit label", "runner-host", "runner-host"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			h := newHarness(t, func(c *config.Runner) { c.HostLabel = tt.label })
			j := h.wait(h.start(StartOptions{WebhookURL: h.hook.srv.URL}).ID)
			reqs := h.hook.all()
			if len(reqs) != 1 {
				t.Fatalf("requests %+v", reqs)
			}
			var finished webhook.Payload
			if err := json.Unmarshal([]byte(reqs[0].Body), &finished); err != nil {
				t.Fatal(err)
			}
			result, err := h.svc.Result(j.ID)
			if err != nil {
				t.Fatal(err)
			}
			for event, p := range map[string]webhook.Payload{"finished": finished, "result": result} {
				if p.Host == nil || *p.Host != tt.want {
					t.Errorf("%s host = %v, want %q", event, p.Host, tt.want)
				}
			}
		})
	}
}
