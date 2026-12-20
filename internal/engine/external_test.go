package engine

import (
	"bytes"
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/xanderwasserman/agent-jobs/internal/config"
)

// installTemplate copies the shipped template adapter into a config dir and
// points it at a stub CLI.
func installTemplate(t *testing.T) (*Registry, string) {
	t.Helper()
	src, err := os.ReadFile(filepath.Join("..", "..", "examples", "engines", "template"))
	if err != nil {
		t.Fatal(err)
	}
	cfgDir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(cfgDir, "engines"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(cfgDir, "engines", "mycli"), src, 0o755); err != nil {
		t.Fatal(err)
	}
	stub := filepath.Join(t.TempDir(), "mycli")
	script := "#!/bin/sh\necho \"model=$2\"\ncat\n"
	if err := os.WriteFile(stub, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("TEMPLATE_CLI", stub)
	cfg := config.RunnerDefaults()
	cfg.ConfigDir = cfgDir
	return NewRegistry(cfg), stub
}

func TestCustomAdapterTemplate(t *testing.T) {
	reg, _ := installTemplate(t)
	if names := reg.CustomNames(); len(names) != 1 || names[0] != "mycli" {
		t.Fatalf("custom names %v", names)
	}
	a, err := reg.Get("mycli")
	if err != nil {
		t.Fatal(err)
	}
	if got := a.AuthEnv(); len(got) != 1 || got[0] != "MYCLI_API_KEY" {
		t.Fatalf("auth env %v", got)
	}
	r := Request{Workdir: t.TempDir(), PromptFile: promptFile(t, "say \"hi\"\n\tindented")}
	if err := a.Validate(&r); err != nil || r.Model != "default" {
		t.Fatalf("validate: %v model=%q", err, r.Model)
	}
	if err := a.Validate(&Request{BudgetUSD: ptr(1.0)}); err == nil || !strings.Contains(err.Error(), "budget") {
		t.Fatalf("budget: %v", err)
	}
	if err := a.Prepare(context.Background(), r); err != nil {
		t.Fatal(err)
	}
	inv, err := a.Command(r)
	if err != nil {
		t.Fatal(err)
	}

	logPath := filepath.Join(t.TempDir(), "events.jsonl")
	cmd := exec.Command(inv.Args[0], inv.Args[1:]...)
	cmd.Env = append(os.Environ(), inv.Env...)
	cmd.Stdin = strings.NewReader(inv.Stdin)
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("exec: %v", err)
	}
	if err := os.WriteFile(logPath, out, 0o600); err != nil {
		t.Fatal(err)
	}
	if !a.Observe([]byte(`{"type":"result","ok":true}`)).Result {
		t.Fatal("result marker not observed")
	}
	f, _ := os.Open(logPath)
	defer f.Close()
	res := a.ParseResult(f)
	if !res.Found || !res.Success || !strings.Contains(res.Summary, "model=default") || !strings.Contains(res.Summary, `say "hi"`) {
		t.Fatalf("parse: %+v\nlog:\n%s", res, out)
	}
	var tail bytes.Buffer
	if err := a.Tail(bytes.NewReader(out), &tail, 2); err != nil || strings.Count(tail.String(), "\n") != 2 {
		t.Fatalf("tail %q %v", tail.String(), err)
	}
	if models, err := a.Models(context.Background()); err != nil || len(models) != 1 {
		t.Fatalf("models %v %v", models, err)
	}
	if c := a.Doctor(context.Background()); c.Status != Pass {
		t.Fatalf("doctor %+v", c)
	}
}

func TestCustomAdapterMustBeExecutable(t *testing.T) {
	cfg := config.RunnerDefaults()
	cfg.ConfigDir = t.TempDir()
	_ = os.MkdirAll(filepath.Join(cfg.ConfigDir, "engines"), 0o700)
	_ = os.WriteFile(filepath.Join(cfg.ConfigDir, "engines", "plain"), []byte("#!/bin/sh\n"), 0o644)
	if _, err := NewRegistry(cfg).Get("plain"); err == nil || !strings.Contains(err.Error(), "not executable") {
		t.Fatalf("got %v", err)
	}
}
