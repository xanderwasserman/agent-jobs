package job

import (
	"strings"
	"testing"
)

func TestResumeHints(t *testing.T) {
	j := &Job{ID: "20260102-150405-a1b2c3"}
	if got, want := j.ResumeHint(), "agent-jobs resume 20260102-150405-a1b2c3 [--prompt-file FILE]"; got != want {
		t.Errorf("ResumeHint() = %q, want %q", got, want)
	}
	if got, want := j.ClientResumeHint(), "agent-jobs client resume 20260102-150405-a1b2c3 [--prompt-file FILE]"; got != want {
		t.Errorf("ClientResumeHint() = %q, want %q", got, want)
	}
}

func TestResumeNoteNamesRunnerAndClientCommands(t *testing.T) {
	note := ResumeNote("j1")
	for _, want := range []string{"resume with: agent-jobs resume j1", "agent-jobs client resume j1"} {
		if !strings.Contains(note, want) {
			t.Errorf("ResumeNote(%q) = %q, lacks %q", "j1", note, want)
		}
	}
}
