package engine

import (
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"slices"
	"strconv"
	"strings"
)

// Efforts accepted by engines that support reasoning effort.
var Efforts = []string{"low", "medium", "high", "xhigh", "max"}

// Claude drives Claude Code in non-interactive print mode with stream-json output.
type Claude struct{ Base }

// NewClaude returns the claude adapter.
func NewClaude(b Base) *Claude {
	if b.Bin == "" {
		b.Bin = "claude"
	}
	return &Claude{Base: b}
}

// Name implements Adapter.
func (c *Claude) Name() string { return "claude" }

// Validate implements Adapter.
func (c *Claude) Validate(r *Request) error {
	if r.Model == "" {
		r.Model = c.DefaultModel
	}
	if r.Model == "" {
		return errors.New("claude requires --model (for example opus, sonnet or a full model id)")
	}
	if !ValidModelID(r.Model) {
		return fmt.Errorf("invalid model id %q", r.Model)
	}
	if r.Effort != "" && !slices.Contains(Efforts, r.Effort) {
		return fmt.Errorf("invalid --effort %q for claude (want one of %s)", r.Effort, strings.Join(Efforts, ", "))
	}
	if b := r.BudgetUSD; b != nil && (math.IsNaN(*b) || math.IsInf(*b, 0) || *b <= 0) {
		return errors.New("--budget-usd must be a positive number")
	}
	return nil
}

// Prepare implements Adapter. Print mode needs no workspace trust.
func (c *Claude) Prepare(context.Context, Request) error { return nil }

// AuthEnv implements Adapter.
func (c *Claude) AuthEnv() []string {
	return c.authEnv("ANTHROPIC_API_KEY", "CLAUDE_CODE_OAUTH_TOKEN", "ANTHROPIC_BASE_URL",
		"CLAUDE_CONFIG_DIR", "CLAUDE_CODE_USE_BEDROCK", "CLAUDE_CODE_USE_VERTEX")
}

// AssignsSessionID implements Adapter.
func (c *Claude) AssignsSessionID() bool { return true }

// Command implements Adapter. The prompt is passed on stdin.
func (c *Claude) Command(r Request) (Invocation, error) {
	prompt, err := ReadPrompt(r)
	if err != nil {
		return Invocation{}, err
	}
	if r.SessionID == "" {
		return Invocation{}, ErrNotResumable
	}
	args := []string{c.Bin, "-p", "--output-format", "stream-json", "--verbose",
		"--dangerously-skip-permissions", "--model", r.Model}
	if r.Resume {
		args = append(args, "--resume", r.SessionID)
	} else {
		args = append(args, "--session-id", r.SessionID)
	}
	if r.Effort != "" {
		args = append(args, "--effort", r.Effort)
	}
	if r.BudgetUSD != nil {
		args = append(args, "--max-budget-usd", strconv.FormatFloat(*r.BudgetUSD, 'f', -1, 64))
	}
	args = append(args, c.ExtraArgs...)
	return Invocation{Args: args, Stdin: prompt}, nil
}

// Observe implements Adapter.
func (c *Claude) Observe(line []byte) Line {
	m := DecodeLine(line)
	if m == nil {
		return Line{}
	}
	return Line{SessionID: Str(m, "session_id"), Result: Str(m, "type") == "result"}
}

// ParseResult implements Adapter.
func (c *Claude) ParseResult(log io.Reader) Result {
	var res Result
	ScanJSONLines(log, func(m map[string]any) {
		if sid := Str(m, "session_id"); sid != "" {
			res.SessionID = sid
		}
		if Str(m, "type") != "result" {
			return
		}
		isErr, _ := m["is_error"].(bool)
		res.Found = true
		res.Success = Str(m, "subtype") == "success" && !isErr
		res.Summary = Str(m, "result")
		if !res.Success {
			res.Error = Str(m, "subtype")
			if errs, ok := m["errors"].([]any); ok && len(errs) > 0 {
				res.Error = fmt.Sprint(errs...)
			}
		}
		res.CostUSD = Num(m, "total_cost_usd")
		res.Usage = Obj(m, "usage")
		res.NumTurns = Int(m, "num_turns")
		res.DurationMS = Int64(m, "duration_ms")
	})
	return res
}

// Tail implements Adapter.
func (c *Claude) Tail(log io.Reader, w io.Writer, n int) error {
	ring := NewRing(n)
	ScanJSONLines(log, func(m map[string]any) {
		switch Str(m, "type") {
		case "system":
			if Str(m, "subtype") == "init" {
				ring.Add("[init] model=%s session=%s", Str(m, "model"), Str(m, "session_id"))
			}
		case "assistant", "user":
			role := Str(m, "type")
			content, _ := Obj(m, "message")["content"].([]any)
			for _, item := range content {
				it, _ := item.(map[string]any)
				switch Str(it, "type") {
				case "text":
					ring.Add("[%s] %s", role, OneLine(Str(it, "text"), 400))
				case "tool_use":
					ring.Add("[tool] %s %s", Str(it, "name"), OneLine(compactJSON(it["input"]), 200))
				case "tool_result":
					ring.Add("[tool result] %s", OneLine(toolResultText(it["content"]), 200))
				}
			}
		case "result":
			ring.Add("[result] %s cost=%s turns=%s: %s", Str(m, "subtype"), fmtNum(Num(m, "total_cost_usd")),
				fmtNum(Num(m, "num_turns")), OneLine(Str(m, "result"), 400))
		}
	})
	_, err := ring.WriteTo(w)
	return err
}

// Models implements Adapter. Claude Code has no listing command, so the
// documented aliases are returned; full model ids are accepted as well.
func (c *Claude) Models(context.Context) ([]string, error) {
	return []string{"opus", "sonnet", "haiku", "(any full Claude model id)"}, nil
}

// Doctor implements Adapter.
func (c *Claude) Doctor(ctx context.Context) Check { return BinaryCheck(ctx, c.Name(), c.Bin) }
