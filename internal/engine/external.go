package engine

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"time"
)

// ExternalTimeout bounds every protocol call to a custom adapter.
var ExternalTimeout = 60 * time.Second

// Description is the reply of a custom adapter to "describe".
type Description struct {
	AuthEnv          []string `json:"auth_env"`
	AssignsSessionID bool     `json:"assigns_session_id"`
	ResultMarker     string   `json:"result_marker"`
}

// External adapts a drop-in executable that implements the adapter protocol:
// it is invoked as "<exe> <operation>" with the request as JSON on stdin and
// as AGENT_JOBS_* environment variables, and replies on stdout.
type External struct {
	name         string
	path         string
	desc         Description
	extraAuthEnv []string
}

// LoadExternal runs "describe" on an adapter executable.
func LoadExternal(name, path string) (*External, error) {
	e := &External{name: name, path: path}
	out, err := e.call(context.Background(), "describe", Request{}, nil)
	if err != nil {
		return nil, err
	}
	if err := json.Unmarshal(out, &e.desc); err != nil {
		return nil, fmt.Errorf("adapter %s: describe returned invalid JSON: %w", name, err)
	}
	return e, nil
}

func requestEnv(r Request) []string {
	budget := ""
	if r.BudgetUSD != nil {
		budget = strconv.FormatFloat(*r.BudgetUSD, 'f', -1, 64)
	}
	return []string{
		"AGENT_JOBS_WORKDIR=" + r.Workdir,
		"AGENT_JOBS_MODEL=" + r.Model,
		"AGENT_JOBS_EFFORT=" + r.Effort,
		"AGENT_JOBS_BUDGET_USD=" + budget,
		"AGENT_JOBS_SESSION_ID=" + r.SessionID,
		"AGENT_JOBS_PROMPT_FILE=" + r.PromptFile,
		"AGENT_JOBS_RESUME=" + strconv.FormatBool(r.Resume),
		"AGENT_JOBS_ATTEMPT=" + strconv.Itoa(r.Attempt),
		"AGENT_JOBS_LOG_FILE=" + r.LogFile,
	}
}

func (e *External) call(ctx context.Context, op string, r Request, extraEnv []string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, ExternalTimeout)
	defer cancel()
	in, err := json.Marshal(r)
	if err != nil {
		return nil, err
	}
	cmd := exec.CommandContext(ctx, e.path, op)
	cmd.Stdin = bytes.NewReader(in)
	cmd.Env = append(append(os.Environ(), requestEnv(r)...), extraEnv...)
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Run(); err != nil {
		msg := strings.TrimSpace(stderr.String())
		if msg == "" {
			msg = err.Error()
		}
		return nil, fmt.Errorf("adapter %s %s: %s", e.name, op, Truncate(msg, 500))
	}
	return stdout.Bytes(), nil
}

// Name implements Adapter.
func (e *External) Name() string { return e.name }

// Path returns the adapter executable.
func (e *External) Path() string { return e.path }

// Validate implements Adapter. The adapter may return normalised model and
// effort values as {"model": "...", "effort": "..."}.
func (e *External) Validate(r *Request) error {
	out, err := e.call(context.Background(), "validate", *r, nil)
	if err != nil {
		return err
	}
	var reply struct {
		Model  *string `json:"model"`
		Effort *string `json:"effort"`
	}
	if len(bytes.TrimSpace(out)) > 0 {
		if err := json.Unmarshal(out, &reply); err != nil {
			return fmt.Errorf("adapter %s validate: invalid JSON: %w", e.name, err)
		}
	}
	if reply.Model != nil {
		r.Model = *reply.Model
	}
	if reply.Effort != nil {
		r.Effort = *reply.Effort
	}
	return nil
}

// Prepare implements Adapter.
func (e *External) Prepare(ctx context.Context, r Request) error {
	_, err := e.call(ctx, "prepare", r, nil)
	return err
}

// AuthEnv implements Adapter.
func (e *External) AuthEnv() []string {
	return append(append([]string{}, e.desc.AuthEnv...), e.extraAuthEnv...)
}

// AssignsSessionID implements Adapter.
func (e *External) AssignsSessionID() bool { return e.desc.AssignsSessionID }

// Command implements Adapter.
func (e *External) Command(r Request) (Invocation, error) {
	out, err := e.call(context.Background(), "command", r, nil)
	if err != nil {
		return Invocation{}, err
	}
	var inv Invocation
	if err := json.Unmarshal(out, &inv); err != nil {
		return Invocation{}, fmt.Errorf("adapter %s command: invalid JSON: %w", e.name, err)
	}
	if len(inv.Args) == 0 {
		return Invocation{}, fmt.Errorf("adapter %s command: empty args", e.name)
	}
	return inv, nil
}

// Observe implements Adapter using the declared result marker.
func (e *External) Observe(line []byte) Line {
	return Line{Result: e.desc.ResultMarker != "" && bytes.Contains(line, []byte(e.desc.ResultMarker))}
}

// ParseResult implements Adapter. The log is passed through AGENT_JOBS_LOG_FILE
// when available, otherwise copied to a temporary file.
func (e *External) ParseResult(log io.Reader) Result {
	path, cleanup, err := logFileFor(log)
	if err != nil {
		return Result{Error: err.Error()}
	}
	defer cleanup()
	out, err := e.call(context.Background(), "parse", Request{LogFile: path}, nil)
	if err != nil {
		return Result{Error: err.Error()}
	}
	var res Result
	if err := json.Unmarshal(out, &res); err != nil {
		return Result{Error: fmt.Sprintf("adapter %s parse: invalid JSON: %v", e.name, err)}
	}
	return res
}

// Tail implements Adapter.
func (e *External) Tail(log io.Reader, w io.Writer, n int) error {
	path, cleanup, err := logFileFor(log)
	if err != nil {
		return err
	}
	defer cleanup()
	out, err := e.call(context.Background(), "tail", Request{LogFile: path}, []string{"AGENT_JOBS_TAIL_LINES=" + strconv.Itoa(n)})
	if err != nil {
		return err
	}
	_, err = w.Write(out)
	return err
}

// Models implements Adapter.
func (e *External) Models(ctx context.Context) ([]string, error) {
	out, err := e.call(ctx, "models", Request{}, nil)
	if err != nil {
		return nil, err
	}
	var reply struct {
		Models []string `json:"models"`
	}
	if err := json.Unmarshal(out, &reply); err != nil {
		return nil, fmt.Errorf("adapter %s models: invalid JSON: %w", e.name, err)
	}
	return reply.Models, nil
}

// Doctor implements Adapter.
func (e *External) Doctor(ctx context.Context) Check {
	out, err := e.call(ctx, "doctor", Request{}, nil)
	if err != nil {
		return Check{Status: Fail, Message: err.Error()}
	}
	var c Check
	if err := json.Unmarshal(out, &c); err != nil || c.Status == "" {
		return Check{Status: Fail, Message: fmt.Sprintf("adapter %s doctor: invalid reply", e.name)}
	}
	c.Message = e.name + ": " + c.Message
	return c
}

// namedReader lets callers pass an open log file whose path is reused.
type namedReader interface {
	io.Reader
	Name() string
}

func logFileFor(log io.Reader) (string, func(), error) {
	if f, ok := log.(namedReader); ok {
		return f.Name(), func() {}, nil
	}
	tmp, err := os.CreateTemp("", "agent-jobs-log-*.jsonl")
	if err != nil {
		return "", nil, err
	}
	cleanup := func() { _ = os.Remove(tmp.Name()) }
	if _, err := io.Copy(tmp, log); err != nil {
		_ = tmp.Close()
		cleanup()
		return "", nil, err
	}
	if err := tmp.Close(); err != nil {
		cleanup()
		return "", nil, err
	}
	return tmp.Name(), cleanup, nil
}

var errNotExecutable = errors.New("not executable")
