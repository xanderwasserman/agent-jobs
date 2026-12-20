// Package runner implements the runner-side job lifecycle: submitting,
// running, resuming, cancelling and sweeping jobs.
package runner

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"
	"unicode"

	"github.com/xanderwasserman/agent-jobs/internal/codecheck"
	"github.com/xanderwasserman/agent-jobs/internal/config"
	"github.com/xanderwasserman/agent-jobs/internal/engine"
	"github.com/xanderwasserman/agent-jobs/internal/fileutil"
	"github.com/xanderwasserman/agent-jobs/internal/job"
	"github.com/xanderwasserman/agent-jobs/internal/launch"
	"github.com/xanderwasserman/agent-jobs/internal/proc"
	"github.com/xanderwasserman/agent-jobs/internal/sched"
	"github.com/xanderwasserman/agent-jobs/internal/webhook"
)

// MaxPromptBytes bounds the size of a prompt file.
const MaxPromptBytes = 8 << 20

// cancelPollInterval is how often Cancel rechecks the job record while
// waiting for the worker to finish.
const cancelPollInterval = 200 * time.Millisecond

// SweepGrace is how long after its current attempt was queued an active job
// is left alone by sweep, so a just started or resumed worker has time to launch.
var SweepGrace = time.Minute

// ErrNotActive reports that a job was already finished.
var ErrNotActive = errors.New("job is not active")

// Service wires the runner components together.
type Service struct {
	Cfg     config.Runner
	Store   *job.Store
	Engines *engine.Registry
	Checker *codecheck.Checker
	Sender  webhook.Sender
	Sched   sched.Scheduler

	// Launcher starts new attempts. LauncherFor resolves the launcher that
	// started an existing job.
	Launcher    launch.Launcher
	LauncherFor func(name string) launch.Launcher
	// WorkerArgs returns the argv that runs the worker for a job.
	WorkerArgs func(id string) ([]string, error)
	// OOMKills returns the oom_kill counter of the cgroup dedicated to the
	// job's worker, or -1 if unknown.
	OOMKills func(j *job.Job) int
	// StopWorker asks a live worker to stop gracefully and reports whether
	// one was found.
	StopWorker func(j *job.Job) bool
	Now        func() time.Time
}

// New builds a service from configuration with production collaborators,
// including the launcher for new attempts.
func New(ctx context.Context, cfg config.Runner) (*Service, error) {
	s, err := NewWithoutLauncher(cfg)
	if err != nil {
		return nil, err
	}
	if s.Launcher, err = launch.Select(ctx, cfg.Launcher); err != nil {
		return nil, err
	}
	return s, nil
}

// NewWithoutLauncher builds a service for commands that never launch a
// worker (run-job, cancel, sweep). Its Start and Resume must not be used.
func NewWithoutLauncher(cfg config.Runner) (*Service, error) {
	store, err := job.NewStore(cfg.StateDir)
	if err != nil {
		return nil, err
	}
	s := &Service{
		Cfg:         cfg,
		Store:       store,
		Engines:     engine.NewRegistry(cfg),
		Checker:     codecheck.New(cfg.ForgeHook, cfg.PRLookupAttempts, cfg.PRLookupDelay.Duration, cfg.CodeCheckTimeout.Duration),
		Sender:      webhook.Sender{Attempts: cfg.WebhookAttempts, Backoff: cfg.WebhookBackoff.Duration},
		Sched:       sched.Scheduler{Dir: store.LocksDir(), Slots: cfg.Slots, Poll: cfg.PollInterval.Duration},
		LauncherFor: launch.ForLauncher,
		OOMKills:    launch.JobOOMKills,
		StopWorker:  signalWorker,
		Now:         time.Now,
	}
	s.Sender.Client = newHTTPClient(cfg.WebhookTimeout.Duration)
	s.WorkerArgs = func(id string) ([]string, error) {
		exe, err := launch.SelfPath()
		if err != nil {
			return nil, err
		}
		return []string{exe, "--config", cfg.ConfigFile, "--state-dir", cfg.StateDir, "run-job", id}, nil
	}
	return s, nil
}

func (s *Service) now() time.Time { return s.Now().UTC() }

// StartOptions are the inputs of a new job.
type StartOptions struct {
	Engine        string
	Model         string
	Effort        string
	Budget        *float64
	Workdir       string
	PromptFile    string
	Kind          string
	Code          job.CodeOptions
	Caller        string
	CallerID      string
	WebhookURL    string
	WebhookHeader string
	WebhookScheme string
	WebhookKey    []byte
	// RequestID is an optional idempotency key: a repeated start with the
	// same key returns the job created by the first one.
	RequestID string
}

func validateLabel(name, v string) error {
	if len(v) > 200 {
		return fmt.Errorf("%s is too long", name)
	}
	for _, r := range v {
		if unicode.IsControl(r) {
			return fmt.Errorf("%s must not contain control characters", name)
		}
	}
	return nil
}

// ResolveWorkdir expands a leading ~ and returns an absolute, existing directory.
func ResolveWorkdir(dir string) (string, error) {
	if dir == "" {
		return "", errors.New("--workdir is required")
	}
	dir, err := fileutil.ExpandHome(dir)
	if err != nil {
		return "", err
	}
	dir, err = filepath.Abs(dir)
	if err != nil {
		return "", err
	}
	st, err := os.Stat(dir)
	if err != nil || !st.IsDir() {
		return "", fmt.Errorf("workdir %s is not a directory", dir)
	}
	return dir, nil
}

func readPromptFile(path string) ([]byte, error) {
	if path == "" {
		return nil, errors.New("--prompt-file is required")
	}
	path, err := fileutil.ExpandHome(path)
	if err != nil {
		return nil, err
	}
	st, err := os.Stat(path)
	if err != nil {
		return nil, fmt.Errorf("prompt file: %w", err)
	}
	if st.Size() > MaxPromptBytes {
		return nil, fmt.Errorf("prompt file is larger than %d bytes", MaxPromptBytes)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("prompt file: %w", err)
	}
	if len(strings.TrimSpace(string(data))) == 0 {
		return nil, errors.New("prompt file is empty")
	}
	return data, nil
}

func buildWebhook(o StartOptions) (*job.Webhook, error) {
	if o.WebhookURL == "" {
		if len(o.WebhookKey) > 0 {
			return nil, errors.New("a webhook key was given without --webhook-url")
		}
		return nil, nil
	}
	if err := webhook.ValidateURL(o.WebhookURL); err != nil {
		return nil, err
	}
	w := &job.Webhook{URL: o.WebhookURL, AuthHeader: o.WebhookHeader, AuthScheme: o.WebhookScheme, HasKey: len(o.WebhookKey) > 0}
	if w.AuthHeader == "" {
		w.AuthHeader = webhook.DefaultHeader
	}
	if err := webhook.ValidateHeader(w.AuthHeader); err != nil {
		return nil, err
	}
	if err := webhook.ValidateScheme(w.AuthScheme); err != nil {
		return nil, err
	}
	return w, nil
}

// Start validates options, records a queued job and launches its worker.
func (s *Service) Start(ctx context.Context, o StartOptions) (*job.Job, error) {
	if o.RequestID == "" {
		return s.start(ctx, o)
	}
	lock, existing, err := s.Store.LockRequest(o.RequestID)
	if err != nil {
		return nil, err
	}
	defer lock.Unlock()
	if existing != "" {
		return s.Store.Load(existing)
	}
	return s.start(ctx, o)
}

func (s *Service) start(ctx context.Context, o StartOptions) (*job.Job, error) {
	if o.Kind == "" {
		o.Kind = job.KindWriting
	}
	if o.Kind != job.KindWriting && o.Kind != job.KindCode {
		return nil, fmt.Errorf("invalid --kind %q (want writing or code)", o.Kind)
	}
	if o.Kind != job.KindCode && (o.Code != job.CodeOptions{}) {
		return nil, errors.New("--branch, --repo, --allow-dirty and --no-pr-check require --kind code")
	}
	if o.Code.Repo != "" && strings.Count(o.Code.Repo, "/") != 1 {
		return nil, fmt.Errorf("--repo must be OWNER/NAME, got %q", o.Code.Repo)
	}
	for name, v := range map[string]string{"--caller": o.Caller, "--caller-id": o.CallerID, "--branch": o.Code.Branch, "--repo": o.Code.Repo} {
		if err := validateLabel(name, v); err != nil {
			return nil, err
		}
	}
	workdir, err := ResolveWorkdir(o.Workdir)
	if err != nil {
		return nil, err
	}
	prompt, err := readPromptFile(o.PromptFile)
	if err != nil {
		return nil, err
	}
	if o.Engine == "" {
		o.Engine = s.Cfg.DefaultEngine
	}
	adapter, err := s.Engines.Get(o.Engine)
	if err != nil {
		return nil, err
	}
	req := engine.Request{Workdir: workdir, Model: o.Model, Effort: o.Effort, BudgetUSD: o.Budget}
	if err := adapter.Validate(&req); err != nil {
		return nil, err
	}
	hook, err := buildWebhook(o)
	if err != nil {
		return nil, err
	}

	now := s.now()
	j := &job.Job{
		ID: job.NewID(now), Status: job.Queued, Kind: o.Kind, Engine: adapter.Name(),
		Model: req.Model, Effort: req.Effort, Budget: o.Budget, Workdir: workdir,
		Caller: o.Caller, CallerID: o.CallerID, Attempt: 1, CreatedAt: now, QueuedAt: now, Webhook: hook,
		RequestID:     o.RequestID,
		Notifications: []job.Notification{}, Attempts: []job.AttemptRecord{},
	}
	if o.Kind == job.KindCode {
		code := o.Code
		j.Code = &code
	}
	if adapter.AssignsSessionID() {
		j.SessionID = job.NewUUID()
	}
	j.PromptPath = s.Store.Path(j.ID, fmt.Sprintf("prompt-%d.md", j.Attempt))
	j.LogPath = s.Store.Path(j.ID, fmt.Sprintf("attempt-%d.events.jsonl", j.Attempt))
	if err := s.Store.Create(j); err != nil {
		return nil, err
	}
	if o.RequestID != "" {
		if err := s.Store.RecordRequest(o.RequestID, j.ID); err != nil {
			return nil, err
		}
	}
	if err := fileutil.WriteAtomic(j.PromptPath, prompt, 0o600); err != nil {
		return nil, err
	}
	if hook != nil && hook.HasKey {
		if err := s.Store.WriteWebhookKey(j.ID, o.WebhookKey); err != nil {
			return nil, err
		}
	}
	return s.launch(ctx, j)
}

func (s *Service) launch(ctx context.Context, j *job.Job) (*job.Job, error) {
	adapter, err := s.Engines.Get(j.Engine)
	if err != nil {
		return j, err
	}
	args, err := s.WorkerArgs(j.ID)
	if err != nil {
		return j, err
	}
	unit := ""
	if s.Launcher.Name() == "systemd" {
		unit = j.UnitName()
	}
	j, err = s.Store.Update(j.ID, func(j *job.Job) error {
		j.Launcher, j.Unit = s.Launcher.Name(), unit
		return nil
	})
	if err != nil {
		return j, err
	}
	forward := append(append([]string{"PATH", "LANG", "LC_ALL", "SSH_AUTH_SOCK", "GH_TOKEN", "GITHUB_TOKEN", "GH_HOST"},
		adapter.AuthEnv()...), s.Cfg.ForwardEnv...)
	spec := launch.Spec{
		Unit: unit, Description: "agent-jobs job " + j.ID, Args: args, ForwardEnv: forward,
		LogPath: s.Store.Path(j.ID, job.FileWorkerLog), StopTimeout: s.Cfg.WorkerStopTimeout(), MemoryHigh: s.Cfg.MemoryHigh,
		MemoryMax: s.Cfg.MemoryMax, MemorySwapMax: s.Cfg.MemorySwapMax,
	}
	if err := s.Launcher.Launch(ctx, spec); err != nil {
		launchErr := err
		j, _ = s.finish(ctx, j.ID, func(j *job.Job) {
			j.Status = job.Failed
			j.Note = "could not launch worker: " + launchErr.Error()
		})
		return j, launchErr
	}
	return s.Store.Load(j.ID)
}

// ResumeOptions are the inputs of a resumed attempt.
type ResumeOptions struct {
	PromptFile string
	Model      string
	Effort     string
	// RequestID is an optional idempotency key: a repeated resume with the
	// same key returns the job without starting another attempt.
	RequestID string
}

var errDuplicateRequest = errors.New("duplicate request")

// DefaultResumePrompt returns the continuation prompt used without --prompt-file.
func DefaultResumePrompt(j *job.Job) string {
	var b strings.Builder
	b.WriteString("Continue the previous task from where you stopped and finish it.")
	if j.Note != "" {
		fmt.Fprintf(&b, "\n\nThe previous attempt ended with status %s: %s", j.Status, j.Note)
	}
	if j.Kind == job.KindCode {
		b.WriteString("\n\nThis is a code job. It only counts as done when all work is committed on a named branch " +
			"(not a detached HEAD), the working tree is clean, the branch is pushed to the remote, and an open pull " +
			"request exists whose head commit equals the pushed tip. Finish committing, pushing and opening or updating the pull request.")
	}
	b.WriteString("\n")
	return b.String()
}

// Resume starts a new attempt of a finished job in the same engine session.
func (s *Service) Resume(ctx context.Context, id string, o ResumeOptions) (*job.Job, error) {
	cur, err := s.Store.Load(id)
	if err != nil {
		return nil, err
	}
	adapter, err := s.Engines.Get(cur.Engine)
	if err != nil {
		return nil, err
	}
	if o.RequestID != "" && !job.ValidID(o.RequestID) {
		return nil, fmt.Errorf("invalid request id %q", o.RequestID)
	}
	var prompt []byte
	if o.PromptFile != "" {
		if prompt, err = readPromptFile(o.PromptFile); err != nil {
			return nil, err
		}
	}
	j, err := s.Store.Update(id, func(j *job.Job) error {
		if o.RequestID != "" && j.ResumeRequestID == o.RequestID {
			return errDuplicateRequest
		}
		if j.Status.Active() {
			return fmt.Errorf("job %s is still %s; wait for it to finish or cancel it first", j.ID, j.Status)
		}
		if j.SessionID == "" {
			return fmt.Errorf("cannot resume job %s: it failed before %s reported a session id, so there is no session to continue; start a new job instead", j.ID, j.Engine)
		}
		req := engine.Request{Workdir: j.Workdir, Model: j.Model, Effort: j.Effort, BudgetUSD: j.Budget, SessionID: j.SessionID, Resume: true}
		if o.Model != "" {
			req.Model = o.Model
			if o.Effort == "" {
				req.Effort = ""
			}
		}
		if o.Effort != "" {
			req.Effort = o.Effort
		}
		if err := adapter.Validate(&req); err != nil {
			return err
		}
		if prompt == nil {
			prompt = []byte(DefaultResumePrompt(j))
		}
		j.Attempt++
		j.Model, j.Effort = req.Model, req.Effort
		j.Status = job.Queued
		j.QueuedAt = s.now()
		j.ResumeRequestID = o.RequestID
		j.PromptPath = s.Store.Path(j.ID, fmt.Sprintf("prompt-%d.md", j.Attempt))
		j.LogPath = s.Store.Path(j.ID, fmt.Sprintf("attempt-%d.events.jsonl", j.Attempt))
		j.EnginePID, j.EngineStart, j.WorkerPID, j.WorkerStart = 0, 0, 0, 0
		j.CancelRequested = false
		j.StartedAt, j.FinishedAt, j.StalledAt = nil, nil, nil
		j.ExitCode, j.ResultSummary, j.Note = nil, "", ""
		j.CostUSD, j.Usage, j.NumTurns, j.DurationMS, j.CodeCheck = nil, nil, nil, nil, nil
		return fileutil.WriteAtomic(j.PromptPath, prompt, 0o600)
	})
	if errors.Is(err, errDuplicateRequest) {
		return j, nil
	}
	if err != nil {
		return nil, err
	}
	return s.launch(ctx, j)
}

// Cancel stops an active job and marks it cancelled. Cancelling a job that is
// already cancelled succeeds without changing it, so a repeated request is safe.
func (s *Service) Cancel(ctx context.Context, id string) (*job.Job, error) {
	errCancelled := errors.New("already cancelled")
	j, err := s.Store.Update(id, func(j *job.Job) error {
		if j.Status == job.Cancelled {
			return errCancelled
		}
		if !j.Status.Active() {
			return fmt.Errorf("job %s is not active (status %s)", j.ID, j.Status)
		}
		j.CancelRequested = true
		return nil
	})
	if errors.Is(err, errCancelled) {
		return j, nil
	}
	if err != nil {
		return nil, err
	}
	if s.StopWorker(j) {
		deadline := time.Now().Add(s.Cfg.WorkerStopTimeout() + 5*time.Second)
		for time.Now().Before(deadline) {
			cur, err := s.Store.Load(id)
			if err == nil && !cur.Status.Active() {
				return cur, nil
			}
			select {
			case <-ctx.Done():
				return cur, ctx.Err()
			case <-time.After(cancelPollInterval):
			}
		}
	}
	_ = s.LauncherFor(j.Launcher).Stop(ctx, j)
	killGroup(j.EnginePID, j.EngineStart)
	j, err = s.finish(ctx, id, func(j *job.Job) {
		j.Status = job.Cancelled
		j.Note = "cancelled by request"
	})
	if errors.Is(err, ErrNotActive) {
		return s.Store.Load(id)
	}
	return j, err
}

// SweepResult describes one orphan found by Sweep.
type SweepResult struct {
	ID     string     `json:"id"`
	Status job.Status `json:"previous_status"`
	Marked bool       `json:"marked"`
}

// Sweep marks active jobs whose worker and engine are both gone as interrupted.
func (s *Service) Sweep(ctx context.Context, dryRun bool) ([]SweepResult, error) {
	jobs, err := s.Store.List()
	if err != nil {
		return nil, err
	}
	var out []SweepResult
	for _, j := range jobs {
		queued := j.QueuedAt
		if queued.IsZero() {
			queued = j.CreatedAt
		}
		if !j.Status.Active() || s.now().Sub(queued) < SweepGrace {
			continue
		}
		if s.alive(ctx, j) {
			continue
		}
		r := SweepResult{ID: j.ID, Status: j.Status}
		if !dryRun {
			_, err := s.finish(ctx, j.ID, func(cur *job.Job) {
				cur.Status = job.Interrupted
				cur.Note = fmt.Sprintf("job was orphaned: its worker and engine process are gone (reboot, crash or manual stop); "+
					"resume with: agent-jobs resume %s", cur.ID)
			}, func(cur *job.Job) bool { return cur.QueuedAt.Equal(j.QueuedAt) && !s.alive(ctx, cur) })
			r.Marked = err == nil
		}
		out = append(out, r)
	}
	return out, nil
}

func (s *Service) alive(ctx context.Context, j *job.Job) bool {
	if j.Launcher != "" && s.LauncherFor(j.Launcher).Active(ctx, j) {
		return true
	}
	return proc.Alive(j.WorkerPID, j.WorkerStart) || proc.Alive(j.EnginePID, j.EngineStart)
}

// finish applies a terminal transition to an active job, records the attempt,
// and sends the job.finished notification. It returns ErrNotActive when the
// job was already finished, so each attempt is finished and notified at most
// once. Optional guards must all hold for the update to apply.
func (s *Service) finish(ctx context.Context, id string, apply func(*job.Job), guards ...func(*job.Job) bool) (*job.Job, error) {
	errSkip := errors.New("guard rejected update")
	j, err := s.Store.Update(id, func(j *job.Job) error {
		if !j.Status.Active() {
			return fmt.Errorf("%w: job %s is %s", ErrNotActive, j.ID, j.Status)
		}
		for _, g := range guards {
			if !g(j) {
				return errSkip
			}
		}
		apply(j)
		now := s.now()
		j.FinishedAt = &now
		if j.StartedAt != nil && j.DurationMS == nil {
			d := now.Sub(*j.StartedAt).Milliseconds()
			j.DurationMS = &d
		}
		j.Attempts = append(j.Attempts, job.AttemptRecord{
			Attempt: j.Attempt, Status: j.Status, ExitCode: j.ExitCode, StartedAt: j.StartedAt,
			FinishedAt: j.FinishedAt, Note: j.Note, LogPath: j.LogPath,
		})
		return nil
	})
	if err != nil {
		return j, err
	}
	return s.notify(ctx, j, webhook.EventFinished)
}

// notify sends event for j and records the outcome on the job.
func (s *Service) notify(ctx context.Context, j *job.Job, event string) (*job.Job, error) {
	var n job.Notification
	if j.Webhook == nil {
		n = job.Notification{Event: event, At: s.now(), Skipped: true, Error: "no webhook configured"}
	} else {
		key, err := s.Store.ReadWebhookKey(j.ID)
		if err != nil {
			n = job.Notification{Event: event, At: s.now(), Error: "could not read webhook key"}
		} else {
			n = s.Sender.Send(ctx, *j.Webhook, key, webhook.BuildPayload(event, j, s.Cfg.HostLabel))
		}
	}
	return s.Store.Update(j.ID, func(j *job.Job) error {
		j.Notifications = append(j.Notifications, n)
		return nil
	})
}
