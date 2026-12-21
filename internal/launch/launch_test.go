package launch

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/xanderwasserman/agent-jobs/internal/job"
)

func TestSystemdArgsForwardEnvByName(t *testing.T) {
	t.Setenv("AJ_TEST_TOKEN", "super-secret-value")
	args := Systemd{}.Args(Spec{
		Unit: "agent-jobs-job-x-a1.service", Description: "d", Args: []string{"/bin/agent-jobs", "run-job", "x"},
		ForwardEnv: []string{"AJ_TEST_TOKEN", "AJ_TEST_UNSET"}, LogPath: "/tmp/log",
		MemoryHigh: "3584M", MemoryMax: "4608M", MemorySwapMax: "1G", StopTimeout: 74500 * time.Millisecond,
	})
	joined := strings.Join(args, " ")
	if strings.Contains(joined, "super-secret-value") {
		t.Fatal("env value on the command line")
	}
	for _, want := range []string{"--user", "--unit=agent-jobs-job-x-a1.service", "--setenv=AJ_TEST_TOKEN ",
		"--property=MemoryHigh=3584M", "--property=MemoryMax=4608M", "--property=MemorySwapMax=1G",
		"--property=OOMPolicy=continue", "--property=TimeoutStopSec=75s", "--property=KillMode=mixed",
		"-- /bin/agent-jobs run-job x"} {
		if !strings.Contains(joined+" ", want) {
			t.Errorf("args lack %q: %s", want, joined)
		}
	}
	if strings.Contains(joined, "AJ_TEST_UNSET") {
		t.Error("unset variable forwarded")
	}
	if strings.Contains(joined, "UMask") {
		t.Errorf("args set UMask, which would apply to files the engine creates: %s", joined)
	}
}

func TestSystemdLaunchWithStub(t *testing.T) {
	dir := t.TempDir()
	logf := filepath.Join(dir, "argv")
	stub := "#!/bin/sh\nprintf '%s\\n' \"$@\" > " + logf + "\n"
	if err := os.WriteFile(filepath.Join(dir, "systemd-run"), []byte(stub), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("AJ_TEST_TOKEN", "super-secret-value")
	err := Systemd{}.Launch(context.Background(), Spec{Unit: "u.service", Args: []string{"/bin/true"},
		ForwardEnv: []string{"AJ_TEST_TOKEN"}, LogPath: filepath.Join(dir, "runner.log")})
	if err != nil {
		t.Fatal(err)
	}
	data, _ := os.ReadFile(logf)
	if !strings.Contains(string(data), "--setenv=AJ_TEST_TOKEN\n") || strings.Contains(string(data), "super-secret-value") {
		t.Fatalf("argv:\n%s", data)
	}
}

func TestParseOOMKills(t *testing.T) {
	if n := ParseOOMKills("low 0\nhigh 12\nmax 3\noom 1\noom_kill 2\noom_group_kill 0\n"); n != 2 {
		t.Fatalf("got %d", n)
	}
	if n := ParseOOMKills("low 0\n"); n != -1 {
		t.Fatalf("got %d", n)
	}
}

func TestDirectLaunch(t *testing.T) {
	dir := t.TempDir()
	marker := filepath.Join(dir, "ran")
	log := filepath.Join(dir, "runner.log")
	if err := (Direct{}).Launch(context.Background(), Spec{Args: []string{"/bin/sh", "-c", "echo hi; touch " + marker}, LogPath: log}); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 200; i++ {
		if _, err := os.Stat(marker); err == nil {
			data, _ := os.ReadFile(log)
			if strings.TrimSpace(string(data)) != "hi" {
				t.Fatalf("log %q", data)
			}
			return
		}
		sleep()
	}
	t.Fatal("direct launch did not run")
}

func sleep() { <-time.After(10 * time.Millisecond) }

func TestSystemdArgsStopTimeoutFloor(t *testing.T) {
	joined := strings.Join(Systemd{}.Args(Spec{Unit: "u", Args: []string{"x"}}), " ")
	if !strings.Contains(joined, "--property=TimeoutStopSec=1s") {
		t.Fatalf("args %s", joined)
	}
}

func TestJobOOMKillsIgnoresSharedCgroups(t *testing.T) {
	for _, j := range []*job.Job{{Launcher: "direct"}, {Launcher: "systemd"}, {Launcher: "systemd", Unit: "agent-jobs-job-none-a1.service"}} {
		if n := JobOOMKills(j); n != -1 {
			t.Errorf("%+v: got %d, want -1", j, n)
		}
	}
}

// stubSystemdRun puts a systemd-run stub that accepts any arguments on PATH.
func stubSystemdRun(t *testing.T) {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "systemd-run"), []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
}

func TestLaunchPreparesPrivateLog(t *testing.T) {
	stubSystemdRun(t)
	launchers := map[string]Launcher{"systemd": Systemd{}, "direct": Direct{}}
	for name, l := range launchers {
		for _, existing := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/existing=%v", name, existing), func(t *testing.T) {
				logPath := filepath.Join(t.TempDir(), "runner.log")
				if existing {
					if err := os.WriteFile(logPath, []byte("earlier attempt\n"), 0o644); err != nil {
						t.Fatal(err)
					}
					if err := os.Chmod(logPath, 0o644); err != nil {
						t.Fatal(err)
					}
				}
				err := l.Launch(context.Background(), Spec{Unit: "u.service", Args: []string{"/bin/true"}, LogPath: logPath})
				if err != nil {
					t.Fatal(err)
				}
				st, err := os.Stat(logPath)
				if err != nil {
					t.Fatal(err)
				}
				if got := st.Mode().Perm(); got != 0o600 {
					t.Errorf("runner.log mode %o, want 600", got)
				}
				if existing {
					if data, _ := os.ReadFile(logPath); !strings.HasPrefix(string(data), "earlier attempt\n") {
						t.Errorf("existing log content lost: %q", data)
					}
				}
			})
		}
	}
}
