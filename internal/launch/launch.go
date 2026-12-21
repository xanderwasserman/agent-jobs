// Package launch starts job workers in the background, either as systemd
// --user transient units with memory limits or as detached processes.
package launch

import (
	"context"
	"errors"
	"fmt"
	"math"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/xanderwasserman/agent-jobs/internal/job"
	"github.com/xanderwasserman/agent-jobs/internal/proc"
)

// Spec describes a worker to start.
type Spec struct {
	Unit          string
	Description   string
	Args          []string
	ForwardEnv    []string
	LogPath       string
	StopTimeout   time.Duration
	MemoryHigh    string
	MemoryMax     string
	MemorySwapMax string
}

// Launcher starts workers and reports whether they are still alive.
type Launcher interface {
	Name() string
	Launch(ctx context.Context, s Spec) error
	Active(ctx context.Context, j *job.Job) bool
	Stop(ctx context.Context, j *job.Job) error
}

// SelfPath returns the absolute path of the running binary.
func SelfPath() (string, error) {
	exe, err := os.Executable()
	if err != nil {
		return "", err
	}
	if resolved, err := filepath.EvalSymlinks(exe); err == nil {
		exe = resolved
	}
	return exe, nil
}

// systemdProbeTimeout bounds the systemctl call in SystemdAvailable.
const systemdProbeTimeout = 10 * time.Second

// SystemdAvailable reports whether systemd user services can be used.
func SystemdAvailable(ctx context.Context) error {
	if _, err := exec.LookPath("systemd-run"); err != nil {
		return errors.New("systemd-run not found")
	}
	ctx, cancel := context.WithTimeout(ctx, systemdProbeTimeout)
	defer cancel()
	if out, err := exec.CommandContext(ctx, "systemctl", "--user", "show-environment").CombinedOutput(); err != nil {
		return fmt.Errorf("systemd user manager unavailable: %s", strings.TrimSpace(firstLine(string(out), err)))
	}
	return nil
}

// Select returns the launcher for mode "auto", "systemd" or "direct".
func Select(ctx context.Context, mode string) (Launcher, error) {
	switch mode {
	case "systemd":
		if err := SystemdAvailable(ctx); err != nil {
			return nil, fmt.Errorf("launcher=systemd: %w", err)
		}
		return Systemd{}, nil
	case "direct":
		return Direct{}, nil
	case "auto", "":
		if SystemdAvailable(ctx) == nil {
			return Systemd{}, nil
		}
		return Direct{}, nil
	default:
		return nil, fmt.Errorf("unknown launcher %q", mode)
	}
}

// ForLauncher returns the launcher that started a job.
func ForLauncher(name string) Launcher {
	if name == (Systemd{}).Name() {
		return Systemd{}
	}
	return Direct{}
}

// Systemd runs each worker in its own transient user unit.
type Systemd struct{}

// Name implements Launcher.
func (Systemd) Name() string { return "systemd" }

// Args returns the systemd-run argument list. Environment variables are
// forwarded by name only, so their values never appear on a command line.
// OOMPolicy=continue keeps the unit running when the kernel OOM killer
// removes one process, so the worker can classify the outcome itself.
func (Systemd) Args(s Spec) []string {
	stop := max(s.StopTimeout, time.Second)
	args := []string{"--user", "--quiet", "--collect", "--unit=" + s.Unit,
		"--description=" + s.Description,
		"--property=StandardOutput=append:" + s.LogPath,
		"--property=StandardError=append:" + s.LogPath,
		"--property=KillMode=mixed",
		"--property=OOMPolicy=continue",
		fmt.Sprintf("--property=TimeoutStopSec=%ds", int64(math.Ceil(stop.Seconds()))),
	}
	for _, kv := range [][2]string{{"MemoryHigh", s.MemoryHigh}, {"MemoryMax", s.MemoryMax}, {"MemorySwapMax", s.MemorySwapMax}} {
		if kv[1] != "" {
			args = append(args, "--property="+kv[0]+"="+kv[1])
		}
	}
	for _, name := range s.ForwardEnv {
		if _, ok := os.LookupEnv(name); ok {
			args = append(args, "--setenv="+name)
		}
	}
	return append(append(args, "--"), s.Args...)
}

// Launch implements Launcher.
func (sd Systemd) Launch(ctx context.Context, s Spec) error {
	if err := prepareLog(s.LogPath); err != nil {
		return err
	}
	out, err := exec.CommandContext(ctx, "systemd-run", sd.Args(s)...).CombinedOutput()
	if err != nil {
		return fmt.Errorf("systemd-run: %s", firstLine(string(out), err))
	}
	return nil
}

// Active implements Launcher.
func (Systemd) Active(ctx context.Context, j *job.Job) bool {
	if j.Unit == "" {
		return false
	}
	out, _ := exec.CommandContext(ctx, "systemctl", "--user", "is-active", j.Unit).Output()
	switch strings.TrimSpace(string(out)) {
	case "active", "activating", "deactivating", "reloading":
		return true
	}
	return false
}

// Stop implements Launcher.
func (Systemd) Stop(ctx context.Context, j *job.Job) error {
	if j.Unit == "" {
		return nil
	}
	out, err := exec.CommandContext(ctx, "systemctl", "--user", "stop", j.Unit).CombinedOutput()
	if err != nil {
		return fmt.Errorf("systemctl stop: %s", firstLine(string(out), err))
	}
	return nil
}

// Direct starts the worker as a detached process in its own session. It
// applies no memory limits.
type Direct struct{}

// Name implements Launcher.
func (Direct) Name() string { return "direct" }

// Launch implements Launcher.
func (Direct) Launch(_ context.Context, s Spec) error {
	logf, err := openLog(s.LogPath)
	if err != nil {
		return err
	}
	defer logf.Close()
	devnull, err := os.Open(os.DevNull)
	if err != nil {
		return err
	}
	defer devnull.Close()
	cmd := exec.Command(s.Args[0], s.Args[1:]...)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = devnull, logf, logf
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := cmd.Start(); err != nil {
		return err
	}
	return cmd.Process.Release()
}

// Active implements Launcher.
func (Direct) Active(_ context.Context, j *job.Job) bool {
	return proc.Alive(j.WorkerPID, j.WorkerStart)
}

// Stop implements Launcher.
func (Direct) Stop(_ context.Context, j *job.Job) error {
	if proc.Alive(j.WorkerPID, j.WorkerStart) {
		return syscall.Kill(-j.WorkerPID, syscall.SIGKILL)
	}
	return nil
}

// prepareLog creates the worker log if needed and sets its mode to 0600, so
// output appended by systemd or a detached worker stays private even when the
// file already existed with a looser mode.
func prepareLog(path string) error {
	f, err := openLog(path)
	if err != nil {
		return err
	}
	return f.Close()
}

func openLog(path string) (*os.File, error) {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return nil, err
	}
	if err := os.Chmod(path, 0o600); err != nil {
		_ = f.Close()
		return nil, err
	}
	return f, nil
}

func firstLine(s string, err error) string {
	s = strings.TrimSpace(s)
	if s == "" {
		return err.Error()
	}
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		return s[:i]
	}
	return s
}

// JobOOMKills returns the oom_kill counter for a job's worker, or -1 when it
// is unknown. Only a worker running in the job's own systemd unit has a
// cgroup that belongs to the job alone; a directly launched worker shares its
// cgroup with unrelated processes, so its counter is not used.
func JobOOMKills(j *job.Job) int {
	if j.Launcher != (Systemd{}).Name() || j.Unit == "" {
		return -1
	}
	cg := proc.SelfCgroup()
	if path.Base(cg) != j.Unit {
		return -1
	}
	return cgroupOOMKills(cg)
}

func cgroupOOMKills(cg string) int {
	if cg == "" {
		return -1
	}
	data, err := os.ReadFile(filepath.Join("/sys/fs/cgroup", cg, "memory.events"))
	if err != nil {
		return -1
	}
	return ParseOOMKills(string(data))
}

// ParseOOMKills extracts oom_kill from memory.events content, or -1.
func ParseOOMKills(events string) int {
	for _, line := range strings.Split(events, "\n") {
		f := strings.Fields(line)
		if len(f) == 2 && f[0] == "oom_kill" {
			var n int
			if _, err := fmt.Sscanf(f[1], "%d", &n); err == nil {
				return n
			}
		}
	}
	return -1
}
