package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

type result struct {
	code   int
	stdout string
	stderr string
}

func run(t *testing.T, stdin string, args ...string) result {
	t.Helper()
	dir := t.TempDir()
	var out, errOut bytes.Buffer
	app := &App{Stdin: strings.NewReader(stdin), Stdout: &out, Stderr: &errOut, Getenv: func(string) string { return "" }}
	full := append([]string{"--config", filepath.Join(dir, "config.toml"), "--state-dir", filepath.Join(dir, "state")}, args...)
	code := app.Run(context.Background(), full)
	return result{code, out.String(), errOut.String()}
}

func TestUsageAndHelp(t *testing.T) {
	if r := run(t, ""); r.code != ExitUsage || !strings.Contains(r.stdout, "Runner commands") || !strings.Contains(r.stdout, "Client commands") {
		t.Fatalf("no args: %+v", r)
	}
	if r := run(t, "", "--help"); r.code != ExitOK {
		t.Fatalf("--help: %+v", r)
	}
	if r := run(t, "", "bogus"); r.code != ExitUsage || !strings.Contains(r.stderr, "unknown command") {
		t.Fatalf("bogus: %+v", r)
	}
	if r := run(t, "", "start", "--help"); r.code != ExitOK || !strings.Contains(r.stdout, "-webhook-key-stdin") {
		t.Fatalf("start --help: %+v", r)
	}
	if r := run(t, "", "version"); r.code != ExitOK || !strings.HasPrefix(r.stdout, "agent-jobs ") {
		t.Fatalf("version: %+v", r)
	}
}

func TestStartArgumentValidation(t *testing.T) {
	work := t.TempDir()
	prompt := filepath.Join(work, "p.md")
	_ = os.WriteFile(prompt, []byte("x"), 0o600)
	cases := []struct {
		stdin string
		args  []string
		code  int
		want  string
	}{
		{"", []string{"start", "--webhook-key-stdin", "--workdir", work}, ExitUsage, "requires --webhook-url"},
		{"\n", []string{"start", "--webhook-url", "https://x.test", "--webhook-key-stdin", "--workdir", work, "--prompt-file", prompt, "--model", "m"}, ExitError, "webhook key on stdin is empty"},
		{"", []string{"start", "--expect-pr", "--kind", "poetry"}, ExitUsage, "conflicts"},
		{"", []string{"start", "--budget-usd", "lots"}, ExitUsage, "invalid number"},
		{"", []string{"start", "extra"}, ExitUsage, "unexpected arguments"},
		{"", []string{"start", "--workdir", work, "--prompt-file", prompt}, ExitError, "requires --model"},
		{"", []string{"status"}, ExitUsage, "exactly one job id"},
		{"", []string{"status", "nope"}, ExitError, "job not found"},
		{"", []string{"tail", "x", "-n", "0"}, ExitUsage, "-n must be positive"},
		{"", []string{"check-code"}, ExitUsage, "exactly one of --job or --dir"},
		{"", []string{"run-job"}, ExitUsage, "internal"},
	}
	for _, tc := range cases {
		r := run(t, tc.stdin, tc.args...)
		if r.code != tc.code || !strings.Contains(r.stderr, tc.want) {
			t.Errorf("%v: code=%d stderr=%q, want %d %q", tc.args, r.code, r.stderr, tc.code, tc.want)
		}
		if strings.Contains(r.stderr, "Usage:") && tc.code != ExitUsage {
			t.Errorf("%v printed usage", tc.args)
		}
	}
}

func TestCheckCodeExitCode(t *testing.T) {
	r := run(t, "", "check-code", "--dir", t.TempDir())
	if r.code != ExitCodeCheck {
		t.Fatalf("code %d: %s", r.code, r.stderr)
	}
	var v map[string]any
	if err := json.Unmarshal([]byte(r.stdout), &v); err != nil || v["ok"] != false || !strings.Contains(v["reason"].(string), "not a git repository") {
		t.Fatalf("output %q", r.stdout)
	}
}

func TestListEmptyJSON(t *testing.T) {
	r := run(t, "", "list", "--json")
	if r.code != ExitOK || strings.TrimSpace(r.stdout) != "[]" {
		t.Fatalf("%+v", r)
	}
}

func TestClientErrors(t *testing.T) {
	t.Setenv("AGENT_JOBS_HOST", "")
	missing := filepath.Join(t.TempDir(), "client.toml")
	r := run(t, "", "client", "--client-config", missing, "status", "x")
	if r.code != ExitError || !strings.Contains(r.stderr, "no runner host configured") {
		t.Fatalf("no host: %+v", r)
	}
	r = run(t, "", "client", "--client-config", missing, "--host", "runner-host", "start", "--webhook-url", "https://x.test", "--webhook-key-env", "NOPE_UNSET")
	if r.code != ExitUsage || !strings.Contains(r.stderr, "NOPE_UNSET is unset or empty") {
		t.Fatalf("unset key env: %+v", r)
	}
	r = run(t, "", "client", "--client-config", missing, "--host", "runner-host", "run-job", "x")
	if r.code != ExitUsage || !strings.Contains(r.stderr, "unknown command") {
		t.Fatalf("internal command forwarded: %+v", r)
	}
}

func TestOptionalFloat(t *testing.T) {
	for _, bad := range []string{"1.5x", "NaN", "inf", "-Inf", "", "1 2"} {
		var o optionalFloat
		if err := o.Set(bad); err == nil {
			t.Errorf("Set(%q) accepted", bad)
		}
	}
	var o optionalFloat
	if err := o.Set(" 0.004 "); err != nil || *o.v != 0.004 || o.String() != "0.004" {
		t.Fatalf("Set(0.004): %v %q", err, o.String())
	}
}
