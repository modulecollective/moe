package session

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/modulecollective/moe/internal/git/gittest"
)

// Two review turns that both add a line to the same intent's status.md
// both close: the second's rebase stops on status.md, the chain-back
// resolution keeps both lines in the worktree, and Resolve lands it.
func TestTwoReviewTurnsEditingOneStatusMDBothClose(t *testing.T) {
	root := newTestRoot(t)
	const status = "projects/moe/runs/level-up/status.md"
	gittest.WriteAndCommit(t, root, status, "# Status\n\n- 2026-12-01 started\n", "seed status")

	a, err := Open(root, "moe", "a", "review")
	if err != nil {
		t.Fatal(err)
	}
	b, err := Open(root, "moe", "b", "review")
	if err != nil {
		t.Fatal(err)
	}
	commitInWorktree(t, a.WorktreePath, "projects/moe/runs/a/documents/review/content.md", "# Review a\n", "work: review a")
	commitInWorktree(t, a.WorktreePath, status, "# Status\n\n- 2026-12-01 started\n- 2026-12-03 moe/a landed the docket\n", "work: status from a")
	commitInWorktree(t, b.WorktreePath, "projects/moe/runs/b/documents/review/content.md", "# Review b\n", "work: review b")
	commitInWorktree(t, b.WorktreePath, status, "# Status\n\n- 2026-12-01 started\n- 2026-12-03 moe/b retired the pulse\n", "work: status from b")

	if err := Close(a); err != nil {
		t.Fatalf("first close: %v", err)
	}
	err = Close(b)
	var rfe *RebaseFailureError
	if !errors.As(err, &rfe) || !slices.Contains(rfe.Conflicts, status) {
		t.Fatalf("second close: %v", err)
	}

	// The chain-back agent's resolution: rebase onto main, keep both lines.
	gittest.RunFails(t, b.WorktreePath, "rebase", "main")
	merged := "# Status\n\n- 2026-12-01 started\n- 2026-12-03 moe/a landed the docket\n- 2026-12-03 moe/b retired the pulse\n"
	if err := os.WriteFile(filepath.Join(b.WorktreePath, status), []byte(merged), 0o644); err != nil {
		t.Fatal(err)
	}
	gittest.Run(t, b.WorktreePath, "add", status)
	gittest.RunWithEnv(t, b.WorktreePath, []string{"GIT_EDITOR=true"}, "rebase", "--continue")

	if err := Resolve(b, false); err != nil {
		t.Fatalf("resolve: %v", err)
	}
	if got := gittest.Output(t, root, "show", "main:"+status); got+"\n" != merged {
		t.Fatalf("status.md on main:\n%s", got)
	}
}
