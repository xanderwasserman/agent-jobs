package cli

import (
	"context"
	"fmt"
	"io"
	"os/signal"
	"strings"
	"syscall"
	"text/tabwriter"
	"time"

	"github.com/xanderwasserman/agent-jobs/internal/codecheck"
	"github.com/xanderwasserman/agent-jobs/internal/config"
	"github.com/xanderwasserman/agent-jobs/internal/doctor"
	"github.com/xanderwasserman/agent-jobs/internal/engine"
	"github.com/xanderwasserman/agent-jobs/internal/job"
	"github.com/xanderwasserman/agent-jobs/internal/reaper"
	"github.com/xanderwasserman/agent-jobs/internal/runner"
	"github.com/xanderwasserman/agent-jobs/internal/webhook"
)

func (a *App) loadConfig() (config.Runner, error) {
	return config.LoadRunner(a.configFile, a.stateDir)
}

func (a *App) service(ctx context.Context) (*runner.Service, error) {
	cfg, err := a.loadConfig()
	if err != nil {
		return nil, err
	}
	return runner.New(ctx, cfg)
}

// workerService builds a service for commands that never launch a worker,
// skipping launcher detection.
func (a *App) workerService() (*runner.Service, error) {
	cfg, err := a.loadConfig()
	if err != nil {
		return nil, err
	}
	return runner.NewWithoutLauncher(cfg)
}

func (a *App) store() (*job.Store, config.Runner, error) {
	cfg, err := a.loadConfig()
	if err != nil {
		return nil, cfg, err
	}
	s, err := job.NewStore(cfg.StateDir)
	return s, cfg, err
}

func (a *App) cmdStart(ctx context.Context, args []string) error {
	fs := a.newFlags("start", "start --prompt-file FILE --workdir DIR [flags]")
	var o runner.StartOptions
	var budget optionalFloat
	var expectPR, keyStdin, jsonOut bool
	fs.StringVar(&o.Engine, "engine", "", "engine adapter: claude, agy, codex, gemini or a custom adapter (default from config, claude)")
	fs.StringVar(&o.Model, "model", "", "model id (required for claude)")
	fs.StringVar(&o.Effort, "effort", "", "reasoning effort, if the engine supports it")
	fs.Var(&budget, "budget-usd", "spending cap in USD (claude only)")
	fs.StringVar(&o.Workdir, "workdir", "", "directory the engine works in; a leading ~ is expanded on the runner")
	fs.StringVar(&o.PromptFile, "prompt-file", "", "file holding the prompt")
	fs.StringVar(&o.Kind, "kind", job.KindWriting, "job kind: writing or code")
	fs.BoolVar(&expectPR, "expect-pr", false, "alias for --kind code")
	fs.StringVar(&o.Code.Branch, "branch", "", "code jobs: require this exact branch")
	fs.StringVar(&o.Code.Repo, "repo", "", "code jobs: OWNER/NAME for the PR lookup (default from the remote)")
	fs.BoolVar(&o.Code.AllowDirty, "allow-dirty", false, "code jobs: accept uncommitted changes")
	fs.BoolVar(&o.Code.NoPRCheck, "no-pr-check", false, "code jobs: skip the pull request check")
	fs.StringVar(&o.Caller, "caller", "", "optional caller name, used for filtering")
	fs.StringVar(&o.CallerID, "caller-id", "", "optional caller-specific id, echoed in the webhook")
	fs.StringVar(&o.WebhookURL, "webhook-url", "", "http(s) URL notified when the job finishes or stalls")
	fs.BoolVar(&keyStdin, "webhook-key-stdin", false, "read the webhook key from stdin")
	fs.StringVar(&o.WebhookHeader, "webhook-auth-header", webhook.DefaultHeader, "header carrying the webhook key")
	fs.StringVar(&o.WebhookScheme, "webhook-auth-scheme", webhook.DefaultScheme, "scheme prefix for the key; empty sends the raw key")
	fs.BoolVar(&jsonOut, "json", false, "print the job record instead of just the id")
	fs.StringVar(&o.RequestID, "request-id", "", "idempotency key: repeating a start with the same key returns the first job (set by agent-jobs client)")
	positional, err := parse(fs, args)
	if err != nil {
		return err
	}
	if len(positional) > 0 {
		return usagef("unexpected arguments: %s", strings.Join(positional, " "))
	}
	o.Budget = budget.v
	if expectPR {
		if o.Kind != job.KindWriting && o.Kind != job.KindCode {
			return usagef("--expect-pr conflicts with --kind %s", o.Kind)
		}
		o.Kind = job.KindCode
	}
	if keyStdin {
		if o.WebhookURL == "" {
			return usagef("--webhook-key-stdin requires --webhook-url")
		}
		raw, err := io.ReadAll(io.LimitReader(a.Stdin, 16*1024))
		if err != nil {
			return fmt.Errorf("read webhook key: %w", err)
		}
		if o.WebhookKey, err = webhook.NormalizeKey(raw); err != nil {
			return err
		}
	}
	svc, err := a.service(ctx)
	if err != nil {
		return err
	}
	j, err := svc.Start(ctx, o)
	if err != nil {
		if j != nil {
			return fmt.Errorf("job %s: %w", j.ID, err)
		}
		return err
	}
	if jsonOut {
		return a.printJSON(j)
	}
	fmt.Fprintln(a.Stdout, j.ID)
	return nil
}

func (a *App) cmdStatus(args []string) error {
	fs := a.newFlags("status", "status ID")
	positional, err := parse(fs, args)
	if err != nil {
		return err
	}
	id, err := oneID(positional, "")
	if err != nil {
		return err
	}
	st, _, err := a.store()
	if err != nil {
		return err
	}
	j, err := st.Load(id)
	if err != nil {
		return err
	}
	return a.printJSON(j)
}

func (a *App) cmdList(args []string) error {
	fs := a.newFlags("list", "list [flags]")
	var f runner.ListFilter
	var jsonOut bool
	fs.StringVar(&f.Caller, "caller", "", "only jobs from this caller")
	fs.StringVar(&f.CallerID, "caller-id", "", "only jobs with this caller id")
	fs.StringVar(&f.Status, "status", "", "only jobs in this status")
	fs.BoolVar(&f.Active, "active", false, "only queued or running jobs")
	fs.IntVar(&f.Limit, "limit", 50, "maximum number of jobs (0 for all)")
	fs.BoolVar(&jsonOut, "json", false, "print JSON")
	if _, err := parse(fs, args); err != nil {
		return err
	}
	cfg, err := a.loadConfig()
	if err != nil {
		return err
	}
	st, err := job.NewStore(cfg.StateDir)
	if err != nil {
		return err
	}
	svc := &runner.Service{Cfg: cfg, Store: st}
	jobs, err := svc.List(f)
	if err != nil {
		return err
	}
	if jsonOut {
		if jobs == nil {
			jobs = []*job.Job{}
		}
		return a.printJSON(jobs)
	}
	tw := tabwriter.NewWriter(a.Stdout, 0, 4, 2, ' ', 0)
	fmt.Fprintln(tw, "ID\tSTATUS\tKIND\tENGINE\tMODEL\tATTEMPT\tCALLER\tWORKDIR")
	for _, j := range jobs {
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%d\t%s\t%s\n", j.ID, j.Status, j.Kind, j.Engine, j.Model, j.Attempt, dash(j.Caller), j.Workdir)
	}
	return tw.Flush()
}

func dash(s string) string {
	if s == "" {
		return "-"
	}
	return s
}

func (a *App) queryService() (*runner.Service, error) {
	cfg, err := a.loadConfig()
	if err != nil {
		return nil, err
	}
	st, err := job.NewStore(cfg.StateDir)
	if err != nil {
		return nil, err
	}
	return &runner.Service{Cfg: cfg, Store: st, Engines: engine.NewRegistry(cfg)}, nil
}

func (a *App) cmdTail(args []string) error {
	fs := a.newFlags("tail", "tail ID [-n LINES] [--raw]")
	n := fs.Int("n", 40, "number of events to show")
	raw := fs.Bool("raw", false, "print raw event log lines")
	positional, err := parse(fs, args)
	if err != nil {
		return err
	}
	id, err := oneID(positional, "")
	if err != nil {
		return err
	}
	if *n < 1 {
		return usagef("-n must be positive")
	}
	svc, err := a.queryService()
	if err != nil {
		return err
	}
	return svc.Tail(id, *n, *raw, a.Stdout)
}

func (a *App) cmdResult(args []string) error {
	fs := a.newFlags("result", "result ID")
	positional, err := parse(fs, args)
	if err != nil {
		return err
	}
	id, err := oneID(positional, "")
	if err != nil {
		return err
	}
	svc, err := a.queryService()
	if err != nil {
		return err
	}
	p, err := svc.Result(id)
	if err != nil {
		return err
	}
	return a.printJSON(p)
}

func (a *App) cmdResume(ctx context.Context, args []string) error {
	fs := a.newFlags("resume", "resume ID [--prompt-file FILE] [--model M] [--effort E]")
	var o runner.ResumeOptions
	fs.StringVar(&o.PromptFile, "prompt-file", "", "follow-up prompt (default: a continuation prompt)")
	fs.StringVar(&o.Model, "model", "", "switch model for this attempt")
	fs.StringVar(&o.Effort, "effort", "", "switch effort for this attempt")
	fs.StringVar(&o.RequestID, "request-id", "", "idempotency key: repeating a resume with the same key starts no new attempt (set by agent-jobs client)")
	positional, err := parse(fs, args)
	if err != nil {
		return err
	}
	id, err := oneID(positional, "")
	if err != nil {
		return err
	}
	svc, err := a.service(ctx)
	if err != nil {
		return err
	}
	j, err := svc.Resume(ctx, id, o)
	if err != nil {
		return err
	}
	fmt.Fprintf(a.Stdout, "%s attempt %d\n", j.ID, j.Attempt)
	return nil
}

func (a *App) cmdCancel(ctx context.Context, args []string) error {
	fs := a.newFlags("cancel", "cancel ID")
	positional, err := parse(fs, args)
	if err != nil {
		return err
	}
	id, err := oneID(positional, "")
	if err != nil {
		return err
	}
	svc, err := a.workerService()
	if err != nil {
		return err
	}
	j, err := svc.Cancel(ctx, id)
	if err != nil {
		return err
	}
	fmt.Fprintf(a.Stdout, "%s %s\n", j.ID, j.Status)
	return nil
}

func (a *App) cmdSweep(ctx context.Context, args []string) error {
	fs := a.newFlags("sweep", "sweep [--dry-run]")
	dry := fs.Bool("dry-run", false, "report orphans without changing them")
	if _, err := parse(fs, args); err != nil {
		return err
	}
	svc, err := a.workerService()
	if err != nil {
		return err
	}
	res, err := svc.Sweep(ctx, *dry)
	if err != nil {
		return err
	}
	for _, r := range res {
		action := "marked interrupted"
		if *dry {
			action = "would mark interrupted"
		} else if !r.Marked {
			action = "skipped (state changed)"
		}
		fmt.Fprintf(a.Stdout, "%s (%s): %s\n", r.ID, r.Status, action)
	}
	return nil
}

func (a *App) cmdModels(ctx context.Context, args []string) error {
	fs := a.newFlags("models", "models [--engine NAME]")
	name := fs.String("engine", "", "engine (default: all built-in engines)")
	if _, err := parse(fs, args); err != nil {
		return err
	}
	cfg, err := a.loadConfig()
	if err != nil {
		return err
	}
	reg := engine.NewRegistry(cfg)
	names := []string{*name}
	if *name == "" {
		names = append(reg.BuiltinNames(), reg.CustomNames()...)
	}
	var firstErr error
	for _, n := range names {
		ad, err := reg.Get(n)
		if err != nil {
			return err
		}
		models, err := ad.Models(ctx)
		if err != nil {
			fmt.Fprintf(a.Stderr, "%s: %v\n", n, err)
			if firstErr == nil {
				firstErr = err
			}
			continue
		}
		for _, m := range models {
			fmt.Fprintf(a.Stdout, "%s\t%s\n", n, m)
		}
	}
	if firstErr != nil && *name != "" {
		return firstErr
	}
	return nil
}

func (a *App) cmdEngines(args []string) error {
	fs := a.newFlags("engines", "engines")
	if _, err := parse(fs, args); err != nil {
		return err
	}
	cfg, err := a.loadConfig()
	if err != nil {
		return err
	}
	reg := engine.NewRegistry(cfg)
	for _, n := range reg.BuiltinNames() {
		fmt.Fprintf(a.Stdout, "%s\tbuilt-in\n", n)
	}
	for _, n := range reg.CustomNames() {
		fmt.Fprintf(a.Stdout, "%s\tcustom (%s)\n", n, reg.CustomDir())
	}
	return nil
}

func (a *App) cmdCheckCode(ctx context.Context, args []string) error {
	fs := a.newFlags("check-code", "check-code (--job ID | --dir DIR) [flags]")
	var o codecheck.Options
	var jobID string
	fs.StringVar(&jobID, "job", "", "check the workdir and options of this job")
	fs.StringVar(&o.Dir, "dir", "", "check this checkout")
	fs.StringVar(&o.Branch, "branch", "", "require this exact branch")
	fs.StringVar(&o.Repo, "repo", "", "OWNER/NAME for the PR lookup")
	fs.BoolVar(&o.AllowDirty, "allow-dirty", false, "accept uncommitted changes")
	fs.BoolVar(&o.NoPRCheck, "no-pr-check", false, "skip the pull request check")
	if _, err := parse(fs, args); err != nil {
		return err
	}
	if (jobID == "") == (o.Dir == "") {
		return usagef("pass exactly one of --job or --dir")
	}
	cfg, err := a.loadConfig()
	if err != nil {
		return err
	}
	if jobID != "" {
		st, err := job.NewStore(cfg.StateDir)
		if err != nil {
			return err
		}
		j, err := st.Load(jobID)
		if err != nil {
			return err
		}
		o.Dir = j.Workdir
		if c := j.Code; c != nil {
			o.Branch = firstNonEmpty(o.Branch, c.Branch)
			o.Repo = firstNonEmpty(o.Repo, c.Repo)
			o.AllowDirty = o.AllowDirty || c.AllowDirty
			o.NoPRCheck = o.NoPRCheck || c.NoPRCheck
		}
	} else if o.Dir, err = runner.ResolveWorkdir(o.Dir); err != nil {
		return err
	}
	checker := codecheck.New(cfg.ForgeHook, cfg.PRLookupAttempts, cfg.PRLookupDelay.Duration, cfg.CodeCheckTimeout.Duration)
	v := checker.Check(ctx, o)
	if err := a.printJSON(v); err != nil {
		return err
	}
	if !v.OK {
		return exitError{ExitCodeCheck}
	}
	return nil
}

func firstNonEmpty(a, b string) string {
	if a != "" {
		return a
	}
	return b
}

func (a *App) cmdReap(args []string) error {
	fs := a.newFlags("reap", "reap [--dry-run] [--max-age DURATION]")
	dry := fs.Bool("dry-run", false, "list what would be stopped")
	maxAge := fs.Duration("max-age", 0, "minimum process age (default from config, 6h)")
	if _, err := parse(fs, args); err != nil {
		return err
	}
	st, cfg, err := a.store()
	if err != nil {
		return err
	}
	patterns, err := reaper.Compile(cfg.Reaper.Patterns)
	if err != nil {
		return err
	}
	jobs, err := st.List()
	if err != nil {
		return err
	}
	active := map[string]bool{}
	for _, j := range jobs {
		if j.Status.Active() {
			active[j.ID] = true
		}
	}
	r := reaper.Reaper{Patterns: patterns, MaxAge: cfg.Reaper.MaxAge.Duration, Grace: cfg.Reaper.Grace.Duration, ActiveJobs: active}
	if *maxAge > 0 {
		r.MaxAge = *maxAge
	}
	res, err := r.Run(*dry)
	if err != nil {
		return err
	}
	for _, c := range res {
		fmt.Fprintf(a.Stdout, "%s pid %d (age %s): %s\n", c.Action, c.PID, c.Age.Round(time.Minute), c.Command)
	}
	return nil
}

func (a *App) cmdDoctor(ctx context.Context, args []string) error {
	fs := a.newFlags("doctor", "doctor [--json]")
	jsonOut := fs.Bool("json", false, "print JSON")
	if _, err := parse(fs, args); err != nil {
		return err
	}
	cfg, cfgErr := a.loadConfig()
	rep := doctor.Runner(ctx, cfg, cfgErr, engine.NewRegistry(cfg))
	return a.report(rep, *jsonOut)
}

func (a *App) report(rep *doctor.Report, jsonOut bool) error {
	if jsonOut {
		if err := a.printJSON(rep); err != nil {
			return err
		}
	} else {
		rep.Print(a.Stdout)
	}
	if rep.Failed() {
		return exitError{ExitError}
	}
	return nil
}

func (a *App) cmdRunJob(ctx context.Context, args []string) error {
	if len(args) != 1 {
		return usagef("run-job is internal and takes exactly one job id")
	}
	ctx, stop := signal.NotifyContext(ctx, syscall.SIGTERM, syscall.SIGINT, syscall.SIGHUP)
	defer stop()
	svc, err := a.workerService()
	if err != nil {
		return err
	}
	return svc.RunJob(ctx, args[0])
}
