package codecheck

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func git(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-C", dir, "-c", "user.name=Test", "-c", "user.email=test@example.com",
		"-c", "commit.gpgsign=false", "-c", "init.defaultBranch=main"}, args...)...)
	cmd.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_NOSYSTEM=1")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

// newRepo creates a bare remote with one commit on main and a clone of it.
func newRepo(t *testing.T) (clone, remote string) {
	t.Helper()
	t.Setenv("GIT_CONFIG_GLOBAL", "/dev/null")
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	root := t.TempDir()
	remote = filepath.Join(root, "remote.git")
	seed := filepath.Join(root, "seed")
	clone = filepath.Join(root, "clone")
	git(t, root, "init", "-q", "--bare", "-b", "main", remote)
	git(t, root, "init", "-q", "-b", "main", seed)
	writeFile(t, seed, "README.md", "seed\n")
	git(t, seed, "add", ".")
	git(t, seed, "commit", "-q", "-m", "seed")
	git(t, seed, "push", "-q", remote, "main")
	git(t, root, "clone", "-q", remote, clone)
	return clone, remote
}

func writeFile(t *testing.T, dir, name, content string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func commitOnBranch(t *testing.T, dir, branch string, push bool) string {
	t.Helper()
	git(t, dir, "checkout", "-q", "-b", branch)
	writeFile(t, dir, "feature.txt", "work\n")
	git(t, dir, "add", ".")
	git(t, dir, "commit", "-q", "-m", "feature")
	if push {
		git(t, dir, "push", "-q", "-u", "origin", branch)
	}
	return git(t, dir, "rev-parse", "HEAD")
}

type fakeForge struct {
	prs   []*PR
	err   error
	calls int
}

func (f *fakeForge) Name() string { return "fake" }

func (f *fakeForge) FindPR(_ context.Context, _ Query) (*PR, error) {
	f.calls++
	if f.err != nil {
		return nil, f.err
	}
	if len(f.prs) == 0 {
		return nil, nil
	}
	i := min(f.calls-1, len(f.prs)-1)
	return f.prs[i], nil
}

func checker(f Forge) *Checker {
	return &Checker{Forge: f, Remote: "origin", LookupAttempts: 3}
}

func TestCheckOutcomes(t *testing.T) {
	ctx := context.Background()
	open := func(sha string) *PR {
		return &PR{Number: 7, URL: "https://example.test/pr/7", State: "OPEN", HeadSHA: sha}
	}
	cases := []struct {
		name   string
		setup  func(t *testing.T, dir string) (Options, Forge)
		ok     bool
		reason string
	}{
		{"open PR", func(t *testing.T, dir string) (Options, Forge) {
			head := commitOnBranch(t, dir, "feat", true)
			return Options{}, &fakeForge{prs: []*PR{open(head)}}
		}, true, "ok"},
		{"merged draft PR", func(t *testing.T, dir string) (Options, Forge) {
			head := commitOnBranch(t, dir, "feat", true)
			return Options{}, &fakeForge{prs: []*PR{{Number: 8, URL: "u", State: "MERGED", Draft: true, HeadSHA: head}}}
		}, true, "ok"},
		{"closed PR", func(t *testing.T, dir string) (Options, Forge) {
			head := commitOnBranch(t, dir, "feat", true)
			return Options{}, &fakeForge{prs: []*PR{{Number: 9, State: "CLOSED", HeadSHA: head}}}
		}, false, "PR #9 is CLOSED, not open"},
		{"detached HEAD", func(t *testing.T, dir string) (Options, Forge) {
			commitOnBranch(t, dir, "feat", true)
			git(t, dir, "checkout", "-q", "--detach")
			return Options{}, &fakeForge{}
		}, false, "detached HEAD: no branch checked out, commits would be lost"},
		{"dirty tree", func(t *testing.T, dir string) (Options, Forge) {
			commitOnBranch(t, dir, "feat", true)
			writeFile(t, dir, "README.md", "changed\n")
			return Options{}, &fakeForge{}
		}, false, "uncommitted changes left in the working tree (1 paths)"},
		{"untracked files", func(t *testing.T, dir string) (Options, Forge) {
			commitOnBranch(t, dir, "feat", true)
			writeFile(t, dir, "new1.txt", "x")
			writeFile(t, dir, "new2.txt", "x")
			return Options{}, &fakeForge{}
		}, false, "uncommitted changes left in the working tree (2 paths)"},
		{"allow dirty", func(t *testing.T, dir string) (Options, Forge) {
			head := commitOnBranch(t, dir, "feat", true)
			writeFile(t, dir, "new.txt", "x")
			return Options{AllowDirty: true}, &fakeForge{prs: []*PR{open(head)}}
		}, true, "ok"},
		{"unpushed commits", func(t *testing.T, dir string) (Options, Forge) {
			commitOnBranch(t, dir, "feat", true)
			writeFile(t, dir, "more.txt", "x")
			git(t, dir, "add", ".")
			git(t, dir, "commit", "-q", "-m", "more")
			return Options{}, &fakeForge{}
		}, false, "unpushed commits: 1 local commit(s) on 'feat' not on origin"},
		{"diverged", func(t *testing.T, dir string) (Options, Forge) {
			commitOnBranch(t, dir, "feat", true)
			git(t, dir, "commit", "-q", "--amend", "-m", "rewritten")
			return Options{}, &fakeForge{}
		}, false, "diverged:"},
		{"branch not pushed", func(t *testing.T, dir string) (Options, Forge) {
			commitOnBranch(t, dir, "feat", false)
			return Options{}, &fakeForge{}
		}, false, "branch 'feat' not pushed to origin"},
		{"no PR", func(t *testing.T, dir string) (Options, Forge) {
			commitOnBranch(t, dir, "feat", true)
			return Options{}, &fakeForge{}
		}, false, "no PR for branch 'feat'"},
		{"forge error", func(t *testing.T, dir string) (Options, Forge) {
			commitOnBranch(t, dir, "feat", true)
			return Options{}, &fakeForge{err: errors.New("gh: HTTP 502")}
		}, false, "could not verify PR (gh: HTTP 502)"},
		{"PR head mismatch", func(t *testing.T, dir string) (Options, Forge) {
			commitOnBranch(t, dir, "feat", true)
			return Options{}, &fakeForge{prs: []*PR{open("0000000000000000000000000000000000000000")}}
		}, false, "PR head mismatch: PR #7 head 0000000000000000000000000000000000000000"},
		{"wrong branch", func(t *testing.T, dir string) (Options, Forge) {
			commitOnBranch(t, dir, "feat", true)
			return Options{Branch: "other"}, &fakeForge{}
		}, false, "on branch 'feat', expected branch 'other'"},
		{"nothing done", func(t *testing.T, dir string) (Options, Forge) {
			return Options{}, &fakeForge{}
		}, false, "no PR for branch 'main' (it is the default branch"},
		{"direct push to main without PR", func(t *testing.T, dir string) (Options, Forge) {
			writeFile(t, dir, "direct.txt", "x")
			git(t, dir, "add", ".")
			git(t, dir, "commit", "-q", "-m", "direct")
			git(t, dir, "push", "-q", "origin", "main")
			return Options{}, &fakeForge{}
		}, false, "no PR for branch 'main' (it is the default branch"},
		{"no PR check", func(t *testing.T, dir string) (Options, Forge) {
			commitOnBranch(t, dir, "feat", true)
			return Options{NoPRCheck: true}, &fakeForge{err: errors.New("must not be called")}
		}, true, "ok"},
		{"PR appears after a retry", func(t *testing.T, dir string) (Options, Forge) {
			head := commitOnBranch(t, dir, "feat", true)
			return Options{}, &fakeForge{prs: []*PR{nil, open(head)}}
		}, true, "ok"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir, _ := newRepo(t)
			opts, forge := tc.setup(t, dir)
			opts.Dir = dir
			v := checker(forge).Check(ctx, opts)
			if v.OK != tc.ok || !strings.HasPrefix(v.Reason, tc.reason) {
				t.Fatalf("got ok=%v reason=%q, want ok=%v reason prefix %q", v.OK, v.Reason, tc.ok, tc.reason)
			}
		})
	}
}

func TestCheckNoCommitsAndNotRepo(t *testing.T) {
	ctx := context.Background()
	plain := t.TempDir()
	if v := checker(&fakeForge{}).Check(ctx, Options{Dir: plain}); v.OK || !strings.Contains(v.Reason, "is not a git repository") {
		t.Fatalf("plain dir: %+v", v)
	}
	empty := t.TempDir()
	git(t, empty, "init", "-q")
	if v := checker(&fakeForge{}).Check(ctx, Options{Dir: empty}); v.Reason != "repository has no commits" {
		t.Fatalf("empty repo: %+v", v)
	}
}

func TestCheckUnreachableRemote(t *testing.T) {
	dir, remote := newRepo(t)
	commitOnBranch(t, dir, "feat", true)
	if err := os.RemoveAll(remote); err != nil {
		t.Fatal(err)
	}
	v := checker(&fakeForge{}).Check(context.Background(), Options{Dir: dir})
	if v.OK || !strings.HasPrefix(v.Reason, "could not reach remote 'origin'") {
		t.Fatalf("got %+v", v)
	}
}

func TestSummary(t *testing.T) {
	dir, _ := newRepo(t)
	head := commitOnBranch(t, dir, "feat", true)
	v := checker(&fakeForge{prs: []*PR{{Number: 3, URL: "https://example.test/pr/3", State: "OPEN", Draft: true, HeadSHA: head}}}).
		Check(context.Background(), Options{Dir: dir})
	want := "CODE JOB COMPLETE: PR https://example.test/pr/3 (OPEN, draft) head " + head + " on branch feat"
	if got := Summary(v); got != want {
		t.Fatalf("summary = %q, want %q", got, want)
	}
	v.OK, v.Reason = false, "no PR for branch 'feat'"
	failed := Summary(v)
	if failed != "CODE JOB NOT COMPLETE (marked failed, exit 3): no PR for branch 'feat'" {
		t.Fatalf("failed summary = %q", failed)
	}
}

// fakeGH installs a gh stub on PATH that prints the given output and exits with code.
func fakeGH(t *testing.T, output string, code int) {
	t.Helper()
	bin := t.TempDir()
	script := "#!/bin/sh\nprintf '%s' '" + output + "'\nexit " + string(rune('0'+code)) + "\n"
	if code != 0 {
		script = "#!/bin/sh\necho 'HTTP 401: Bad credentials' >&2\nexit " + string(rune('0'+code)) + "\n"
	}
	if err := os.WriteFile(filepath.Join(bin, "gh"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
}

func TestGitHubForge(t *testing.T) {
	dir, _ := newRepo(t)
	head := commitOnBranch(t, dir, "feat", true)
	fakeGH(t, `[{"number":4,"url":"https://example.test/pr/4","state":"CLOSED","isDraft":false,"headRefOid":"`+head+`","headRefName":"feat"},`+
		`{"number":5,"url":"https://example.test/pr/5","state":"OPEN","isDraft":true,"headRefOid":"`+head+`","headRefName":"feat"}]`, 0)
	v := New("", 1, 0, time.Minute).Check(context.Background(), Options{Dir: dir, Repo: "owner/name"})
	if !v.OK || v.PRNumber != 5 || !v.PRDraft || v.Repo != "owner/name" {
		t.Fatalf("got %+v", v)
	}
}

func TestGitHubForgeError(t *testing.T) {
	dir, _ := newRepo(t)
	commitOnBranch(t, dir, "feat", true)
	fakeGH(t, "", 1)
	v := New("", 2, 0, time.Minute).Check(context.Background(), Options{Dir: dir})
	if v.OK || v.Reason != "could not verify PR (gh: HTTP 401: Bad credentials)" {
		t.Fatalf("got %+v", v)
	}
}

func TestForgeHook(t *testing.T) {
	dir, _ := newRepo(t)
	head := commitOnBranch(t, dir, "feat", true)
	hook := filepath.Join(t.TempDir(), "hook")
	script := "#!/bin/sh\n[ \"$AGENT_JOBS_BRANCH\" = feat ] || exit 1\n" +
		"printf '{\"found\":true,\"number\":12,\"url\":\"https://forge.test/12\",\"state\":\"open\",\"head_sha\":\"%s\"}' \"$(git rev-parse HEAD)\"\n"
	if err := os.WriteFile(hook, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	v := New(hook, 1, 0, time.Minute).Check(context.Background(), Options{Dir: dir})
	if !v.OK || v.PRNumber != 12 || v.PRState != "OPEN" || v.HeadSHA != head {
		t.Fatalf("got %+v", v)
	}
}

func TestRepoFromURL(t *testing.T) {
	for in, want := range map[string]string{
		"git@github.com:owner/name.git":       "owner/name",
		"https://github.com/owner/name":       "owner/name",
		"ssh://git@github.com/owner/name.git": "owner/name",
		"https://gitlab.example/owner/name":   "",
	} {
		if got := RepoFromURL(in); got != want {
			t.Errorf("RepoFromURL(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestCheckTimeoutForgeHook(t *testing.T) {
	dir, _ := newRepo(t)
	commitOnBranch(t, dir, "feat", true)
	hook := filepath.Join(t.TempDir(), "hook")
	if err := os.WriteFile(hook, []byte("#!/bin/sh\nsleep 30 &\nsleep 30\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	v := New(hook, 3, 0, 500*time.Millisecond).Check(context.Background(), Options{Dir: dir})
	if v.OK || !strings.HasPrefix(v.Reason, "code check timed out after 500ms") {
		t.Fatalf("got %+v", v)
	}
	if d := time.Since(start); d > 10*time.Second {
		t.Fatalf("check took %s", d)
	}
}

func TestCheckTimeoutGitRemote(t *testing.T) {
	dir, _ := newRepo(t)
	commitOnBranch(t, dir, "feat", true)
	git(t, dir, "config", "remote.origin.uploadpack", "sleep 30; git-upload-pack")
	start := time.Now()
	v := New("", 1, 0, 500*time.Millisecond).Check(context.Background(), Options{Dir: dir, NoPRCheck: true})
	if v.OK || !strings.HasPrefix(v.Reason, "code check timed out after 500ms") {
		t.Fatalf("got %+v", v)
	}
	if d := time.Since(start); d > 10*time.Second {
		t.Fatalf("check took %s", d)
	}
}
