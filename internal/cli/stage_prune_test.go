package cli

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/modulecollective/moe/internal/agent"
	"github.com/modulecollective/moe/internal/agent/agenttest"
	"github.com/modulecollective/moe/internal/git/gittest"
	"github.com/modulecollective/moe/internal/run"
	"github.com/modulecollective/moe/internal/trailers/trailerstest"
)

// designDoc is filingDesignFixture's design folder, root-relative.
var designDoc = filepath.ToSlash(run.DocDir("tele", "design-gate", "design"))

// trackedUnder lists the files HEAD tracks under dir, relative to it.
func trackedUnder(t *testing.T, root, dir string) []string {
	t.Helper()
	var out []string
	for p := range strings.FieldsSeq(gittest.Output(t, root, "ls-tree", "-r", "--name-only", "HEAD", "--", dir)) {
		out = append(out, strings.TrimPrefix(p, dir+"/"))
	}
	return out
}

// assertNotKept checks each of rels (relative to dir) is untracked at
// HEAD, absent from root's worktree, absent under strays/, and named on
// the turn's output.
func assertNotKept(t *testing.T, root, dir, strays, out string, rels ...string) {
	t.Helper()
	for _, rel := range rels {
		p := dir + "/" + rel
		if got := gittest.Output(t, root, "ls-files", "--", p); got != "" {
			t.Errorf("%s is tracked", p)
		}
		if _, err := os.Lstat(filepath.Join(root, p)); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("%s is still in the worktree (err=%v)", p, err)
		}
		if !strings.Contains(out, "not kept: "+p+"\n") {
			t.Errorf("output does not name %s:\n%s", p, out)
		}
	}
	if got := gittest.Output(t, root, "ls-tree", "-r", "--name-only", "HEAD", "--", strays); got != "" {
		t.Errorf("strays/ tracks:\n%s", got)
	}
}

// TestFileFormTurnKeepsCanvasAndShownImageOnly is design case 1 and 5: a
// design turn that writes a shown image, an unshown image, an image named
// only inside fenced code, a script and a nested log commits the canvas,
// the prompt and the shown image; the rest are deleted, named, and not
// moved to strays/.
func TestFileFormTurnKeepsCanvasAndShownImageOnly(t *testing.T) {
	root, md := filingDesignFixture(t)
	filingFake(t, `
d="$root/`+designDoc+`"
printf '\n![shot](shot.png)\n\n`+"```"+`\n![fenced](fenced.png)\n`+"```"+`\n' >> "$d/content.md"
printf '\211PNG\r\n\032\nshot' > "$d/shot.png"
printf '\211PNG\r\n\032\nother' > "$d/other.png"
printf '\211PNG\r\n\032\nfenced' > "$d/fenced.png"
printf 'print(1)\n' > "$d/probe.py"
mkdir -p "$d/evidence"
printf 'ok\n' > "$d/evidence/run.log"
`, "")
	code, out := runFilingDesign(t, md)
	if code != 0 {
		t.Fatalf("design exit %d:\n%s", code, out)
	}
	got := trackedUnder(t, root, designDoc)
	for _, want := range []string{"content.md", "prompt-claude.md", "shot.png"} {
		if !slices.Contains(got, want) {
			t.Errorf("%s not committed; tracked %v", want, got)
		}
	}
	for _, p := range got {
		if !slices.Contains([]string{"content.md", "prompt-claude.md", "thread-claude.jsonl", "shot.png"}, p) {
			t.Errorf("unexpected tracked file %s", p)
		}
	}
	if body := gittest.Output(t, root, "show", "HEAD:"+designDoc+"/shot.png"); !strings.HasSuffix(body, "shot") {
		t.Errorf("shot.png = %q", body)
	}
	assertNotKept(t, root, designDoc, designStrays, out, "evidence/run.log", "fenced.png", "other.png", "probe.py")
	assertClean(t, root)
}

// TestDirectoryFormTurnKeepsImageBesideCanvas is design case 2: in a
// build turn an image in content/ named by test.md is kept; a script in
// content/, a note at the stage folder's top, and an image at the top
// that test.md names (the board serves canvas images from content/ only)
// are removed.
func TestDirectoryFormTurnKeepsImageBesideCanvas(t *testing.T) {
	root := buildFixture(t, "prune-build")
	doc := filepath.ToSlash(run.DocDir("tele", "prune-build", "build"))
	dir := t.TempDir()
	turn := filepath.Join(dir, "turn.sh")
	if err := os.WriteFile(turn, []byte(`
d="$root/`+doc+`"
printf '\n![s](shot.png)\n\n![t](top.png)\n' >> "$d/content/test.md"
printf '\211PNG\r\n\032\nshot' > "$d/content/shot.png"
printf 'echo hi\n' > "$d/content/probe.sh"
printf '\211PNG\r\n\032\ntop' > "$d/top.png"
printf 'notes\n' > "$d/notes.txt"
`), 0o644); err != nil {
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
	code := openSdlcBuild("tele", "prune-build", true, "", &out, &errb)
	all := out.String() + errb.String()
	if code != 0 {
		t.Fatalf("build exit %d:\n%s", code, all)
	}
	got := trackedUnder(t, root, doc)
	for _, want := range []string{"content/code.md", "content/test.md", "content/shot.png", "prompt-claude.md"} {
		if !slices.Contains(got, want) {
			t.Errorf("%s not committed; tracked %v", want, got)
		}
	}
	assertNotKept(t, root, doc, straysRel("tele", "prune-build"), all, "content/probe.sh", "notes.txt", "top.png")
	assertClean(t, root)
}

// TestTrackedJunkIsDeletedByNextTurn is design case 3: a log an earlier
// commit tracked in the stage folder is deleted by the next turn's
// commit.
func TestTrackedJunkIsDeletedByNextTurn(t *testing.T) {
	root, md := filingDesignFixture(t)
	gittest.WriteAndCommit(t, root, designDoc+"/evidence/x.log", "old\n", "earlier junk")
	filingFake(t, "", "")
	code, out := runFilingDesign(t, md)
	if code != 0 {
		t.Fatalf("design exit %d:\n%s", code, out)
	}
	assertNotKept(t, root, designDoc, designStrays, out, "evidence/x.log")
	turn := gittest.Output(t, root, "log", "-1", "--format=%H", "--grep", "^MoE-Kind: turn$")
	if names := gittest.Output(t, root, "diff-tree", "--no-commit-id", "--name-status", "-r", turn); !strings.Contains(names, "D\t"+designDoc+"/evidence/x.log") {
		t.Errorf("the turn commit does not delete the log:\n%s", names)
	}
	assertClean(t, root)
}

// TestDroppedLinkDeletesKeptImage is design case 4: an image a canvas
// showed and an earlier turn kept is deleted by the turn that drops the
// link.
func TestDroppedLinkDeletesKeptImage(t *testing.T) {
	root, md := filingDesignFixture(t)
	filingFake(t, `
d="$root/`+designDoc+`"
printf '\n![shot](shot.png)\n' >> "$d/content.md"
printf '\211PNG\r\n\032\nshot' > "$d/shot.png"
`, "")
	if code, out := runFilingDesign(t, md); code != 0 {
		t.Fatalf("first design exit %d:\n%s", code, out)
	}
	if got := gittest.Output(t, root, "ls-files", "--", designDoc+"/shot.png"); got == "" {
		t.Fatal("the shown image was not kept by the first turn")
	}
	filingFake(t, `sed -i '/shot.png/d' "$root/`+designDoc+`/content.md"`, "")
	code, out := runFilingDesign(t, md)
	if code != 0 {
		t.Fatalf("second design exit %d:\n%s", code, out)
	}
	assertNotKept(t, root, designDoc, designStrays, out, "shot.png")
	assertClean(t, root)
}

// TestFiledCanvasKeepsShownImageOnly is design case 6: a new run's canvas
// filed with a shown image and a script beside it opens holding the
// canvas and the image; the script is deleted and named.
func TestFiledCanvasKeepsShownImageOnly(t *testing.T) {
	root, md := filingDesignFixture(t)
	filed := filepath.ToSlash(run.DocDir("tele", "shown-filing", "design"))
	filingFake(t, `
d="$root/`+filed+`"
mkdir -p "$d/scratch"
printf '# Shown filing\n\nWhy.\n\n![flow](flow.png)\n' > "$d/content.md"
printf '\211PNG\r\n\032\nfake' > "$d/flow.png"
printf 'echo hi\n' > "$d/probe.sh"
printf 'x\n' > "$d/scratch/dump.json"
`, "")
	code, out := runFilingDesign(t, md)
	if code != 0 {
		t.Fatalf("design exit %d:\n%s", code, out)
	}
	assertFilingOpened(t, root, "tele", "shown-filing", "tele/design-gate", "content.md", "flow.png")
	assertNotKept(t, root, filed, designStrays, out, "probe.sh", "scratch/dump.json")
	assertClean(t, root)
}

// TestCollidingFilingIsPruned: a canvas written into an existing run's
// design document moves to <slug>.collision with its shown image, and
// the script beside it is deleted rather than moved.
func TestCollidingFilingIsPruned(t *testing.T) {
	root, md := filingDesignFixture(t)
	if _, err := run.New(root, "tele", run.Options{ID: "other-run", Workflow: "sdlc"}); err != nil {
		t.Fatal(err)
	}
	filingFake(t, `
d="$root/projects/tele/runs/other-run/documents/design"
mkdir -p "$d"
printf '# Into other\n\n![flow](flow.png)\n' > "$d/content.md"
printf '\211PNG\r\n\032\nfake' > "$d/flow.png"
printf 'echo hi\n' > "$d/probe.sh"
`, `rm -r "$root/projects/tele/runs/other-run.collision"`)
	code, out := runFilingDesign(t, md)
	if code != 0 {
		t.Fatalf("design exit %d:\n%s", code, out)
	}
	moved := filepath.ToSlash(run.DocDir("tele", "other-run.collision", "design"))
	if !strings.Contains(out, "not kept: "+moved+"/probe.sh\n") {
		t.Errorf("output does not name the collision's script:\n%s", out)
	}
	turn := gittest.Output(t, root, "log", "-1", "--format=%H", "--grep", "^MoE-Kind: turn$", "--grep", "^MoE-Document: design$", "--all-match")
	names := gittest.Output(t, root, "diff-tree", "--no-commit-id", "--name-only", "-r", turn+"~1", turn)
	for _, want := range []string{moved + "/content.md", moved + "/flow.png"} {
		if !strings.Contains(names, want) {
			t.Errorf("collision commit lacks %s:\n%s", want, names)
		}
	}
	if strings.Contains(names, "probe.sh") {
		t.Errorf("a commit carried the script:\n%s", names)
	}
	assertClean(t, root)
}

// TestRefusedTurnPrunesNothing is design case 7: a turn refused for an
// empty canvas leaves every file in its stage folder.
func TestRefusedTurnPrunesNothing(t *testing.T) {
	root := newTestBureaucracy(t)
	markBureaucracy(t, root)
	trailerstest.SeedProject(t, root, "tele")
	if _, err := run.New(root, "tele", run.Options{ID: "refused", Workflow: "sdlc"}); err != nil {
		t.Fatal(err)
	}
	md := mustLoad(t, root, "tele", "refused")
	doc := filepath.Join(root, run.DocDir("tele", "refused", "design"))
	for name, body := range map[string]string{"content.md": "", "probe.py": "print(1)\n", "evidence/run.log": "ok\n"} {
		gittest.WriteFile(t, filepath.Join(doc, name), body)
	}
	var errb bytes.Buffer
	s := &stageSession{root: root, projectID: "tele", runID: "refused", docID: "design", md: md, agentName: "claude", stderr: &errb}
	err := s.commitStager(root, nil)
	if _, ok := err.(*canvasRefusalError); !ok {
		t.Fatalf("commitStager = %v, want a canvas refusal", err)
	}
	for _, name := range []string{"content.md", "probe.py", "evidence/run.log"} {
		if _, err := os.Stat(filepath.Join(doc, name)); err != nil {
			t.Errorf("refused turn removed %s: %v", name, err)
		}
	}
	if strings.Contains(errb.String(), "not kept") {
		t.Errorf("refused turn reported a prune:\n%s", errb.String())
	}
}

// TestTimedOutCodexTurnIsPruned: a turn that reaches its commit after a
// timeout prunes like any other, and the codex backend's prompt and
// thread are kept as MoE's own.
func TestTimedOutCodexTurnIsPruned(t *testing.T) {
	root := newTestBureaucracy(t)
	markBureaucracy(t, root)
	trailerstest.SeedProject(t, root, "tele")
	if _, err := run.New(root, "tele", run.Options{ID: "timed", Workflow: "sdlc"}); err != nil {
		t.Fatal(err)
	}
	md := mustLoad(t, root, "tele", "timed")
	if _, _, err := run.EnsureDocument(root, md, "design"); err != nil {
		t.Fatal(err)
	}
	doc := filepath.ToSlash(run.DocDir("tele", "timed", "design"))
	for name, body := range map[string]string{
		"content.md": "# Timed\n\nhalf done\n", "prompt-codex.md": "prompt\n", "thread-codex.jsonl": "{}\n",
		"probe.py": "print(1)\n", "evidence/run.log": "ok\n",
	} {
		gittest.WriteFile(t, filepath.Join(root, doc, name), body)
	}
	var errb bytes.Buffer
	s := &stageSession{root: root, projectID: "tele", runID: "timed", docID: "design", md: md, agentName: "codex", stderr: &errb}
	if err := s.commitStager(root, &agent.TimeoutError{Label: "codex: exec", Timeout: time.Minute}); err != nil {
		t.Fatalf("commitStager: %v\n%s", err, errb.String())
	}
	if got, want := trackedUnder(t, root, doc), []string{"content.md", "prompt-codex.md", "thread-codex.jsonl"}; !slices.Equal(got, want) {
		t.Errorf("tracked = %v, want %v", got, want)
	}
	if body := gittest.Output(t, root, "log", "-1", "--format=%B"); !strings.Contains(body, "MoE-Timed-Out: 1m0s") {
		t.Errorf("turn commit is not the timed-out turn's:\n%s", body)
	}
	assertNotKept(t, root, doc, straysRel("tele", "timed"), errb.String(), "evidence/run.log", "probe.py")
	assertClean(t, root)
}

// TestPruneStageFolder covers the keep set directly: harness files of
// any backend, links and special names under kept names, the ambiguous
// layout, a folder with no canvas, and the report cap.
func TestPruneStageFolder(t *testing.T) {
	root := t.TempDir()
	rel := "projects/p/runs/r/documents/build"
	dir := filepath.Join(root, rel)
	write := func(name, body string) {
		t.Helper()
		gittest.WriteFile(t, filepath.Join(dir, name), body)
	}
	write("content.md", "![a](a.png) ![b](b.png) ![c](c.png) ![up](../x.png)\n")
	write("content/test.md", "![d](d.png)\n")
	write("content/d.png", "d")
	write("content/nested/e.md", "e")
	write("a.png", "a")
	write("c.png", "c")
	write("prompt-codex.md", "p")
	write("thread-codex.jsonl", "t")
	write("thread-codex.jsonl.bak", "t")
	write("notes.MD", "n")
	if err := os.Symlink("a.png", filepath.Join(dir, "b.png")); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(dir, "c.png.d"), 0o755); err != nil {
		t.Fatal(err)
	}
	removed, err := pruneStageFolder(root, rel)
	if err != nil {
		t.Fatal(err)
	}
	wantRemoved := []string{"b.png", "c.png.d", "content/nested/e.md", "notes.MD", "thread-codex.jsonl.bak"}
	for i := range wantRemoved {
		wantRemoved[i] = rel + "/" + wantRemoved[i]
	}
	if !slices.Equal(removed, wantRemoved) {
		t.Errorf("removed = %v\nwant %v", removed, wantRemoved)
	}
	for _, kept := range []string{"content.md", "content/test.md", "content/d.png", "a.png", "c.png", "prompt-codex.md", "thread-codex.jsonl"} {
		if _, err := os.Lstat(filepath.Join(dir, kept)); err != nil {
			t.Errorf("%s removed: %v", kept, err)
		}
	}

	// No canvas: nothing to say what is shown, so nothing goes.
	bare := "projects/p/runs/r/documents/design"
	gittest.WriteFile(t, filepath.Join(root, bare, "notes.txt"), "n")
	if removed, err := pruneStageFolder(root, bare); err != nil || removed != nil {
		t.Errorf("canvasless prune = %v, %v; want nothing", removed, err)
	}
	if removed, err := pruneStageFolder(root, "projects/p/runs/r/documents/missing"); err != nil || removed != nil {
		t.Errorf("missing-folder prune = %v, %v; want nothing", removed, err)
	}

	var w bytes.Buffer
	many := make([]string, prunedShown+3)
	for i := range many {
		many[i] = "p" + string(rune('a'+i))
	}
	reportPruned(&w, many)
	lines := strings.Split(strings.TrimSpace(w.String()), "\n")
	if len(lines) != prunedShown+1 || lines[prunedShown] != "not kept: 3 more" {
		t.Errorf("report =\n%s", w.String())
	}
}
