package webhook

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/xanderwasserman/agent-jobs/internal/job"
)

func TestValidateURL(t *testing.T) {
	for _, ok := range []string{"https://hooks.example.test/x?y=1", "http://127.0.0.1:8080/hook"} {
		if err := ValidateURL(ok); err != nil {
			t.Errorf("ValidateURL(%q) = %v", ok, err)
		}
	}
	for _, bad := range []string{"", "ftp://example.test", "https://exa mple.test", "https://example.test/\n", "/relative", "https://"} {
		if err := ValidateURL(bad); err == nil {
			t.Errorf("ValidateURL(%q) accepted", bad)
		}
	}
}

func TestValidateHeaderAndScheme(t *testing.T) {
	if ValidateHeader("X-Hook-Token") != nil || ValidateHeader("Bad Header") == nil || ValidateHeader("") == nil ||
		ValidateHeader("X:Y") == nil {
		t.Fatal("header validation wrong")
	}
	if ValidateScheme("") != nil || ValidateScheme("Token") != nil || ValidateScheme("a b") == nil {
		t.Fatal("scheme validation wrong")
	}
}

func TestNormalizeKey(t *testing.T) {
	if k, err := NormalizeKey([]byte("s3cret\n")); err != nil || string(k) != "s3cret" {
		t.Fatalf("got %q %v", k, err)
	}
	for _, bad := range []string{"", "\n", "  \n", "a\nb\n", "a\tb", "a\x00b", "a\x1bb", "a\x7fb"} {
		if _, err := NormalizeKey([]byte(bad)); err == nil {
			t.Errorf("NormalizeKey(%q) accepted", bad)
		}
	}
}

type recorder struct {
	mu      sync.Mutex
	headers []http.Header
	bodies  [][]byte
	codes   []int
}

func (r *recorder) handler(w http.ResponseWriter, req *http.Request) {
	body, _ := io.ReadAll(req.Body)
	r.mu.Lock()
	defer r.mu.Unlock()
	r.headers = append(r.headers, req.Header.Clone())
	r.bodies = append(r.bodies, body)
	code := http.StatusOK
	if len(r.codes) > 0 {
		code, r.codes = r.codes[0], r.codes[1:]
	}
	w.WriteHeader(code)
}

func TestSendHeaders(t *testing.T) {
	cases := []struct {
		header, scheme, wantHeader, wantValue string
	}{
		{"", "Bearer", "Authorization", "Bearer k3y"},
		{"X-Hook-Key", "Token", "X-Hook-Key", "Token k3y"},
		{"X-Hook-Key", "", "X-Hook-Key", "k3y"},
	}
	for _, tc := range cases {
		rec := &recorder{}
		srv := httptest.NewServer(http.HandlerFunc(rec.handler))
		j := &job.Job{ID: "j1", Status: job.Succeeded, Kind: job.KindWriting}
		n := Sender{Attempts: 1}.Send(context.Background(), job.Webhook{URL: srv.URL, AuthHeader: tc.header, AuthScheme: tc.scheme},
			[]byte("k3y"), BuildPayload(EventFinished, j, ""))
		srv.Close()
		if !n.Delivered || n.Attempts != 1 {
			t.Fatalf("notification %+v", n)
		}
		if got := rec.headers[0].Get(tc.wantHeader); got != tc.wantValue {
			t.Errorf("%s = %q, want %q", tc.wantHeader, got, tc.wantValue)
		}
		if rec.headers[0].Get("Content-Type") != "application/json" {
			t.Error("missing content type")
		}
	}
}

func TestSendRetriesAndRecordsFailure(t *testing.T) {
	rec := &recorder{codes: []int{500, 502, 200}}
	srv := httptest.NewServer(http.HandlerFunc(rec.handler))
	defer srv.Close()
	j := &job.Job{ID: "j1"}
	n := Sender{Attempts: 4}.Send(context.Background(), job.Webhook{URL: srv.URL}, nil, BuildPayload(EventFinished, j, ""))
	if !n.Delivered || n.Attempts != 3 || n.StatusCode != 200 {
		t.Fatalf("got %+v", n)
	}
	if rec.headers[0].Get("Authorization") != "" {
		t.Fatal("auth header sent without a key")
	}

	rec2 := &recorder{codes: []int{500, 500}}
	srv2 := httptest.NewServer(http.HandlerFunc(rec2.handler))
	defer srv2.Close()
	n = Sender{Attempts: 2}.Send(context.Background(), job.Webhook{URL: srv2.URL}, []byte("k3y"), BuildPayload(EventFinished, j, ""))
	if n.Delivered || n.Attempts != 2 || n.Error != "HTTP 500" {
		t.Fatalf("got %+v", n)
	}
}

func TestSendRetriesUnlessOK(t *testing.T) {
	rec := &recorder{codes: []int{204, 401, 200}}
	srv := httptest.NewServer(http.HandlerFunc(rec.handler))
	defer srv.Close()
	n := Sender{Attempts: 4}.Send(context.Background(), job.Webhook{URL: srv.URL}, []byte("k"), BuildPayload(EventFinished, &job.Job{ID: "j"}, ""))
	if !n.Delivered || n.Attempts != 3 || n.StatusCode != 200 {
		t.Fatalf("got %+v", n)
	}

	rec2 := &recorder{codes: []int{404, 404}}
	srv2 := httptest.NewServer(http.HandlerFunc(rec2.handler))
	defer srv2.Close()
	n = Sender{Attempts: 2}.Send(context.Background(), job.Webhook{URL: srv2.URL}, []byte("k"), BuildPayload(EventFinished, &job.Job{ID: "j"}, ""))
	if n.Delivered || n.Attempts != 2 || n.Error != "HTTP 404" {
		t.Fatalf("got %+v", n)
	}
}

func TestSendErrorDoesNotLeakKey(t *testing.T) {
	n := Sender{Attempts: 1}.Send(context.Background(), job.Webhook{URL: "http://127.0.0.1:1/hook"}, []byte("topsecret"),
		BuildPayload(EventFinished, &job.Job{ID: "j"}, ""))
	if n.Delivered || n.Error == "" || strings.Contains(n.Error, "topsecret") {
		t.Fatalf("got %+v", n)
	}
}

func TestPayloadFieldsAlwaysPresent(t *testing.T) {
	data, err := json.Marshal(BuildPayload(EventStalled, &job.Job{ID: "j1", Status: job.Running, Kind: job.KindCode, Attempt: 1}, ""))
	if err != nil {
		t.Fatal(err)
	}
	var m map[string]any
	if err := json.Unmarshal(data, &m); err != nil {
		t.Fatal(err)
	}
	fields := []string{"event", "job_id", "status", "exit_code", "workdir", "engine", "model", "effort", "attempt",
		"session_id", "log_path", "result_summary", "pr_url", "head_sha", "pr_state", "note", "duration_ms", "cost_usd",
		"usage", "kind", "code_check", "caller", "caller_id", "num_turns", "started_at", "finished_at", "resume", "resume_client", "host"}
	for _, f := range fields {
		if _, ok := m[f]; !ok {
			t.Errorf("payload lacks %q", f)
		}
	}
	if m["event"] != EventStalled || m["exit_code"] != nil || m["host"] != nil || m["resume"] != "agent-jobs resume j1 [--prompt-file FILE]" ||
		m["resume_client"] != "agent-jobs client resume j1 [--prompt-file FILE]" {
		t.Errorf("unexpected payload %s", data)
	}
}
