package cli

import (
	"bytes"
	"os"
	"strings"
	"testing"

	"github.com/modulecollective/moe/internal/git"
	"github.com/modulecollective/moe/internal/git/gittest"
	"github.com/modulecollective/moe/internal/run"
	"github.com/modulecollective/moe/internal/runopen"
)

// `moe sdlc edit` rewrites an unstarted run's brief through the one edit
// writer: no MoE-Kind, so no work turn lands and design stays unsettled.
func TestSDLCEditCommitsEditorEdits(t *testing.T) {
	root := captureRoot(t)
	parkedRun(t, root, "tele", "starter", "# Starter\n")
	rewriteEditor(t, "# Starter refined\n\n- a bullet\n")

	var out, errb bytes.Buffer
	if code := Run([]string{"sdlc", "edit", "tele/starter"}, &out, &errb); code != 0 {
		t.Fatalf("exit=%d stderr=%q", code, errb.String())
	}
	if !strings.Contains(out.String(), "edited tele/starter design") {
		t.Fatalf("missing confirmation: %q", out.String())
	}
	if b, _ := os.ReadFile(designCanvas(root, "tele", "starter")); string(b) != "# Starter refined\n\n- a bullet\n" {
		t.Fatalf("canvas = %q", b)
	}
	if got, want := gitLog(t, root, "-1", "--format=%B"), "Edit design for tele/starter\n\nMoE-Run: starter\nMoE-Project: tele\nMoE-Workflow: sdlc\nMoE-Document: design"; got != want {
		t.Fatalf("commit =\n%q\nwant\n%q", got, want)
	}
	if sha, _, err := run.LatestWorkTurnSHA(root, "tele", "starter", "design"); err != nil || sha != "" {
		t.Fatalf("edit read as a work turn: %q %v", sha, err)
	}
	md, err := run.Load(root, "tele", "starter")
	if err != nil {
		t.Fatal(err)
	}
	if settled, turned := rootDesignSettled(root, md, nil); settled || turned {
		t.Fatalf("edit settled design: settled=%v turn=%v", settled, turned)
	}
	if entries, err := git.Status(root); err != nil || len(entries) != 0 {
		t.Fatalf("tree after edit: %v %v", entries, err)
	}
}

func TestSDLCEditNoChangeDoesNotCommit(t *testing.T) {
	root := captureRoot(t)
	parkedRun(t, root, "tele", "leave-it", "# Leave it\n")
	stubEditor(t)
	before := gitLog(t, root, "-1", "--format=%H")
	var out, errb bytes.Buffer
	if code := Run([]string{"sdlc", "edit", "tele/leave-it"}, &out, &errb); code != 0 {
		t.Fatalf("exit=%d stderr=%q", code, errb.String())
	}
	if !strings.Contains(out.String(), "unchanged") || gitLog(t, root, "-1", "--format=%H") != before {
		t.Fatalf("no-op edit: %q", out.String())
	}
}

// The refusals: no such run, no editor, a dirty tree, a run past design,
// a run a session holds, and a run in another workflow.
func TestSDLCEditRefusals(t *testing.T) {
	for _, tc := range []struct {
		name  string
		setup func(t *testing.T, root string)
		want  string
	}{
		{"missing run", func(*testing.T, string) {}, "run not found"},
		{"no editor", func(t *testing.T, root string) { noEditor(t) }, "EDITOR"},
		{"dirty tree", func(t *testing.T, root string) { dirtyTracked(t, root) }, "uncommitted changes"},
		{"past design", func(t *testing.T, root string) {
			gittest.WriteAndCommit(t, root, run.ContentPath("tele", "x", "design"), "# X\n\n## Gate\n\n```json\n{\"status\":\"ready\"}\n```\n",
				"Update design for tele/x\n\nMoE-Run: x\nMoE-Project: tele\nMoE-Workflow: sdlc\nMoE-Document: design\nMoE-Kind: turn")
			if err := runopen.MarkAdvanced(root, "tele", "x", "design"); err != nil {
				t.Fatal(err)
			}
		}, "is past design"},
		{"session open", func(t *testing.T, root string) { gittest.Run(t, root, "branch", "session/tele/x/design") }, "session"},
		{"intent", func(t *testing.T, root string) {
			md, err := run.Load(root, "tele", "x")
			if err != nil {
				t.Fatal(err)
			}
			md.Workflow = "intent"
			saveCommittedMetadata(t, root, md)
		}, "is a intent run"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := captureRoot(t)
			slug := "x"
			if tc.name == "missing run" {
				slug = "ghost"
			}
			parkedRun(t, root, "tele", "x", "# X\n")
			stubEditor(t)
			tc.setup(t, root)
			before := gitLog(t, root, "-1", "--format=%H")
			var out, errb bytes.Buffer
			if code := Run([]string{"sdlc", "edit", "tele/" + slug}, &out, &errb); code == 0 {
				t.Fatalf("edit succeeded: %q", out.String())
			}
			if !strings.Contains(errb.String(), tc.want) {
				t.Fatalf("stderr = %q, want %q", errb.String(), tc.want)
			}
			if gitLog(t, root, "-1", "--format=%H") != before {
				t.Fatal("refused edit committed")
			}
		})
	}
}
