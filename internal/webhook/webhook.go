// Package webhook validates webhook settings and delivers job notifications.
package webhook

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"
	"unicode"

	"github.com/xanderwasserman/agent-jobs/internal/job"
)

// Events.
const (
	EventFinished = "job.finished"
	EventStalled  = "job.stalled"
)

// Defaults for auth header settings.
const (
	DefaultHeader = "Authorization"
	DefaultScheme = "Bearer"
)

// DefaultTimeout bounds one delivery attempt when no client is configured.
const DefaultTimeout = 15 * time.Second

var headerName = regexp.MustCompile(`^[A-Za-z0-9!#$%&'*+.^_` + "`" + `|~-]+$`)

// ValidateURL accepts absolute http and https URLs without whitespace or
// control characters.
func ValidateURL(raw string) error {
	if raw == "" {
		return errors.New("webhook URL is empty")
	}
	for _, r := range raw {
		if unicode.IsSpace(r) || unicode.IsControl(r) {
			return errors.New("webhook URL must not contain whitespace or control characters")
		}
	}
	u, err := url.Parse(raw)
	if err != nil {
		return fmt.Errorf("invalid webhook URL: %v", err)
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return errors.New("webhook URL must use http or https")
	}
	if u.Host == "" {
		return errors.New("webhook URL has no host")
	}
	return nil
}

// ValidateHeader checks an HTTP header name.
func ValidateHeader(name string) error {
	if !headerName.MatchString(name) {
		return fmt.Errorf("invalid webhook auth header name %q", name)
	}
	return nil
}

// ValidateScheme checks an auth scheme, which may be empty.
func ValidateScheme(s string) error {
	if s != "" && !headerName.MatchString(s) {
		return fmt.Errorf("invalid webhook auth scheme %q", s)
	}
	return nil
}

// NormalizeKey trims a trailing newline from a key read from stdin and
// rejects empty or multi-line keys and keys holding control characters.
func NormalizeKey(raw []byte) ([]byte, error) {
	key := bytes.TrimRight(raw, "\r\n")
	if len(bytes.TrimSpace(key)) == 0 {
		return nil, errors.New("webhook key on stdin is empty")
	}
	if bytes.ContainsAny(key, "\r\n") {
		return nil, errors.New("webhook key must be a single line")
	}
	if bytes.ContainsFunc(key, func(r rune) bool { return r < 0x20 || r == 0x7f }) {
		return nil, errors.New("webhook key must not contain control characters")
	}
	return key, nil
}

// Payload is the JSON body sent to the webhook.
type Payload struct {
	Event         string         `json:"event"`
	JobID         string         `json:"job_id"`
	Status        job.Status     `json:"status"`
	ExitCode      *int           `json:"exit_code"`
	Workdir       string         `json:"workdir"`
	Engine        string         `json:"engine"`
	Model         *string        `json:"model"`
	Effort        *string        `json:"effort"`
	Attempt       int            `json:"attempt"`
	SessionID     *string        `json:"session_id"`
	LogPath       *string        `json:"log_path"`
	ResultSummary *string        `json:"result_summary"`
	PRURL         *string        `json:"pr_url"`
	HeadSHA       *string        `json:"head_sha"`
	PRState       *string        `json:"pr_state"`
	Note          *string        `json:"note"`
	DurationMS    *int64         `json:"duration_ms"`
	CostUSD       *float64       `json:"cost_usd"`
	Usage         map[string]any `json:"usage"`
	Kind          string         `json:"kind"`
	CodeCheck     *job.CodeCheck `json:"code_check"`
	Caller        *string        `json:"caller"`
	CallerID      *string        `json:"caller_id"`
	NumTurns      *int           `json:"num_turns"`
	StartedAt     *time.Time     `json:"started_at"`
	FinishedAt    *time.Time     `json:"finished_at"`
	Resume        string         `json:"resume"`
	ResumeClient  string         `json:"resume_client"`
	Host          *string        `json:"host"`
}

func strPtr(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}

// BuildPayload renders a job as a webhook payload.
func BuildPayload(event string, j *job.Job, hostLabel string) Payload {
	p := Payload{
		Event: event, JobID: j.ID, Status: j.Status, ExitCode: j.ExitCode, Workdir: j.Workdir,
		Engine: j.Engine, Model: strPtr(j.Model), Effort: strPtr(j.Effort), Attempt: j.Attempt,
		SessionID: strPtr(j.SessionID), LogPath: strPtr(j.LogPath), ResultSummary: strPtr(j.ResultSummary),
		Note: strPtr(j.Note), DurationMS: j.DurationMS, CostUSD: j.CostUSD, Usage: j.Usage, Kind: j.Kind,
		CodeCheck: j.CodeCheck, Caller: strPtr(j.Caller), CallerID: strPtr(j.CallerID), NumTurns: j.NumTurns,
		StartedAt: j.StartedAt, FinishedAt: j.FinishedAt, Resume: j.ResumeHint(), ResumeClient: j.ClientResumeHint(),
		Host: strPtr(hostLabel),
	}
	if c := j.CodeCheck; c != nil {
		p.PRURL, p.HeadSHA, p.PRState = strPtr(c.PRURL), strPtr(c.HeadSHA), strPtr(c.PRState)
	}
	return p
}

// Sender delivers payloads with retries.
type Sender struct {
	Client   *http.Client
	Attempts int
	Backoff  time.Duration
}

// Send posts payload to the configured webhook and returns the outcome. Only
// HTTP 200 counts as delivered; any other response or a transport error is
// retried. The key is placed in a request header in memory only and never in
// any error.
func (s Sender) Send(ctx context.Context, w job.Webhook, key []byte, payload Payload) job.Notification {
	n := job.Notification{Event: payload.Event, At: time.Now().UTC()}
	body, err := json.Marshal(payload)
	if err != nil {
		n.Error = err.Error()
		return n
	}
	client := s.Client
	if client == nil {
		client = &http.Client{Timeout: DefaultTimeout}
	}
	attempts := max(s.Attempts, 1)
	backoff := s.Backoff
	for i := 1; i <= attempts; i++ {
		n.Attempts = i
		code, err := s.post(ctx, client, w, key, body)
		n.StatusCode = code
		if err == nil && code == http.StatusOK {
			n.Delivered, n.Error = true, ""
			return n
		}
		if err != nil {
			n.Error = err.Error()
		} else {
			n.Error = fmt.Sprintf("HTTP %d", code)
		}
		if i < attempts {
			select {
			case <-ctx.Done():
				n.Error = ctx.Err().Error()
				return n
			case <-time.After(backoff):
			}
			backoff *= 2
		}
	}
	return n
}

func (s Sender) post(ctx context.Context, client *http.Client, w job.Webhook, key, body []byte) (int, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, w.URL, bytes.NewReader(body))
	if err != nil {
		return 0, errors.New("could not build request")
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", "agent-jobs")
	if len(key) > 0 {
		header := w.AuthHeader
		if header == "" {
			header = DefaultHeader
		}
		value := string(key)
		if w.AuthScheme != "" {
			value = w.AuthScheme + " " + value
		}
		req.Header.Set(header, value)
	}
	resp, err := client.Do(req)
	if err != nil {
		return 0, sanitize(err, key)
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64*1024))
	return resp.StatusCode, nil
}

func sanitize(err error, key []byte) error {
	msg := err.Error()
	if len(key) > 0 {
		msg = strings.ReplaceAll(msg, string(key), "[redacted]")
	}
	return errors.New(msg)
}
