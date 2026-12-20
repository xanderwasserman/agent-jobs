// Package engine defines the adapter contract between the runner and AI CLIs,
// the built-in adapters, and the loader for custom drop-in adapters.
package engine

import (
	"context"
	"io"
)

// Request carries the job parameters an adapter needs.
type Request struct {
	Workdir    string   `json:"workdir"`
	Model      string   `json:"model"`
	Effort     string   `json:"effort"`
	BudgetUSD  *float64 `json:"budget_usd"`
	SessionID  string   `json:"session_id"`
	PromptFile string   `json:"prompt_file"`
	Resume     bool     `json:"resume"`
	Attempt    int      `json:"attempt"`
	LogFile    string   `json:"log_file"`
}

// Invocation is a fully prepared engine process.
type Invocation struct {
	Args  []string `json:"args"`
	Stdin string   `json:"stdin"`
	Env   []string `json:"env"`
}

// Result is the outcome an adapter parses from an engine event log.
type Result struct {
	Found      bool           `json:"found"`
	Success    bool           `json:"success"`
	Summary    string         `json:"summary"`
	Error      string         `json:"error"`
	SessionID  string         `json:"session_id"`
	CostUSD    *float64       `json:"cost_usd"`
	Usage      map[string]any `json:"usage"`
	NumTurns   *int           `json:"num_turns"`
	DurationMS *int64         `json:"duration_ms"`
}

// Line is what an adapter observes from a single live output line.
type Line struct {
	SessionID string
	Result    bool
}

// Check is a doctor result.
type Check struct {
	Status  string `json:"status"`
	Message string `json:"message"`
}

// Doctor check statuses.
const (
	Pass = "pass"
	Warn = "warn"
	Fail = "fail"
)

// Adapter is the contract every engine implements.
type Adapter interface {
	// Name is the engine name used with --engine.
	Name() string
	// Validate checks arguments and fills defaults for model and effort.
	Validate(r *Request) error
	// Prepare performs per-job setup such as trusting the workdir.
	Prepare(ctx context.Context, r Request) error
	// AuthEnv lists environment variable names forwarded to the job by name.
	AuthEnv() []string
	// Command builds the run or resume invocation, depending on r.Resume.
	Command(r Request) (Invocation, error)
	// AssignsSessionID reports whether the runner assigns a UUID session id
	// before the first attempt instead of capturing one from the engine.
	AssignsSessionID() bool
	// Observe inspects one live output line.
	Observe(line []byte) Line
	// ParseResult extracts the outcome from the full event log.
	ParseResult(log io.Reader) Result
	// Tail writes a readable rendering of the last n events.
	Tail(log io.Reader, w io.Writer, n int) error
	// Models lists known model ids.
	Models(ctx context.Context) ([]string, error)
	// Doctor reports whether the CLI is installed and usable.
	Doctor(ctx context.Context) Check
}
