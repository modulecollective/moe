package session

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/modulecollective/moe/internal/git/gittest"
	"github.com/modulecollective/moe/internal/input"
	"github.com/modulecollective/moe/internal/run"
)

// A comment made on a live session's canvas, read through CanvasWorktree
// as the canvas page reads it, still names that canvas on main after
// Close rebases the session branch: its blob is main's canvas blob, while
// the session commit it was read at is gone from main.
func TestCommentVersionSurvivesClose(t *testing.T) {
	root := t.TempDir()
	gittest.InitAt(t, root)
	for rel, body := range map[string]string{
		"bureaucracy.conf":          "",
		"projects/moe/project.json": `{"id":"moe"}`,
	} {
		p := filepath.Join(root, rel)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	gittest.Run(t, root, "add", "-A")
	gittest.Run(t, root, "commit", "-q", "-m", "seed bureaucracy")
	if _, err := run.New(root, "moe", run.Options{ID: "r1", Workflow: "sdlc"}); err != nil {
		t.Fatal(err)
	}

	s, err := Open(root, "moe", "r1", "design")
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	rel := run.ContentPath("moe", "r1", "design")
	body := "# Design\n\nThe cache expires hourly.\n"
	commitInWorktree(t, s.WorktreePath, rel, body, "work: design")
	sessionHead := gittest.HeadSHA(t, s.WorktreePath)

	at, err := input.ParseAt("design:3")
	if err != nil {
		t.Fatal(err)
	}
	at.Locate = func(stage string) (string, error) { return CanvasWorktree(root, "moe", "r1", stage) }
	e, err := input.AddWithOrigin(root, "moe", "r1", "Why hourly?", nil, &at)
	if err != nil {
		t.Fatalf("comment: %v", err)
	}
	if e.Anchor.Blob == "" || e.Anchor.Commit != "" || e.Anchor.Uncommitted {
		t.Fatalf("anchor = %+v, want a blob read from the session worktree", e.Anchor)
	}

	if err := Close(s); err != nil {
		t.Fatalf("Close: %v", err)
	}
	gittest.RunFails(t, root, "merge-base", "--is-ancestor", sessionHead, "main")
	if got := gittest.Output(t, root, "rev-parse", "main:"+rel); got != e.Anchor.Blob {
		t.Fatalf("main's canvas is blob %s, comment recorded %s", got, e.Anchor.Blob)
	}
	f, err := input.Load(root, "moe", "r1")
	if err != nil {
		t.Fatal(err)
	}
	if a := f.Notes[0].Anchor; a == nil || a.Blob != e.Anchor.Blob {
		t.Fatalf("record on main = %+v", a)
	}
}
