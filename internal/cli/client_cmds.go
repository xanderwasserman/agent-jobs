package cli

import (
	"context"
	"flag"
	"fmt"

	"github.com/xanderwasserman/agent-jobs/internal/client"
	"github.com/xanderwasserman/agent-jobs/internal/config"
)

// clientCommands are the runner commands a client may forward.
var clientCommands = map[string]bool{
	"start": true, "submit": true, "status": true, "list": true, "tail": true, "result": true,
	"resume": true, "cancel": true, "sweep": true, "models": true, "engines": true,
	"check-code": true, "reap": true, "doctor": true, "version": true,
}

// NewTransport builds the client transport; tests replace it.
var NewTransport = client.NewTransport

func (a *App) cmdClient(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("client", flag.ContinueOnError)
	fs.SetOutput(a.Stderr)
	host := fs.String("host", "", "runner SSH host (overrides AGENT_JOBS_HOST and the client config)")
	cfgPath := fs.String("client-config", "", "client config file (default: client.toml in the config directory)")
	fs.Usage = func() {
		fmt.Fprint(a.Stdout, "Usage: agent-jobs client [--host HOST] [--client-config FILE] <command> [flags]\n\n"+
			"Forwards a runner command over SSH. See agent-jobs --help for commands.\n")
	}
	if err := fs.Parse(args); err != nil {
		if err == flag.ErrHelp {
			return err
		}
		return usageError{err.Error()}
	}
	rest := fs.Args()
	if len(rest) == 0 {
		fs.Usage()
		return usagef("missing command")
	}
	cfg, cfgErr := config.LoadClient(*cfgPath)
	if *host != "" {
		cfg.Host = *host
	}
	t := NewTransport(cfg)
	t.Stderr = a.Stderr
	cmd, cmdArgs := rest[0], rest[1:]

	if cmd == "doctor" {
		remote := false
		for _, arg := range cmdArgs {
			if arg == "--remote" || arg == "-remote" {
				remote = true
			}
		}
		if err := a.report(client.Doctor(ctx, t, cfgErr), false); err != nil {
			return err
		}
		if !remote {
			return nil
		}
		fmt.Fprintln(a.Stdout, "\nRunner:")
		cmdArgs = nil
	} else if cfgErr != nil {
		return cfgErr
	}
	if !clientCommands[cmd] {
		return usagef("unknown command %q", cmd)
	}
	f := &client.Forwarder{T: t, Getenv: a.Getenv, Stdout: a.Stdout, Stderr: a.Stderr}
	code, err := f.Forward(ctx, cmd, cmdArgs)
	if err != nil {
		if code == ExitUsage {
			return usageError{err.Error()}
		}
		return err
	}
	if code != 0 {
		return exitError{code}
	}
	return nil
}
