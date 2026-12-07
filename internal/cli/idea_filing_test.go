package cli

import (
	"bytes"
	"fmt"
	"html"
	"io"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/modulecollective/moe/internal/agent"
	"github.com/modulecollective/moe/internal/dash"
	"github.com/modulecollective/moe/internal/git/gittest"
	"github.com/modulecollective/moe/internal/lore"
	"github.com/modulecollective/moe/internal/run"
	"github.com/modulecollective/moe/internal/runopen"
	"github.com/modulecollective/moe/internal/serve"
	"github.com/modulecollective/moe/internal/trailers"
	"github.com/modulecollective/moe/internal/trailers/trailerstest"
)

func assertCommitPaths(t *testing.T, root, ref string, want ...string) {
	t.Helper()
	got := strings.Fields(gittest.Output(t, root, "diff-tree", "--no-commit-id", "--name-only", "-r", ref))
	want = slices.Clone(want)
	slices.Sort(want)
	if !slices.Equal(got, want) {
		t.Fatalf("%s paths = %v, want %v", ref, got, want)
	}
}

// quietFakeClaudeScript writes only the canvas — a session that files
// nothing, which is what most session ends look like.
const quietFakeClaudeScript = `#!/bin/sh
prompt=
next=0
for a in "$@"; do
  if [ "$next" = "1" ]; then prompt=$a; next=0; fi
  case "$a" in --append-system-prompt) next=1 ;; esac
done
canvas=$(printf '%s' "$prompt" | awk '/Your canvas for this document is the single file:/ {getline; gsub(/^ +| +$/, ""); print; exit}')
[ -n "$canvas" ] || exit 1
printf 'another turn\n' >> "$canvas"
exit 0
`

// filingFakeClaudeScript appends a line to the turn's canvas, then
// sources $MOE_TEST_TURN — or $MOE_TEST_FIX when the kickoff is the
// hygiene gate's fix turn — with $root set to the session worktree, so
// each test scripts what the agent files at its natural paths.
const filingFakeClaudeScript = `#!/bin/sh
set -eu
prompt=
next=0
fix=0
for a in "$@"; do
  if [ "$next" = 1 ]; then prompt=$a; next=0; fi
  case "$a" in --append-system-prompt) next=1 ;; esac
  case "$a" in *"Repair only the structural findings"*) fix=1 ;; esac
done
canvas=$(printf '%s' "$prompt" | awk '/Your canvas for this document is the single file:/ {getline; gsub(/^ +| +$/, ""); print; exit}')
[ -n "$canvas" ] || exit 1
root=${canvas%%/projects/*}
printf '\nturn (fix=%s)\n' "$fix" >> "$canvas"
if [ "$fix" = 1 ]; then . "$MOE_TEST_FIX"; else . "$MOE_TEST_TURN"; fi
`

// filingFake installs filingFakeClaudeScript with the given turn and
// fix-turn bodies.
func filingFake(t *testing.T, turn, fix string) {
	t.Helper()
	dir := t.TempDir()
	for name, body := range map[string]string{"turn.sh": turn, "fix.sh": fix} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body+"\n:\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("MOE_TEST_TURN", filepath.Join(dir, "turn.sh"))
	t.Setenv("MOE_TEST_FIX", filepath.Join(dir, "fix.sh"))
	t.Setenv("MOE_FORCE_AGENT", "")
	fakeClaudeOnPath(t, filingFakeClaudeScript)
}

// seedCaptureRun stands up a bureaucracy with one document-only capture
// run, ready for an `edit --chat` session.
func seedCaptureRun(t *testing.T, workflow, runID string) string {
	t.Helper()
	root := newTestBureaucracy(t)
	markBureaucracy(t, root)
	gittest.Run(t, root, "add", "bureaucracy.conf")
	gittest.Run(t, root, "commit", "-m", "mark bureaucracy")
	trailerstest.SeedRun(t, root, "tele", runID, workflow, run.StatusInProgress)
	t.Setenv("MOE_HOME", root)
	t.Setenv("NO_COLOR", "1")
	noEditor(t)
	return root
}

// ideaOpenCommit returns the commit that opened projectID/slug.
func ideaOpenCommit(t *testing.T, root, projectID, slug string) string {
	t.Helper()
	out := strings.Fields(gittest.Output(t, root, "log", "--format=%H", "--all-match",
		"--grep", "^MoE-Run: "+slug+"$", "--grep", "^MoE-Kind: open$", "--grep", "^MoE-Project: "+projectID+"$"))
	if len(out) != 1 {
		t.Fatalf("open commits for %s/%s = %v, want one", projectID, slug, out)
	}
	return out[0]
}

// assertIdeaOpened checks projectID/slug is an idea run whose own open
// commit names from in MoE-From-Run and carries exactly files.
func assertIdeaOpened(t *testing.T, root, projectID, slug, from string, files ...string) {
	t.Helper()
	md, err := run.Load(root, projectID, slug)
	if err != nil {
		t.Fatalf("idea %s/%s not opened: %v", projectID, slug, err)
	}
	if md.Workflow != dash.IdeaWorkflow || md.Status != run.StatusInProgress {
		t.Fatalf("idea %s/%s = %s/%s, want an in-progress idea", projectID, slug, md.Workflow, md.Status)
	}
	sha := ideaOpenCommit(t, root, projectID, slug)
	body := gittest.Output(t, root, "log", "-1", "--format=%B", sha)
	if !slices.Contains(strings.Split(body, "\n"), "MoE-From-Run: "+from) {
		t.Fatalf("open commit of %s/%s lacks MoE-From-Run %s:\n%s", projectID, slug, from, body)
	}
	want := []string{filepath.Join(run.Dir(projectID, slug), "run.json")}
	for _, f := range files {
		want = append(want, filepath.Join(run.DocDir(projectID, slug, "idea"), f))
	}
	assertCommitPaths(t, root, sha, want...)
}

func assertClean(t *testing.T, root string) {
	t.Helper()
	if st := gittest.Output(t, root, "status", "--porcelain"); strings.TrimSpace(st) != "" {
		t.Fatalf("tree dirty after the turn:\n%s", st)
	}
}

const pngBytes = "\x89PNG\r\n\x1a\nfake"

// TestChatTurnOpensFiledIdeaAndCommitsLore drives `idea edit --chat` and
// `intent edit --chat` through the real session: a turn that writes a
// new idea canvas with an image beside it, adds a lore entry, edits one
// and deletes another leaves an opened idea (its own open commit, image
// tracked, listed by `moe idea list`) and all three lore changes in the
// turn commit. A second, quiet session opens nothing more.
func TestChatTurnOpensFiledIdeaAndCommitsLore(t *testing.T) {
	for _, tc := range []struct{ workflow, slug string }{
		{dash.IdeaWorkflow, "shelf-note"},
		{dash.IntentWorkflow, "sharpen-me"},
	} {
		t.Run(tc.workflow, func(t *testing.T) {
			root := seedCaptureRun(t, tc.workflow, tc.slug)
			gittest.WriteAndCommit(t, root, "lore/old-a.md", "---\ntitle: A\napplies-when: a\n---\n\n# A\n\nBody a.\n", "seed lore a")
			gittest.WriteAndCommit(t, root, "lore/old-b.md", "---\ntitle: B\napplies-when: b\n---\n\n# B\n\nBody b.\n", "seed lore b")
			filingFake(t, `
d="$root/projects/tele/runs/chase-the-thing/documents/idea"
mkdir -p "$d"
printf '# Chase the thing\n\nThe report omits expired records.\n\n![flow](flow.png)\n' > "$d/content.md"
printf '\211PNG\r\n\032\nfake' > "$d/flow.png"
printf -- '---\ntitle: New fact\napplies-when: always\ndiscovered-in: tele/runs/x\n---\n\n# New fact\n\nBody.\n' > "$root/lore/new-fact.md"
printf '\nAmended.\n' >> "$root/lore/old-a.md"
rm "$root/lore/old-b.md"
`, "")

			var out, errb bytes.Buffer
			if code := Run([]string{tc.workflow, "edit", "--chat", "tele/" + tc.slug}, &out, &errb); code != 0 {
				t.Fatalf("exit=%d stderr=%q stdout=%q", code, errb.String(), out.String())
			}
			assertIdeaOpened(t, root, "tele", "chase-the-thing", "tele/"+tc.slug, "content.md", "flow.png")
			if got, err := os.ReadFile(filepath.Join(root, run.DocDir("tele", "chase-the-thing", "idea"), "flow.png")); err != nil || string(got) != pngBytes {
				t.Fatalf("image not carried byte-for-byte (err=%v): %q", err, got)
			}
			turn := gittest.Output(t, root, "log", "-1", "--format=%H", "--grep", "^MoE-Kind: turn$")
			names := gittest.Output(t, root, "diff-tree", "--no-commit-id", "--name-status", "-r", turn)
			for _, want := range []string{"A\tlore/new-fact.md", "M\tlore/old-a.md", "D\tlore/old-b.md"} {
				if !strings.Contains(names, want) {
					t.Errorf("turn commit missing %q:\n%s", want, names)
				}
			}
			assertClean(t, root)

			out.Reset()
			if code := Run([]string{"idea", "list"}, &out, &errb); code != 0 || !strings.Contains(out.String(), "chase-the-thing") {
				t.Fatalf("idea list (exit %d) misses the opened idea:\n%s", code, out.String())
			}

			fakeClaudeOnPath(t, quietFakeClaudeScript)
			if code := Run([]string{tc.workflow, "edit", "--chat", "tele/" + tc.slug}, &out, &errb); code != 0 {
				t.Fatalf("second session exit=%d stderr=%q", code, errb.String())
			}
			ideas := 0
			mds, err := run.Scan(root)
			if err != nil {
				t.Fatal(err)
			}
			for _, md := range mds {
				if md.Workflow == dash.IdeaWorkflow && md.ID != tc.slug {
					ideas++
				}
			}
			if ideas != 1 {
				t.Fatalf("filed ideas after a quiet second session = %d, want 1", ideas)
			}
		})
	}
}

// filingDesignFixture is designFixture plus a second registered project,
// for a headless sdlc design turn whose fake agent files through
// filingFake.
func filingDesignFixture(t *testing.T) (string, *run.Metadata) {
	t.Helper()
	root, md, _ := designFixture(t, "")
	gittest.WriteAndCommit(t, root, "projects/other/project.json", "{\"id\":\"other\"}\n", "register other")
	return root, md
}

func runFilingDesign(t *testing.T, md *run.Metadata) (int, string) {
	t.Helper()
	var out, errb bytes.Buffer
	code := openSdlcDesign(md.Project, md.ID, true, "", &out, &errb)
	return code, out.String() + errb.String()
}

// TestHeadlessTurnOpensIdeasAcrossProjects: an sdlc design turn files
// one idea in its own project and one in another registered project;
// both open with the source run in MoE-From-Run. An sdlc stage commits
// lore edits too.
func TestHeadlessTurnOpensIdeasAcrossProjects(t *testing.T) {
	root, md := filingDesignFixture(t)
	filingFake(t, `
for p in tele other; do
  d="$root/projects/$p/runs/filed-in-$p/documents/idea"
  mkdir -p "$d"
  printf '# Filed in %s\n\nWhy it matters.\n' "$p" > "$d/content.md"
done
mkdir -p "$root/lore"
printf -- '---\ntitle: T\napplies-when: w\n---\n\n# T\n\nB.\n' > "$root/lore/sdlc-fact.md"
`, "")
	if code, out := runFilingDesign(t, md); code != 0 {
		t.Fatalf("design exit %d:\n%s", code, out)
	}
	assertIdeaOpened(t, root, "tele", "filed-in-tele", "tele/design-gate", "content.md")
	assertIdeaOpened(t, root, "other", "filed-in-other", "tele/design-gate", "content.md")
	if got := gittest.Output(t, root, "ls-files", "lore/sdlc-fact.md"); got != "lore/sdlc-fact.md" {
		t.Fatalf("sdlc turn did not commit its lore entry: %q", got)
	}
	assertClean(t, root)
}

// TestUnopenableCanvasFixTurnOpensIt: a headless turn that writes an idea
// under an invalid slug and another with an empty canvas has both
// committed unopened; the gate's one fix turn renames one and fills the
// other, both open, and the turn exits zero. The first canvas's text
// stays in the journal under its first path.
func TestUnopenableCanvasFixTurnOpensIt(t *testing.T) {
	root, md := filingDesignFixture(t)
	filingFake(t, `
d="$root/projects/tele/runs/Bad_Slug/documents/idea"
mkdir -p "$d"
printf '# Misnamed\n\nkept text\n' > "$d/content.md"
e="$root/projects/tele/runs/empty-one/documents/idea"
mkdir -p "$e"
: > "$e/content.md"
`, `
mv "$root/projects/tele/runs/Bad_Slug" "$root/projects/tele/runs/good-slug"
printf '# Filled\n\nNow it says something.\n' > "$root/projects/tele/runs/empty-one/documents/idea/content.md"
`)
	code, out := runFilingDesign(t, md)
	if code != 0 {
		t.Fatalf("design exit %d:\n%s", code, out)
	}
	for _, want := range []string{
		"projects/tele/runs/Bad_Slug/documents/idea/content.md — slug \"Bad_Slug\" is not a run id",
		"projects/tele/runs/empty-one/documents/idea/content.md — the canvas is empty",
		"project-doc hygiene (headless fix turn)",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("output missing %q:\n%s", want, out)
		}
	}
	assertIdeaOpened(t, root, "tele", "good-slug", "tele/design-gate", "content.md")
	assertIdeaOpened(t, root, "tele", "empty-one", "tele/design-gate", "content.md")
	if got := gittest.Output(t, root, "ls-tree", "-r", "--name-only", "HEAD", "projects/tele/runs/Bad_Slug"); got != "" {
		t.Fatalf("renamed canvas still tracked at its old path: %s", got)
	}
	if got := gittest.Output(t, root, "log", "--format=%H", "-S", "kept text", "--", "projects/tele/runs/Bad_Slug"); got == "" {
		t.Fatal("the unopened canvas never reached the journal")
	}
	assertClean(t, root)
}

// TestUnfixedFindingsParkTheRun: when the fix turn leaves the findings —
// an unopened canvas and a misshapen lore entry — the run parks with
// them printed, and both files are committed.
func TestUnfixedFindingsParkTheRun(t *testing.T) {
	root, md := filingDesignFixture(t)
	filingFake(t, `
d="$root/projects/tele/runs/Bad_Slug/documents/idea"
mkdir -p "$d"
printf '# Misnamed\n' > "$d/content.md"
mkdir -p "$root/lore"
printf -- '---\ntitle: No applies\n---\n\n' > "$root/lore/Bad_Name.md"
`, "")
	code, out := runFilingDesign(t, md)
	if code == 0 {
		t.Fatalf("design exited zero with findings left:\n%s", out)
	}
	for _, want := range []string{
		"findings survived the fix turn; parking",
		"projects/tele/runs/Bad_Slug/documents/idea/content.md",
		"lore/Bad_Name.md — filename is not a slug",
		"lore/Bad_Name.md — frontmatter has no nonempty applies-when:",
		"lore/Bad_Name.md — body is empty",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("output missing %q:\n%s", want, out)
		}
	}
	for _, rel := range []string{"projects/tele/runs/Bad_Slug/documents/idea/content.md", "lore/Bad_Name.md"} {
		if got := gittest.Output(t, root, "ls-files", rel); got != rel {
			t.Errorf("%s not committed: %q", rel, got)
		}
	}
}

// TestInteractiveUnopenableCanvasRefusesTheTurn: an interactive session
// gets no fix turn; it exits non-zero with the finding, the canvas
// committed where it sits.
func TestInteractiveUnopenableCanvasRefusesTheTurn(t *testing.T) {
	root := seedCaptureRun(t, dash.IdeaWorkflow, "shelf-note")
	filingFake(t, `
d="$root/projects/tele/runs/blank-idea/documents/idea"
mkdir -p "$d"
printf '\n\n' > "$d/content.md"
`, "")
	var out, errb bytes.Buffer
	if code := Run([]string{"idea", "edit", "--chat", "tele/shelf-note"}, &out, &errb); code == 0 {
		t.Fatalf("an unopenable canvas let the turn exit zero:\n%s", errb.String())
	}
	for _, want := range []string{"blank-idea/documents/idea/content.md — the canvas is empty", "Re-run this stage"} {
		if !strings.Contains(errb.String(), want) {
			t.Errorf("stderr missing %q:\n%s", want, errb.String())
		}
	}
	if _, err := os.Stat(filepath.Join(root, run.Dir("tele", "blank-idea"), "run.json")); err == nil {
		t.Fatal("an empty canvas opened")
	}
	if got := gittest.Output(t, root, "ls-files", run.ContentPath("tele", "blank-idea", "idea")); got == "" {
		t.Fatal("the empty canvas was not committed")
	}
}

// TestCollidingCanvasesNeverOpenUnderAnotherID: a canvas under a slug
// used only in history, one written into an existing sdlc run's
// directory, and one overwriting another idea's canvas. None opens; the
// last two move to <slug>.collision with the overwritten canvas
// restored; each is a finding. The fix turn moves all three to free
// slugs, they open, and no .collision directory remains.
func TestCollidingCanvasesNeverOpenUnderAnotherID(t *testing.T) {
	root, md := filingDesignFixture(t)
	gittest.Run(t, root, "commit", "--allow-empty", "-m", "Old run\n\n"+trailers.Block{Project: "tele", Run: "gone-run"}.String())
	if _, err := runopen.Open(root, "tele", run.Options{ID: "existing-idea", Workflow: "idea",
		SeedDocs: map[string]string{"idea": "# Existing\n\nOriginal.\n"}}); err != nil {
		t.Fatal(err)
	}
	if _, err := runopen.Open(root, "tele", run.Options{ID: "other-run", Workflow: "sdlc",
		SeedDocs: map[string]string{"design": "# Other\n"}}); err != nil {
		t.Fatal(err)
	}
	original := gittest.Output(t, root, "show", "HEAD:"+run.ContentPath("tele", "existing-idea", "idea"))
	filingFake(t, `
r="$root/projects/tele/runs"
mkdir -p "$r/gone-run/documents/idea" "$r/other-run/documents/idea"
printf '# Reused\n\nhistory slug\n' > "$r/gone-run/documents/idea/content.md"
printf '# Into other\n\nexisting dir\n' > "$r/other-run/documents/idea/content.md"
printf '# Overwrite\n\nclobber\n' > "$r/existing-idea/documents/idea/content.md"
`, `
r="$root/projects/tele/runs"
mv "$r/gone-run" "$r/fresh-a"
mv "$r/other-run.collision" "$r/fresh-b"
mv "$r/existing-idea.collision" "$r/fresh-c"
`)
	code, out := runFilingDesign(t, md)
	if code != 0 {
		t.Fatalf("design exit %d:\n%s", code, out)
	}
	for _, want := range []string{
		"projects/tele/runs/gone-run/documents/idea/content.md — slug \"gone-run\" was already used in project tele's history",
		"projects/tele/runs/other-run.collision/documents/idea/content.md — it was written into existing run tele/other-run",
		"projects/tele/runs/existing-idea.collision/documents/idea/content.md — it was written into existing run tele/existing-idea",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("output missing %q:\n%s", want, out)
		}
	}
	for _, slug := range []string{"fresh-a", "fresh-b", "fresh-c"} {
		assertIdeaOpened(t, root, "tele", slug, "tele/design-gate", "content.md")
	}
	if got := gittest.Output(t, root, "show", "HEAD:"+run.ContentPath("tele", "existing-idea", "idea")); got != original {
		t.Fatalf("overwritten canvas not restored:\n%s", got)
	}
	if got := gittest.Output(t, root, "ls-tree", "-r", "--name-only", "HEAD", "projects/tele/runs/other-run/documents"); strings.Contains(got, "/idea/") {
		t.Fatalf("existing run gained an idea document: %s", got)
	}
	if got := gittest.Output(t, root, "ls-tree", "--name-only", "HEAD", "projects/tele/runs/"); strings.Contains(got, ".collision") {
		t.Fatalf("a .collision directory remains:\n%s", got)
	}
	// None of the three ever opened under the taken ids.
	for _, slug := range []string{"gone-run", "other-run", "existing-idea"} {
		if log := gittest.Output(t, root, "log", "--format=%H", "--all-match", "--grep", "^MoE-Run: "+slug+"$", "--grep", "^MoE-From-Run:"); log != "" {
			t.Errorf("an idea opened under taken id %s: %s", slug, log)
		}
	}
	assertClean(t, root)
}

// TestOldScratchFilesAreLeftAlone: a run carrying followups.md and
// feedback/lore.md with unchecked entries finishes a turn with both
// byte-identical, and nothing is opened or promoted from them.
func TestOldScratchFilesAreLeftAlone(t *testing.T) {
	root, md := filingDesignFixture(t)
	followups := filepath.Join(run.Dir("tele", md.ID), "followups.md")
	feedback := filepath.Join(run.Dir("tele", md.ID), "feedback", "lore.md")
	bodies := map[string]string{
		followups: "- [ ] `old-entry` — An old followup\n",
		feedback:  "- [ ] `old-fact` — An old fact\n\n  applies-when: never\n",
	}
	for rel, body := range bodies {
		gittest.WriteAndCommit(t, root, rel, body, "old scratch file")
	}
	filingFake(t, "", "")
	if code, out := runFilingDesign(t, md); code != 0 {
		t.Fatalf("design exit %d:\n%s", code, out)
	}
	for rel, body := range bodies {
		if got, err := os.ReadFile(filepath.Join(root, rel)); err != nil || string(got) != body {
			t.Errorf("%s changed (err=%v):\n%s", rel, err, got)
		}
	}
	if _, err := os.Stat(filepath.Join(root, run.Dir("tele", "old-entry"))); !os.IsNotExist(err) {
		t.Errorf("an idea opened from followups.md: %v", err)
	}
	if _, err := os.Stat(filepath.Join(root, lore.DirRel)); !os.IsNotExist(err) {
		t.Errorf("lore promoted from feedback/lore.md: %v", err)
	}
}

// TestOpenFiledIdeaFailureLeavesTheCanvas: when the open commit is
// refused, nothing is opened, run.json is gone, nothing stays staged, and
// the agent's canvas and image are untouched for the turn commit to
// carry.
func TestOpenFiledIdeaFailureLeavesTheCanvas(t *testing.T) {
	root := newTestBureaucracy(t)
	gittest.WriteAndCommit(t, root, "projects/tele/project.json", "{\"id\":\"tele\"}\n", "register tele")
	canvas := filepath.Join(root, run.ContentPath("tele", "refused", "idea"))
	writeFile(t, canvas, "# Refused\n\nbody\n")
	writeFile(t, filepath.Join(filepath.Dir(canvas), "img.png"), pngBytes)
	installCreateFailureHook(t, root, `if [ "$(head -n 1 "$1")" = "Open run tele/refused" ]; then exit 1; fi
`)
	var errb bytes.Buffer
	paths, err := commitFilings(root, &run.Metadata{Project: "tele", ID: "source"}, &errb)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(paths, "projects/tele/runs/refused") {
		t.Fatalf("write set %v misses the unopened canvas", paths)
	}
	if !strings.Contains(errb.String(), "idea tele/refused not opened") {
		t.Fatalf("stderr = %q", errb.String())
	}
	if _, err := os.Stat(filepath.Join(root, run.Dir("tele", "refused"), "run.json")); !os.IsNotExist(err) {
		t.Fatalf("run.json left behind: %v", err)
	}
	if staged := gittest.Output(t, root, "diff", "--cached", "--name-only"); staged != "" {
		t.Fatalf("index holds %s", staged)
	}
	if got, err := os.ReadFile(canvas); err != nil || string(got) != "# Refused\n\nbody\n" {
		t.Fatalf("canvas changed (err=%v): %q", err, got)
	}
}

func TestIdeaOpenProblem(t *testing.T) {
	root := newTestBureaucracy(t)
	gittest.WriteAndCommit(t, root, "projects/tele/project.json", "{\"id\":\"tele\"}\n", "register tele")
	gittest.WriteAndCommit(t, root, "projects/_cabinet/project.json", "{}\n", "leftover")
	gittest.Run(t, root, "commit", "--allow-empty", "-m", "Old\n\n"+trailers.Block{Project: "tele", Run: "used"}.String())
	for _, slug := range []string{"fine", "used", "Upper", "empty", "x.collision", "x.collision-2"} {
		body := "# Title\n"
		if slug == "empty" {
			body = " \n"
		}
		writeFile(t, filepath.Join(root, run.ContentPath("tele", slug, "idea")), body)
	}
	writeFile(t, filepath.Join(root, run.ContentPath("_cabinet", "first", "idea")), "# T\n")
	writeFile(t, filepath.Join(root, run.ContentPath("nowhere", "first", "idea")), "# T\n")
	for _, tc := range []struct{ project, slug, want string }{
		{"tele", "fine", ""},
		{"tele", "used", "already used in project tele's history"},
		{"tele", "Upper", "is not a run id"},
		{"tele", "empty", "the canvas is empty"},
		{"tele", "x.collision", "written into existing run tele/x"},
		{"tele", "x.collision-2", "written into existing run tele/x"},
		{"_cabinet", "first", "is not registered"},
		{"nowhere", "first", "is not registered"},
	} {
		got := ideaOpenProblem(root, tc.project, tc.slug)
		if (tc.want == "") != (got == "") || !strings.Contains(got, tc.want) {
			t.Errorf("%s/%s: problem %q, want %q", tc.project, tc.slug, got, tc.want)
		}
	}
	// The scan reports every unopened canvas but the openable one's
	// fallback, in path order, and a run directory with a run.json never.
	found, err := scanUnopenedIdeas(root)
	if err != nil {
		t.Fatal(err)
	}
	if len(found) != 8 {
		t.Fatalf("scan found %d, want 8: %+v", len(found), found)
	}
	// A directory without project.json does not break the run scan.
	if _, err := run.Scan(root); err != nil {
		t.Fatalf("run.Scan over unopened canvases: %v", err)
	}
}

// TestHarvestVerbsAreGone: the manual harvest verb is unregistered on
// every workflow that carried it.
func TestHarvestVerbsAreGone(t *testing.T) {
	for _, wf := range []string{"sdlc", "idea", "intent", "chat"} {
		g, err := LookupGroup(wf)
		if err != nil {
			t.Fatalf("%s: %v", wf, err)
		}
		if _, ok := g.commands["harvest"]; ok {
			t.Errorf("moe %s harvest is still registered", wf)
		}
		var out, errb bytes.Buffer
		if code := Run([]string{wf, "harvest", "tele/x"}, &out, &errb); code == 0 {
			t.Errorf("moe %s harvest exited zero", wf)
		}
	}
}

// TestBoardShowsOpenedIdeas drives the real server (serveOptions, so the
// real runFollowups) over a bureaucracy where an `idea edit --chat` turn
// opened an idea with an image and a mermaid block, wrote a lore entry
// with a mermaid block, and left an unopened canvas under a project
// directory with no project.json. The source run's page lists the idea
// with its status, the idea's canvas serves the image and the diagram,
// the lore page draws its diagram, and the dashboard, project listing
// and run scan all still work.
func TestBoardShowsOpenedIdeas(t *testing.T) {
	root := seedCaptureRun(t, dash.IdeaWorkflow, "shelf-note")
	filingFake(t, `
d="$root/projects/tele/runs/chase-the-thing/documents/idea"
mkdir -p "$d"
printf '# Chase the thing\n\n![flow](flow.png)\n\n`+"```"+`mermaid\nflowchart LR\n  A --> B\n`+"```"+`\n' > "$d/content.md"
printf '\211PNG\r\n\032\nfake' > "$d/flow.png"
mkdir -p "$root/lore"
printf -- '---\ntitle: Drawn fact\napplies-when: always\n---\n\n# Drawn fact\n\n`+"```"+`mermaid\nflowchart LR\n  C --> D\n`+"```"+`\n' > "$root/lore/drawn-fact.md"
`, "")
	var out, errb bytes.Buffer
	if code := Run([]string{"idea", "edit", "--chat", "tele/shelf-note"}, &out, &errb); code != 0 {
		t.Fatalf("exit=%d stderr=%q", code, errb.String())
	}
	// An unopened canvas under an unregistered project directory, committed
	// the way the gate leaves one.
	gittest.WriteAndCommit(t, root, run.ContentPath("ghost", "lost-idea", "idea"), "# Lost\n", "unopened canvas")

	s, err := serve.New(serveOptions(root, io.Discard, io.Discard))
	if err != nil {
		t.Fatal(err)
	}
	get := func(path string) string {
		t.Helper()
		res := httptest.NewRecorder()
		s.Handler().ServeHTTP(res, httptest.NewRequest("GET", path, nil))
		if res.Code != 200 {
			t.Fatalf("GET %s = %d\n%s", path, res.Code, res.Body.String())
		}
		return res.Body.String()
	}
	page := get("/run/tele/shelf-note")
	for _, want := range []string{"<h2>Followups</h2>", `href="/run/tele/chase-the-thing">tele/chase-the-thing</a>`, "<span>Chase the thing</span>", `<span class="status-label">Stopped</span>`} {
		if !strings.Contains(page, want) {
			t.Errorf("source run page missing %q:\n%s", want, page)
		}
	}
	canvas := get("/run/tele/chase-the-thing/canvas/idea")
	if !strings.Contains(canvas, `data-diagram="mermaid"`) {
		t.Error("idea canvas lost its mermaid block")
	}
	src := regexp.MustCompile(`<img src="([^"]+)" alt="flow"`).FindStringSubmatch(canvas)
	if src == nil {
		t.Fatalf("idea canvas has no image:\n%s", canvas)
	}
	if img := get(html.UnescapeString(src[1])); img != pngBytes {
		t.Fatalf("image bytes = %q", img)
	}
	if lorePage := get("/lore/drawn-fact"); !strings.Contains(lorePage, `data-diagram="mermaid"`) {
		t.Errorf("lore page lost its mermaid block:\n%s", lorePage)
	}
	if dash := get("/"); !strings.Contains(dash, "shelf-note") {
		t.Error("dashboard lost the source run")
	}
	out.Reset()
	errb.Reset()
	if code := Run([]string{"project", "list"}, &out, &errb); code != 0 || strings.Contains(out.String(), "ghost") {
		t.Fatalf("project list (exit %d) over an unregistered dir:\n%s%s", code, out.String(), errb.String())
	}
	if _, err := run.Scan(root); err != nil {
		t.Fatalf("run.Scan: %v", err)
	}
}

// TestRefusedTurnOpensNothing: a turn whose own canvas comes back empty
// is refused before the filing step, so the idea canvas it also wrote is
// not opened and stays in the worktree as the turn's evidence.
func TestRefusedTurnOpensNothing(t *testing.T) {
	root, md := filingDesignFixture(t)
	filingFake(t, `
d="$root/projects/tele/runs/never-opened/documents/idea"
mkdir -p "$d"
printf '# Never opened\n\nbody\n' > "$d/content.md"
: > "$canvas"
`, "")
	code, out := runFilingDesign(t, md)
	if code == 0 {
		t.Fatalf("a refused turn exited zero:\n%s", out)
	}
	if _, err := os.Stat(filepath.Join(root, run.Dir("tele", "never-opened"), "run.json")); !os.IsNotExist(err) {
		t.Fatalf("a refused turn opened its idea: %v\n%s", err, out)
	}
	if log := gittest.Output(t, root, "log", "--all", "--format=%H", "--grep", "^MoE-Run: never-opened$"); log != "" {
		t.Fatalf("an open commit exists on some ref: %s", log)
	}
	kept, _ := filepath.Glob(filepath.Join(root, ".moe", "worktrees", "*", run.ContentPath("tele", "never-opened", "idea")))
	if len(kept) != 1 {
		t.Fatalf("the refused worktree did not keep the idea canvas (%v):\n%s", kept, out)
	}
}

// failedTurnFiles is what each failed-turn case files before it fails:
// an openable idea, an idea under an invalid slug, a new lore entry and
// an edit to a tracked one.
const failedTurnFiles = `
d="$root/projects/tele/runs/kept-idea/documents/idea"
mkdir -p "$d"
printf '# Kept idea\n\nWhy it matters.\n' > "$d/content.md"
b="$root/projects/tele/runs/Bad_Slug/documents/idea"
mkdir -p "$b"
printf '# Misnamed\n\nkept text\n' > "$b/content.md"
mkdir -p "$root/lore"
printf -- '---\ntitle: New fact\napplies-when: always\n---\n\n# New fact\n\nBody.\n' > "$root/lore/new-fact.md"
printf '\nAmended.\n' >> "$root/lore/old-a.md"
`

// seedOldLore commits the tracked lore entry failedTurnFiles edits.
func seedOldLore(t *testing.T, root string) {
	t.Helper()
	gittest.WriteAndCommit(t, root, "lore/old-a.md", "---\ntitle: A\napplies-when: a\n---\n\n# A\n\nBody a.\n", "seed lore a")
}

// assertFailedTurnFiled checks what failedTurnFiles wrote reached the
// journal after a turn that did not end cleanly: the openable idea is
// opened from from, the invalid one is committed unopened and reported,
// and both lore changes are committed rather than dropped.
func assertFailedTurnFiled(t *testing.T, root, from, out string) {
	t.Helper()
	assertIdeaOpened(t, root, "tele", "kept-idea", from, "content.md")
	if got := gittest.Output(t, root, "ls-files", run.ContentPath("tele", "Bad_Slug", "idea")); got == "" {
		t.Errorf("the unopenable canvas was not committed:\n%s", out)
	}
	if _, err := os.Stat(filepath.Join(root, run.Dir("tele", "Bad_Slug"), "run.json")); !os.IsNotExist(err) {
		t.Errorf("an invalid slug opened: %v", err)
	}
	if !strings.Contains(out, `projects/tele/runs/Bad_Slug/documents/idea/content.md — slug "Bad_Slug" is not a run id`) {
		t.Errorf("the unopened canvas was not reported:\n%s", out)
	}
	if got := gittest.Output(t, root, "ls-files", "lore/new-fact.md"); got != "lore/new-fact.md" {
		t.Errorf("new lore entry not committed: %q", got)
	}
	if got := gittest.Output(t, root, "show", "HEAD:lore/old-a.md"); !strings.Contains(got, "Amended.") {
		t.Errorf("edit to tracked lore not committed:\n%s", got)
	}
	if strings.Contains(out, "dropped edit outside this turn's write set") {
		t.Errorf("a filing was dropped as a stray edit:\n%s", out)
	}
	assertClean(t, root)
}

// TestFailedTurnStillCommitsFilings: a turn that writes its canvas and
// then exits non-zero still commits and closes, so its filings ride its
// commit rather than leaving with the worktree. The idea it wrote opens,
// lore edits land, and an unopenable canvas is committed and reported
// even though the hygiene gate does not run.
func TestFailedTurnStillCommitsFilings(t *testing.T) {
	root, md := filingDesignFixture(t)
	seedOldLore(t, root)
	filingFake(t, failedTurnFiles+"exit 3\n", "")
	code, out := runFilingDesign(t, md)
	if code == 0 {
		t.Fatalf("a failed turn exited zero:\n%s", out)
	}
	if !strings.Contains(out, "this turn did not end cleanly") {
		t.Errorf("failed turn did not print its findings:\n%s", out)
	}
	assertFailedTurnFiled(t, root, "tele/design-gate", out)
}

// TestTimedOutTurnStillCommitsFilings is the same seam for a headless
// deadline kill: the turn commit carries MoE-Timed-Out and the filings.
func TestTimedOutTurnStillCommitsFilings(t *testing.T) {
	root, fake := setupResumeFixture(t, "fake-timeout-filings")
	gittest.Run(t, root, "add", "bureaucracy.conf")
	gittest.Run(t, root, "commit", "-m", "mark bureaucracy")
	seedOldLore(t, root)
	fake.oneShotErr = &agent.TimeoutError{Label: "claude: -p", Timeout: time.Hour}
	fake.files = func(wt string) error {
		cmd := exec.Command("sh", "-c", "set -eu\n"+failedTurnFiles)
		cmd.Env = append(os.Environ(), "root="+wt)
		if b, err := cmd.CombinedOutput(); err != nil {
			return fmt.Errorf("%v: %s", err, b)
		}
		return nil
	}
	var stdout, stderr bytes.Buffer
	code := runStageSession("tele", "fix-it", "design", stageSessionOpts{
		Agent:         "fake-timeout-filings",
		Headless:      true,
		SkipNextStage: true,
	}, &stdout, &stderr)
	out := stdout.String() + stderr.String()
	if code == 0 {
		t.Fatalf("a timed-out turn exited zero:\n%s", out)
	}
	turn := gittest.Output(t, root, "log", "-1", "--format=%B", "--grep", "^MoE-Kind: turn$")
	if !strings.Contains(turn, "MoE-Timed-Out: 1h0m0s") {
		t.Fatalf("turn commit lacks the timeout stamp:\n%s", turn)
	}
	assertFailedTurnFiled(t, root, "tele/fix-it", out)
}

// TestPushSynthesisCommitsFilings: the push synthesis session's prompt
// teaches filing like every stage's, so its idea opens and its lore
// lands.
func TestPushSynthesisCommitsFilings(t *testing.T) {
	root, md := filingDesignFixture(t)
	filingFake(t, `
d="$root/projects/tele/runs/from-push/documents/idea"
mkdir -p "$d"
printf '# From push\n\nSeen while shipping.\n' > "$d/content.md"
mkdir -p "$root/lore"
printf -- '---\ntitle: P\napplies-when: p\n---\n\n# P\n\nB.\n' > "$root/lore/push-fact.md"
`, "")
	var out, errb bytes.Buffer
	if code := runPushSynthesisSession(md.Project, md.ID, true, &out, &errb); code != 0 {
		t.Fatalf("synthesis exit %d:\n%s%s", code, out.String(), errb.String())
	}
	assertIdeaOpened(t, root, "tele", "from-push", "tele/design-gate", "content.md")
	if got := gittest.Output(t, root, "ls-files", "lore/push-fact.md"); got != "lore/push-fact.md" {
		t.Fatalf("push synthesis did not commit its lore entry: %q", got)
	}
	assertClean(t, root)
}
