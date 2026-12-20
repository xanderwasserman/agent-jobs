package engine

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/xanderwasserman/agent-jobs/internal/config"
)

func promptFile(t *testing.T, text string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "prompt.md")
	if err := os.WriteFile(p, []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

func ptr[T any](v T) *T { return &v }

func TestClaudeValidate(t *testing.T) {
	c := NewClaude(Base{})
	if err := c.Validate(&Request{}); err == nil || !strings.Contains(err.Error(), "--model") {
		t.Fatalf("missing model: %v", err)
	}
	if err := c.Validate(&Request{Model: "opus", Effort: "turbo"}); err == nil {
		t.Fatal("bad effort accepted")
	}
	if err := c.Validate(&Request{Model: "opus", BudgetUSD: ptr(-1.0)}); err == nil {
		t.Fatal("negative budget accepted")
	}
	if err := c.Validate(&Request{Model: "bad model"}); err == nil {
		t.Fatal("bad model id accepted")
	}
	if err := c.Validate(&Request{Model: "opus", Effort: "high", BudgetUSD: ptr(2.5)}); err != nil {
		t.Fatal(err)
	}
}

func TestClaudeCommand(t *testing.T) {
	c := NewClaude(Base{Bin: "claude-bin"})
	r := Request{Model: "opus", Effort: "high", BudgetUSD: ptr(3.0), SessionID: "sid-1", PromptFile: promptFile(t, "secret plan")}
	inv, err := c.Command(r)
	if err != nil {
		t.Fatal(err)
	}
	argv := strings.Join(inv.Args, " ")
	for _, want := range []string{"claude-bin -p", "--output-format stream-json", "--dangerously-skip-permissions",
		"--session-id sid-1", "--model opus", "--effort high", "--max-budget-usd 3"} {
		if !strings.Contains(argv, want) {
			t.Errorf("argv %q lacks %q", argv, want)
		}
	}
	if strings.Contains(argv, "secret plan") || inv.Stdin != "secret plan" {
		t.Fatal("prompt must travel on stdin only")
	}
	r.BudgetUSD = ptr(0.004)
	if inv, _ = c.Command(r); !strings.Contains(strings.Join(inv.Args, " "), "--max-budget-usd 0.004") {
		t.Fatalf("small budget rounded: %v", inv.Args)
	}
	r.Resume = true
	inv, _ = c.Command(r)
	if !slices.Contains(inv.Args, "--resume") || slices.Contains(inv.Args, "--session-id") {
		t.Fatalf("resume argv %v", inv.Args)
	}
}

const claudeLog = `{"type":"system","subtype":"init","session_id":"s-1","model":"opus"}
{"type":"assistant","message":{"content":[{"type":"text","text":"Hello there"},{"type":"tool_use","name":"Bash","input":{"command":"ls"}}]}}
{"type":"user","message":{"content":[{"type":"tool_result","content":"file.txt"}]}}
{"type":"result","subtype":"success","is_error":false,"result":"All done","session_id":"s-1","total_cost_usd":0.42,"num_turns":3,"duration_ms":1234,"usage":{"input_tokens":10}}
`

func TestClaudeParseAndTail(t *testing.T) {
	c := NewClaude(Base{})
	res := c.ParseResult(strings.NewReader(claudeLog))
	if !res.Found || !res.Success || res.Summary != "All done" || res.SessionID != "s-1" || *res.CostUSD != 0.42 ||
		*res.NumTurns != 3 || *res.DurationMS != 1234 || res.Usage["input_tokens"] != 10.0 {
		t.Fatalf("got %+v", res)
	}
	failed := c.ParseResult(strings.NewReader(`{"type":"result","subtype":"error_max_turns","is_error":true}`))
	if !failed.Found || failed.Success || failed.Error != "error_max_turns" {
		t.Fatalf("got %+v", failed)
	}
	var out bytes.Buffer
	if err := c.Tail(strings.NewReader(claudeLog), &out, 10); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"[assistant] Hello there", "[tool] Bash", "[tool result] file.txt", "[result] success"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("tail lacks %q:\n%s", want, out.String())
		}
	}
	out.Reset()
	_ = c.Tail(strings.NewReader(claudeLog), &out, 1)
	if strings.Count(strings.TrimSpace(out.String()), "\n") != 0 {
		t.Fatalf("tail -n 1 printed %q", out.String())
	}
	if !c.Observe([]byte(`{"type":"result"}`)).Result || c.Observe([]byte("not json")).Result {
		t.Fatal("observe wrong")
	}
}

func TestAgyValidate(t *testing.T) {
	a := NewAgy(Base{}, "")
	cases := []struct {
		in         Request
		wantModel  string
		wantEffort string
		wantErr    string
	}{
		{Request{}, "", "medium", ""},
		{Request{Effort: "high"}, "", "high", ""},
		{Request{Model: "gemini-pro-orchestrator"}, "gemini-pro-orchestrator", "medium", ""},
		{Request{Model: "gemini-pro-orchestrator", Effort: "xhigh"}, "gemini-pro-orchestrator", "xhigh", ""},
		{Request{Model: "claude-opus-5-5-high"}, "claude-opus-5-5-high", "", ""},
		{Request{Model: "claude-opus-5-5-high", Effort: "high"}, "claude-opus-5-5-high", "", ""},
		{Request{Model: "claude-opus-5-5-high", Effort: "low"}, "", "", "already selects effort"},
		{Request{Model: "m", Effort: "none-such"}, "", "", "invalid --effort"},
		{Request{Model: "m", BudgetUSD: ptr(1.0)}, "", "", "does not support --budget-usd"},
	}
	for _, tc := range cases {
		r := tc.in
		err := a.Validate(&r)
		if tc.wantErr != "" {
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Errorf("%+v: err %v, want %q", tc.in, err, tc.wantErr)
			}
			continue
		}
		if err != nil || r.Model != tc.wantModel || r.Effort != tc.wantEffort {
			t.Errorf("%+v: got model=%q effort=%q err=%v", tc.in, r.Model, r.Effort, err)
		}
	}
}

func TestAgyCommand(t *testing.T) {
	a := NewAgy(Base{}, "")
	r := Request{Model: "m", Effort: "medium", PromptFile: promptFile(t, "do \"it\"\nnow")}
	inv, err := a.Command(r)
	if err != nil {
		t.Fatal(err)
	}
	if slices.Contains(inv.Args, "--conversation") || !slices.Contains(inv.Args, "--dangerously-skip-permissions") ||
		!slices.Contains(inv.Args, "stream-json") {
		t.Fatalf("argv %v", inv.Args)
	}
	var ev struct {
		Event   string `json:"event"`
		Message struct {
			Content string `json:"content"`
		} `json:"message"`
	}
	if err := json.Unmarshal([]byte(inv.Stdin), &ev); err != nil || ev.Event != "user" || ev.Message.Content != "do \"it\"\nnow" {
		t.Fatalf("stdin %q: %v", inv.Stdin, err)
	}
	r.Resume = true
	if _, err := a.Command(r); !errors.Is(err, ErrNotResumable) {
		t.Fatalf("resume without conversation id: %v", err)
	}
	r.SessionID = "conv-9"
	inv, _ = a.Command(r)
	if i := slices.Index(inv.Args, "--conversation"); i < 0 || inv.Args[i+1] != "conv-9" {
		t.Fatalf("resume argv %v", inv.Args)
	}
}

func TestAgyParse(t *testing.T) {
	a := NewAgy(Base{}, "")
	log := `{"event":"init","conversation_id":"c-1","init":{"model":"m"}}
{"event":"step_update","step_update":{"conversation_id":"c-1","step_index":1,"state":"ACTIVE","step_type":"agent_response","text_delta":"Hel"}}
{"event":"step_update","step_update":{"conversation_id":"c-1","step_index":1,"state":"DONE","step_type":"agent_response","text_delta":"lo"}}
{"event":"result","result":{"conversation_id":"c-1","status":"SUCCESS","response":"Hello","duration_seconds":2.5,"num_turns":1,"usage":{"total_tokens":99}}}
`
	res := a.ParseResult(strings.NewReader(log))
	if !res.Success || res.SessionID != "c-1" || res.Summary != "Hello" || *res.DurationMS != 2500 || res.Usage["total_tokens"] != 99.0 || res.CostUSD != nil {
		t.Fatalf("got %+v", res)
	}
	early := a.ParseResult(strings.NewReader(`{"event":"init","conversation_id":"c-2"}`))
	if early.Found || early.SessionID != "c-2" {
		t.Fatalf("got %+v", early)
	}
	if a.Observe([]byte(`{"event":"init","conversation_id":"c-3"}`)).SessionID != "c-3" {
		t.Fatal("observe did not capture conversation id")
	}
	var out bytes.Buffer
	_ = a.Tail(strings.NewReader(log), &out, 10)
	if !strings.Contains(out.String(), "[assistant] Hello") || !strings.Contains(out.String(), "[result] SUCCESS") {
		t.Fatalf("tail:\n%s", out.String())
	}
}

func TestTrustWorkspaces(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "settings.json")
	if err := os.WriteFile(path, []byte(`{"theme":"dark","trustedWorkspaces":["/a"]}`), 0o640); err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			if err := TrustWorkspaces(path, []string{"/w/" + string(rune('a'+i)), "/a"}); err != nil {
				t.Error(err)
			}
		}(i)
	}
	wg.Wait()
	data, _ := os.ReadFile(path)
	var got struct {
		Theme   string   `json:"theme"`
		Trusted []string `json:"trustedWorkspaces"`
	}
	if err := json.Unmarshal(data, &got); err != nil {
		t.Fatal(err)
	}
	if got.Theme != "dark" || len(got.Trusted) != 9 {
		t.Fatalf("settings %s", data)
	}
	if st, _ := os.Stat(path); st.Mode().Perm() != 0o640 {
		t.Fatalf("mode changed to %o", st.Mode().Perm())
	}
	before, _ := os.ReadFile(path)
	if err := TrustWorkspaces(path, []string{"/a"}); err != nil {
		t.Fatal(err)
	}
	if after, _ := os.ReadFile(path); !bytes.Equal(before, after) {
		t.Fatal("idempotent call rewrote the file")
	}

	fresh := filepath.Join(dir, "new", "settings.json")
	if err := TrustWorkspaces(fresh, []string{"/x"}); err != nil {
		t.Fatal(err)
	}
	if st, _ := os.Stat(fresh); st.Mode().Perm() != 0o600 {
		t.Fatalf("new file mode %o", st.Mode().Perm())
	}
}

func TestAgyPrepareTrustsWorkdir(t *testing.T) {
	settings := filepath.Join(t.TempDir(), "settings.json")
	work := t.TempDir()
	if err := NewAgy(Base{}, settings).Prepare(context.Background(), Request{Workdir: work}); err != nil {
		t.Fatal(err)
	}
	data, _ := os.ReadFile(settings)
	if !strings.Contains(string(data), work) {
		t.Fatalf("workdir not trusted: %s", data)
	}
}

func TestCodex(t *testing.T) {
	c := NewCodex(Base{})
	if err := c.Validate(&Request{BudgetUSD: ptr(1.0)}); err == nil {
		t.Fatal("budget accepted")
	}
	if err := c.Validate(&Request{Effort: "max"}); err == nil {
		t.Fatal("unsupported effort accepted")
	}
	r := Request{Workdir: "/w", Model: "m", Effort: "high", PromptFile: promptFile(t, "task")}
	inv, err := c.Command(r)
	if err != nil {
		t.Fatal(err)
	}
	argv := strings.Join(inv.Args, " ")
	if !strings.HasPrefix(argv, "codex exec --json") || !strings.Contains(argv, "model_reasoning_effort=high") ||
		!strings.HasSuffix(argv, " -") || inv.Stdin != "task" {
		t.Fatalf("argv %q", argv)
	}
	r.Resume, r.SessionID = true, "th-1"
	inv, _ = c.Command(r)
	if !strings.HasSuffix(strings.Join(inv.Args, " "), "resume th-1 -") {
		t.Fatalf("resume argv %v", inv.Args)
	}
	log := `{"type":"thread.started","thread_id":"th-1"}
{"type":"item.completed","item":{"type":"agent_message","text":"Finished"}}
{"type":"turn.completed","usage":{"input_tokens":5,"output_tokens":7}}
`
	res := c.ParseResult(strings.NewReader(log))
	if !res.Success || res.SessionID != "th-1" || res.Summary != "Finished" || res.Usage["output_tokens"] != 7.0 {
		t.Fatalf("got %+v", res)
	}
	res = c.ParseResult(strings.NewReader(`{"type":"turn.failed","error":{"message":"quota"}}`))
	if res.Success || res.Error != "quota" {
		t.Fatalf("got %+v", res)
	}
}

func TestGemini(t *testing.T) {
	g := NewGemini(Base{})
	if g.Validate(&Request{Effort: "high"}) == nil || g.Validate(&Request{BudgetUSD: ptr(1.0)}) == nil {
		t.Fatal("unsupported options accepted")
	}
	r := Request{Model: "pro", PromptFile: promptFile(t, "task")}
	inv, err := g.Command(r)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(inv.Args, "--approval-mode=yolo") || inv.Stdin != "task" {
		t.Fatalf("argv %v", inv.Args)
	}
	log := `{"type":"init","session_id":"g-1","model":"pro"}
{"type":"message","role":"assistant","content":"Hi ","delta":true}
{"type":"message","role":"assistant","content":"there","delta":true}
{"type":"result","status":"success","stats":{"total_tokens":12,"duration_ms":900}}
`
	res := g.ParseResult(strings.NewReader(log))
	if !res.Success || res.SessionID != "g-1" || res.Summary != "Hi there" || *res.DurationMS != 900 {
		t.Fatalf("got %+v", res)
	}
	r.Resume, r.SessionID = true, "g-1"
	inv, _ = g.Command(r)
	if i := slices.Index(inv.Args, "--resume"); i < 0 || inv.Args[i+1] != "g-1" {
		t.Fatalf("resume argv %v", inv.Args)
	}
}

func TestRegistry(t *testing.T) {
	cfg := config.RunnerDefaults()
	cfg.ConfigDir = t.TempDir()
	reg := NewRegistry(cfg)
	if got := reg.BuiltinNames(); !slices.Equal(got, []string{"agy", "claude", "codex", "gemini"}) {
		t.Fatalf("builtins %v", got)
	}
	if _, err := reg.Get("nope"); err == nil || !strings.Contains(err.Error(), "unknown engine") {
		t.Fatalf("unknown: %v", err)
	}
	if _, err := reg.Get("../x"); err == nil {
		t.Fatal("path traversal accepted")
	}
}

func TestAgyTrustWorkspacesFollowsSymlink(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "real", "settings.json")
	if err := os.MkdirAll(filepath.Dir(target), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(target, []byte(`{"theme":"dark"}`), 0o640); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(dir, "settings.json")
	if err := os.Symlink(filepath.Join("real", "settings.json"), link); err != nil {
		t.Fatal(err)
	}
	if err := TrustWorkspaces(link, []string{"/w"}); err != nil {
		t.Fatal(err)
	}
	if st, err := os.Lstat(link); err != nil || st.Mode()&os.ModeSymlink == 0 {
		t.Fatalf("symlink replaced: %v", err)
	}
	data, _ := os.ReadFile(target)
	if !strings.Contains(string(data), `"/w"`) || !strings.Contains(string(data), "dark") {
		t.Fatalf("target not updated: %s", data)
	}
	if st, _ := os.Stat(target); st.Mode().Perm() != 0o640 {
		t.Fatalf("mode %o", st.Mode().Perm())
	}
}

func TestAgyCommandWithoutModel(t *testing.T) {
	a := NewAgy(Base{}, "")
	r := Request{PromptFile: promptFile(t, "x")}
	if err := a.Validate(&r); err != nil {
		t.Fatal(err)
	}
	inv, err := a.Command(r)
	if err != nil {
		t.Fatal(err)
	}
	if slices.Contains(inv.Args, "--model") {
		t.Fatalf("--model passed without a model: %v", inv.Args)
	}
	if i := slices.Index(inv.Args, "--effort"); i < 0 || inv.Args[i+1] != "medium" {
		t.Fatalf("default effort not medium: %v", inv.Args)
	}
}
