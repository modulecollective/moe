package cli

import (
	"bytes"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/modulecollective/moe/internal/agent/agenttest"
	"github.com/modulecollective/moe/internal/dash"
	"github.com/modulecollective/moe/internal/git/gittest"
	"github.com/modulecollective/moe/internal/run"
)

// designStrays is the strays/ of filingDesignFixture's run.
const designStrays = "projects/tele/runs/design-gate/strays"

// strayTurn writes a new run's canvas as a bare file under runs/, the
// brief's case.
const strayTurn = `
printf '# Wrong E\n\nkept stray text\n' > "$root/projects/tele/runs/wrong-e.md"
`

// strayFinding is the finding strayTurn earns.
const strayFinding = designStrays + "/projects/tele/runs/wrong-e.md — written at projects/tele/runs/wrong-e.md, outside what this stage may write"

// assertNoStrays checks nothing is tracked under the run's strays/ and
// the output carries no strays finding.
func assertNoStrays(t *testing.T, root, dir, out string) {
	t.Helper()
	if got := gittest.Output(t, root, "ls-files", "--", dir); got != "" {
		t.Errorf("strays/ tracks files:\n%s\noutput:\n%s", got, out)
	}
	if strings.Contains(out, "Writes outside this stage's write set") {
		t.Errorf("output carries a strays finding:\n%s", out)
	}
}

// TestStrayFollowUpFixedByFixTurn is the brief's case: a canvas written
// as a bare file under runs/ is moved to strays/, committed, and
// reported; the fix turn moves it to a canvas path, the run opens from
// it, and strays/ is empty again.
func TestStrayFollowUpFixedByFixTurn(t *testing.T) {
	root, md := filingDesignFixture(t)
	filingFake(t, strayTurn, `
d="$root/projects/tele/runs/good-e/documents/design"
mkdir -p "$d"
mv "$root/`+designStrays+`/projects/tele/runs/wrong-e.md" "$d/content.md"
`)
	code, out := runFilingDesign(t, md)
	if code != 0 {
		t.Fatalf("design exit %d:\n%s", code, out)
	}
	for _, want := range []string{strayFinding, "project-doc hygiene (headless fix turn)", "this turn edited " + designStrays + " and left 1"} {
		if !strings.Contains(out, want) {
			t.Errorf("output missing %q:\n%s", want, out)
		}
	}
	assertFilingOpened(t, root, "tele", "good-e", "tele/design-gate", "content.md")
	if got := gittest.Output(t, root, "show", "HEAD:"+run.ContentPath("tele", "good-e", "design")); !strings.Contains(got, "kept stray text") {
		t.Errorf("good-e's canvas is not the stray's text: %q", got)
	}
	if got := gittest.Output(t, root, "ls-files", "--", designStrays); got != "" {
		t.Errorf("strays/ still tracks: %s", got)
	}
	if got := gittest.Output(t, root, "log", "--format=%H", "-S", "kept stray text", "--", designStrays); got == "" {
		t.Error("the stray never reached the journal under strays/")
	}
	if _, err := os.Stat(filepath.Join(root, "projects/tele/runs/wrong-e.md")); err == nil {
		t.Error("the stray is still at the path it was written at")
	}
	assertClean(t, root)
}

// TestStrayUnfixedParksTheRun: an empty fix turn leaves the stray under
// strays/; the run parks with the finding, and the file is tracked
// there with the text the agent wrote. A later turn that writes only its
// canvas ends in the gate with the same finding.
func TestStrayUnfixedParksTheRun(t *testing.T) {
	root, md := filingDesignFixture(t)
	filingFake(t, strayTurn, "")
	code, out := runFilingDesign(t, md)
	if code == 0 {
		t.Fatalf("design exited zero with a stray left:\n%s", out)
	}
	if !strings.Contains(out, "findings survived the fix turn; parking") {
		t.Errorf("output missing the park line:\n%s", out)
	}
	if n := strings.Count(out, strayFinding); n != 2 {
		t.Errorf("finding printed %d times, want before and after the fix turn:\n%s", n, out)
	}
	kept := designStrays + "/projects/tele/runs/wrong-e.md"
	if got := gittest.Output(t, root, "show", "HEAD:"+kept); got != "# Wrong E\n\nkept stray text" {
		t.Errorf("strays/ holds %q", got)
	}
	assertClean(t, root)

	// The parked run is reported again on a turn that strays nothing.
	filingFake(t, "", "")
	code, out = runFilingDesign(t, md)
	if code == 0 {
		t.Fatalf("a turn on a run with strays exited zero:\n%s", out)
	}
	if !strings.Contains(out, strayFinding) || !strings.Contains(out, "findings survived the fix turn; parking") {
		t.Errorf("the parked stray was not reported again:\n%s", out)
	}
	assertClean(t, root)
}

// TestStrayDeletedByFixTurn: deleting the stray withdraws it.
func TestStrayDeletedByFixTurn(t *testing.T) {
	root, md := filingDesignFixture(t)
	filingFake(t, strayTurn, `rm -r "$root/`+designStrays+`"`)
	code, out := runFilingDesign(t, md)
	if code != 0 {
		t.Fatalf("design exit %d:\n%s", code, out)
	}
	if !strings.Contains(out, strayFinding) {
		t.Errorf("output missing the finding:\n%s", out)
	}
	if got := gittest.Output(t, root, "ls-files", "--", designStrays); got != "" {
		t.Errorf("strays/ still tracks: %s", got)
	}
	assertClean(t, root)
}

// TestStrayTrackedEditKeptAndReverted: an edit to a tracked file outside
// the write set is reverted and named as before, and its text is kept
// under strays/ and reported.
func TestStrayTrackedEditKeptAndReverted(t *testing.T) {
	root, md := filingDesignFixture(t)
	gittest.WriteAndCommit(t, root, "README.md", "# Bureaucracy\n", "readme")
	filingFake(t, `printf 'agent line\n' >> "$root/README.md"`, "")
	code, out := runFilingDesign(t, md)
	if code == 0 {
		t.Fatalf("design exited zero with a stray edit left:\n%s", out)
	}
	for _, want := range []string{
		"dropped edit outside this turn's write set: README.md",
		designStrays + "/README.md — written at README.md, outside what this stage may write",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("output missing %q:\n%s", want, out)
		}
	}
	if got := gittest.Output(t, root, "show", "HEAD:"+designStrays+"/README.md"); got != "# Bureaucracy\nagent line" {
		t.Errorf("strays/README.md = %q", got)
	}
	if got, _ := os.ReadFile(filepath.Join(root, "README.md")); string(got) != "# Bureaucracy\n" {
		t.Errorf("README.md changed on main: %q", got)
	}
	assertClean(t, root)
}

// TestOldHabitPathsLandUnderStrays: the retired ideas/ tree, the run's
// own followups.md, and a new file in another existing run's directory
// outside its design document are each kept under strays/.
func TestOldHabitPathsLandUnderStrays(t *testing.T) {
	root, md := filingDesignFixture(t)
	seedOwner(t, root, "tele", "bystander", "sdlc")
	filingFake(t, `
mkdir -p "$root/projects/tele/ideas"
printf 'idea\n' > "$root/projects/tele/ideas/x.md"
printf 'follow\n' > "$root/projects/tele/runs/design-gate/followups.md"
printf 'note\n' > "$root/projects/tele/runs/bystander/notes.md"
`, "")
	code, out := runFilingDesign(t, md)
	if code == 0 {
		t.Fatalf("design exited zero with strays left:\n%s", out)
	}
	for _, p := range []string{
		"projects/tele/ideas/x.md",
		"projects/tele/runs/design-gate/followups.md",
		"projects/tele/runs/bystander/notes.md",
	} {
		kept := designStrays + "/" + p
		if got := gittest.Output(t, root, "ls-files", "--", kept); got != kept {
			t.Errorf("%s not kept under strays/: %q", p, got)
		}
		if got := gittest.Output(t, root, "ls-files", "--", p); got != "" {
			t.Errorf("%s committed where it was written", p)
		}
		if want := kept + " — written at " + p; !strings.Contains(out, want) {
			t.Errorf("output missing %q:\n%s", want, out)
		}
	}
	assertClean(t, root)
}

// TestFixTurnStrayIsCaught: the first turn breaks the knowledge index
// and strays nothing; the fix turn repairs the index and writes a
// stray. The rescan reads strays/ and the run parks.
func TestFixTurnStrayIsCaught(t *testing.T) {
	root, md := filingDesignFixture(t)
	writeKnowledge(t, root, "tele", "index.md", "# Knowledge\n")
	gittest.Run(t, root, "add", "-A")
	gittest.Run(t, root, "commit", "-m", "seed knowledge")
	filingFake(t, `
mkdir -p "$root/projects/tele/knowledge/topics"
printf '# Orphan\n\nA fact.\n' > "$root/projects/tele/knowledge/topics/orphan.md"
`, `
printf '# Knowledge\n\n- [Orphan](topics/orphan.md)\n' > "$root/projects/tele/knowledge/index.md"
printf '# Wrong F\n' > "$root/projects/tele/runs/wrong-f.md"
`)
	code, out := runFilingDesign(t, md)
	if code == 0 {
		t.Fatalf("design exited zero with the fix turn's stray left:\n%s", out)
	}
	_, after, ok := strings.Cut(out, "findings survived the fix turn; parking")
	if !ok {
		t.Fatalf("output missing the park line:\n%s", out)
	}
	if want := designStrays + "/projects/tele/runs/wrong-f.md — written at projects/tele/runs/wrong-f.md"; !strings.Contains(after, want) {
		t.Errorf("surviving findings miss %q:\n%s", want, after)
	}
	if strings.Contains(after, "orphan") {
		t.Errorf("the repaired index is still reported:\n%s", after)
	}
	assertClean(t, root)
}

// legitimateTurn writes everything an sdlc stage may write: a knowledge
// topic with its index line, a lore entry, the reply file, a proposed
// stylesheet, a well-formed filing and a misplaced one. $run names the
// run.
const legitimateTurn = `
k="$root/projects/tele/knowledge"
mkdir -p "$k/topics"
printf '# Fact\n\nA fact.\n' > "$k/topics/fact.md"
printf '# Knowledge\n\n- [Fact](topics/fact.md)\n' > "$k/index.md"
mkdir -p "$root/lore"
printf -- '---\ntitle: T\napplies-when: w\n---\n\n# T\n\nB.\n' > "$root/lore/legit-fact.md"
mkdir -p "$root/projects/tele/runs/$run/feedback"
printf '# Replies\n' > "$root/projects/tele/runs/$run/feedback/replies.md"
printf '/* proposed */\n' > "$root/projects/tele/runs/$run/model-stylesheet.css"
d="$root/projects/tele/runs/ok-filed-$run/documents/design"
mkdir -p "$d"
printf '# Filed\n\nWhy.\n' > "$d/content.md"
mkdir -p "$root/projects/tele/runs/wrong-a/idea"
printf '# Misplaced\n' > "$root/projects/tele/runs/wrong-a/idea/content.md"
`

// TestLegitimateWritesLeaveNoStrays: a design turn that writes only what
// it may leaves no strays/; the misplaced canvas is the filings
// scanner's finding, not a stray.
func TestLegitimateWritesLeaveNoStrays(t *testing.T) {
	root, md := filingDesignFixture(t)
	filingFake(t, "run=design-gate\n"+legitimateTurn, `rm -r "$root/projects/tele/runs/wrong-a"`)
	code, out := runFilingDesign(t, md)
	if code != 0 {
		t.Fatalf("design exit %d:\n%s", code, out)
	}
	if !strings.Contains(out, misplacedFinding) {
		t.Errorf("the misplaced canvas was not the filings finding:\n%s", out)
	}
	assertNoStrays(t, root, designStrays, out)
	assertFilingOpened(t, root, "tele", "ok-filed-design-gate", "tele/design-gate", "content.md")
	for _, rel := range []string{"projects/tele/knowledge/topics/fact.md", "lore/legit-fact.md", "projects/tele/runs/design-gate/feedback/replies.md", "projects/tele/runs/design-gate/model-stylesheet.css"} {
		if got := gittest.Output(t, root, "ls-files", "--", rel); got != rel {
			t.Errorf("%s not committed: %q", rel, got)
		}
	}
	assertClean(t, root)
}

// TestBuildLegitimateWritesLeaveNoStrays is the same for the two-canvas
// build stage, driven end to end.
func TestBuildLegitimateWritesLeaveNoStrays(t *testing.T) {
	root := buildFixture(t, "strays-build")
	dir := t.TempDir()
	turn := filepath.Join(dir, "turn.sh")
	if err := os.WriteFile(turn, []byte("run=strays-build\n"+legitimateTurn+"rm -r \"$root/projects/tele/runs/wrong-a\"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Setenv("MOE_TEST_TURN", turn)
	agenttest.FakeOnPath(t, "claude", `#!/bin/sh
set -eu
prompt=
next=0
for a in "$@"; do
  if [ "$next" = 1 ]; then prompt=$a; next=0; fi
  case "$a" in --append-system-prompt) next=1 ;; esac
done
`+fakeBuildCanvasesSnippet("built")+`
root=${build_canvas%%/projects/*}
. "$MOE_TEST_TURN"
`)
	var out, errb bytes.Buffer
	code := openSdlcBuild("tele", "strays-build", true, "", &out, &errb)
	all := out.String() + errb.String()
	if code != 0 {
		t.Fatalf("build exit %d:\n%s", code, all)
	}
	assertNoStrays(t, root, straysRel("tele", "strays-build"), all)
	for _, rel := range []string{"lore/legit-fact.md", "projects/tele/runs/strays-build/model-stylesheet.css", run.ContentFilePath("tele", "strays-build", "build", "test.md")} {
		if got := gittest.Output(t, root, "ls-files", "--", rel); got != rel {
			t.Errorf("%s not committed: %q", rel, got)
		}
	}
	assertClean(t, root)
}

// TestReviewStagePathsLeaveNoStrays: review's own write set (an open
// intent's status.md, run.json carrying the intent link) rides the
// review commit through commitStager and nothing lands under strays/,
// while a write beside them does.
func TestReviewStagePathsLeaveNoStrays(t *testing.T) {
	root, md := reviewFixture(t)
	if _, _, err := run.EnsureDocument(root, md, "review"); err != nil {
		t.Fatal(err)
	}
	status := run.StatusPath("moe", "level-up")
	gittest.WriteFile(t, filepath.Join(root, run.ContentPath(md.Project, md.ID, "review")), reviewCanvas(`{"status":"ready","serves":"level-up"}`))
	gittest.WriteFile(t, filepath.Join(root, status), "2026-12-07\n- Reviewed.\n")
	gittest.WriteFile(t, filepath.Join(root, "projects/moe/runs/level-up/notes.md"), "beside the status\n")
	var errb bytes.Buffer
	s := &stageSession{root: root, projectID: "moe", runID: md.ID, docID: "review", md: md, agentName: "claude", stderr: &errb,
		opts: stageSessionOpts{ExtraStagePaths: reviewStagePaths}}
	if err := s.commitStager(root, nil); err != nil {
		t.Fatalf("commitStager: %v\n%s", err, errb.String())
	}
	got := strings.Fields(gittest.Output(t, root, "show", "--name-only", "--format=", "HEAD"))
	strays := straysRel("moe", md.ID)
	want := []string{
		run.ContentPath("moe", md.ID, "review"),
		filepath.Join(run.Dir("moe", md.ID), "run.json"),
		status,
		strays + "/projects/moe/runs/level-up/notes.md",
	}
	for _, w := range want {
		if !slices.Contains(got, w) {
			t.Errorf("review commit lacks %s: %v", w, got)
		}
	}
	for _, p := range got {
		if strings.HasPrefix(p, strays+"/") && p != strays+"/projects/moe/runs/level-up/notes.md" {
			t.Errorf("unexpected stray %s", p)
		}
	}
	if !slices.Contains(s.projectDocsTouched, straysScanner) {
		t.Errorf("touched = %v, want strays", s.projectDocsTouched)
	}
	assertClean(t, root)
}

// TestToolDirtIsNotAStray: the agent tools' files (.claude and .codex
// paths at any depth), anything that is not a regular file, and empty
// files stay where they are; the turn closes clean with no strays/. The
// empty mode-0444 .mcp.json and .gitconfig are what the Claude sandbox's
// /dev/null masks leave on disk as the harness sees them. The sandbox
// plants them at tree roots today; the subdirectory one shows the rule
// does not depend on where they sit.
func TestToolDirtIsNotAStray(t *testing.T) {
	root, md := filingDesignFixture(t)
	filingFake(t, `
mkdir -p "$root/.claude" "$root/sub/.claude/.cc-writes" "$root/.codex" "$root/projects/tele"
printf 'x\n' > "$root/.claude/x"
printf 'y\n' > "$root/sub/.claude/.cc-writes/y"
printf 'z\n' > "$root/.codex/z"
ln -s /nonexistent "$root/dangling-link"
for f in "$root/.mcp.json" "$root/.gitconfig" "$root/projects/tele/.mcp.json"; do
  : > "$f"; chmod 0444 "$f"
done
`, "")
	code, out := runFilingDesign(t, md)
	if code != 0 {
		t.Fatalf("design exit %d:\n%s", code, out)
	}
	assertNoStrays(t, root, designStrays, out)
	if strings.Contains(out, "structural finding") {
		t.Errorf("tool dirt raised a finding:\n%s", out)
	}
	assertClean(t, root)
}

// TestStagedStrayIsNotCommittedInPlace: a stray the agent staged in the
// index itself, new or edited, is kept under strays/ and unstaged, so
// the turn commit, which takes the whole index, never carries it where
// it was written.
func TestStagedStrayIsNotCommittedInPlace(t *testing.T) {
	root, md := filingDesignFixture(t)
	if _, _, err := run.EnsureDocument(root, md, "design"); err != nil {
		t.Fatal(err)
	}
	gittest.WriteAndCommit(t, root, "README.md", "# Bureaucracy\n", "readme")
	writeStageCanvas(t, root, md, "design", "# Design\n\nbody\n")
	gittest.WriteFile(t, filepath.Join(root, "staged-new.md"), "new\n")
	gittest.WriteFile(t, filepath.Join(root, "README.md"), "# Bureaucracy\nedited\n")
	gittest.Run(t, root, "add", "--", "staged-new.md", "README.md")
	var errb bytes.Buffer
	s := &stageSession{root: root, projectID: "tele", runID: md.ID, docID: "design", md: md, agentName: "claude", stderr: &errb,
		opts: stageSessionOpts{ExtraStagePaths: stageCommitPathsPresent}}
	if err := s.commitStager(root, nil); err != nil {
		t.Fatalf("commitStager: %v\n%s", err, errb.String())
	}
	got := strings.Fields(gittest.Output(t, root, "show", "--name-only", "--format=", "HEAD"))
	for _, p := range []string{"staged-new.md", "README.md"} {
		if slices.Contains(got, p) {
			t.Errorf("turn commit carries %s in place: %v", p, got)
		}
		if !slices.Contains(got, designStrays+"/"+p) {
			t.Errorf("turn commit lacks strays/%s: %v", p, got)
		}
	}
	if _, err := os.Stat(filepath.Join(root, "staged-new.md")); err == nil {
		t.Error("the staged new file is still where it was written")
	}
	if b, _ := os.ReadFile(filepath.Join(root, "README.md")); string(b) != "# Bureaucracy\n" {
		t.Errorf("README.md not reverted: %q", b)
	}
	assertClean(t, root)
}

// TestInteractiveStrayRefusesTheTurn: an interactive session that
// strays exits non-zero with the finding, the file committed under
// strays/.
func TestInteractiveStrayRefusesTheTurn(t *testing.T) {
	root := seedCaptureRun(t, dash.IntentWorkflow, "shelf-note")
	filingFake(t, strayTurn, "")
	var out, errb bytes.Buffer
	if code := Run([]string{"intent", "edit", "--chat", "tele/shelf-note"}, &out, &errb); code == 0 {
		t.Fatalf("a stray let the turn exit zero:\n%s", errb.String())
	}
	strays := straysRel("tele", "shelf-note")
	for _, want := range []string{strays + "/projects/tele/runs/wrong-e.md — written at projects/tele/runs/wrong-e.md", "Re-run this stage"} {
		if !strings.Contains(errb.String(), want) {
			t.Errorf("stderr missing %q:\n%s", want, errb.String())
		}
	}
	if got := gittest.Output(t, root, "ls-files", "--", strays+"/projects/tele/runs/wrong-e.md"); got == "" {
		t.Fatal("the stray was not committed under strays/")
	}
}

// TestFailedTurnReportsStray: a turn that strays and exits non-zero
// prints the finding through the unclean-turn report.
func TestFailedTurnReportsStray(t *testing.T) {
	root, md := filingDesignFixture(t)
	filingFake(t, strayTurn+"exit 3\n", "")
	code, out := runFilingDesign(t, md)
	if code == 0 {
		t.Fatalf("a failed turn exited zero:\n%s", out)
	}
	for _, want := range []string{"this turn did not end cleanly", strayFinding} {
		if !strings.Contains(out, want) {
			t.Errorf("output missing %q:\n%s", want, out)
		}
	}
	if got := gittest.Output(t, root, "ls-files", "--", designStrays+"/projects/tele/runs/wrong-e.md"); got == "" {
		t.Fatal("the stray was not committed under strays/")
	}
	assertClean(t, root)
}

// TestPromptNamesStraysContract: every stage prompt, with a clone,
// read-only or writable, or without one, names where a write outside the
// write set goes and that it sends the turn back.
func TestPromptNamesStraysContract(t *testing.T) {
	root := newTestBureaucracy(t)
	md := &run.Metadata{ID: "fix-it", Project: "tele", Workflow: sdlcWorkflow}
	want := "A file written or edited at a bureaucracy path this prompt does not name\nas writable is moved under `projects/tele/runs/fix-it/strays/` and sends the turn back."
	for _, tc := range []struct {
		clone    string
		readOnly bool
	}{{"", false}, {"/clone", false}, {"/clone", true}} {
		got, _, err := buildSystemPrompt(root, md, "design", tc.clone, tc.readOnly, "claude")
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(got, want) {
			t.Errorf("clone=%q readOnly=%v: prompt lacks the strays contract", tc.clone, tc.readOnly)
		}
	}
}
