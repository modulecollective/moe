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

// `moe sdlc edit` rewrites a parked run's brief through the one edit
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

// Every surface that describes `moe sdlc edit` names the rule
// firstStageCanvas and runopen.EditCanvas enforce: in progress, design
// still next, no session holding the run. None calls the run unstarted,
// which a blocked design turn would contradict.
func TestSDLCEditDescriptionsSayDesignIsNext(t *testing.T) {
	stale := []string{"unstarted", "nobody has started", "not started"}
	check := func(name, text string, want ...string) {
		t.Helper()
		lower := strings.ToLower(text)
		for _, w := range want {
			if !strings.Contains(lower, w) {
				t.Errorf("%s lacks %q:\n%s", name, w, text)
			}
		}
		for _, s := range stale {
			if strings.Contains(lower, s) {
				t.Errorf("%s still says %q:\n%s", name, s, text)
			}
		}
	}

	var out, errb bytes.Buffer
	if code := Run([]string{"sdlc", "--help"}, &out, &errb); code != 0 {
		t.Fatalf("sdlc --help exit=%d stderr=%q", code, errb.String())
	}
	var line string
	for _, l := range strings.Split(out.String(), "\n") {
		if f := strings.Fields(l); len(f) > 0 && f[0] == "edit" {
			line = l
		}
	}
	check("sdlc --help edit line", line, "design is still next")

	out.Reset()
	errb.Reset()
	if code := Run([]string{"sdlc", "edit", "--help"}, &out, &errb); code != 2 || out.Len() != 0 {
		t.Fatalf("sdlc edit --help exit=%d stdout=%q", code, out.String())
	}
	usage := strings.Join(strings.Fields(errb.String()), " ")
	check("sdlc edit --help", usage, "in progress", "design is still next", "no session holds the run", "blocked design turn", "`moe sdlc design`")

	// Definitions is what MCP tools/list hands the chat agent.
	var description string
	for _, d := range mustCommandCatalog(t.TempDir()).Definitions() {
		if d.Name == "sdlc_edit" {
			description = d.Description
		}
	}
	check("sdlc_edit description", description, "exact sdlc run", "read its revision first", "operator's supplied wording",
		"in progress", "design is still next", "no session holds the run", "blocked design turn", "refused once design has advanced")
}
