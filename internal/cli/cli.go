// Package cli implements the agent-jobs command line.
package cli

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"math"
	"os"
	"strconv"
	"strings"
)

// Version is set at build time.
var Version = "dev"

// Exit codes.
const (
	ExitOK        = 0
	ExitError     = 1
	ExitUsage     = 2
	ExitCodeCheck = 3
)

// App holds process-level dependencies so commands are testable.
type App struct {
	Stdin  io.Reader
	Stdout io.Writer
	Stderr io.Writer
	Getenv func(string) string

	configFile string
	stateDir   string
}

// usageError marks errors that should print usage and exit 2.
type usageError struct{ msg string }

func (e usageError) Error() string { return e.msg }

func usagef(format string, args ...any) error { return usageError{fmt.Sprintf(format, args...)} }

// exitError carries a specific exit code without an error message.
type exitError struct{ code int }

func (e exitError) Error() string { return fmt.Sprintf("exit %d", e.code) }

// Main runs the CLI and returns the process exit code.
func Main(ctx context.Context, args []string) int {
	app := &App{Stdin: os.Stdin, Stdout: os.Stdout, Stderr: os.Stderr, Getenv: os.Getenv}
	return app.Run(ctx, args)
}

const usageText = `agent-jobs: run AI CLI jobs in the background on a runner machine.

Usage:
  agent-jobs [--config FILE] [--state-dir DIR] <command> [flags]
  agent-jobs client [--host HOST] [--client-config FILE] <command> [flags]

Runner commands (run locally on the runner machine):
  start         Queue a job and print its id (alias: submit)
  status ID     Show the full job record as JSON
  list          List jobs, newest first
  tail ID       Show recent engine events (for debugging; agents should use result)
  result ID     Show the job outcome as JSON
  resume ID     Continue a finished job's engine session as a new attempt
  cancel ID     Stop an active job and mark it cancelled
  sweep         Mark orphaned queued/running jobs as interrupted
  models        List models for an engine
  engines       List built-in and custom engines
  check-code    Verify a code handoff by hand (exit 0 complete, 3 not complete)
  reap          Stop stale dev servers and watchers (optional)
  doctor        Runner preflight checks
  version       Print the version

Client commands (run on the agent machine, forwarded over SSH):
  client doctor [--remote]   Client preflight; --remote also runs the runner doctor
  client <runner command>    Run any runner command on the runner. A local
                             --prompt-file is uploaded first, and
                             --webhook-key-env VAR pipes $VAR to the runner on stdin.

Run "agent-jobs <command> --help" for command flags.
Exit codes: 0 success, 1 error, 2 usage error, 3 code job not complete.
`

// Run dispatches args (without the program name).
func (a *App) Run(ctx context.Context, args []string) int {
	global := flag.NewFlagSet("agent-jobs", flag.ContinueOnError)
	global.SetOutput(io.Discard)
	global.StringVar(&a.configFile, "config", "", "runner config file")
	global.StringVar(&a.stateDir, "state-dir", "", "job state directory")
	help := global.Bool("help", false, "show help")
	global.BoolVar(help, "h", false, "show help")
	if err := global.Parse(args); err != nil {
		fmt.Fprintf(a.Stderr, "agent-jobs: %v\n\n%s", err, usageText)
		return ExitUsage
	}
	rest := global.Args()
	if *help || len(rest) == 0 {
		fmt.Fprint(a.Stdout, usageText)
		if *help {
			return ExitOK
		}
		return ExitUsage
	}
	cmd, cmdArgs := rest[0], rest[1:]
	err := a.dispatch(ctx, cmd, cmdArgs)
	return a.exitCode(cmd, err)
}

func (a *App) exitCode(cmd string, err error) int {
	if err == nil {
		return ExitOK
	}
	var ee exitError
	if errors.As(err, &ee) {
		return ee.code
	}
	if errors.Is(err, flag.ErrHelp) {
		return ExitOK
	}
	var ue usageError
	if errors.As(err, &ue) {
		fmt.Fprintf(a.Stderr, "agent-jobs %s: %v\n", cmd, err)
		return ExitUsage
	}
	fmt.Fprintf(a.Stderr, "agent-jobs %s: %v\n", cmd, err)
	return ExitError
}

func (a *App) dispatch(ctx context.Context, cmd string, args []string) error {
	switch cmd {
	case "start", "submit":
		return a.cmdStart(ctx, args)
	case "status":
		return a.cmdStatus(args)
	case "list":
		return a.cmdList(args)
	case "tail":
		return a.cmdTail(args)
	case "result":
		return a.cmdResult(args)
	case "resume":
		return a.cmdResume(ctx, args)
	case "cancel":
		return a.cmdCancel(ctx, args)
	case "sweep":
		return a.cmdSweep(ctx, args)
	case "models":
		return a.cmdModels(ctx, args)
	case "engines":
		return a.cmdEngines(args)
	case "check-code":
		return a.cmdCheckCode(ctx, args)
	case "reap":
		return a.cmdReap(args)
	case "doctor":
		return a.cmdDoctor(ctx, args)
	case "version":
		fmt.Fprintf(a.Stdout, "agent-jobs %s\n", Version)
		return nil
	case "run-job":
		return a.cmdRunJob(ctx, args)
	case "client":
		return a.cmdClient(ctx, args)
	case "help":
		fmt.Fprint(a.Stdout, usageText)
		return nil
	default:
		return usagef("unknown command %q (run agent-jobs --help)", cmd)
	}
}

// newFlags returns a flag set whose usage prints to stdout.
func (a *App) newFlags(name, synopsis string) *flag.FlagSet {
	fs := flag.NewFlagSet(name, flag.ContinueOnError)
	fs.SetOutput(a.Stderr)
	fs.Usage = func() {
		fmt.Fprintf(a.Stdout, "Usage: agent-jobs %s\n\nFlags:\n", synopsis)
		fs.SetOutput(a.Stdout)
		fs.PrintDefaults()
		fs.SetOutput(a.Stderr)
	}
	return fs
}

// parse parses flags that may be interleaved with positional arguments.
func parse(fs *flag.FlagSet, args []string) ([]string, error) {
	var positional []string
	for {
		if err := fs.Parse(args); err != nil {
			if errors.Is(err, flag.ErrHelp) {
				return nil, err
			}
			return nil, usageError{err.Error()}
		}
		rest := fs.Args()
		if len(rest) == 0 {
			return positional, nil
		}
		if rest[0] == "--" {
			return append(positional, rest[1:]...), nil
		}
		positional = append(positional, rest[0])
		args = rest[1:]
	}
}

func oneID(positional []string, idFlag string) (string, error) {
	switch {
	case idFlag != "" && len(positional) == 0:
		return idFlag, nil
	case idFlag == "" && len(positional) == 1:
		return positional[0], nil
	default:
		return "", usagef("expected exactly one job id")
	}
}

func (a *App) printJSON(v any) error {
	enc := json.NewEncoder(a.Stdout)
	enc.SetIndent("", "  ")
	enc.SetEscapeHTML(false)
	return enc.Encode(v)
}

// optionalFloat is a flag.Value for an optional float.
type optionalFloat struct{ v *float64 }

func (o *optionalFloat) String() string {
	if o.v == nil {
		return ""
	}
	return strconv.FormatFloat(*o.v, 'f', -1, 64)
}

func (o *optionalFloat) Set(s string) error {
	f, err := strconv.ParseFloat(strings.TrimSpace(s), 64)
	if err != nil || math.IsNaN(f) || math.IsInf(f, 0) {
		return fmt.Errorf("invalid number %q", s)
	}
	o.v = &f
	return nil
}
