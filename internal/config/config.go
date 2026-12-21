// Package config loads runner and client configuration with environment overrides.
package config

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/BurntSushi/toml"

	"github.com/xanderwasserman/agent-jobs/internal/fileutil"
)

// Environment variables that override file locations.
const (
	EnvConfigDir = "AGENT_JOBS_CONFIG_DIR"
	EnvStateDir  = "AGENT_JOBS_STATE_DIR"
	EnvHost      = "AGENT_JOBS_HOST"
)

// Duration is a time.Duration that decodes from TOML strings such as "20m".
type Duration struct{ time.Duration }

// UnmarshalText implements encoding.TextUnmarshaler.
func (d *Duration) UnmarshalText(b []byte) error {
	v, err := time.ParseDuration(strings.TrimSpace(string(b)))
	if err != nil {
		return err
	}
	d.Duration = v
	return nil
}

// MarshalText implements encoding.TextMarshaler.
func (d Duration) MarshalText() ([]byte, error) { return []byte(d.String()), nil }

// Engine holds per-engine overrides.
type Engine struct {
	Binary       string   `toml:"binary"`
	ExtraArgs    []string `toml:"extra_args"`
	AuthEnv      []string `toml:"auth_env"`
	DefaultModel string   `toml:"default_model"`
	SettingsPath string   `toml:"settings_path"`
}

// Reaper configures the optional stale dev-server reaper.
type Reaper struct {
	MaxAge   Duration `toml:"max_age"`
	Patterns []string `toml:"patterns"`
	Grace    Duration `toml:"grace"`
}

// Runner is the runner-side configuration.
type Runner struct {
	StateDir         string            `toml:"state_dir"`
	Slots            int               `toml:"slots"`
	Launcher         string            `toml:"launcher"`
	MemoryHigh       string            `toml:"memory_high"`
	MemoryMax        string            `toml:"memory_max"`
	MemorySwapMax    string            `toml:"memory_swap_max"`
	StallTimeout     Duration          `toml:"stall_timeout"`
	ResultGrace      Duration          `toml:"result_grace"`
	CancelGrace      Duration          `toml:"cancel_grace"`
	PollInterval     Duration          `toml:"poll_interval"`
	DefaultEngine    string            `toml:"default_engine"`
	HostLabel        string            `toml:"host_label"`
	ForgeHook        string            `toml:"forge_hook"`
	PRLookupAttempts int               `toml:"pr_lookup_attempts"`
	PRLookupDelay    Duration          `toml:"pr_lookup_delay"`
	CodeCheckTimeout Duration          `toml:"code_check_timeout"`
	WebhookAttempts  int               `toml:"webhook_attempts"`
	WebhookBackoff   Duration          `toml:"webhook_backoff"`
	WebhookTimeout   Duration          `toml:"webhook_timeout"`
	ForwardEnv       []string          `toml:"forward_env"`
	Engines          map[string]Engine `toml:"engines"`
	Reaper           Reaper            `toml:"reaper"`

	// ConfigDir is the directory the configuration was loaded from. It also
	// holds custom engine adapters under engines/.
	ConfigDir string `toml:"-"`
	// ConfigFile is the configuration file path, which may not exist.
	ConfigFile string `toml:"-"`
}

// hostname reports the machine hostname.
var hostname = os.Hostname

// Host returns the label sent as "host" in webhook payloads: host_label when
// set, otherwise the machine hostname, or "" when that cannot be determined.
func (r Runner) Host() string {
	if r.HostLabel != "" {
		return r.HostLabel
	}
	name, err := hostname()
	if err != nil {
		return ""
	}
	return name
}

// Client is the client-side configuration.
type Client struct {
	Host       string   `toml:"host"`
	SSHOptions []string `toml:"ssh_options"`
	RemoteBin  string   `toml:"remote_bin"`
	Retries    int      `toml:"retries"`
	RetryDelay Duration `toml:"retry_delay"`
}

// DefaultConfigDir returns the configuration directory honouring
// AGENT_JOBS_CONFIG_DIR and XDG_CONFIG_HOME, defaulting to ~/.config/agent-jobs
// on every platform.
func DefaultConfigDir() (string, error) {
	if d := os.Getenv(EnvConfigDir); d != "" {
		return fileutil.ExpandHome(d)
	}
	if d := os.Getenv("XDG_CONFIG_HOME"); d != "" {
		return filepath.Join(d, "agent-jobs"), nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(home, ".config", "agent-jobs"), nil
}

// DefaultStateDir returns the job state directory honouring
// AGENT_JOBS_STATE_DIR and XDG_STATE_HOME.
func DefaultStateDir() (string, error) {
	if d := os.Getenv(EnvStateDir); d != "" {
		return fileutil.ExpandHome(d)
	}
	if d := os.Getenv("XDG_STATE_HOME"); d != "" {
		return filepath.Join(d, "agent-jobs"), nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(home, ".local", "state", "agent-jobs"), nil
}

// DefaultReaperPatterns are command-line patterns of dev servers and watchers.
var DefaultReaperPatterns = []string{
	`(^|[/ ])gunicorn( |$)`,
	`(^|[/ ])tailwindcss( |$)`,
	`manage\.py runserver`,
	`(^|[/ ])vite( |$)`,
	`(^|[/ ])next dev( |$)`,
	`npm run dev`,
	`esbuild .*--watch`,
}

// RunnerDefaults returns a runner configuration with production defaults.
func RunnerDefaults() Runner {
	return Runner{
		Slots:            2,
		Launcher:         "auto",
		MemoryHigh:       "3584M",
		MemoryMax:        "4608M",
		MemorySwapMax:    "1G",
		StallTimeout:     Duration{20 * time.Minute},
		ResultGrace:      Duration{30 * time.Second},
		CancelGrace:      Duration{10 * time.Second},
		PollInterval:     Duration{2 * time.Second},
		DefaultEngine:    "claude",
		PRLookupAttempts: 4,
		PRLookupDelay:    Duration{3 * time.Second},
		CodeCheckTimeout: Duration{2 * time.Minute},
		WebhookAttempts:  4,
		WebhookBackoff:   Duration{2 * time.Second},
		WebhookTimeout:   Duration{15 * time.Second},
		Engines:          map[string]Engine{},
		Reaper: Reaper{
			MaxAge:   Duration{6 * time.Hour},
			Patterns: DefaultReaperPatterns,
			Grace:    Duration{5 * time.Second},
		},
	}
}

// LoadRunner reads the runner configuration. path may be empty, in which case
// config.toml in the default configuration directory is used if present.
func LoadRunner(path, stateDirOverride string) (Runner, error) {
	cfg := RunnerDefaults()
	dir, err := DefaultConfigDir()
	if err != nil {
		return cfg, err
	}
	if path == "" {
		path = filepath.Join(dir, "config.toml")
	} else {
		if path, err = fileutil.ExpandHome(path); err != nil {
			return cfg, err
		}
		dir = filepath.Dir(path)
	}
	cfg.ConfigDir = dir
	cfg.ConfigFile = path
	if err := decodeIfExists(path, &cfg); err != nil {
		return cfg, err
	}
	if cfg.Engines == nil {
		cfg.Engines = map[string]Engine{}
	}
	if stateDirOverride != "" {
		cfg.StateDir = stateDirOverride
	} else if env := os.Getenv(EnvStateDir); env != "" {
		cfg.StateDir = env
	}
	if cfg.StateDir == "" {
		if cfg.StateDir, err = DefaultStateDir(); err != nil {
			return cfg, err
		}
	}
	if cfg.StateDir, err = fileutil.ExpandHome(cfg.StateDir); err != nil {
		return cfg, err
	}
	if cfg.ForgeHook, err = fileutil.ExpandHome(cfg.ForgeHook); err != nil {
		return cfg, err
	}
	for name, e := range cfg.Engines {
		if e.Binary, err = fileutil.ExpandHome(e.Binary); err != nil {
			return cfg, err
		}
		if e.SettingsPath, err = fileutil.ExpandHome(e.SettingsPath); err != nil {
			return cfg, err
		}
		cfg.Engines[name] = e
	}
	return cfg, cfg.Validate()
}

// Validate checks the runner configuration for invalid values.
func (c Runner) Validate() error {
	var errs []error
	if c.Slots < 1 {
		errs = append(errs, fmt.Errorf("slots must be at least 1, got %d", c.Slots))
	}
	switch c.Launcher {
	case "auto", "systemd", "direct":
	default:
		errs = append(errs, fmt.Errorf("launcher must be auto, systemd or direct, got %q", c.Launcher))
	}
	if c.StallTimeout.Duration < 0 || c.ResultGrace.Duration < 0 || c.CancelGrace.Duration < 0 {
		errs = append(errs, errors.New("durations must not be negative"))
	}
	if c.CodeCheckTimeout.Duration <= 0 {
		errs = append(errs, errors.New("code_check_timeout must be positive"))
	}
	if c.PRLookupAttempts < 1 || c.WebhookAttempts < 1 {
		errs = append(errs, errors.New("pr_lookup_attempts and webhook_attempts must be at least 1"))
	}
	for _, v := range []string{c.MemoryHigh, c.MemoryMax, c.MemorySwapMax} {
		if strings.ContainsAny(v, " \t\n=") {
			errs = append(errs, fmt.Errorf("invalid memory limit %q", v))
		}
	}
	return errors.Join(errs...)
}

// engineDrainBudget covers the worker's output drain and bookkeeping after
// the engine has been stopped.
const engineDrainBudget = 15 * time.Second

// WorkerStopTimeout bounds how long a worker needs after SIGTERM to stop its
// engine (SIGINT, SIGTERM and SIGKILL, cancel_grace apart), drain its output,
// finish a code check, record the outcome and deliver the job.finished
// webhook with all retries.
func (c Runner) WorkerStopTimeout() time.Duration {
	webhook := time.Duration(0)
	backoff := c.WebhookBackoff.Duration
	for i := 1; i <= max(c.WebhookAttempts, 1); i++ {
		webhook += c.WebhookTimeout.Duration
		if i < c.WebhookAttempts {
			webhook += backoff
			backoff *= 2
		}
	}
	return 3*c.CancelGrace.Duration + engineDrainBudget + c.CodeCheckTimeout.Duration + webhook
}

// EngineConfig returns overrides for an engine, or the zero value.
func (c Runner) EngineConfig(name string) Engine { return c.Engines[name] }

// ClientConfigPath returns the default client configuration file path.
func ClientConfigPath() (string, error) {
	dir, err := DefaultConfigDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, "client.toml"), nil
}

// LoadClient reads the client configuration from path, or the default path
// when empty. AGENT_JOBS_HOST overrides the configured host.
func LoadClient(path string) (Client, error) {
	cfg := Client{
		RemoteBin:  `PATH="$HOME/.local/bin:$HOME/bin:$PATH" agent-jobs`,
		Retries:    3,
		RetryDelay: Duration{2 * time.Second},
	}
	var err error
	if path == "" {
		if path, err = ClientConfigPath(); err != nil {
			return cfg, err
		}
	} else if path, err = fileutil.ExpandHome(path); err != nil {
		return cfg, err
	}
	if err := decodeIfExists(path, &cfg); err != nil {
		return cfg, err
	}
	if h := os.Getenv(EnvHost); h != "" {
		cfg.Host = h
	}
	if cfg.Retries < 1 {
		cfg.Retries = 1
	}
	return cfg, nil
}

func decodeIfExists(path string, v any) error {
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	md, err := toml.Decode(string(data), v)
	if err != nil {
		return fmt.Errorf("parse %s: %w", path, err)
	}
	if undecoded := md.Undecoded(); len(undecoded) > 0 {
		keys := make([]string, len(undecoded))
		for i, k := range undecoded {
			keys[i] = k.String()
		}
		return fmt.Errorf("parse %s: unknown keys: %s", path, strings.Join(keys, ", "))
	}
	return nil
}
