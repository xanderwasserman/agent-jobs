package engine

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"

	"github.com/xanderwasserman/agent-jobs/internal/fileutil"
)

// Agy drives the Antigravity CLI with stream-json input and output.
type Agy struct {
	Base
	// SettingsPath is the CLI settings file holding trustedWorkspaces.
	SettingsPath string
}

// NewAgy returns the agy adapter.
func NewAgy(b Base, settingsPath string) *Agy {
	if b.Bin == "" {
		b.Bin = "agy"
	}
	if settingsPath == "" {
		if home, err := os.UserHomeDir(); err == nil {
			settingsPath = filepath.Join(home, ".gemini", "antigravity-cli", "settings.json")
		}
	}
	return &Agy{Base: b, SettingsPath: settingsPath}
}

// Name implements Adapter.
func (a *Agy) Name() string { return "agy" }

// effortSuffix returns the effort encoded at the end of a model id, if any.
func effortSuffix(model string) string {
	for _, e := range Efforts {
		if strings.HasSuffix(model, "-"+e) {
			return e
		}
	}
	return ""
}

// Validate implements Adapter. The model is optional; without one the CLI
// uses its own default model.
func (a *Agy) Validate(r *Request) error {
	if err := rejectBudget("agy", r); err != nil {
		return err
	}
	if r.Model == "" {
		r.Model = a.DefaultModel
	}
	if r.Model != "" && !ValidModelID(r.Model) {
		return fmt.Errorf("invalid model id %q", r.Model)
	}
	if r.Effort != "" && !slices.Contains(Efforts, r.Effort) {
		return fmt.Errorf("invalid --effort %q for agy (want one of %s)", r.Effort, strings.Join(Efforts, ", "))
	}
	if suffix := effortSuffix(r.Model); suffix != "" {
		if r.Effort != "" && r.Effort != suffix {
			return fmt.Errorf("model %q already selects effort %q; drop --effort %s or choose a model id without an effort suffix", r.Model, suffix, r.Effort)
		}
		r.Effort = ""
		return nil
	}
	if r.Effort == "" {
		r.Effort = "medium"
	}
	return nil
}

// Prepare implements Adapter. The CLI only trusts exact workspace paths, so the
// workdir is added to trustedWorkspaces in its settings file.
func (a *Agy) Prepare(_ context.Context, r Request) error {
	if a.SettingsPath == "" {
		return errors.New("agy settings path unknown; set engines.agy.settings_path")
	}
	paths := []string{filepath.Clean(r.Workdir)}
	if resolved, err := filepath.EvalSymlinks(r.Workdir); err == nil && resolved != paths[0] {
		paths = append(paths, resolved)
	}
	return TrustWorkspaces(a.SettingsPath, paths)
}

// TrustWorkspaces idempotently adds paths to the trustedWorkspaces list of a
// JSON settings file, preserving other keys and the file mode, under a lock.
// When the settings file is a symlink, its target is updated.
func TrustWorkspaces(settingsPath string, paths []string) error {
	settingsPath, err := resolveSymlink(settingsPath)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(settingsPath), 0o700); err != nil {
		return err
	}
	lock, err := fileutil.LockFile(settingsPath + ".agent-jobs.lock")
	if err != nil {
		return err
	}
	defer lock.Unlock()

	settings := map[string]json.RawMessage{}
	mode := os.FileMode(0o600)
	data, err := os.ReadFile(settingsPath)
	switch {
	case err == nil:
		if st, serr := os.Stat(settingsPath); serr == nil {
			mode = st.Mode().Perm()
		}
		if len(strings.TrimSpace(string(data))) > 0 {
			if err := json.Unmarshal(data, &settings); err != nil {
				return fmt.Errorf("parse %s: %w", settingsPath, err)
			}
		}
	case !errors.Is(err, os.ErrNotExist):
		return err
	}
	var trusted []string
	if raw, ok := settings["trustedWorkspaces"]; ok {
		if err := json.Unmarshal(raw, &trusted); err != nil {
			return fmt.Errorf("parse trustedWorkspaces in %s: %w", settingsPath, err)
		}
	}
	changed := false
	for _, p := range paths {
		if !slices.Contains(trusted, p) {
			trusted = append(trusted, p)
			changed = true
		}
	}
	if !changed {
		return nil
	}
	raw, err := json.Marshal(trusted)
	if err != nil {
		return err
	}
	settings["trustedWorkspaces"] = raw
	out, err := json.MarshalIndent(settings, "", "  ")
	if err != nil {
		return err
	}
	return fileutil.WriteAtomic(settingsPath, append(out, '\n'), mode)
}

// resolveSymlink follows path while it is a symlink, including dangling ones,
// and returns the final target path.
func resolveSymlink(path string) (string, error) {
	for range 40 {
		target, err := os.Readlink(path)
		if err != nil {
			var pe *os.PathError
			if errors.As(err, &pe) && (errors.Is(err, os.ErrNotExist) || errors.Is(err, syscall.EINVAL)) {
				return path, nil
			}
			return "", err
		}
		if !filepath.IsAbs(target) {
			target = filepath.Join(filepath.Dir(path), target)
		}
		path = target
	}
	return "", fmt.Errorf("%s: too many levels of symbolic links", path)
}

// AuthEnv implements Adapter.
func (a *Agy) AuthEnv() []string { return a.authEnv() }

// AssignsSessionID implements Adapter. The CLI assigns conversation ids.
func (a *Agy) AssignsSessionID() bool { return false }

// Command implements Adapter. The prompt is sent on stdin as a stream-json
// user event, which keeps it out of argv.
func (a *Agy) Command(r Request) (Invocation, error) {
	if err := requireSession(r); err != nil {
		return Invocation{}, err
	}
	prompt, err := ReadPrompt(r)
	if err != nil {
		return Invocation{}, err
	}
	event, err := json.Marshal(map[string]any{
		"event":   "user",
		"message": map[string]any{"content": prompt},
	})
	if err != nil {
		return Invocation{}, err
	}
	args := []string{a.Bin, "--print=", "--input-format", "stream-json", "--output-format", "stream-json",
		"--dangerously-skip-permissions"}
	if r.Model != "" {
		args = append(args, "--model", r.Model)
	}
	if r.Effort != "" {
		args = append(args, "--effort", r.Effort)
	}
	if r.Resume {
		args = append(args, "--conversation", r.SessionID)
	}
	args = append(args, a.ExtraArgs...)
	return Invocation{Args: args, Stdin: string(event) + "\n"}, nil
}

func agyConversation(m map[string]any) string {
	if id := Str(m, "conversation_id"); id != "" {
		return id
	}
	for _, k := range []string{"result", "step_update", "init"} {
		if id := Str(Obj(m, k), "conversation_id"); id != "" {
			return id
		}
	}
	return ""
}

// Observe implements Adapter.
func (a *Agy) Observe(line []byte) Line {
	m := DecodeLine(line)
	if m == nil {
		return Line{}
	}
	return Line{SessionID: agyConversation(m), Result: Str(m, "event") == "result"}
}

// ParseResult implements Adapter.
func (a *Agy) ParseResult(log io.Reader) Result {
	var res Result
	ScanJSONLines(log, func(m map[string]any) {
		if id := agyConversation(m); id != "" {
			res.SessionID = id
		}
		if Str(m, "event") != "result" {
			return
		}
		r := Obj(m, "result")
		res.Found = true
		res.Success = Str(r, "status") == "SUCCESS"
		res.Summary = Str(r, "response")
		res.Error = Str(r, "error")
		res.Usage = Obj(r, "usage")
		res.NumTurns = Int(r, "num_turns")
		if d := Num(r, "duration_seconds"); d != nil {
			ms := int64(*d * 1000)
			res.DurationMS = &ms
		}
	})
	return res
}

// Tail implements Adapter. Streaming text deltas are joined per step.
func (a *Agy) Tail(log io.Reader, w io.Writer, n int) error {
	ring := NewRing(n)
	var text strings.Builder
	flush := func() {
		if text.Len() > 0 {
			ring.Add("[assistant] %s", OneLine(text.String(), 400))
			text.Reset()
		}
	}
	ScanJSONLines(log, func(m map[string]any) {
		switch Str(m, "event") {
		case "init":
			ring.Add("[init] model=%s conversation=%s", Str(Obj(m, "init"), "model"), agyConversation(m))
		case "step_update":
			s := Obj(m, "step_update")
			stepType := Str(s, "step_type")
			if stepType == "agent_response" {
				text.WriteString(Str(s, "text_delta"))
				if Str(s, "state") == "DONE" {
					flush()
				}
				return
			}
			flush()
			if Str(s, "state") == "DONE" && stepType != "user_input" {
				ring.Add("[step] %s %s", stepType, OneLine(compactJSON(s["tool_call"]), 200))
			}
		case "result":
			flush()
			r := Obj(m, "result")
			ring.Add("[result] %s turns=%s: %s%s", Str(r, "status"), fmtNum(Num(r, "num_turns")),
				OneLine(Str(r, "response"), 400), OneLine(Str(r, "error"), 200))
		}
	})
	flush()
	_, err := ring.WriteTo(w)
	return err
}

// Models implements Adapter by asking the CLI for its model list.
func (a *Agy) Models(ctx context.Context) ([]string, error) {
	out, err := exec.CommandContext(ctx, a.Bin, "models").Output()
	if err != nil {
		return nil, fmt.Errorf("%s models: %w", a.Bin, err)
	}
	var models []string
	sc := bufio.NewScanner(strings.NewReader(string(out)))
	for sc.Scan() {
		id, _, ok := strings.Cut(sc.Text(), "\t")
		if f := strings.Fields(id); ok && len(f) == 1 && ValidModelID(f[0]) {
			models = append(models, f[0])
		}
	}
	return models, nil
}

// Doctor implements Adapter.
func (a *Agy) Doctor(ctx context.Context) Check { return BinaryCheck(ctx, a.Name(), a.Bin) }
