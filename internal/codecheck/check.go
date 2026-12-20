// Package codecheck verifies, read-only, that a code job handed off its work:
// committed on a named branch, pushed, and covered by a matching pull request.
package codecheck

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"regexp"
	"strings"
	"syscall"
	"time"

	"github.com/xanderwasserman/agent-jobs/internal/job"
)

// Options configures a check.
type Options struct {
	Dir        string
	Branch     string
	Repo       string
	AllowDirty bool
	NoPRCheck  bool
}

// Checker runs code handoff checks.
type Checker struct {
	Forge          Forge
	Remote         string
	LookupAttempts int
	LookupDelay    time.Duration
	// Timeout bounds the whole check, including git, gh and forge hook
	// calls. Zero means no limit.
	Timeout time.Duration
	Now     func() time.Time
}

// New returns a checker using gh, or the forge hook when hookPath is set.
func New(hookPath string, attempts int, delay, timeout time.Duration) *Checker {
	var f Forge = GitHub{}
	if hookPath != "" {
		f = Hook{Path: hookPath}
	}
	return &Checker{Forge: f, Remote: "origin", LookupAttempts: attempts, LookupDelay: delay, Timeout: timeout, Now: time.Now}
}

// waitDelay bounds how long a killed command may keep its output pipes open.
const waitDelay = 2 * time.Second

// command returns a command that runs in its own process group, which is
// killed as a whole when ctx ends, so helpers such as ssh or credential
// programs cannot keep a check alive.
func command(ctx context.Context, name string, args ...string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }
	cmd.WaitDelay = waitDelay
	return cmd
}

type gitRunner struct{ dir string }

func (g gitRunner) run(ctx context.Context, args ...string) (string, error) {
	cmd := command(ctx, "git", append([]string{"-C", g.dir}, args...)...)
	env := append(os.Environ(), "GIT_TERMINAL_PROMPT=0", "GCM_INTERACTIVE=never", "LC_ALL=C")
	if os.Getenv("GIT_SSH_COMMAND") == "" {
		env = append(env, "GIT_SSH_COMMAND=ssh -o BatchMode=yes -o ConnectTimeout=20")
	}
	cmd.Env = env
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Run(); err != nil {
		return stdout.String(), fmt.Errorf("%s", firstLine(stderr.String(), err))
	}
	return strings.TrimRight(stdout.String(), "\n"), nil
}

// Check runs the verification and always returns a verdict. A check that
// exceeds Timeout fails with a reason saying so.
func (c *Checker) Check(ctx context.Context, o Options) job.CodeCheck {
	v := job.CodeCheck{Dir: o.Dir, CheckedAt: c.now()}
	if c.Timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, c.Timeout)
		defer cancel()
	}
	reason := c.check(ctx, o, &v)
	if errors.Is(ctx.Err(), context.DeadlineExceeded) {
		v.OK, v.Reason = false, fmt.Sprintf("code check timed out after %s (%s)", c.Timeout, reason)
		return v
	}
	if reason != "" {
		v.OK, v.Reason = false, reason
		return v
	}
	v.OK = true
	v.Reason = "ok"
	return v
}

func (c *Checker) now() time.Time {
	if c.Now != nil {
		return c.Now().UTC()
	}
	return time.Now().UTC()
}

func (c *Checker) check(ctx context.Context, o Options, v *job.CodeCheck) string {
	if st, err := os.Stat(o.Dir); err != nil || !st.IsDir() {
		return fmt.Sprintf("workdir %s does not exist", o.Dir)
	}
	g := gitRunner{dir: o.Dir}
	if out, err := g.run(ctx, "rev-parse", "--is-inside-work-tree"); err != nil || out != "true" {
		return fmt.Sprintf("%s is not a git repository", o.Dir)
	}
	head, err := g.run(ctx, "rev-parse", "--verify", "-q", "HEAD^{commit}")
	if err != nil || head == "" {
		return "repository has no commits"
	}
	v.HeadSHA = head
	branch, err := g.run(ctx, "symbolic-ref", "-q", "--short", "HEAD")
	if err != nil || branch == "" {
		return "detached HEAD: no branch checked out, commits would be lost"
	}
	v.Branch = branch
	if o.Branch != "" && o.Branch != branch {
		return fmt.Sprintf("on branch '%s', expected branch '%s'", branch, o.Branch)
	}

	if !o.AllowDirty {
		status, err := g.run(ctx, "status", "--porcelain", "--untracked-files=all")
		if err != nil {
			return fmt.Sprintf("could not read working tree status (%v)", err)
		}
		if n := countLines(status); n > 0 {
			return fmt.Sprintf("uncommitted changes left in the working tree (%d paths)", n)
		}
	}

	remote := c.remoteFor(ctx, g, branch)
	remoteURL, _ := g.run(ctx, "remote", "get-url", remote)
	if reason := c.checkPushed(ctx, g, remote, branch, head, v); reason != "" {
		return reason
	}
	if o.NoPRCheck {
		return ""
	}
	v.PRChecked = true
	repo := o.Repo
	if repo == "" {
		repo = RepoFromURL(remoteURL)
	}
	v.Repo = repo
	return c.checkPR(ctx, Query{Dir: o.Dir, Repo: repo, Branch: branch, RemoteURL: remoteURL}, head, defaultBranch(ctx, g, remote), v)
}

func (c *Checker) remoteFor(ctx context.Context, g gitRunner, branch string) string {
	if r, err := g.run(ctx, "config", "--get", "branch."+branch+".remote"); err == nil && r != "" && r != "." {
		return r
	}
	if c.Remote != "" {
		return c.Remote
	}
	return "origin"
}

func (c *Checker) checkPushed(ctx context.Context, g gitRunner, remote, branch, head string, v *job.CodeCheck) string {
	out, err := g.run(ctx, "ls-remote", "--heads", remote, "refs/heads/"+branch)
	if err != nil {
		return fmt.Sprintf("could not reach remote '%s' (%v)", remote, err)
	}
	remoteSHA := ""
	for _, line := range strings.Split(out, "\n") {
		f := strings.Fields(line)
		if len(f) == 2 && f[1] == "refs/heads/"+branch {
			remoteSHA = f[0]
		}
	}
	if remoteSHA == "" {
		return fmt.Sprintf("branch '%s' not pushed to %s", branch, remote)
	}
	v.RemoteSHA = remoteSHA
	if remoteSHA == head {
		return ""
	}
	short := func(s string) string { return s[:min(len(s), 12)] }
	known := false
	if _, err := g.run(ctx, "cat-file", "-e", remoteSHA+"^{commit}"); err == nil {
		known = true
	}
	if known {
		if _, err := g.run(ctx, "merge-base", "--is-ancestor", remoteSHA, head); err == nil {
			n, _ := g.run(ctx, "rev-list", "--count", remoteSHA+".."+head)
			return fmt.Sprintf("unpushed commits: %s local commit(s) on '%s' not on %s (local %s, remote %s)",
				strings.TrimSpace(n), branch, remote, short(head), short(remoteSHA))
		}
		if _, err := g.run(ctx, "merge-base", "--is-ancestor", head, remoteSHA); err == nil {
			return fmt.Sprintf("diverged: local '%s' is behind %s/%s (local %s, remote %s)",
				branch, remote, branch, short(head), short(remoteSHA))
		}
	}
	return fmt.Sprintf("diverged: local '%s' and %s/%s have different histories (local %s, remote %s)",
		branch, remote, branch, short(head), short(remoteSHA))
}

func (c *Checker) checkPR(ctx context.Context, q Query, head, defBranch string, v *job.CodeCheck) string {
	attempts := max(c.LookupAttempts, 1)
	var reason string
	for i := 0; i < attempts; i++ {
		if i > 0 && c.LookupDelay > 0 {
			select {
			case <-ctx.Done():
				return fmt.Sprintf("could not verify PR (%v)", ctx.Err())
			case <-time.After(c.LookupDelay):
			}
		}
		var retry bool
		reason, retry = c.lookupOnce(ctx, q, head, defBranch, v)
		if !retry {
			return reason
		}
	}
	return reason
}

func (c *Checker) lookupOnce(ctx context.Context, q Query, head, defBranch string, v *job.CodeCheck) (string, bool) {
	pr, err := c.Forge.FindPR(ctx, q)
	if err != nil {
		return fmt.Sprintf("could not verify PR (%v)", err), true
	}
	if pr == nil {
		if defBranch != "" && q.Branch == defBranch {
			return fmt.Sprintf("no PR for branch '%s' (it is the default branch; push the work to a feature branch and open a PR)", q.Branch), true
		}
		return fmt.Sprintf("no PR for branch '%s'", q.Branch), true
	}
	v.PRNumber, v.PRURL, v.PRState, v.PRDraft = pr.Number, pr.URL, pr.State, pr.Draft
	switch pr.State {
	case "OPEN", "MERGED":
	case "CLOSED":
		return fmt.Sprintf("PR #%d is CLOSED, not open", pr.Number), true
	default:
		return fmt.Sprintf("PR #%d has unexpected state %q", pr.Number, pr.State), false
	}
	if pr.HeadSHA != head {
		return fmt.Sprintf("PR head mismatch: PR #%d head %s, pushed tip %s", pr.Number, pr.HeadSHA, head), true
	}
	return "", false
}

func defaultBranch(ctx context.Context, g gitRunner, remote string) string {
	out, err := g.run(ctx, "symbolic-ref", "-q", "--short", "refs/remotes/"+remote+"/HEAD")
	if err != nil {
		return ""
	}
	return strings.TrimPrefix(out, remote+"/")
}

func countLines(s string) int {
	n := 0
	for _, l := range strings.Split(s, "\n") {
		if strings.TrimSpace(l) != "" {
			n++
		}
	}
	return n
}

var githubURL = regexp.MustCompile(`github\.com[:/]+([^/]+)/([^/]+?)(\.git)?/?$`)

// RepoFromURL extracts OWNER/NAME from a GitHub remote URL, or "".
func RepoFromURL(u string) string {
	m := githubURL.FindStringSubmatch(strings.TrimSpace(u))
	if m == nil {
		return ""
	}
	return m[1] + "/" + m[2]
}

// Summary returns the result_summary header line for a verdict.
func Summary(v job.CodeCheck) string {
	if !v.OK {
		return fmt.Sprintf("CODE JOB NOT COMPLETE (marked failed, exit %d): %s", job.ExitCodeCheckFailed, v.Reason)
	}
	if !v.PRChecked {
		return fmt.Sprintf("CODE JOB COMPLETE: pushed head %s on branch %s (PR check skipped)", v.HeadSHA, v.Branch)
	}
	state := v.PRState
	if v.PRDraft {
		state += ", draft"
	}
	return fmt.Sprintf("CODE JOB COMPLETE: PR %s (%s) head %s on branch %s", v.PRURL, state, v.HeadSHA, v.Branch)
}
