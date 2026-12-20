package runner

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/xanderwasserman/agent-jobs/internal/codecheck"
	"github.com/xanderwasserman/agent-jobs/internal/config"
	"github.com/xanderwasserman/agent-jobs/internal/engine"
	"github.com/xanderwasserman/agent-jobs/internal/job"
	"github.com/xanderwasserman/agent-jobs/internal/launch"
	"github.com/xanderwasserman/agent-jobs/internal/sched"
	"github.com/xanderwasserman/agent-jobs/internal/webhook"
)

// hookRecorder is a local webhook endpoint that records requests.
type hookRecorder struct {
	mu       sync.Mutex
	srv      *httptest.Server
	requests []hookRequest
}

type hookRequest struct {
	Header http.Header
	Body   string
}

func newHookRecorder(t *testing.T) *hookRecorder {
	h := &hookRecorder{}
	h.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		h.mu.Lock()
		h.requests = append(h.requests, hookRequest{Header: r.Header.Clone(), Body: string(body)})
		h.mu.Unlock()
	}))
	t.Cleanup(h.srv.Close)
	return h
}

func (h *hookRecorder) all() []hookRequest {
	h.mu.Lock()
	defer h.mu.Unlock()
	return append([]hookRequest{}, h.requests...)
}

// inlineLauncher runs workers as goroutines in the test process.
type inlineLauncher struct {
	svc     *Service
	mu      sync.Mutex
	cancels map[string]context.CancelFunc
	done    map[string]chan struct{}
	errs    map[string]error
}

func (l *inlineLauncher) Name() string { return "inline" }

func (l *inlineLauncher) Launch(_ context.Context, s launch.Spec) error {
	id := s.Args[len(s.Args)-1]
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	l.mu.Lock()
	l.cancels[id], l.done[id] = cancel, done
	l.mu.Unlock()
	go func() {
		defer close(done)
		err := l.svc.RunJob(ctx, id)
		l.mu.Lock()
		l.errs[id] = err
		l.mu.Unlock()
	}()
	return nil
}

func (l *inlineLauncher) Active(_ context.Context, j *job.Job) bool {
	l.mu.Lock()
	done, ok := l.done[j.ID]
	l.mu.Unlock()
	if !ok {
		return false
	}
	select {
	case <-done:
		return false
	default:
		return true
	}
}

func (l *inlineLauncher) Stop(_ context.Context, j *job.Job) error {
	l.stop(j)
	return nil
}

func (l *inlineLauncher) stop(j *job.Job) bool {
	l.mu.Lock()
	cancel, ok := l.cancels[j.ID]
	l.mu.Unlock()
	if ok {
		cancel()
	}
	return ok
}

type fakeForge struct {
	mu  sync.Mutex
	prs map[string]*codecheck.PR
}

func (f *fakeForge) Name() string { return "fake" }

func (f *fakeForge) FindPR(_ context.Context, q codecheck.Query) (*codecheck.PR, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.prs[q.Branch], nil
}

type harness struct {
	t      *testing.T
	svc    *Service
	inline *inlineLauncher
	hook   *hookRecorder
	forge  *fakeForge
	tmp    string
}

func stubPath(t *testing.T) string {
	p, err := filepath.Abs(filepath.Join("testdata", "stub-engine.sh"))
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func newHarness(t *testing.T, mutate func(*config.Runner)) *harness {
	t.Helper()
	tmp := t.TempDir()
	cfg := config.RunnerDefaults()
	cfg.StateDir = filepath.Join(tmp, "state")
	cfg.ConfigDir = filepath.Join(tmp, "config")
	cfg.Engines = map[string]config.Engine{"claude": {Binary: stubPath(t)}}
	cfg.PollInterval.Duration = 20 * time.Millisecond
	cfg.ResultGrace.Duration = 300 * time.Millisecond
	cfg.CancelGrace.Duration = 300 * time.Millisecond
	cfg.StallTimeout.Duration = 0
	cfg.WebhookAttempts = 1
	cfg.PRLookupAttempts = 1
	if mutate != nil {
		mutate(&cfg)
	}
	store, err := job.NewStore(cfg.StateDir)
	if err != nil {
		t.Fatal(err)
	}
	forge := &fakeForge{prs: map[string]*codecheck.PR{}}
	svc := &Service{
		Cfg:         cfg,
		Store:       store,
		Engines:     engine.NewRegistry(cfg),
		Checker:     &codecheck.Checker{Forge: forge, Remote: "origin", LookupAttempts: 1},
		Sender:      webhook.Sender{Attempts: 1, Client: newHTTPClient(5 * time.Second)},
		Sched:       sched.Scheduler{Dir: store.LocksDir(), Slots: cfg.Slots, Poll: cfg.PollInterval.Duration},
		WorkerArgs:  func(id string) ([]string, error) { return []string{"worker", id}, nil },
		OOMKills:    func(*job.Job) int { return -1 },
		Now:         time.Now,
		LauncherFor: func(string) launch.Launcher { return nil },
	}
	inline := &inlineLauncher{svc: svc, cancels: map[string]context.CancelFunc{}, done: map[string]chan struct{}{}, errs: map[string]error{}}
	svc.Launcher = inline
	svc.LauncherFor = func(string) launch.Launcher { return inline }
	svc.StopWorker = inline.stop
	return &harness{t: t, svc: svc, inline: inline, hook: newHookRecorder(t), forge: forge, tmp: tmp}
}

func (h *harness) prompt(text string) string {
	h.t.Helper()
	f, err := os.CreateTemp(h.tmp, "prompt-*.md")
	if err != nil {
		h.t.Fatal(err)
	}
	if _, err := f.WriteString(text); err != nil {
		h.t.Fatal(err)
	}
	_ = f.Close()
	return f.Name()
}

func (h *harness) workdir() string {
	h.t.Helper()
	d, err := os.MkdirTemp(h.tmp, "work-")
	if err != nil {
		h.t.Fatal(err)
	}
	return d
}

func (h *harness) start(o StartOptions) *job.Job {
	h.t.Helper()
	if o.Model == "" && (o.Engine == "" || o.Engine == "claude") {
		o.Model = "sonnet"
	}
	if o.Workdir == "" {
		o.Workdir = h.workdir()
	}
	if o.PromptFile == "" {
		o.PromptFile = h.prompt("build the thing")
	}
	j, err := h.svc.Start(context.Background(), o)
	if err != nil {
		h.t.Fatalf("start: %v", err)
	}
	return j
}

// wait blocks until the worker for id finishes and returns the final job.
func (h *harness) wait(id string) *job.Job {
	h.t.Helper()
	h.inline.mu.Lock()
	done := h.inline.done[id]
	h.inline.mu.Unlock()
	select {
	case <-done:
	case <-time.After(20 * time.Second):
		h.t.Fatalf("job %s did not finish", id)
	}
	j, err := h.svc.Store.Load(id)
	if err != nil {
		h.t.Fatal(err)
	}
	return j
}

func (h *harness) waitStatus(id string, want job.Status) {
	h.t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if j, err := h.svc.Store.Load(id); err == nil && j.Status == want {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	h.t.Fatalf("job %s never reached %s", id, want)
}

// gitRepo creates a clone of a local bare remote with one commit on main.
func gitRepo(t *testing.T, root string) string {
	t.Helper()
	t.Setenv("GIT_CONFIG_GLOBAL", "/dev/null")
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	run := func(dir string, args ...string) {
		cmd := exec.Command("git", append([]string{"-C", dir, "-c", "user.name=Test", "-c", "user.email=test@example.com"}, args...)...)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	remote := filepath.Join(root, "remote.git")
	seed := filepath.Join(root, "seed")
	clone := filepath.Join(root, "clone")
	run(root, "init", "-q", "--bare", "-b", "main", remote)
	run(root, "init", "-q", "-b", "main", seed)
	if err := os.WriteFile(filepath.Join(seed, "README.md"), []byte("seed\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	run(seed, "add", ".")
	run(seed, "commit", "-q", "-m", "seed")
	run(seed, "push", "-q", remote, "main")
	run(root, "clone", "-q", remote, clone)
	return clone
}

func gitHead(t *testing.T, dir string) string {
	t.Helper()
	out, err := exec.Command("git", "-C", dir, "rev-parse", "HEAD").Output()
	if err != nil {
		t.Fatal(err)
	}
	return strings.TrimSpace(string(out))
}

// grepTree reports files under root that contain needle.
func grepTree(t *testing.T, root, needle string) []string {
	t.Helper()
	var hits []string
	_ = filepath.Walk(root, func(path string, info os.FileInfo, err error) error {
		if err != nil || info.IsDir() {
			return nil
		}
		data, _ := os.ReadFile(path)
		if strings.Contains(string(data), needle) {
			hits = append(hits, path)
		}
		return nil
	})
	return hits
}

func newRegistry(cfg config.Runner) *engine.Registry { return engine.NewRegistry(cfg) }
