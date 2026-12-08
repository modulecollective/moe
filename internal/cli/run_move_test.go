package cli

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/modulecollective/moe/internal/git"
	"github.com/modulecollective/moe/internal/git/gittest"
	"github.com/modulecollective/moe/internal/run"
)

// `moe run move` re-homes an unstarted run under the same slug.
func TestRunMoveRehomesRunAndCommits(t *testing.T) {
	root := captureRoot(t)
	parkedRun(t, root, "tele", "belongs-to-moe", "# Belongs to moe\n")

	var out, errb bytes.Buffer
	if code := Run([]string{"run", "move", "tele/belongs-to-moe", "moe"}, &out, &errb); code != 0 {
		t.Fatalf("exit=%d stderr=%q", code, errb.String())
	}
	if !strings.Contains(out.String(), "moved run tele/belongs-to-moe to moe/belongs-to-moe") {
		t.Fatalf("missing move confirmation: %q", out.String())
	}
	if _, err := os.Stat(filepath.Join(root, run.Dir("tele", "belongs-to-moe"))); !os.IsNotExist(err) {
		t.Fatalf("source dir should be gone, stat err=%v", err)
	}
	if b, err := os.ReadFile(designCanvas(root, "moe", "belongs-to-moe")); err != nil || string(b) != "# Belongs to moe\n" {
		t.Fatalf("destination canvas = %q, %v", b, err)
	}
	md, err := run.Load(root, "moe", "belongs-to-moe")
	if err != nil || md.Project != "moe" || md.Status != run.StatusInProgress || md.Workflow != "sdlc" {
		t.Fatalf("destination run.json = %+v, %v", md, err)
	}
	head := gitLog(t, root, "-1", "--format=%s%n%b")
	for _, want := range []string{
		"Move run tele/belongs-to-moe to moe",
		"MoE-Run: belongs-to-moe",
		"MoE-Project: moe",
		"MoE-Workflow: sdlc",
		"MoE-Moved-From: tele/belongs-to-moe",
	} {
		if !strings.Contains(head, want) {
			t.Fatalf("commit missing %q:\n%s", want, head)
		}
	}
	if entries, err := git.Status(root); err != nil || len(entries) != 0 {
		t.Fatalf("tree after move: %v %v", entries, err)
	}
}

// A move is refused for anything but an unstarted sdlc run, onto an
// unknown or the same project, or onto a slug the destination has used.
func TestRunMoveRefusals(t *testing.T) {
	for _, tc := range []struct {
		name, from, to string
		setup          func(t *testing.T, root string)
		want           string
	}{
		{"unknown project", "tele/x", "ghost", nil, "not registered"},
		{"same project", "tele/x", "tele", nil, "same"},
		{"collision", "tele/x", "moe", func(t *testing.T, root string) { parkedRun(t, root, "moe", "x", "# Other\n") }, "already exists"},
		{"missing", "tele/ghost", "moe", nil, "run not found"},
		{"dirty tree", "tele/x", "moe", func(t *testing.T, root string) { dirtyTracked(t, root) }, "uncommitted changes"},
		{"closed", "tele/x", "moe", func(t *testing.T, root string) {
			md, _ := run.Load(root, "tele", "x")
			md.Status = run.StatusClosed
			saveCommittedMetadata(t, root, md)
		}, "only an in-progress sdlc run nobody has started moves"},
		{"design turn", "tele/x", "moe", func(t *testing.T, root string) {
			gittest.WriteAndCommit(t, root, run.ContentPath("tele", "x", "design"), "# X\n\nworked\n",
				"Update design for tele/x\n\nMoE-Run: x\nMoE-Project: tele\nMoE-Workflow: sdlc\nMoE-Document: design\nMoE-Kind: turn")
		}, "has a design turn"},
		{"session", "tele/x", "moe", func(t *testing.T, root string) { gittest.Run(t, root, "branch", "session/tele/x/design") }, "session"},
		{"docketed", "tele/x", "moe", func(t *testing.T, root string) { docketRuns(t, root, "tele/x") }, "is on the docket"},
		{"open idea", "tele/x", "moe", func(t *testing.T, root string) {
			md, _ := run.Load(root, "tele", "x")
			md.Workflow = "idea"
			saveCommittedMetadata(t, root, md)
		}, "only an in-progress sdlc run nobody has started moves"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := captureRoot(t)
			parkedRun(t, root, "tele", "x", "# X\n")
			if tc.setup != nil {
				tc.setup(t, root)
			}
			before := gitLog(t, root, "-1", "--format=%H")
			var out, errb bytes.Buffer
			if code := Run([]string{"run", "move", tc.from, tc.to}, &out, &errb); code == 0 {
				t.Fatalf("move succeeded: %q", out.String())
			}
			if !strings.Contains(errb.String(), tc.want) {
				t.Fatalf("stderr = %q, want %q", errb.String(), tc.want)
			}
			if gitLog(t, root, "-1", "--format=%H") != before {
				t.Fatal("refused move committed")
			}
		})
	}
}
