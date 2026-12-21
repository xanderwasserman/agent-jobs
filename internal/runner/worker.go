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

// engineOOMScoreAdj makes the kernel OOM killer prefer the engine over the
// worker that supervises it.
const engineOOMScoreAdj = "500"

func newHTTPClient(timeout time.Duration) *http.Client {
	if timeout <= 0 {
		timeout = webhook.DefaultTimeout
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
		return errors.Join(err, finishedElsewhere(ferr))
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
	oomBefore := s.OOMKills(j)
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
	_ = os.WriteFile(fmt.Sprintf("%s/%d/oom_score_adj", proc.Root, j.EnginePID), []byte(engineOOMScoreAdj), 0)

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
			select {
			case <-run.done:
				return false
			default:
			}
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

// outcome is what the worker observed about a finished engine run.
type outcome struct {
	jobID           string
	result          engine.Result
	exitCode        int
	signal          syscall.Signal
	stopped         bool
	cancelRequested bool
	killedByUs      bool
	resultSeen      bool
	oomBefore       int
	oomAfter        int
	stderrTail      string
}

func (o outcome) oomKilled() bool { return o.oomBefore >= 0 && o.oomAfter > o.oomBefore }

// classify turns an outcome into a status, note and exit code. The order is
// fixed: a reported success wins, so an engine that survives the OOM kill of
// a child and finishes still succeeds; then an explicit cancel; then OOM
// evidence, which a stop caused by the OOM must not mask; then a worker stop;
// then reported failures and plain exits.
func classify(o outcome) (job.Status, string, int) {
	res, code := o.result, o.exitCode
	resume := "resume with: agent-jobs resume " + o.jobID
	switch {
	case res.Found && res.Success:
		if o.killedByUs && o.resultSeen {
			return job.Succeeded, "engine did not exit after reporting its result; stopped after the grace period", 0
		}
		return job.Succeeded, "", 0
	case o.cancelRequested:
		return job.Cancelled, "cancelled by request", code
	case o.oomKilled():
		return job.OOM, fmt.Sprintf("engine was killed by the out-of-memory killer (cgroup oom_kill counter rose from %d to %d); %s",
			o.oomBefore, o.oomAfter, resume), code
	case o.stopped:
		return job.Interrupted, "worker was stopped (shutdown or unit stop); " + resume, code
	case res.Found:
		note := "engine reported failure"
		if res.Error != "" {
			note += ": " + engine.OneLine(res.Error, 500)
		}
		if code == 0 {
			code = 1
		}
		return job.Failed, note, code
	case !o.killedByUs && (code == 137 || o.signal == syscall.SIGKILL):
		return job.OOM, "engine was killed by the out-of-memory killer (exit code 137); " + resume, code
	default:
		note := fmt.Sprintf("engine exited with code %d without reporting a result", code)
		if res.Error != "" {
			note += " (" + engine.OneLine(res.Error, 300) + ")"
		}
		if o.stderrTail != "" {
			note += ": " + engine.OneLine(o.stderrTail, 300)
		}
		return job.Failed, note, code
	}
}

func (s *Service) complete(ctx context.Context, id string, adapter engine.Adapter, run *engineRun, stopped bool, oomBefore int) error {
	cur, err := s.Store.Load(id)
	if err != nil {
		return err
	}
	o := outcome{jobID: id, result: parseLog(adapter, cur.LogPath), stopped: stopped, cancelRequested: cur.CancelRequested,
		oomBefore: oomBefore, oomAfter: s.OOMKills(cur),
		stderrTail: lastLine(s.Store.Path(id, fmt.Sprintf("attempt-%d.stderr.log", cur.Attempt)))}
	o.exitCode, o.signal = exitInfo(run.waitErr, run.cmd.ProcessState)
	run.mu.Lock()
	o.killedByUs, o.resultSeen = run.killedByUs, !run.resultAt.IsZero()
	run.mu.Unlock()
	status, note, code := classify(o)
	res := o.result

	var verdict *job.CodeCheck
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
	return finishedElsewhere(err)
}

// finishedElsewhere treats a job already finished by cancel or sweep as done.
func finishedElsewhere(err error) error {
	if errors.Is(err, ErrNotActive) {
		return nil
	}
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
	return finishedElsewhere(err)
}

func (s *Service) failEarly(ctx context.Context, id, note string) error {
	_, err := s.finish(context.WithoutCancel(ctx), id, func(j *job.Job) {
		j.Status, j.Note = job.Failed, note
		c := 1
		j.ExitCode = &c
	})
	if err != nil {
		return finishedElsewhere(err)
	}
	return errors.New(note)
}
