package engine

import (
	"context"
	"fmt"
	"io"
	"slices"
	"strings"
)

// CodexEfforts are the reasoning efforts accepted by Codex CLI.
var CodexEfforts = []string{"minimal", "low", "medium", "high", "xhigh"}

// Codex drives Codex CLI through "codex exec --json". The prompt is read from
// stdin ("-") and sessions are resumed with "codex exec resume <id>".
type Codex struct{ Base }

// NewCodex returns the codex adapter.
func NewCodex(b Base) *Codex {
	if b.Bin == "" {
		b.Bin = "codex"
	}
	return &Codex{Base: b}
}

// Name implements Adapter.
func (c *Codex) Name() string { return "codex" }

// Validate implements Adapter. The model is optional; Codex falls back to its
// own configured default.
func (c *Codex) Validate(r *Request) error {
	if err := rejectBudget("codex", r); err != nil {
		return err
	}
	if r.Model == "" {
		r.Model = c.DefaultModel
	}
	if r.Model != "" && !ValidModelID(r.Model) {
		return fmt.Errorf("invalid model id %q", r.Model)
	}
	if r.Effort != "" && !slices.Contains(CodexEfforts, r.Effort) {
		return fmt.Errorf("invalid --effort %q for codex (want one of %s)", r.Effort, strings.Join(CodexEfforts, ", "))
	}
	return nil
}

// Prepare implements Adapter.
func (c *Codex) Prepare(context.Context, Request) error { return nil }

// AuthEnv implements Adapter.
func (c *Codex) AuthEnv() []string { return c.authEnv("OPENAI_API_KEY", "CODEX_API_KEY", "CODEX_HOME") }

// AssignsSessionID implements Adapter.
func (c *Codex) AssignsSessionID() bool { return false }

// Command implements Adapter. Unattended jobs run without a sandbox, and
// exec mode never asks for approvals.
func (c *Codex) Command(r Request) (Invocation, error) {
	if err := requireSession(r); err != nil {
		return Invocation{}, err
	}
	prompt, err := ReadPrompt(r)
	if err != nil {
		return Invocation{}, err
	}
	args := []string{c.Bin, "exec", "--json", "--skip-git-repo-check", "--sandbox", "danger-full-access", "-C", r.Workdir}
	if r.Model != "" {
		args = append(args, "--model", r.Model)
	}
	if r.Effort != "" {
		args = append(args, "-c", "model_reasoning_effort="+r.Effort)
	}
	args = append(args, c.ExtraArgs...)
	if r.Resume {
		args = append(args, "resume", r.SessionID)
	}
	args = append(args, "-")
	return Invocation{Args: args, Stdin: prompt}, nil
}

// Observe implements Adapter. A completed or failed turn is the final event.
func (c *Codex) Observe(line []byte) Line {
	m := DecodeLine(line)
	if m == nil {
		return Line{}
	}
	t := Str(m, "type")
	return Line{SessionID: Str(m, "thread_id"), Result: t == "turn.completed" || t == "turn.failed"}
}

// ParseResult implements Adapter.
func (c *Codex) ParseResult(log io.Reader) Result {
	var res Result
	turns := 0
	ScanJSONLines(log, func(m map[string]any) {
		switch Str(m, "type") {
		case "thread.started":
			res.SessionID = Str(m, "thread_id")
		case "item.completed":
			if item := Obj(m, "item"); Str(item, "type") == "agent_message" {
				res.Summary = Str(item, "text")
			}
		case "turn.completed":
			turns++
			res.Found, res.Success, res.Error = true, true, ""
			res.Usage = Obj(m, "usage")
		case "turn.failed":
			turns++
			res.Found, res.Success = true, false
			res.Error = Str(Obj(m, "error"), "message")
		case "error":
			res.Found, res.Success = true, false
			res.Error = Str(m, "message")
		}
	})
	if turns > 0 {
		res.NumTurns = &turns
	}
	return res
}

// Tail implements Adapter.
func (c *Codex) Tail(log io.Reader, w io.Writer, n int) error {
	ring := NewRing(n)
	ScanJSONLines(log, func(m map[string]any) {
		switch Str(m, "type") {
		case "thread.started":
			ring.Add("[init] thread=%s", Str(m, "thread_id"))
		case "item.completed":
			item := Obj(m, "item")
			switch Str(item, "type") {
			case "agent_message":
				ring.Add("[assistant] %s", OneLine(Str(item, "text"), 400))
			case "command_execution":
				ring.Add("[command] %s (%s)", OneLine(Str(item, "command"), 200), Str(item, "status"))
			case "reasoning":
			default:
				ring.Add("[%s] %s", Str(item, "type"), OneLine(compactJSON(item), 200))
			}
		case "turn.completed":
			ring.Add("[turn completed] usage=%s", compactJSON(m["usage"]))
		case "turn.failed":
			ring.Add("[turn failed] %s", OneLine(Str(Obj(m, "error"), "message"), 300))
		case "error":
			ring.Add("[error] %s", OneLine(Str(m, "message"), 300))
		}
	})
	_, err := ring.WriteTo(w)
	return err
}

// Models implements Adapter. Codex has no stable listing command.
func (c *Codex) Models(context.Context) ([]string, error) {
	return []string{"(any model id accepted by codex --model; omit to use the Codex default)"}, nil
}

// Doctor implements Adapter.
func (c *Codex) Doctor(ctx context.Context) Check { return BinaryCheck(ctx, c.Name(), c.Bin) }
