// Package client forwards runner commands to the runner machine over SSH,
// uploading prompt files and piping webhook keys on stdin.
package client

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/xanderwasserman/agent-jobs/internal/config"
	"github.com/xanderwasserman/agent-jobs/internal/doctor"
	"github.com/xanderwasserman/agent-jobs/internal/engine"
	"github.com/xanderwasserman/agent-jobs/internal/job"
)

var envName = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

// sshConnectionError is the exit status ssh uses for connection failures.
const sshConnectionError = 255

// ErrNoHost reports that no runner host is configured.
var ErrNoHost = errors.New("no runner host configured: pass --host, set AGENT_JOBS_HOST, or set host in the client config file")

// Transport runs commands on the runner over ssh and copies files with scp.
type Transport struct {
	Cfg    config.Client
	SSH    string
	SCP    string
	Stderr io.Writer
	Sleep  func(time.Duration)
	// Scrub names environment variables that ssh and scp must not inherit.
	Scrub []string
}

// NewTransport returns a transport for cfg.
func NewTransport(cfg config.Client) *Transport {
	return &Transport{Cfg: cfg, SSH: "ssh", SCP: "scp", Stderr: os.Stderr, Sleep: time.Sleep}
}

func (t *Transport) baseOpts() []string {
	opts := []string{"-o", "BatchMode=yes", "-o", "ConnectTimeout=15"}
	for _, o := range t.Cfg.SSHOptions {
		opts = append(opts, "-o", o)
	}
	return opts
}

// env returns the environment for ssh and scp without the scrubbed variables.
func (t *Transport) env() []string {
	out := make([]string, 0, len(os.Environ()))
	for _, kv := range os.Environ() {
		name, _, _ := strings.Cut(kv, "=")
		if !slices.Contains(t.Scrub, name) {
			out = append(out, kv)
		}
	}
	return out
}

func (t *Transport) checkHost() error {
	switch {
	case t.Cfg.Host == "":
		return ErrNoHost
	case strings.HasPrefix(t.Cfg.Host, "-"):
		return fmt.Errorf("invalid runner host %q: it must not start with '-'", t.Cfg.Host)
	}
	return nil
}

// Quote returns s quoted for a POSIX shell.
func Quote(s string) string {
	if s != "" && strings.IndexFunc(s, func(r rune) bool {
		return !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || strings.ContainsRune("-_./=:,+@%", r))
	}) < 0 {
		return s
	}
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

// RemoteCommand renders a runner command line for the remote shell.
func (t *Transport) RemoteCommand(args ...string) string {
	parts := []string{t.Cfg.RemoteBin}
	for _, a := range args {
		parts = append(parts, Quote(a))
	}
	return strings.Join(parts, " ")
}

// Exec runs a remote shell command, retrying ssh connection failures. It
// returns the remote exit code. A retry may repeat a command that already ran
// before the connection dropped, so callers only pass idempotent commands.
func (t *Transport) Exec(ctx context.Context, remote string, stdin []byte, stdout, stderr io.Writer) (int, error) {
	if err := t.checkHost(); err != nil {
		return 1, err
	}
	args := append(t.baseOpts(), t.Cfg.Host, "--", remote)
	var lastErr string
	for attempt := 1; attempt <= t.Cfg.Retries; attempt++ {
		var outBuf, errBuf bytes.Buffer
		cmd := exec.CommandContext(ctx, t.SSH, args...)
		cmd.Env = t.env()
		cmd.Stdin = bytes.NewReader(stdin)
		cmd.Stdout, cmd.Stderr = &outBuf, &errBuf
		err := cmd.Run()
		code := 0
		var exitErr *exec.ExitError
		switch {
		case err == nil:
		case errors.As(err, &exitErr):
			code = exitErr.ExitCode()
		default:
			return 1, fmt.Errorf("ssh: %w", err)
		}
		if code != sshConnectionError {
			_, _ = stdout.Write(outBuf.Bytes())
			_, _ = stderr.Write(errBuf.Bytes())
			return code, nil
		}
		lastErr = strings.TrimSpace(errBuf.String())
		if attempt < t.Cfg.Retries {
			t.Sleep(t.Cfg.RetryDelay.Duration)
		}
	}
	return sshConnectionError, fmt.Errorf("ssh to %s failed after %d attempts: %s", t.Cfg.Host, t.Cfg.Retries, lastErr)
}

// Output runs a remote command and returns its trimmed stdout.
func (t *Transport) Output(ctx context.Context, remote string) (string, error) {
	var out, errOut bytes.Buffer
	code, err := t.Exec(ctx, remote, nil, &out, &errOut)
	if err != nil {
		return "", err
	}
	if code != 0 {
		return "", fmt.Errorf("remote command failed (exit %d): %s", code, strings.TrimSpace(errOut.String()))
	}
	return strings.TrimSpace(out.String()), nil
}

// Upload copies a local file to a path on the runner, retrying failures. The
// local path is made absolute so scp never reads a ':' in it as a host.
func (t *Transport) Upload(ctx context.Context, local, remote string) error {
	if err := t.checkHost(); err != nil {
		return err
	}
	local, err := filepath.Abs(local)
	if err != nil {
		return err
	}
	args := append(append([]string{"-q"}, t.baseOpts()...), "--", local, t.Cfg.Host+":"+remote)
	var lastErr string
	for attempt := 1; attempt <= t.Cfg.Retries; attempt++ {
		cmd := exec.CommandContext(ctx, t.SCP, args...)
		cmd.Env = t.env()
		out, err := cmd.CombinedOutput()
		if err == nil {
			return nil
		}
		lastErr = strings.TrimSpace(string(out))
		if lastErr == "" {
			lastErr = err.Error()
		}
		if attempt < t.Cfg.Retries {
			t.Sleep(t.Cfg.RetryDelay.Duration)
		}
	}
	return fmt.Errorf("scp to %s failed after %d attempts: %s", t.Cfg.Host, t.Cfg.Retries, lastErr)
}

// Forwarder translates client invocations into runner invocations.
type Forwarder struct {
	T      *Transport
	Getenv func(string) string
	Stdout io.Writer
	Stderr io.Writer
}

// flagValue finds "--name value" or "--name=value" (one or two dashes) in args
// and returns the value, the index of the flag and how many args it spans.
func flagValue(args []string, name string) (value string, idx, span int) {
	for i, a := range args {
		if a == "--" {
			break
		}
		trimmed := strings.TrimLeft(a, "-")
		if len(a)-len(trimmed) < 1 || len(a)-len(trimmed) > 2 {
			continue
		}
		if trimmed == name {
			if i+1 < len(args) {
				return args[i+1], i, 2
			}
			return "", i, 1
		}
		if v, ok := strings.CutPrefix(trimmed, name+"="); ok {
			return v, i, 1
		}
	}
	return "", -1, 0
}

func hasFlag(args []string, name string) bool {
	_, idx, _ := flagValue(args, name)
	return idx >= 0
}

// idempotencyKeyed are the commands that create work on the runner. The
// client adds a --request-id so a retried ssh call cannot repeat them.
var idempotencyKeyed = map[string]bool{"start": true, "submit": true, "resume": true}

// Forward runs command with args on the runner and returns the exit code.
func (f *Forwarder) Forward(ctx context.Context, command string, args []string) (int, error) {
	args = append([]string{}, args...)
	var stdin []byte
	if idempotencyKeyed[command] && !hasFlag(args, "request-id") {
		args = append(args, "--request-id", job.NewUUID())
	}

	if keyEnv, idx, span := flagValue(args, "webhook-key-env"); idx >= 0 {
		if !envName.MatchString(keyEnv) {
			return 2, errors.New("--webhook-key-env requires an environment variable name")
		}
		if !hasFlag(args, "webhook-url") {
			return 2, errors.New("--webhook-key-env requires --webhook-url")
		}
		key := f.Getenv(keyEnv)
		if strings.TrimSpace(key) == "" {
			return 2, fmt.Errorf("environment variable %s is unset or empty", keyEnv)
		}
		f.T.Scrub = append(f.T.Scrub, keyEnv)
		args = append(args[:idx], args[idx+span:]...)
		args = append(args, "--webhook-key-stdin")
		stdin = []byte(key + "\n")
	} else if hasFlag(args, "webhook-key-stdin") {
		return 2, errors.New("use --webhook-key-env on the client; the key is piped to the runner for you")
	}

	if local, idx, span := flagValue(args, "prompt-file"); idx >= 0 && local != "" {
		st, err := os.Stat(local)
		if err != nil || !st.Mode().IsRegular() {
			return 2, fmt.Errorf("prompt file %s is not a readable file", local)
		}
		dir, err := f.T.Output(ctx, `umask 077 && mktemp -d "${TMPDIR:-/tmp}/agent-jobs-upload.XXXXXXXX"`)
		if err != nil {
			return 1, fmt.Errorf("create upload directory on runner: %w", err)
		}
		if dir == "" || strings.ContainsAny(dir, "\n'") {
			return 1, fmt.Errorf("unexpected upload directory %q", dir)
		}
		defer func() {
			_, _ = f.T.Exec(context.WithoutCancel(ctx), "rm -rf -- "+Quote(dir), nil, io.Discard, io.Discard)
		}()
		remote := dir + "/prompt.md"
		if err := f.T.Upload(ctx, local, remote); err != nil {
			return 1, err
		}
		replaced := []string{"--prompt-file", remote}
		args = append(args[:idx], append(replaced, args[idx+span:]...)...)
	}

	return f.T.Exec(ctx, f.T.RemoteCommand(append([]string{command}, args...)...), stdin, f.Stdout, f.Stderr)
}

// Doctor checks the client side and the connection to the runner.
func Doctor(ctx context.Context, t *Transport, cfgErr error) *doctor.Report {
	r := &doctor.Report{}
	if cfgErr != nil {
		r.Add(engine.Fail, "client config", "%v", cfgErr)
	}
	for _, bin := range []string{t.SSH, t.SCP} {
		if p, err := exec.LookPath(bin); err != nil {
			r.Add(engine.Fail, bin, "%s not found on PATH", bin)
		} else {
			r.Add(engine.Pass, bin, "%s", p)
		}
	}
	if t.Cfg.Host == "" {
		r.Add(engine.Fail, "runner host", "%v", ErrNoHost)
		return r
	}
	r.Add(engine.Pass, "runner host", "%s", t.Cfg.Host)
	if _, err := t.Output(ctx, "true"); err != nil {
		r.Add(engine.Fail, "ssh", "cannot run commands on %s: %v (set up key-based SSH access)", t.Cfg.Host, err)
		return r
	}
	r.Add(engine.Pass, "ssh", "non-interactive SSH to %s works", t.Cfg.Host)
	if v, err := t.Output(ctx, t.RemoteCommand("version")); err != nil {
		r.Add(engine.Fail, "remote binary", "agent-jobs not runnable on %s: %v", t.Cfg.Host, err)
	} else {
		r.Add(engine.Pass, "remote binary", "%s", v)
	}
	return r
}
