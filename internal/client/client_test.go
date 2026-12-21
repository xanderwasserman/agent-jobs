package client

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/xanderwasserman/agent-jobs/internal/config"
)

type env struct {
	dir  string
	fwd  *Forwarder
	out  *bytes.Buffer
	vars map[string]string
}

func newEnv(t *testing.T) *env {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("STUB_DIR", dir)
	t.Setenv("TMPDIR", dir)
	abs := func(name string) string {
		p, err := filepath.Abs(filepath.Join("testdata", name))
		if err != nil {
			t.Fatal(err)
		}
		return p
	}
	cfg := config.Client{Host: "runner-host", RemoteBin: abs("stub-agent-jobs.sh"), Retries: 3}
	tr := &Transport{Cfg: cfg, SSH: abs("stub-ssh.sh"), SCP: abs("stub-scp.sh"), Sleep: func(time.Duration) {}}
	e := &env{dir: dir, out: &bytes.Buffer{}, vars: map[string]string{}}
	e.fwd = &Forwarder{T: tr, Getenv: func(k string) string { return e.vars[k] }, Stdout: e.out, Stderr: e.out}
	return e
}

func (e *env) read(t *testing.T, name string) string {
	t.Helper()
	data, _ := os.ReadFile(filepath.Join(e.dir, name))
	return string(data)
}

func TestForwardUploadsPromptAndPipesKey(t *testing.T) {
	e := newEnv(t)
	prompt := filepath.Join(t.TempDir(), "local prompt.md")
	if err := os.WriteFile(prompt, []byte("the task"), 0o600); err != nil {
		t.Fatal(err)
	}
	e.vars["HOOK_KEY"] = "k3y-value"
	code, err := e.fwd.Forward(context.Background(), "start", []string{"--model", "opus", "--workdir", "~/work/repo",
		"--prompt-file", prompt, "--webhook-url", "https://hooks.example.test/x", "--webhook-key-env", "HOOK_KEY"})
	if err != nil || code != 0 {
		t.Fatalf("forward: %d %v\n%s", code, err, e.out)
	}
	if strings.TrimSpace(e.out.String()) != "job-123" {
		t.Fatalf("stdout %q", e.out)
	}
	runnerLog := e.read(t, "runner.log")
	if !strings.Contains(runnerLog, "PROMPT the task") || !strings.Contains(runnerLog, "KEY k3y-value") {
		t.Fatalf("runner log:\n%s", runnerLog)
	}
	if !strings.Contains(runnerLog, "--workdir ~/work/repo") || strings.Contains(runnerLog, prompt) ||
		strings.Contains(runnerLog, "--webhook-key-env") || !strings.Contains(runnerLog, "--webhook-key-stdin") {
		t.Fatalf("runner args:\n%s", runnerLog)
	}
	sshLog := e.read(t, "ssh.log")
	for _, line := range strings.Split(sshLog, "\n") {
		if (strings.HasPrefix(line, "ARGV") || strings.HasPrefix(line, "SCP")) && strings.Contains(line, "k3y-value") {
			t.Fatalf("key in argv: %s", line)
		}
	}
	if !strings.Contains(sshLog, "SCP") || !strings.Contains(sshLog, "BatchMode=yes") {
		t.Fatalf("ssh log:\n%s", sshLog)
	}
	uploads, _ := filepath.Glob(filepath.Join(e.dir, "agent-jobs-upload.*"))
	if len(uploads) != 0 {
		t.Fatalf("upload dir not cleaned up: %v", uploads)
	}
}

func TestForwardKeyErrors(t *testing.T) {
	e := newEnv(t)
	cases := []struct {
		args []string
		want string
	}{
		{[]string{"--webhook-url", "https://x.test", "--webhook-key-env", "UNSET_VAR"}, "UNSET_VAR is unset or empty"},
		{[]string{"--webhook-key-env", "HOOK_KEY"}, "requires --webhook-url"},
		{[]string{"--webhook-url", "https://x.test", "--webhook-key-env", "--other"}, "requires an environment variable name"},
		{[]string{"--webhook-key-stdin"}, "use --webhook-key-env"},
	}
	e.vars["HOOK_KEY"] = "k"
	for _, tc := range cases {
		code, err := e.fwd.Forward(context.Background(), "start", tc.args)
		if err == nil || code != 2 || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%v: code=%d err=%v", tc.args, code, err)
		}
	}
	if log := e.read(t, "ssh.log"); log != "" {
		t.Fatalf("ssh called despite validation errors:\n%s", log)
	}
}

func TestForwardEmptyKeyCleansUpNothingUploaded(t *testing.T) {
	e := newEnv(t)
	prompt := filepath.Join(t.TempDir(), "p.md")
	_ = os.WriteFile(prompt, []byte("x"), 0o600)
	e.vars["HOOK_KEY"] = "   "
	if _, err := e.fwd.Forward(context.Background(), "start", []string{"--prompt-file", prompt,
		"--webhook-url", "https://x.test", "--webhook-key-env", "HOOK_KEY"}); err == nil {
		t.Fatal("empty key accepted")
	}
	uploads, _ := filepath.Glob(filepath.Join(e.dir, "agent-jobs-upload.*"))
	if len(uploads) != 0 || e.read(t, "ssh.log") != "" {
		t.Fatal("prompt uploaded despite the key error")
	}
}

func TestForwardCleansUpWhenRunnerFails(t *testing.T) {
	e := newEnv(t)
	t.Setenv("STUB_RUNNER_EXIT", "3")
	prompt := filepath.Join(t.TempDir(), "p.md")
	_ = os.WriteFile(prompt, []byte("x"), 0o600)
	code, err := e.fwd.Forward(context.Background(), "resume", []string{"job-1", "--prompt-file=" + prompt})
	if err != nil || code != 3 {
		t.Fatalf("code=%d err=%v", code, err)
	}
	uploads, _ := filepath.Glob(filepath.Join(e.dir, "agent-jobs-upload.*"))
	if len(uploads) != 0 {
		t.Fatalf("upload dir left behind: %v", uploads)
	}
	if !strings.Contains(e.read(t, "runner.log"), "PROMPT x") {
		t.Fatal("prompt not uploaded")
	}
}

func TestSSHRetries(t *testing.T) {
	e := newEnv(t)
	t.Setenv("STUB_SSH_FAILS", "2")
	code, err := e.fwd.Forward(context.Background(), "status", []string{"job-1"})
	if err != nil || code != 0 {
		t.Fatalf("code=%d err=%v", code, err)
	}

	e2 := newEnv(t)
	t.Setenv("STUB_SSH_FAILS", "10")
	code, err = e2.fwd.Forward(context.Background(), "status", []string{"job-1"})
	if err == nil || code != 255 || !strings.Contains(err.Error(), "after 3 attempts") || !strings.Contains(err.Error(), "Connection refused") {
		t.Fatalf("code=%d err=%v", code, err)
	}
}

func TestNoHost(t *testing.T) {
	tr := &Transport{Cfg: config.Client{Retries: 1}, SSH: "ssh"}
	if _, err := tr.Exec(context.Background(), "true", nil, &bytes.Buffer{}, &bytes.Buffer{}); err != ErrNoHost {
		t.Fatalf("got %v", err)
	}
}

func TestQuote(t *testing.T) {
	for in, want := range map[string]string{
		"plain":       "plain",
		"":            "''",
		"~/work/repo": "'~/work/repo'",
		"it's":        `'it'\''s'`,
		"a b":         "'a b'",
		"$(x)":        "'$(x)'",
	} {
		if got := Quote(in); got != want {
			t.Errorf("Quote(%q) = %q, want %q", in, got, want)
		}
	}
}

func requestIDs(t *testing.T, runnerLog string) []string {
	t.Helper()
	var ids []string
	for _, line := range strings.Split(runnerLog, "\n") {
		f := strings.Fields(line)
		for i := range f {
			if f[i] == "--request-id" && i+1 < len(f) {
				ids = append(ids, f[i+1])
			}
		}
	}
	return ids
}

func TestRetriedStartReusesRequestID(t *testing.T) {
	for _, command := range []string{"start", "resume"} {
		t.Run(command, func(t *testing.T) {
			e := newEnv(t)
			t.Setenv("STUB_SSH_DROPS", "1")
			code, err := e.fwd.Forward(context.Background(), command, []string{"job-1"})
			if err != nil || code != 0 {
				t.Fatalf("code=%d err=%v", code, err)
			}
			ids := requestIDs(t, e.read(t, "runner.log"))
			if len(ids) != 2 || ids[0] != ids[1] || ids[0] == "" {
				t.Fatalf("runner invocations carry request ids %v", ids)
			}
		})
	}
	e := newEnv(t)
	if _, err := e.fwd.Forward(context.Background(), "start", []string{"--request-id", "mine"}); err != nil {
		t.Fatal(err)
	}
	if ids := requestIDs(t, e.read(t, "runner.log")); len(ids) != 1 || ids[0] != "mine" {
		t.Fatalf("request ids %v", ids)
	}
	if _, err := e.fwd.Forward(context.Background(), "status", []string{"job-1"}); err != nil {
		t.Fatal(err)
	}
	if ids := requestIDs(t, e.read(t, "runner.log")); len(ids) != 1 {
		t.Fatalf("read-only command got a request id: %v", ids)
	}
}

func TestWebhookKeyVariableNotInherited(t *testing.T) {
	e := newEnv(t)
	t.Setenv("HOOK_KEY", "k3y-value")
	e.vars["HOOK_KEY"] = "k3y-value"
	prompt := filepath.Join(t.TempDir(), "p.md")
	_ = os.WriteFile(prompt, []byte("x"), 0o600)
	code, err := e.fwd.Forward(context.Background(), "start", []string{"--prompt-file", prompt,
		"--webhook-url", "https://x.test", "--webhook-key-env", "HOOK_KEY"})
	if err != nil || code != 0 {
		t.Fatalf("code=%d err=%v", code, err)
	}
	log := e.read(t, "ssh.log")
	if !strings.Contains(log, "ENV HOOK_KEY=\n") || strings.Contains(log, "ENV HOOK_KEY=k3y-value") {
		t.Fatalf("key variable inherited:\n%s", log)
	}
}

func TestHostStartingWithDashRejected(t *testing.T) {
	e := newEnv(t)
	e.fwd.T.Cfg.Host = "-oProxyCommand=evil"
	if _, err := e.fwd.Forward(context.Background(), "status", []string{"job-1"}); err == nil || !strings.Contains(err.Error(), "must not start with '-'") {
		t.Fatalf("got %v", err)
	}
	if err := e.fwd.T.Upload(context.Background(), "p.md", "/tmp/p.md"); err == nil {
		t.Fatal("upload accepted a dash host")
	}
	if log := e.read(t, "ssh.log"); log != "" {
		t.Fatalf("ssh or scp ran:\n%s", log)
	}
}

func TestUploadPathWithColon(t *testing.T) {
	e := newEnv(t)
	dir := t.TempDir()
	t.Chdir(dir)
	if err := os.WriteFile("host:p.md", []byte("colon prompt"), 0o600); err != nil {
		t.Fatal(err)
	}
	code, err := e.fwd.Forward(context.Background(), "start", []string{"--prompt-file", "host:p.md"})
	if err != nil || code != 0 {
		t.Fatalf("code=%d err=%v", code, err)
	}
	if !strings.Contains(e.read(t, "ssh.log"), "-- "+filepath.Join(dir, "host:p.md")+" ") {
		t.Fatalf("local path not absolute:\n%s", e.read(t, "ssh.log"))
	}
	if !strings.Contains(e.read(t, "runner.log"), "PROMPT colon prompt") {
		t.Fatal("prompt not uploaded")
	}
}
