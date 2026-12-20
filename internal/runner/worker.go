package runner

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/xanderwasserman/agent-jobs/internal/codecheck"
	"github.com/xanderwasserman/agent-jobs/internal/engine"
	"github.com/xanderwasserman/agent-jobs/internal/fileutil"
	"github.com/xanderwasserman/agent-jobs/internal/job"
	"github.com/xanderwasserman/agent-jobs/internal/proc"
	"github.com/xanderwasserman/agent-jobs/internal/webhook"
)

const maxSummaryBytes = 16 * 1024

func newHTTPClient(timeout time.Duration) *http.Client {
	if timeout <= 0 {
		timeout = 15 * time.Second
	}
	return &http.Client{Timeout: timeout}
}

// signalWorker asks a live worker to stop gracefully and reports whether one was found.
func signalWorker(j *job.Job) bool {
	if !proc.Alive(j.WorkerPID, j.WorkerStart) {
		return false
	}
	return syscall.Kill(j.WorkerPID, syscall.SIGTERM) == nil
}

// killGroup kills the process group led by pid if it is still the same process.
func killGroup(pid int, start uint64) {
	if proc.Alive(pid, start) {
		_ = syscall.Kill(-pid, syscall.SIGKILL)
	}
}

// engineRun tracks one engine process.
type engineRun struct {
	cmd        *exec.Cmd
	done       chan struct{}
	pumped     chan struct{}
	waitErr    error
	mu         sync.Mutex
	resultAt   time.Time
	sessionID  string
	killedByUs bool
}

func (r *engineRun) signal(sig syscall.Signal) {
	if r.cmd.Process != nil {
		_ = syscall.Kill(-r.cmd.Process.Pid, sig)
	}
}

// stop interrupts, then terminates, then kills the engine process group,
// waiting grace between steps.
func (r *engineRun) stop(grace time.Duration) {
	r.mu.Lock()
	r.killedByUs = true
	r.mu.Unlock()
	for _, sig := range []syscall.Signal{syscall.SIGINT, syscall.SIGTERM, syscall.SIGKILL} {
		r.signal(sig)
		select {
		case <-r.done:
			return
		case <-time.After(grace):
		}
	}
	<-r.done
}

// RunJob is the worker entry point. It waits for the workdir lock and a slot,
// runs the engine, classifies the outcome, verifies code handoff and notifies.
// Cancelling ctx stops the job: it is marked cancelled when a cancel was
// requested and interrupted otherwise.
func (s *Service) RunJob(ctx context.Context, id string) error {
	j, err := s.Store.Update(id, func(j *job.Job) error {
		if !j.Status.Active() {
			return fmt.Errorf("job %s is %s, not queued", j.ID, j.Status)
		}
		j.WorkerPID = os.Getpid()
		j.WorkerStart = proc.StartTicks(j.WorkerPID)
		return nil
	})
	if err != nil {
		return err
	}
	adapter, err := s.Engines.Get(j.Engine)
	if err != nil {
		_, ferr := s.finish(context.WithoutCancel(ctx), id, func(j *job.Job) { j.Status, j.Note = job.Failed, err.Error() })
		return errors.Join(err, ferr)
	}

	wdLock, err := s.Sched.AcquireWorkdir(ctx, j.Workdir)
	if err != nil {
		return s.abort(ctx, id, "while waiting for the workdir lock", err)
	}
	defer wdLock.Unlock()
	slot, err := s.Sched.AcquireSlot(ctx)
	if err != nil {
		return s.abort(ctx, id, "while waiting for a run slot", err)
	}
	defer slot.Unlock()

	req := engine.Request{
		Workdir: j.Workdir, Model: j.Model, Effort: j.Effort, BudgetUSD: j.Budget, SessionID: j.SessionID,
		PromptFile: j.PromptPath, Resume: j.Attempt > 1, Attempt: j.Attempt, LogFile: j.LogPath,
	}
	if err := adapter.Prepare(ctx, req); err != nil {
		return s.failEarly(ctx, id, "engine prepare failed: "+err.Error())
	}
	inv, err := adapter.Command(req)
	if err != nil {
		return s.failEarly(ctx, id, err.Error())
	}
	run, err := s.startEngine(id, j, inv)
	if err != nil {
		return s.failEarly(ctx, id, "could not start engine: "+err.Error())
	}
	oomBefore := s.OOMKills()
	j, err = s.Store.Update(id, func(j *job.Job) error {
		now := s.now()
		j.Status, j.StartedAt = job.Running, &now
		j.EnginePID = run.cmd.Process.Pid
		j.EngineStart = proc.StartTicks(j.EnginePID)
		return nil
	})
	if err != nil {
		run.stop(time.Second)
		return err
	}
	_ = os.WriteFile(fmt.Sprintf("%s/%d/oom_score_adj", proc.Root, j.EnginePID), []byte("500"), 0)

	cancelled := s.supervise(ctx, id, adapter, run)
	if cancelled {
		run.signal(syscall.SIGKILL)
	}
	run.drain(5 * time.Second)
	return s.complete(context.WithoutCancel(ctx), id, adapter, run, cancelled, oomBefore)
}

func (s *Service) startEngine(id string, j *job.Job, inv engine.Invocation) (*engineRun, error) {
	logf, err := os.OpenFile(j.LogPath, os.O_WRONLY|os.O_CREATE|os.O_APPEND, 0o600)
	if err != nil {
		return nil, err
	}
	errf, err := os.OpenFile(s.Store.Path(id, fmt.Sprintf("attempt-%d.stderr.log", j.Attempt)), os.O_WRONLY|os.O_CREATE|os.O_APPEND, 0o600)
	if err != nil {
		_ = logf.Close()
		return nil, err
	}
	cmd := exec.Command(inv.Args[0], inv.Args[1:]...)
	cmd.Dir = j.Workdir
	cmd.Env = append(append(os.Environ(), inv.Env...), "AGENT_JOBS_JOB_ID="+id)
	cmd.Stdin = strings.NewReader(inv.Stdin)
	cmd.Stderr = errf
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	pr, pw, err := os.Pipe()
	if err != nil {
		_ = logf.Close()
		_ = errf.Close()
		return nil, err
	}
	cmd.Stdout = pw
	if err := cmd.Start(); err != nil {
		_ = pr.Close()
		_ = pw.Close()
		_ = logf.Close()
		_ = errf.Close()
		return nil, err
	}
	_ = pw.Close()
	run := &engineRun{cmd: cmd, done: make(chan struct{}), pumped: make(chan struct{})}
	adapter, _ := s.Engines.Get(j.Engine)
	go func() {
		defer close(run.pumped)
		defer logf.Close()
		defer pr.Close()
		s.pump(id, adapter, pr, logf, run)
	}()
	go func() {
		run.waitErr = cmd.Wait()
		_ = errf.Close()
		close(run.done)
	}()
	return run, nil
}

// drain waits for the output pump to finish after the engine exited. Leftover
// processes in the engine's group that keep the pipe open are killed.
func (r *engineRun) drain(grace time.Duration) {
	select {
	case <-r.pumped:
		return
	case <-time.After(grace):
	}
	r.signal(syscall.SIGKILL)
	select {
	case <-r.pumped:
	case <-time.After(grace):
	}
}

// pump copies engine output to the event log and observes each line.
func (s *Service) pump(id string, adapter engine.Adapter, stdout io.Reader, logf *os.File, run *engineRun) {
	br := bufio.NewReaderSize(stdout, 256*1024)
	for {
		line, err := br.ReadBytes('\n')
		if len(line) > 0 {
			_, _ = logf.Write(line)
			obs := adapter.Observe(line)
			run.mu.Lock()
			if obs.Result && run.resultAt.IsZero() {
				run.resultAt = time.Now()
			}
			newSession := obs.SessionID != "" && obs.SessionID != run.sessionID
			if newSession {
				run.sessionID = obs.SessionID
			}
			run.mu.Unlock()
			if newSession {
				sid := obs.SessionID
				_, _ = s.Store.Update(id, func(j *job.Job) error {
					if j.SessionID == "" || !adapter.AssignsSessionID() {
						j.SessionID = sid
					}
					return nil
				})
			}
		}
		if err != nil {
			return
		}
	}
}

// supervise waits for the engine while enforcing the result grace period,
// sending a stall alert, and honouring cancellation. It reports whether ctx
// was cancelled.
func (s *Service) supervise(ctx context.Context, id string, adapter engine.Adapter, run *engineRun) bool {
	j, _ := s.Store.Load(id)
	tracker := fileutil.NewFileGrowthTracker(j.LogPath, time.Now())
	tick := s.Cfg.PollInterval.Duration
	if stall := s.Cfg.StallTimeout.Duration; stall > 0 && stall/4 < tick {
		tick = stall / 4
	}
	if tick <= 0 {
		tick = time.Second
	}
	ticker := time.NewTicker(tick)
	defer ticker.Stop()
	stalled := false
	for {
		select {
		case <-run.done:
			return false
		case <-ctx.Done():
			run.stop(s.Cfg.CancelGrace.Duration)
			return true
		case <-ticker.C:
		}
		run.mu.Lock()
		resultAt := run.resultAt
		run.mu.Unlock()
		if !resultAt.IsZero() {
			if time.Since(resultAt) >= s.Cfg.ResultGrace.Duration {
				run.stop(5 * time.Second)
				return false
			}
			continue
		}
		if stall := s.Cfg.StallTimeout.Duration; stall > 0 && !stalled && tracker.Idle(time.Now()) >= stall {
			stalled = true
			s.reportStall(ctx, id, stall)
		}
	}
}

func (s *Service) reportStall(ctx context.Context, id string, stall time.Duration) {
	j, err := s.Store.Update(id, func(j *job.Job) error {
		now := s.now()
		j.StalledAt = &now
		j.Note = fmt.Sprintf("no engine output for %s; the job is still running", stall)
		return nil
	})
	if err == nil {
		_, _ = s.notify(ctx, j, webhook.EventStalled)
		_, _ = s.Store.Update(id, func(j *job.Job) error {
			j.Note = ""
			return nil
		})
	}
}

// exitInfo returns the exit code (128+signal when signalled) and the signal.
func exitInfo(err error, ps *os.ProcessState) (int, syscall.Signal) {
	if ps == nil {
		return -1, 0
	}
	if ws, ok := ps.Sys().(syscall.WaitStatus); ok && ws.Signaled() {
		return 128 + int(ws.Signal()), ws.Signal()
	}
	if err != nil && ps.ExitCode() < 0 {
		return -1, 0
	}
	return ps.ExitCode(), 0
}

func (s *Service) complete(ctx context.Context, id string, adapter engine.Adapter, run *engineRun, cancelled bool, oomBefore int) error {
	cur, err := s.Store.Load(id)
	if err != nil {
		return err
	}
	res := parseLog(adapter, cur.LogPath)
	code, sig := exitInfo(run.waitErr, run.cmd.ProcessState)
	run.mu.Lock()
	killedByUs, resultSeen := run.killedByUs, !run.resultAt.IsZero()
	run.mu.Unlock()
	oomAfter := s.OOMKills()
	oomKilled := oomBefore >= 0 && oomAfter > oomBefore
	stderrTail := lastLine(s.Store.Path(id, fmt.Sprintf("attempt-%d.stderr.log", cur.Attempt)))

	var verdict *job.CodeCheck
	status, note := job.Failed, ""
	switch {
	case cancelled:
		status, note = job.Interrupted, fmt.Sprintf("worker was stopped (shutdown or unit stop); resume with: agent-jobs resume %s", id)
		if c, err := s.Store.Load(id); err == nil && c.CancelRequested {
			status, note = job.Cancelled, "cancelled by request"
		}
	case res.Found && res.Success:
		status = job.Succeeded
		code = 0
		if killedByUs && resultSeen {
			note = "engine did not exit after reporting its result; stopped after the grace period"
		}
	case res.Found:
		note = "engine reported failure"
		if res.Error != "" {
			note += ": " + engine.OneLine(res.Error, 500)
		}
		if code == 0 {
			code = 1
		}
	case oomKilled || (!killedByUs && (code == 137 || sig == syscall.SIGKILL)):
		status = job.OOM
		evidence := "exit code 137"
		if oomKilled {
			evidence = fmt.Sprintf("cgroup oom_kill counter rose from %d to %d", oomBefore, oomAfter)
		}
		note = fmt.Sprintf("engine was killed by the out-of-memory killer (%s); resume with: agent-jobs resume %s", evidence, id)
	default:
		note = fmt.Sprintf("engine exited with code %d without reporting a result", code)
		if res.Error != "" {
			note += " (" + engine.OneLine(res.Error, 300) + ")"
		}
		if stderrTail != "" {
			note += ": " + engine.OneLine(stderrTail, 300)
		}
	}

	summary := engine.Truncate(strings.TrimSpace(res.Summary), maxSummaryBytes)
	if status == job.Succeeded && cur.Kind == job.KindCode {
		opts := codecheck.Options{Dir: cur.Workdir}
		if cur.Code != nil {
			opts.Branch, opts.Repo, opts.AllowDirty, opts.NoPRCheck = cur.Code.Branch, cur.Code.Repo, cur.Code.AllowDirty, cur.Code.NoPRCheck
		}
		v := s.Checker.Check(ctx, opts)
		verdict = &v
		header := codecheck.Summary(v)
		if !v.OK {
			status, code, note = job.Failed, job.ExitCodeCheckFailed, v.Reason
		}
		summary = strings.TrimSpace(header + "\n\n" + summary)
	}

	_, err = s.finish(ctx, id, func(j *job.Job) {
		j.Status, j.Note = status, note
		if code >= 0 {
			c := code
			j.ExitCode = &c
		}
		j.ResultSummary = summary
		if res.SessionID != "" && (j.SessionID == "" || !adapter.AssignsSessionID()) {
			j.SessionID = res.SessionID
		}
		j.CostUSD, j.Usage, j.NumTurns, j.DurationMS = res.CostUSD, res.Usage, res.NumTurns, res.DurationMS
		j.CodeCheck = verdict
	})
	return err
}

func parseLog(adapter engine.Adapter, path string) engine.Result {
	f, err := os.Open(path)
	if err != nil {
		return engine.Result{}
	}
	defer f.Close()
	return adapter.ParseResult(f)
}

func lastLine(path string) string {
	data, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	lines := strings.Split(strings.TrimSpace(string(data)), "\n")
	return strings.TrimSpace(lines[len(lines)-1])
}

// abort finishes a job that never started its engine because ctx ended or a
// lock could not be taken.
func (s *Service) abort(ctx context.Context, id, while string, cause error) error {
	bg := context.WithoutCancel(ctx)
	_, err := s.finish(bg, id, func(j *job.Job) {
		switch {
		case j.CancelRequested:
			j.Status, j.Note = job.Cancelled, "cancelled by request "+while
		case ctx.Err() != nil:
			j.Status, j.Note = job.Interrupted, fmt.Sprintf("worker was stopped %s; resume with: agent-jobs resume %s", while, j.ID)
		default:
			j.Status, j.Note = job.Failed, fmt.Sprintf("error %s: %v", while, cause)
		}
	})
	return err
}

func (s *Service) failEarly(ctx context.Context, id, note string) error {
	_, err := s.finish(context.WithoutCancel(ctx), id, func(j *job.Job) {
		j.Status, j.Note = job.Failed, note
		c := 1
		j.ExitCode = &c
	})
	if err != nil {
		return err
	}
	return errors.New(note)
}
