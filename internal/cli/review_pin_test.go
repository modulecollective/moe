package cli

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/modulecollective/moe/internal/git/gittest"
	"github.com/modulecollective/moe/internal/project"
	"github.com/modulecollective/moe/internal/run"
	"github.com/modulecollective/moe/internal/rundiff"
)

// TestReleasePinsTheRunsReview: releasing a run's tree pins its branch tip
// as final and its merge base as base in the canonical repository, for a
// per-run clone and a named workspace; an empty branch pins nothing; a
// pin that fails still releases.
func TestReleasePinsTheRunsReview(t *testing.T) {
	for _, tc := range []struct {
		name   string
		args   []string
		commit bool
		break_ bool
	}{
		{name: "per-run clone", commit: true},
		{name: "named workspace", args: []string{"--workspace", "tele/dev"}, commit: true},
		{name: "empty branch"},
		{name: "pin fails", commit: true, break_: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := stageWorkspaceFixture(t, tc.args...)
			tree := attachFixtureTree(t, root)
			canonical := filepath.Join(root, project.SubmoduleDir("tele"))
			var base, tip string
			if tc.commit {
				base = gittest.HeadSHA(t, tree)
				tip = gittest.WriteAndCommit(t, tree, "feature.txt", "a feature\n", "add a feature")
			}
			if tc.break_ {
				// Refs the fetch must write cannot be: a file sits where
				// the run's ref directory goes.
				dir := filepath.Join(gittest.Output(t, canonical, "rev-parse", "--absolute-git-dir"), "refs", "moe", "review")
				if err := os.MkdirAll(dir, 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(dir, "fix-it"), []byte("not a directory\n"), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			md := loadRun(t, root, "tele", "fix-it")
			md.Status = run.StatusClosed
			if err := run.Save(root, md); err != nil {
				t.Fatal(err)
			}
			gittest.Run(t, root, "add", run.Dir("tele", "fix-it"))
			gittest.Run(t, root, "commit", "-q", "-m", "close\n\nMoE-Project: tele\nMoE-Run: fix-it\nMoE-Workflow: sdlc\n")
			if err := releaseTestRunWorkspace(t, root, md); err != nil {
				t.Fatalf("release: %v", err)
			}
			gotBase, gotFinal, ok := rundiff.Pins(canonical, "fix-it")
			switch {
			case tc.break_ || !tc.commit:
				if ok {
					t.Fatalf("pins = %s %s, want none", gotBase, gotFinal)
				}
			case !ok || gotFinal != tip || gotBase != base:
				t.Fatalf("pins = %s %s %v, want base %s final %s", gotBase, gotFinal, ok, base, tip)
			}
			if tc.args == nil {
				if _, err := os.Stat(tree); !os.IsNotExist(err) {
					t.Fatalf("clone still on disk after release: %v", err)
				}
			}
			if tc.commit && !tc.break_ && !rundiff.HasCommit(canonical, tip) {
				t.Fatal("the canonical repository does not hold the pinned tip")
			}
		})
	}
}
