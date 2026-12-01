package run

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/modulecollective/moe/internal/git"
	"github.com/modulecollective/moe/internal/git/gittest"
)

// During a paused rebase Save refuses before run.json is written and Stage
// before anything is added, so a refused write leaves nothing for the
// operator's `git rebase --continue` to fold into the replayed commit.
func TestSaveAndStageRefuseDuringPausedRebase(t *testing.T) {
	root := newTestRoot(t)
	writeRun(t, root, "p", "r", "active")
	gittest.Commit(t, root, "open run")
	gittest.Pause(t, root, "rebase", "main")

	path := filepath.Join(root, Dir("p", "r"), "run.json")
	before, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	md := &Metadata{ID: "r", Project: "p", Status: "done", Workflow: "sdlc"}
	var p *git.PausedError
	if err := Save(root, md); !errors.As(err, &p) || p.State != "rebase-merge" {
		t.Fatalf("Save = %v; want the paused-rebase error", err)
	}
	if after, _ := os.ReadFile(path); string(after) != string(before) {
		t.Fatalf("Save wrote run.json during the pause:\n%s", after)
	}

	if err := os.WriteFile(filepath.Join(root, "new.md"), []byte("x\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	status := gittest.Output(t, root, "status", "--porcelain")
	if err := Stage(root, "new.md"); !errors.As(err, &p) || p.State != "rebase-merge" {
		t.Fatalf("Stage = %v; want the paused-rebase error", err)
	}
	if got := gittest.Output(t, root, "status", "--porcelain"); got != status {
		t.Fatalf("Stage changed the index:\n%s\nwant\n%s", got, status)
	}
}
