// Package job defines the persistent job record and its on-disk store.
package job

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"time"
)

// Status is the lifecycle state of a job.
type Status string

// Job states. Queued and Running are active; the rest are terminal.
const (
	Queued      Status = "queued"
	Running     Status = "running"
	Succeeded   Status = "succeeded"
	Failed      Status = "failed"
	Interrupted Status = "interrupted"
	OOM         Status = "oom"
	Cancelled   Status = "cancelled"
)

// Active reports whether the status is queued or running.
func (s Status) Active() bool { return s == Queued || s == Running }

// Kinds of job.
const (
	KindWriting = "writing"
	KindCode    = "code"
)

// ExitCodeCheckFailed is the exit code of a code job whose handoff check failed.
const ExitCodeCheckFailed = 3

// CodeOptions controls the code handoff check.
type CodeOptions struct {
	Branch     string `json:"branch,omitempty"`
	Repo       string `json:"repo,omitempty"`
	AllowDirty bool   `json:"allow_dirty,omitempty"`
	NoPRCheck  bool   `json:"no_pr_check,omitempty"`
}

// Webhook holds non-secret webhook settings. The key lives in webhook.key.
type Webhook struct {
	URL        string `json:"url"`
	AuthHeader string `json:"auth_header"`
	AuthScheme string `json:"auth_scheme"`
	HasKey     bool   `json:"has_key"`
}

// Notification records one webhook delivery outcome.
type Notification struct {
	Event      string    `json:"event"`
	At         time.Time `json:"at"`
	Delivered  bool      `json:"delivered"`
	Skipped    bool      `json:"skipped,omitempty"`
	Attempts   int       `json:"attempts,omitempty"`
	StatusCode int       `json:"status_code,omitempty"`
	Error      string    `json:"error,omitempty"`
}

// AttemptRecord summarises a finished attempt.
type AttemptRecord struct {
	Attempt    int        `json:"attempt"`
	Status     Status     `json:"status"`
	ExitCode   *int       `json:"exit_code"`
	StartedAt  *time.Time `json:"started_at"`
	FinishedAt *time.Time `json:"finished_at"`
	Note       string     `json:"note,omitempty"`
	LogPath    string     `json:"log_path,omitempty"`
}

// CodeCheck is the stored verdict of a code handoff check.
type CodeCheck struct {
	OK        bool      `json:"ok"`
	Reason    string    `json:"reason"`
	Dir       string    `json:"dir"`
	Branch    string    `json:"branch,omitempty"`
	HeadSHA   string    `json:"head_sha,omitempty"`
	RemoteSHA string    `json:"remote_sha,omitempty"`
	Repo      string    `json:"repo,omitempty"`
	PRNumber  int       `json:"pr_number,omitempty"`
	PRURL     string    `json:"pr_url,omitempty"`
	PRState   string    `json:"pr_state,omitempty"`
	PRDraft   bool      `json:"pr_draft,omitempty"`
	PRChecked bool      `json:"pr_checked"`
	CheckedAt time.Time `json:"checked_at"`
}

// Job is the persistent record of one background job.
type Job struct {
	ID       string   `json:"id"`
	Status   Status   `json:"status"`
	Kind     string   `json:"kind"`
	Engine   string   `json:"engine"`
	Model    string   `json:"model"`
	Effort   string   `json:"effort,omitempty"`
	Budget   *float64 `json:"budget_usd,omitempty"`
	Workdir  string   `json:"workdir"`
	Caller   string   `json:"caller,omitempty"`
	CallerID string   `json:"caller_id,omitempty"`

	Attempt    int    `json:"attempt"`
	SessionID  string `json:"session_id,omitempty"`
	PromptPath string `json:"prompt_path"`
	LogPath    string `json:"log_path"`

	Launcher        string `json:"launcher,omitempty"`
	Unit            string `json:"unit,omitempty"`
	WorkerPID       int    `json:"worker_pid,omitempty"`
	WorkerStart     uint64 `json:"worker_start,omitempty"`
	EnginePID       int    `json:"engine_pid,omitempty"`
	EngineStart     uint64 `json:"engine_start,omitempty"`
	CancelRequested bool   `json:"cancel_requested,omitempty"`

	// RequestID is the idempotency key of the start request.
	RequestID string `json:"request_id,omitempty"`
	// ResumeRequestID is the idempotency key of the latest resume request.
	ResumeRequestID string `json:"resume_request_id,omitempty"`

	CreatedAt time.Time `json:"created_at"`
	// QueuedAt is when the current attempt was queued.
	QueuedAt   time.Time  `json:"queued_at"`
	StartedAt  *time.Time `json:"started_at"`
	FinishedAt *time.Time `json:"finished_at"`
	StalledAt  *time.Time `json:"stalled_at,omitempty"`

	ExitCode      *int           `json:"exit_code"`
	ResultSummary string         `json:"result_summary,omitempty"`
	Note          string         `json:"note,omitempty"`
	CostUSD       *float64       `json:"cost_usd"`
	Usage         map[string]any `json:"usage"`
	NumTurns      *int           `json:"num_turns"`
	DurationMS    *int64         `json:"duration_ms"`

	Code      *CodeOptions `json:"code_options,omitempty"`
	CodeCheck *CodeCheck   `json:"code_check"`

	Webhook       *Webhook        `json:"webhook"`
	Notifications []Notification  `json:"notifications"`
	Attempts      []AttemptRecord `json:"attempts"`
}

// NewID returns a sortable, unique job id such as 20260102-150405-a1b2c3.
func NewID(now time.Time) string {
	var b [3]byte
	_, _ = rand.Read(b[:])
	return now.UTC().Format("20060102-150405") + "-" + hex.EncodeToString(b[:])
}

// NewUUID returns a random RFC 4122 version 4 UUID.
func NewUUID() string {
	var b [16]byte
	_, _ = rand.Read(b[:])
	b[6] = (b[6] & 0x0f) | 0x40
	b[8] = (b[8] & 0x3f) | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16])
}

// ValidID reports whether id is safe to use as a directory name.
func ValidID(id string) bool {
	if id == "" || len(id) > 64 {
		return false
	}
	for _, r := range id {
		if !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '-' || r == '_') {
			return false
		}
	}
	return true
}

// UnitName returns the systemd unit name for the job's current attempt.
func (j *Job) UnitName() string {
	return fmt.Sprintf("agent-jobs-job-%s-a%d.service", j.ID, j.Attempt)
}

// ResumeHint returns the command that continues this job when run on the runner.
func (j *Job) ResumeHint() string {
	return fmt.Sprintf("agent-jobs resume %s [--prompt-file FILE]", j.ID)
}

// ClientResumeHint returns the command that continues this job from a client
// machine through agent-jobs client.
func (j *Job) ClientResumeHint() string {
	return fmt.Sprintf("agent-jobs client resume %s [--prompt-file FILE]", j.ID)
}

// ResumeNote returns the note text that tells a caller how to continue job id,
// on the runner or from a client machine.
func ResumeNote(id string) string {
	return fmt.Sprintf("resume with: agent-jobs resume %s on the runner, or agent-jobs client resume %s from a client", id, id)
}

// MarshalIndent renders the job as indented JSON.
func (j *Job) MarshalIndent() ([]byte, error) { return json.MarshalIndent(j, "", "  ") }
