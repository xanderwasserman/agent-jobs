package codecheck

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"strings"
)

// PR is a pull request as reported by a forge.
type PR struct {
	Number  int    `json:"number"`
	URL     string `json:"url"`
	State   string `json:"state"`
	Draft   bool   `json:"draft"`
	HeadSHA string `json:"head_sha"`
}

// Query identifies the branch whose pull request is wanted.
type Query struct {
	Dir       string
	Repo      string
	Branch    string
	RemoteURL string
}

// Forge finds pull requests for a branch. FindPR returns nil, nil when no
// pull request exists.
type Forge interface {
	Name() string
	FindPR(ctx context.Context, q Query) (*PR, error)
}

// GitHub queries pull requests through the gh CLI.
type GitHub struct {
	Bin string
}

// Name implements Forge.
func (g GitHub) Name() string { return "gh" }

// FindPR implements Forge. When several pull requests share the head branch,
// an open one is preferred, then a merged one, then the most recent closed one.
func (g GitHub) FindPR(ctx context.Context, q Query) (*PR, error) {
	bin := g.Bin
	if bin == "" {
		bin = "gh"
	}
	args := []string{"pr", "list", "--head", q.Branch, "--state", "all", "--limit", "30",
		"--json", "number,url,state,isDraft,headRefOid,headRefName"}
	if q.Repo != "" {
		args = append(args, "--repo", q.Repo)
	}
	cmd := exec.CommandContext(ctx, bin, args...)
	cmd.Dir = q.Dir
	cmd.Env = append(os.Environ(), "GH_PROMPT_DISABLED=1", "GIT_TERMINAL_PROMPT=0", "NO_COLOR=1")
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Run(); err != nil {
		return nil, fmt.Errorf("gh: %s", firstLine(stderr.String(), err))
	}
	var prs []struct {
		Number      int    `json:"number"`
		URL         string `json:"url"`
		State       string `json:"state"`
		IsDraft     bool   `json:"isDraft"`
		HeadRefOid  string `json:"headRefOid"`
		HeadRefName string `json:"headRefName"`
	}
	if err := json.Unmarshal(stdout.Bytes(), &prs); err != nil {
		return nil, fmt.Errorf("gh: unexpected output: %v", err)
	}
	var best *PR
	rank := func(state string) int {
		switch state {
		case "OPEN":
			return 3
		case "MERGED":
			return 2
		default:
			return 1
		}
	}
	for _, p := range prs {
		if p.HeadRefName != "" && p.HeadRefName != q.Branch {
			continue
		}
		cand := &PR{Number: p.Number, URL: p.URL, State: strings.ToUpper(p.State), Draft: p.IsDraft, HeadSHA: p.HeadRefOid}
		if best == nil || rank(cand.State) > rank(best.State) ||
			rank(cand.State) == rank(best.State) && cand.Number > best.Number {
			best = cand
		}
	}
	return best, nil
}

// Hook delegates the lookup to a user-provided executable, which lets any
// forge be supported. The executable receives AGENT_JOBS_REPO,
// AGENT_JOBS_BRANCH, AGENT_JOBS_DIR and AGENT_JOBS_REMOTE_URL, runs in the
// checkout, and prints {"found": false} or
// {"found": true, "number": N, "url": "...", "state": "OPEN|MERGED|CLOSED",
// "draft": false, "head_sha": "..."}. A non-zero exit is a lookup error.
type Hook struct {
	Path string
}

// Name implements Forge.
func (h Hook) Name() string { return "forge hook" }

// FindPR implements Forge.
func (h Hook) FindPR(ctx context.Context, q Query) (*PR, error) {
	cmd := exec.CommandContext(ctx, h.Path)
	cmd.Dir = q.Dir
	cmd.Env = append(os.Environ(),
		"AGENT_JOBS_REPO="+q.Repo, "AGENT_JOBS_BRANCH="+q.Branch,
		"AGENT_JOBS_DIR="+q.Dir, "AGENT_JOBS_REMOTE_URL="+q.RemoteURL)
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Run(); err != nil {
		return nil, fmt.Errorf("forge hook: %s", firstLine(stderr.String(), err))
	}
	var reply struct {
		Found bool `json:"found"`
		PR
	}
	if err := json.Unmarshal(stdout.Bytes(), &reply); err != nil {
		return nil, fmt.Errorf("forge hook: invalid JSON: %v", err)
	}
	if !reply.Found {
		return nil, nil
	}
	reply.State = strings.ToUpper(reply.State)
	return &reply.PR, nil
}

func firstLine(s string, err error) string {
	s = strings.TrimSpace(s)
	if s == "" {
		return err.Error()
	}
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		s = s[:i]
	}
	if len(s) > 300 {
		s = s[:300]
	}
	return s
}
