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
	"regexp"
	"strings"
	"time"
	"unicode/utf8"
)

// ErrNotResumable reports that a job lacks the session id needed to resume.
var ErrNotResumable = errors.New("cannot resume: the engine never reported a session id for this job; start a new job instead")

var safeID = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:/@\[\]-]{0,199}$`)

// ValidModelID reports whether a model id is safe to place in argv.
func ValidModelID(m string) bool { return safeID.MatchString(m) }

// ReadPrompt reads the prompt file of a request.
func ReadPrompt(r Request) (string, error) {
	if r.PromptFile == "" {
		return "", errors.New("no prompt file")
	}
	b, err := os.ReadFile(r.PromptFile)
	if err != nil {
		return "", fmt.Errorf("read prompt: %w", err)
	}
	return string(b), nil
}

// ScanJSONLines calls fn for each JSON object line of r. Non-JSON lines are skipped.
func ScanJSONLines(r io.Reader, fn func(m map[string]any)) {
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 64*1024), 64*1024*1024)
	for sc.Scan() {
		line := sc.Bytes()
		if len(line) == 0 || line[0] != '{' {
			continue
		}
		var m map[string]any
		if json.Unmarshal(line, &m) == nil {
			fn(m)
		}
	}
}

// DecodeLine decodes a single JSON object line, returning nil on failure.
func DecodeLine(line []byte) map[string]any {
	if len(line) == 0 || line[0] != '{' {
		return nil
	}
	var m map[string]any
	if json.Unmarshal(line, &m) != nil {
		return nil
	}
	return m
}

// Str returns m[k] as a string.
func Str(m map[string]any, k string) string {
	s, _ := m[k].(string)
	return s
}

// Obj returns m[k] as an object.
func Obj(m map[string]any, k string) map[string]any {
	o, _ := m[k].(map[string]any)
	return o
}

// Num returns m[k] as a float pointer.
func Num(m map[string]any, k string) *float64 {
	f, ok := m[k].(float64)
	if !ok {
		return nil
	}
	return &f
}

// Int returns m[k] as an int pointer.
func Int(m map[string]any, k string) *int {
	f := Num(m, k)
	if f == nil {
		return nil
	}
	v := int(*f)
	return &v
}

// Int64 returns m[k] as an int64 pointer.
func Int64(m map[string]any, k string) *int64 {
	f := Num(m, k)
	if f == nil {
		return nil
	}
	v := int64(*f)
	return &v
}

// Truncate shortens s to at most n bytes on a rune boundary.
func Truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	cut := n
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut] + "..."
}

// OneLine collapses whitespace for compact rendering.
func OneLine(s string, n int) string {
	return Truncate(strings.Join(strings.Fields(s), " "), n)
}

// Ring keeps the last n rendered lines.
type Ring struct {
	n     int
	lines []string
}

// NewRing returns a ring buffer of capacity n (at least 1).
func NewRing(n int) *Ring {
	if n < 1 {
		n = 1
	}
	return &Ring{n: n}
}

// Add appends a line, dropping the oldest beyond capacity.
func (r *Ring) Add(format string, args ...any) {
	r.lines = append(r.lines, fmt.Sprintf(format, args...))
	if len(r.lines) > r.n {
		r.lines = r.lines[len(r.lines)-r.n:]
	}
}

// WriteTo writes the buffered lines.
func (r *Ring) WriteTo(w io.Writer) (int64, error) {
	var total int64
	for _, l := range r.lines {
		n, err := fmt.Fprintln(w, l)
		total += int64(n)
		if err != nil {
			return total, err
		}
	}
	return total, nil
}

// versionCheckTimeout bounds the version command run by BinaryCheck.
const versionCheckTimeout = 20 * time.Second

// BinaryCheck reports whether bin resolves on PATH and prints a version.
func BinaryCheck(ctx context.Context, name, bin string, versionArgs ...string) Check {
	path, err := exec.LookPath(bin)
	if err != nil {
		return Check{Status: Warn, Message: fmt.Sprintf("%s: %q not found on PATH", name, bin)}
	}
	if len(versionArgs) == 0 {
		versionArgs = []string{"--version"}
	}
	ctx, cancel := context.WithTimeout(ctx, versionCheckTimeout)
	defer cancel()
	out, err := exec.CommandContext(ctx, path, versionArgs...).CombinedOutput()
	if err != nil {
		return Check{Status: Warn, Message: fmt.Sprintf("%s: %s found but version check failed: %v", name, path, err)}
	}
	return Check{Status: Pass, Message: fmt.Sprintf("%s: %s (%s)", name, path, OneLine(firstLine(string(out)), 80))}
}

func firstLine(s string) string {
	s = strings.TrimSpace(s)
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		return s[:i]
	}
	return s
}

// Base holds configuration shared by built-in adapters.
type Base struct {
	Bin          string
	ExtraArgs    []string
	ExtraAuthEnv []string
	DefaultModel string
}

func (b Base) authEnv(defaults ...string) []string {
	return append(append([]string{}, defaults...), b.ExtraAuthEnv...)
}

func rejectBudget(name string, r *Request) error {
	if r.BudgetUSD != nil {
		return fmt.Errorf("%s does not support --budget-usd: the CLI reports tokens, not cost", name)
	}
	return nil
}

func requireSession(r Request) error {
	if r.Resume && r.SessionID == "" {
		return ErrNotResumable
	}
	return nil
}
