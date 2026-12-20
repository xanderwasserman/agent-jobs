package engine

import (
	"context"
	"errors"
	"fmt"
	"io"
)

// GeminiPromptSuffix is passed with -p; Gemini CLI appends it to the prompt
// read from stdin and runs headless.
const GeminiPromptSuffix = "Carry out the task described above."

// Gemini drives Gemini CLI in headless mode with stream-json output.
type Gemini struct{ Base }

// NewGemini returns the gemini adapter.
func NewGemini(b Base) *Gemini {
	if b.Bin == "" {
		b.Bin = "gemini"
	}
	return &Gemini{Base: b}
}

// Name implements Adapter.
func (g *Gemini) Name() string { return "gemini" }

// Validate implements Adapter.
func (g *Gemini) Validate(r *Request) error {
	if err := rejectBudget("gemini", r); err != nil {
		return err
	}
	if r.Effort != "" {
		return errors.New("gemini does not support --effort")
	}
	if r.Model == "" {
		r.Model = g.DefaultModel
	}
	if r.Model != "" && !ValidModelID(r.Model) {
		return fmt.Errorf("invalid model id %q", r.Model)
	}
	return nil
}

// Prepare implements Adapter.
func (g *Gemini) Prepare(context.Context, Request) error { return nil }

// AuthEnv implements Adapter.
func (g *Gemini) AuthEnv() []string {
	return g.authEnv("GEMINI_API_KEY", "GOOGLE_API_KEY", "GOOGLE_CLOUD_PROJECT",
		"GOOGLE_CLOUD_LOCATION", "GOOGLE_GENAI_USE_VERTEXAI", "GOOGLE_APPLICATION_CREDENTIALS")
}

// AssignsSessionID implements Adapter.
func (g *Gemini) AssignsSessionID() bool { return false }

// Command implements Adapter.
func (g *Gemini) Command(r Request) (Invocation, error) {
	if err := requireSession(r); err != nil {
		return Invocation{}, err
	}
	prompt, err := ReadPrompt(r)
	if err != nil {
		return Invocation{}, err
	}
	args := []string{g.Bin, "--output-format", "stream-json", "--approval-mode=yolo"}
	if r.Model != "" {
		args = append(args, "--model", r.Model)
	}
	if r.Resume {
		args = append(args, "--resume", r.SessionID)
	}
	args = append(args, g.ExtraArgs...)
	args = append(args, "--prompt", GeminiPromptSuffix)
	return Invocation{Args: args, Stdin: prompt}, nil
}

// Observe implements Adapter.
func (g *Gemini) Observe(line []byte) Line {
	m := DecodeLine(line)
	if m == nil {
		return Line{}
	}
	return Line{SessionID: Str(m, "session_id"), Result: Str(m, "type") == "result"}
}

// ParseResult implements Adapter.
func (g *Gemini) ParseResult(log io.Reader) Result {
	var res Result
	var text string
	ScanJSONLines(log, func(m map[string]any) {
		if sid := Str(m, "session_id"); sid != "" {
			res.SessionID = sid
		}
		switch Str(m, "type") {
		case "message":
			if Str(m, "role") != "assistant" {
				return
			}
			if delta, _ := m["delta"].(bool); delta {
				text += Str(m, "content")
			} else {
				text = Str(m, "content")
			}
		case "error":
			res.Error = Str(m, "message")
		case "result":
			res.Found = true
			res.Success = Str(m, "status") == "success"
			if e := Obj(m, "error"); e != nil {
				res.Error = Str(e, "message")
			}
			stats := Obj(m, "stats")
			res.Usage = stats
			res.DurationMS = Int64(stats, "duration_ms")
		}
	})
	res.Summary = text
	return res
}

// Tail implements Adapter.
func (g *Gemini) Tail(log io.Reader, w io.Writer, n int) error {
	ring := NewRing(n)
	var text string
	flush := func() {
		if text != "" {
			ring.Add("[assistant] %s", OneLine(text, 400))
			text = ""
		}
	}
	ScanJSONLines(log, func(m map[string]any) {
		switch Str(m, "type") {
		case "init":
			ring.Add("[init] model=%s session=%s", Str(m, "model"), Str(m, "session_id"))
		case "message":
			if Str(m, "role") == "assistant" {
				text += Str(m, "content")
			}
		case "tool_use":
			flush()
			ring.Add("[tool] %s %s", Str(m, "tool_name"), OneLine(compactJSON(m["parameters"]), 200))
		case "tool_result":
			ring.Add("[tool result] %s %s", Str(m, "status"), OneLine(Str(m, "output"), 200))
		case "error":
			flush()
			ring.Add("[error] %s", OneLine(Str(m, "message"), 300))
		case "result":
			flush()
			ring.Add("[result] %s stats=%s", Str(m, "status"), OneLine(compactJSON(m["stats"]), 200))
		}
	})
	flush()
	_, err := ring.WriteTo(w)
	return err
}

// Models implements Adapter. Gemini CLI has no listing command.
func (g *Gemini) Models(context.Context) ([]string, error) {
	return []string{"auto", "pro", "flash", "flash-lite", "(any model id accepted by gemini --model)"}, nil
}

// Doctor implements Adapter.
func (g *Gemini) Doctor(ctx context.Context) Check { return BinaryCheck(ctx, g.Name(), g.Bin) }
