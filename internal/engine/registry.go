package engine

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"

	"github.com/xanderwasserman/agent-jobs/internal/config"
)

var engineName = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,31}$`)

// Registry resolves engine names to adapters.
type Registry struct {
	builtin map[string]Adapter
	cfg     config.Runner
}

// NewRegistry builds the registry of built-in adapters from configuration.
// Custom adapters are loaded lazily from <config dir>/engines/<name>.
func NewRegistry(cfg config.Runner) *Registry {
	base := func(name string) Base {
		e := cfg.EngineConfig(name)
		return Base{Bin: e.Binary, ExtraArgs: e.ExtraArgs, ExtraAuthEnv: e.AuthEnv, DefaultModel: e.DefaultModel}
	}
	r := &Registry{cfg: cfg, builtin: map[string]Adapter{}}
	for _, a := range []Adapter{
		NewClaude(base("claude")),
		NewAgy(base("agy"), cfg.EngineConfig("agy").SettingsPath),
		NewCodex(base("codex")),
		NewGemini(base("gemini")),
	} {
		r.builtin[a.Name()] = a
	}
	return r
}

// CustomDir is where drop-in adapters live.
func (r *Registry) CustomDir() string { return filepath.Join(r.cfg.ConfigDir, "engines") }

// Get returns the adapter for name.
func (r *Registry) Get(name string) (Adapter, error) {
	if a, ok := r.builtin[name]; ok {
		return a, nil
	}
	if !engineName.MatchString(name) {
		return nil, fmt.Errorf("invalid engine name %q", name)
	}
	path := filepath.Join(r.CustomDir(), name)
	st, err := os.Stat(path)
	if err != nil {
		return nil, fmt.Errorf("unknown engine %q (built-in: %s; custom adapters go in %s)",
			name, strings.Join(r.BuiltinNames(), ", "), r.CustomDir())
	}
	if st.IsDir() || st.Mode().Perm()&0o111 == 0 {
		return nil, fmt.Errorf("custom engine %s: %w", path, errNotExecutable)
	}
	ext, err := LoadExternal(name, path)
	if err != nil {
		return nil, err
	}
	ext.extraAuthEnv = r.cfg.EngineConfig(name).AuthEnv
	return ext, nil
}

// BuiltinNames lists built-in engines.
func (r *Registry) BuiltinNames() []string {
	names := make([]string, 0, len(r.builtin))
	for n := range r.builtin {
		names = append(names, n)
	}
	sort.Strings(names)
	return names
}

// CustomNames lists executables found in the custom adapter directory.
func (r *Registry) CustomNames() []string {
	entries, err := os.ReadDir(r.CustomDir())
	if err != nil {
		return nil
	}
	var names []string
	for _, e := range entries {
		if e.IsDir() || !engineName.MatchString(e.Name()) {
			continue
		}
		if _, builtin := r.builtin[e.Name()]; builtin {
			continue
		}
		names = append(names, e.Name())
	}
	return names
}

// ShadowedCustom lists custom adapters that a built-in adapter overrides.
func (r *Registry) ShadowedCustom() []string {
	entries, err := os.ReadDir(r.CustomDir())
	if err != nil {
		return nil
	}
	var names []string
	for _, e := range entries {
		if _, builtin := r.builtin[e.Name()]; builtin {
			names = append(names, e.Name())
		}
	}
	return names
}
