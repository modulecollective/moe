package cli

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/modulecollective/moe/internal/git/gittest"
	"github.com/modulecollective/moe/internal/input"
	"github.com/modulecollective/moe/internal/run"
	"github.com/modulecollective/moe/internal/rundiff/rundifftest"
	"github.com/modulecollective/moe/internal/sandbox"
	"github.com/modulecollective/moe/internal/session"
)

// TestCodeCommentFromCLIAndConversation: `moe input add --at code:…`
// and the note_run shared operation resolve the run's clone at its
// workspace path, on its run branch against origin/<default>, and write
// the same held anchor, quoting the lines.
func TestCodeCommentFromCLIAndConversation(t *testing.T) {
	root := conversationContextFixture(t)
	t.Setenv("MOE_HOME", root)
	src := rundifftest.Repo(t)
	clone := sandbox.Path(root, "tele", "work")
	if err := os.MkdirAll(filepath.Dir(clone), 0o755); err != nil {
		t.Fatal(err)
	}
	gittest.Run(t, filepath.Dir(clone), "clone", "-q", src.Dir, clone)
	gittest.Run(t, clone, "checkout", "-q", "-b", branchPrefix+"work", "origin/"+rundifftest.Branch)

	var out, errb bytes.Buffer
	if code := runInputAdd([]string{"tele/work", "--at", "code:mod.go:30-32", "From the CLI."}, &out, &errb); code != 0 {
		t.Fatalf("input add exit=%d stderr=%q", code, errb.String())
	}
	if !strings.Contains(out.String(), "at code:mod.go:30-32 blob ") {
		t.Fatalf("stdout = %q", out.String())
	}
	if _, err := conversationRunInput(context.Background(), root, runInputRequest{Project: "tele", Run: "work", Text: "From the conversation.", At: "code:mod.go:30-32"}, nil, false); err != nil {
		t.Fatal(err)
	}
	f, err := input.Load(root, "tele", "work")
	if err != nil {
		t.Fatal(err)
	}
	if len(f.Notes) != 2 || f.Notes[0].Anchor == nil || f.Notes[1].Anchor == nil {
		t.Fatalf("entries = %+v", f.Notes)
	}
	cli, conv := *f.Notes[0].Anchor, *f.Notes[1].Anchor
	want := strings.TrimSpace(gittest.Output(t, clone, "rev-parse", branchPrefix+"work:mod.go"))
	lines := rundifftest.RunModLines()
	if !reflect.DeepEqual(cli, conv) || cli.Hunk == nil || cli.Blob != want || cli.Quote != strings.TrimSpace(strings.Join(lines[29:32], "\n")) || !f.Notes[0].Held || !f.Notes[1].Held {
		t.Fatalf("CLI %+v, conversation %+v, want blob %s", cli, conv, want)
	}
}

// TestRunPendingRepliesReadsAnyLiveSession: a reply written in a live
// session's worktree shows before the turn commits, whatever the
// session's stage, over the root's reply file.
func TestRunPendingRepliesReadsAnyLiveSession(t *testing.T) {
	root := conversationContextFixture(t)
	t.Setenv("MOE_HOME", root)
	rel := run.FeedbackPath("tele", "work", repliesRecipient)
	gittest.WriteAndCommit(t, root, rel, "- [ ] `1` — From the root.\n- [ ] `2` — Old.\n", "harvested reply file")
	s, err := session.Open(root, "tele", "work", "build")
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	if err := os.WriteFile(filepath.Join(s.WorktreePath, rel), []byte("- [ ] `2` — Live in build.\n- [ ] `3` — A code comment's reply.\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	got, err := runPendingReplies(root, "tele", "work")
	if err != nil {
		t.Fatal(err)
	}
	want := map[int]string{1: "From the root.", 2: "Live in build.", 3: "A code comment's reply."}
	for id, text := range want {
		if got[id] != text {
			t.Errorf("reply %d = %q, want %q (all: %v)", id, got[id], text, got)
		}
	}
}
