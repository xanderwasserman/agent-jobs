// Package doctor runs preflight checks for the runner and client sides.
package doctor

import (
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/xanderwasserman/agent-jobs/internal/config"
	"github.com/xanderwasserman/agent-jobs/internal/engine"
	"github.com/xanderwasserman/agent-jobs/internal/launch"
)

// Check is one preflight line.
type Check struct {
	Status  string `json:"status"`
	Name    string `json:"name"`
	Message string `json:"message"`
}

// Report collects checks.
type Report struct {
	Checks []Check `json:"checks"`
}

// Add appends a check.
func (r *Report) Add(status, name, format string, args ...any) {
	r.Checks = append(r.Checks, Check{Status: status, Name: name, Message: fmt.Sprintf(format, args...)})
}

// Failed reports whether any check failed.
func (r *Report) Failed() bool {
	for _, c := range r.Checks {
		if c.Status == engine.Fail {
			return true
		}
	}
	return false
}

// Print writes PASS/WARN/FAIL lines and a summary.
func (r *Report) Print(w io.Writer) {
	counts := map[string]int{}
	for _, c := range r.Checks {
		counts[c.Status]++
		fmt.Fprintf(w, "%-4s  %-18s %s\n", strings.ToUpper(c.Status), c.Name, c.Message)
	}
	fmt.Fprintf(w, "\n%d passed, %d warnings, %d failed\n", counts[engine.Pass], counts[engine.Warn], counts[engine.Fail])
}

// commandTimeout bounds each external command a doctor check runs.
const commandTimeout = 20 * time.Second

func run(ctx context.Context, name string, args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, commandTimeout)
	defer cancel()
	out, err := exec.CommandContext(ctx, name, args...).CombinedOutput()
	return strings.TrimSpace(string(out)), err
}

// Runner checks the runner machine.
func Runner(ctx context.Context, cfg config.Runner, cfgErr error, reg *engine.Registry) *Report {
	r := &Report{}
	r.Add(engine.Pass, "os", "%s/%s", runtime.GOOS, runtime.GOARCH)
	if cfgErr != nil {
		r.Add(engine.Fail, "config", "%v", cfgErr)
	} else if _, err := os.Stat(cfg.ConfigFile); err == nil {
		r.Add(engine.Pass, "config", "%s is valid", cfg.ConfigFile)
	} else {
		r.Add(engine.Pass, "config", "no %s, using defaults", cfg.ConfigFile)
	}
	if exe, err := launch.SelfPath(); err == nil {
		r.Add(engine.Pass, "binary", "%s", exe)
	}

	checkSystemd(ctx, r, cfg)
	checkStateDir(r, cfg.StateDir)

	if out, err := run(ctx, "git", "--version"); err != nil {
		r.Add(engine.Fail, "git", "git not found: %v", err)
	} else {
		r.Add(engine.Pass, "git", "%s", out)
	}
	if cfg.ForgeHook != "" {
		if st, err := os.Stat(cfg.ForgeHook); err != nil || st.Mode().Perm()&0o111 == 0 {
			r.Add(engine.Fail, "forge hook", "%s is not an executable file", cfg.ForgeHook)
		} else {
			r.Add(engine.Pass, "forge hook", "%s", cfg.ForgeHook)
		}
	} else if _, err := exec.LookPath("gh"); err != nil {
		r.Add(engine.Warn, "gh", "gh not found: code jobs cannot verify pull requests (install gh or set forge_hook)")
	} else if out, err := run(ctx, "gh", "auth", "status"); err != nil {
		r.Add(engine.Warn, "gh", "gh is not authenticated; run gh auth login (%s)", firstLine(out))
	} else {
		r.Add(engine.Pass, "gh", "authenticated")
	}

	for _, name := range reg.BuiltinNames() {
		a, _ := reg.Get(name)
		c := a.Doctor(ctx)
		r.Add(c.Status, "engine "+name, "%s", c.Message)
	}
	for _, name := range reg.CustomNames() {
		a, err := reg.Get(name)
		if err != nil {
			r.Add(engine.Fail, "engine "+name, "%v", err)
			continue
		}
		c := a.Doctor(ctx)
		r.Add(c.Status, "engine "+name, "custom adapter: %s", c.Message)
	}
	for _, name := range reg.ShadowedCustom() {
		r.Add(engine.Warn, "engine "+name, "custom adapter %s is ignored because a built-in engine has that name",
			filepath.Join(reg.CustomDir(), name))
	}
	return r
}

func checkSystemd(ctx context.Context, r *Report, cfg config.Runner) {
	err := launch.SystemdAvailable(ctx)
	switch {
	case err == nil:
		r.Add(engine.Pass, "systemd --user", "available: jobs run in transient units with MemoryHigh=%s MemoryMax=%s MemorySwapMax=%s",
			cfg.MemoryHigh, cfg.MemoryMax, cfg.MemorySwapMax)
	case cfg.Launcher == "systemd":
		r.Add(engine.Fail, "systemd --user", "launcher=systemd but %v", err)
	default:
		r.Add(engine.Warn, "systemd --user", "%v; jobs run as detached processes without memory caps, "+
			"and the sweep timer cannot be installed (run agent-jobs sweep from cron instead)", err)
	}
	if err != nil {
		return
	}
	if u, uerr := user.Current(); uerr == nil {
		if out, lerr := run(ctx, "loginctl", "show-user", u.Username, "--property=Linger"); lerr == nil && strings.TrimSpace(out) == "Linger=yes" {
			r.Add(engine.Pass, "linger", "enabled: jobs and timers survive logout and start at boot")
		} else {
			r.Add(engine.Warn, "linger", "not enabled: run 'loginctl enable-linger' so jobs survive logout and the sweep runs after boot")
		}
	}
	if out, _ := run(ctx, "systemctl", "--user", "is-enabled", "agent-jobs-sweep.timer"); out == "enabled" {
		r.Add(engine.Pass, "sweep timer", "agent-jobs-sweep.timer enabled")
	} else {
		r.Add(engine.Warn, "sweep timer", "agent-jobs-sweep.timer not enabled; orphaned jobs will not be marked interrupted (run install.sh --runner)")
	}
}

func checkStateDir(r *Report, dir string) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		r.Add(engine.Fail, "state dir", "%s: %v", dir, err)
		return
	}
	st, err := os.Stat(dir)
	if err != nil {
		r.Add(engine.Fail, "state dir", "%s: %v", dir, err)
		return
	}
	probe, err := os.CreateTemp(dir, ".doctor-*")
	if err != nil {
		r.Add(engine.Fail, "state dir", "%s is not writable: %v", dir, err)
		return
	}
	_ = probe.Close()
	_ = os.Remove(probe.Name())
	if st.Mode().Perm()&0o077 != 0 {
		r.Add(engine.Warn, "state dir", "%s is accessible by other users (mode %o); run chmod 700", dir, st.Mode().Perm())
		return
	}
	r.Add(engine.Pass, "state dir", "%s (mode %o)", dir, st.Mode().Perm())
}

func firstLine(s string) string {
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		return s[:i]
	}
	return s
}
