package cli

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/modulecollective/moe/internal/git"
	"github.com/modulecollective/moe/internal/git/gittest"
	"github.com/modulecollective/moe/internal/run"
	"github.com/modulecollective/moe/internal/runopen"
	"github.com/modulecollective/moe/internal/trailers/trailerstest"
)

// stubEditor points EDITOR at `true` — a no-op that exits 0 — so
// launchEditor spawns something real but non-interactive. Satisfies
// the editor-available gate without dropping the test into vi.
func stubEditor(t *testing.T) {
	t.Helper()
	t.Setenv("EDITOR", "true")
	t.Setenv("VISUAL", "")
}

// noEditor clears both EDITOR and VISUAL so the editor-available gate
// trips. Used by the handful of tests that explicitly exercise the
// "no editor configured" failure path.
func noEditor(t *testing.T) {
	t.Helper()
	t.Setenv("EDITOR", "")
	t.Setenv("VISUAL", "")
}

func fakeClaudeOnPath(t *testing.T, script string) {
	t.Helper()
	dir := t.TempDir()
	p := filepath.Join(dir, "claude")
	if err := os.WriteFile(p, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
}

// gitLog runs `git -C root log <args>` and returns its stdout.
func gitLog(t *testing.T, root string, args ...string) string {
	t.Helper()
	return gittest.Output(t, root, append([]string{"log"}, args...)...)
}

// TestIdeaMoveRehomesRunAndCommits is the happy path: capture an idea
// in project A, move it to project B, and assert the on-disk run dir
// relocated, run.json's project field rewrote, the source dir is gone,
// and HEAD carries the move subject + canonical trailers including
// MoE-Idea-Moved-From.
// parkedRun opens projectID/slug as a parked sdlc run with brief as its
// design canvas — what `sdlc new --seed --park`, the New run form and
// open_run all write.
func parkedRun(t *testing.T, root, projectID, slug, brief string) {
	t.Helper()
	if _, err := runopen.Open(root, projectID, parkedRunOptions(slug, brief)); err != nil {
		t.Fatal(err)
	}
}

// captureRoot is a bureaucracy with projects tele and moe, MOE_HOME on it.
func captureRoot(t *testing.T) string {
	t.Helper()
	root := newTestBureaucracy(t)
	markBureaucracy(t, root)
	trailerstest.SeedProject(t, root, "tele")
	trailerstest.SeedProject(t, root, "moe")
	t.Setenv("MOE_HOME", root)
	t.Setenv("NO_COLOR", "1")
	return root
}

// rewriteEditor points EDITOR at a script that replaces the file with body.
func rewriteEditor(t *testing.T, body string) {
	t.Helper()
	script := filepath.Join(t.TempDir(), "editor.sh")
	if err := os.WriteFile(script, []byte("#!/bin/sh\ncat > \"$1\" <<'BODY'\n"+body+"BODY\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("EDITOR", script)
	t.Setenv("VISUAL", "")
}

func designCanvas(root, projectID, slug string) string {
	return filepath.Join(root, run.ContentPath(projectID, slug, "design"))
}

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

func saveCommittedMetadata(t *testing.T, root string, md *run.Metadata) {
	t.Helper()
	body, err := json.MarshalIndent(md, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	gittest.WriteAndCommit(t, root, filepath.Join(run.Dir(md.Project, md.ID), "run.json"), string(body)+"\n", "fixture")
}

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
		{"unconverted idea", "tele/x", "moe", func(t *testing.T, root string) {
			md, _ := run.Load(root, "tele", "x")
			md.Workflow = "idea"
			saveCommittedMetadata(t, root, md)
		}, "moe idea convert"},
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

// seedOpenIdea writes an open idea the way `moe idea new` did before ideas
// became runs: run.json in the idea workflow and the canvas under the idea
// document, plus an image beside it and an earlier chat's transcript.
func seedOpenIdea(t *testing.T, root, projectID, slug, status string) {
	t.Helper()
	md := &run.Metadata{ID: slug, Project: projectID, Status: status, Workflow: "idea", Created: "2026-11-01",
		Documents: map[string]*run.Document{"idea": {Session: "abc"}}}
	body, err := json.MarshalIndent(md, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	dir := run.Dir(projectID, slug)
	files := map[string]string{
		filepath.Join(dir, "run.json"):                                            string(body) + "\n",
		run.ContentPath(projectID, slug, "idea"):                                  "# " + slug + "\n\nThe brief.\n",
		filepath.Join(run.DocDir(projectID, slug, "idea"), "fig.png"):             "png",
		filepath.Join(run.DocDir(projectID, slug, "idea"), "thread-claude.jsonl"): "{}\n",
	}
	for rel, b := range files {
		if err := os.MkdirAll(filepath.Join(root, filepath.Dir(rel)), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(root, rel), []byte(b), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	gittest.Run(t, root, "add", "--", dir)
	gittest.Run(t, root, "commit", "-m", "Open idea "+projectID+"/"+slug+"\n\nMoE-Run: "+slug+"\nMoE-Project: "+projectID+"\nMoE-Workflow: idea")
}

// `moe idea convert` turns every open idea into a parked sdlc run in
// place, one commit each, and is safe to run again; closed and promoted
// ideas stay as they are.
func TestIdeaConvertTurnsOpenIdeasIntoParkedRuns(t *testing.T) {
	root := captureRoot(t)
	seedOpenIdea(t, root, "tele", "alpha", run.StatusInProgress)
	seedOpenIdea(t, root, "moe", "beta", run.StatusInProgress)
	seedOpenIdea(t, root, "tele", "gone", run.StatusClosed)
	seedOpenIdea(t, root, "tele", "went", run.StatusPromoted)
	before := gitLog(t, root, "-1", "--format=%H")

	var out, errb bytes.Buffer
	if code := Run([]string{"idea", "convert"}, &out, &errb); code != 0 {
		t.Fatalf("exit=%d stderr=%q", code, errb.String())
	}
	if out.String() != "converted moe/beta\nconverted tele/alpha\n" {
		t.Fatalf("stdout = %q", out.String())
	}
	if n := strings.TrimSpace(gitLog(t, root, "--format=%H", before+"..HEAD")); len(strings.Fields(n)) != 2 {
		t.Fatalf("want one commit per idea, got %q", n)
	}
	md, err := run.Load(root, "tele", "alpha")
	if err != nil || md.Workflow != "sdlc" || md.Status != run.StatusInProgress || md.Documents["idea"] != nil {
		t.Fatalf("converted run.json = %+v, %v", md, err)
	}
	if b, err := os.ReadFile(designCanvas(root, "tele", "alpha")); err != nil || !strings.Contains(string(b), "The brief.") {
		t.Fatalf("design canvas = %q, %v", b, err)
	}
	ideaDir := filepath.Join(root, run.DocDir("tele", "alpha", "idea"))
	if _, err := os.Stat(filepath.Join(root, run.DocDir("tele", "alpha", "design"), "fig.png")); err != nil {
		t.Fatalf("image did not move: %v", err)
	}
	if _, err := os.Stat(filepath.Join(ideaDir, "content.md")); !os.IsNotExist(err) {
		t.Fatalf("idea canvas left behind: %v", err)
	}
	if _, err := os.Stat(filepath.Join(ideaDir, "thread-claude.jsonl")); err != nil {
		t.Fatalf("transcript should stay under the idea document: %v", err)
	}
	head := gitLog(t, root, "-1", "--format=%B")
	if want := "Convert idea tele/alpha to an sdlc run\n\nMoE-Run: alpha\nMoE-Project: tele\nMoE-Workflow: sdlc"; head != want {
		t.Fatalf("commit =\n%q\nwant\n%q", head, want)
	}
	for _, key := range []string{"tele/gone", "tele/went"} {
		p, s, _ := strings.Cut(key, "/")
		if md, err := run.Load(root, p, s); err != nil || md.Workflow != "idea" {
			t.Fatalf("%s changed: %+v %v", key, md, err)
		}
	}
	// The converted run is a Backlog row: design unsettled, nothing open.
	if settled, turned := rootDesignSettled(root, md, nil); settled || turned {
		t.Fatalf("converted run settled: settled=%v turn=%v", settled, turned)
	}
	if entries, err := git.Status(root); err != nil || len(entries) != 0 {
		t.Fatalf("tree after convert: %v %v", entries, err)
	}

	head1 := gitLog(t, root, "-1", "--format=%H")
	out.Reset()
	if code := Run([]string{"idea", "convert"}, &out, &errb); code != 0 || out.String() != "no open ideas to convert\n" {
		t.Fatalf("second convert: %d %q %q", code, out.String(), errb.String())
	}
	if gitLog(t, root, "-1", "--format=%H") != head1 {
		t.Fatal("second convert committed")
	}
}
