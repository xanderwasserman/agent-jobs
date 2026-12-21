package config

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestLoadRunner(t *testing.T) {
	dir := t.TempDir()
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv(EnvStateDir, "")
	path := filepath.Join(dir, "config.toml")
	content := `slots = 3
stall_timeout = "5m"
state_dir = "~/jobs"
[engines.claude]
binary = "~/bin/claude"
`
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := LoadRunner(path, "")
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Slots != 3 || cfg.StallTimeout.Duration != 5*time.Minute || cfg.StateDir != filepath.Join(home, "jobs") ||
		cfg.ConfigDir != dir || cfg.EngineConfig("claude").Binary != filepath.Join(home, "bin", "claude") || cfg.MemoryMax != "4608M" {
		t.Fatalf("cfg %+v", cfg)
	}
	if cfg, _ := LoadRunner(path, "/override"); cfg.StateDir != "/override" {
		t.Fatalf("override ignored: %s", cfg.StateDir)
	}
}

func TestLoadRunnerErrors(t *testing.T) {
	dir := t.TempDir()
	for content, want := range map[string]string{
		"slotz = 1\n":          "unknown keys",
		"slots = 0\n":          "slots must be at least 1",
		"launcher = \"x\"\n":   "launcher must be",
		"stall_timeout = 5\n":  "parse",
		"memory_max = \"1 G\"": "invalid memory limit",
	} {
		path := filepath.Join(dir, "c.toml")
		_ = os.WriteFile(path, []byte(content), 0o600)
		if _, err := LoadRunner(path, dir); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%q: err %v, want %q", content, err, want)
		}
	}
}

func TestLoadClient(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "client.toml")
	_ = os.WriteFile(path, []byte("host = \"runner-a\"\nretries = 5\n"), 0o600)
	t.Setenv(EnvHost, "")
	cfg, err := LoadClient(path)
	if err != nil || cfg.Host != "runner-a" || cfg.Retries != 5 || cfg.RemoteBin == "" {
		t.Fatalf("cfg %+v %v", cfg, err)
	}
	t.Setenv(EnvHost, "runner-b")
	if cfg, _ := LoadClient(path); cfg.Host != "runner-b" {
		t.Fatalf("env override ignored: %s", cfg.Host)
	}
	t.Setenv(EnvHost, "")
	if cfg, _ := LoadClient(filepath.Join(dir, "missing.toml")); cfg.Host != "" {
		t.Fatal("host invented")
	}
}

func TestDefaultDirs(t *testing.T) {
	t.Setenv(EnvConfigDir, "")
	t.Setenv("XDG_CONFIG_HOME", "/xdg")
	if d, _ := DefaultConfigDir(); d != "/xdg/agent-jobs" {
		t.Fatalf("config dir %s", d)
	}
	t.Setenv(EnvStateDir, "")
	t.Setenv("XDG_STATE_HOME", "/state")
	if d, _ := DefaultStateDir(); d != "/state/agent-jobs" {
		t.Fatalf("state dir %s", d)
	}
}

func TestWorkerStopTimeout(t *testing.T) {
	c := RunnerDefaults()
	// 3 x 10s cancel grace + 15s drain + 2m code check + 4 x 15s webhook timeouts + 2s+4s+8s backoff.
	if got, want := c.WorkerStopTimeout(), 30*time.Second+15*time.Second+2*time.Minute+60*time.Second+14*time.Second; got != want {
		t.Fatalf("got %s, want %s", got, want)
	}
	c.CancelGrace.Duration = time.Minute
	if c.WorkerStopTimeout() <= 3*time.Minute {
		t.Fatal("stop timeout does not follow cancel_grace")
	}
	c.CodeCheckTimeout.Duration = 0
	if err := c.Validate(); err == nil {
		t.Fatal("zero code_check_timeout accepted")
	}
}

func TestRunnerHost(t *testing.T) {
	tests := []struct {
		name     string
		label    string
		hostname func() (string, error)
		want     string
	}{
		{"default to hostname", "", func() (string, error) { return "machine", nil }, "machine"},
		{"explicit label", "runner-host", func() (string, error) { return "machine", nil }, "runner-host"},
		{"hostname error", "", func() (string, error) { return "", errors.New("no hostname") }, ""},
		{"empty hostname", "", func() (string, error) { return "", nil }, ""},
	}
	orig := hostname
	t.Cleanup(func() { hostname = orig })
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			hostname = tt.hostname
			if got := (Runner{HostLabel: tt.label}).Host(); got != tt.want {
				t.Errorf("Host() = %q, want %q", got, tt.want)
			}
		})
	}
}
