package serve

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/modulecollective/moe/internal/git"
	"github.com/modulecollective/moe/internal/git/gittest"
	"github.com/modulecollective/moe/internal/input"
	"github.com/modulecollective/moe/internal/run"
	"github.com/modulecollective/moe/internal/rundiff"
	"github.com/modulecollective/moe/internal/rundiff/rundifftest"
)

const pushDiffPage = "/run/alpha/fix-it/canvas/push/diff"

// reviewFixture is alpha/fix-it with three code comments made on its
// first head, then a second commit that moves one comment's quote and
// rewrites another's line, the final pins taken and the source tree
// deleted: the state every route that ends a run leaves.
type reviewFixture struct {
	s          *server
	root       string
	src        rundiff.Source
	reviewed   string // the head the comments were made on
	base       string
	final      string
	byBlob     int // on a file the second commit leaves alone
	byQuote    int // on a line the second commit moves down
	byHunk     int // on a line the second commit rewrites
	movedStart int // where byQuote's line now is
}

func newReviewFixture(t *testing.T) *reviewFixture {
	t.Helper()
	src := rundifftest.WithCanonical(t, rundifftest.Repo(t))
	s, root := diffServerFor(t, src)
	f := &reviewFixture{s: s, root: root, src: src}
	add := func(spec, text string) int {
		t.Helper()
		at := codeAtFor(t, src, spec)
		e, err := input.AddWithOrigin(root, "alpha", "fix-it", text, nil, at)
		if err != nil || at.PinErr != nil {
			t.Fatalf("%s: %v, pin %v", spec, err, at.PinErr)
		}
		return e.ID
	}
	f.byBlob = add("code:"+rundifftest.RenamedTo+":4", "Shouting?")
	f.byQuote = add("code:mod.go:20", "Why rewrite twenty?")
	f.byHunk = add("code:"+rundifftest.Added+":1", "Brand new how?")
	f.reviewed = gittest.HeadSHA(t, src.Dir)

	lines := append([]string{"// a header line"}, rundifftest.RunModLines()...)
	gittest.WriteFile(t, filepath.Join(src.Dir, "mod.go"), strings.Join(lines, "\n")+"\n")
	gittest.WriteFile(t, filepath.Join(src.Dir, rundifftest.Added), "rewritten\nfile\n")
	gittest.Commit(t, src.Dir, "run: three")
	f.movedStart = 21
	if _, err := rundiff.PinFinal(src, "fix-it"); err != nil {
		t.Fatal(err)
	}
	var ok bool
	if f.base, f.final, ok = rundiff.Pins(src.Canonical, "fix-it"); !ok {
		t.Fatal("no pins")
	}
	if err := os.RemoveAll(src.Dir); err != nil {
		t.Fatal(err)
	}
	return f
}

// merge records the run merged as m and lands m in the canonical
// repository when land is set.
func (f *reviewFixture) merge(t *testing.T, m string) {
	t.Helper()
	md, err := run.Load(f.root, "alpha", "fix-it")
	if err != nil {
		t.Fatal(err)
	}
	md.Status = run.StatusMerged
	writeRunJSON(t, f.root, md)
	gittest.Run(t, f.root, "add", "-A")
	gittest.Run(t, f.root, "commit", "-q", "--allow-empty", "-m", "merged\n\nMoE-Run: fix-it\nMoE-Project: alpha\nMoE-Workflow: sdlc\nMoE-Document: push\nMoE-Merged: "+m+"\n")
}

// squash lands the run's final tree on main in the canonical repository
// as one commit and returns it.
func (f *reviewFixture) squash(t *testing.T) string {
	t.Helper()
	m := gittest.Output(t, f.src.Canonical, "commit-tree", f.final+"^{tree}", "-p", "main", "-m", "squashed")
	gittest.Run(t, f.src.Canonical, "update-ref", "refs/heads/main", m)
	return m
}

// TestBuildDiffReadsPinsOnceTheTreeIsGone: build's Diff shows base..final
// from the canonical repository, says so, places one comment by blob, one
// by quote and one by its stored hunk, and takes no comments.
func TestBuildDiffReadsPinsOnceTheTreeIsGone(t *testing.T) {
	f := newReviewFixture(t)
	page := getOK(t, f.s, diffPage)
	for _, want := range []string{
		git.ShortSHA(f.base) + ".." + git.ShortSHA(f.final),
		`<span class="badge mono">` + rundifftest.Branch + `</span>`,
		`data-path="mod.go"`,
	} {
		if !strings.Contains(page, want) {
			t.Errorf("page missing %q", want)
		}
	}
	if strings.Contains(page, `class="diff-kept"`) {
		t.Error("build's kept diff carries a note")
	}
	// Read-only is the rail's closed mode. The composer stays in the page,
	// hidden: rail.js wires it up on every rail, and without it diff.js
	// stops before the view switcher's handler.
	if !strings.Contains(page, `data-comments="closed"`) || !strings.Contains(page, `id="comment-box"`) || !strings.Contains(page, `id="comment-add"`) {
		t.Error("a pinned diff is not a closed rail with its hidden composer")
	}
	if !strings.Contains(page, "<h1>Build</h1>") || !strings.Contains(page, "<title>Build · Diff") {
		t.Error("the Diff tab is not titled by its stage")
	}
	blob := railItem(t, page, f.byBlob)
	if strings.Contains(blob, "is-changed") || strings.Contains(blob, "comment-hunk") || !strings.Contains(blob, `data-start="4"`) {
		t.Errorf("by blob:\n%s", blob)
	}
	quote := railItem(t, page, f.byQuote)
	if strings.Contains(quote, "is-changed") || !strings.Contains(quote, `data-start="21"`) {
		t.Errorf("by quote:\n%s", quote)
	}
	hunk := railItem(t, page, f.byHunk)
	for _, want := range []string{"is-changed", `class="comment-hunk"`, `<span class="tx">brand new</span>`, "?at=" + f.reviewed, "Show the diff as reviewed"} {
		if !strings.Contains(hunk, want) {
			t.Errorf("by hunk missing %q:\n%s", want, hunk)
		}
	}
}

// TestDiffAtAReviewedHead: ?at= a head a comment records renders that
// diff from its pin, names it, links back and places its comments
// unchanged; any other commit is a 404.
func TestDiffAtAReviewedHead(t *testing.T) {
	f := newReviewFixture(t)
	page := getOK(t, f.s, diffPage+"?at="+f.reviewed)
	for _, want := range []string{
		`· <a href="` + diffPage + `">Show the current diff</a>`,
		".." + git.ShortSHA(f.reviewed),
	} {
		if !strings.Contains(page, want) {
			t.Errorf("page missing %q", want)
		}
	}
	// The run is open; only this diff takes no comments.
	if strings.Contains(page, "This run takes no more input") {
		t.Error("an open run's kept diff reads as a closed run")
	}
	if item := railItem(t, page, f.byHunk); strings.Contains(item, "is-changed") || strings.Contains(item, "Show the diff as reviewed") {
		t.Errorf("on its own diff the comment is changed:\n%s", item)
	}
	for _, at := range []string{f.final, f.base, strings.Repeat("a", 40), "HEAD"} {
		rr := httptest.NewRecorder()
		f.s.Handler().ServeHTTP(rr, httptest.NewRequest("GET", diffPage+"?at="+at, nil))
		if rr.Code != http.StatusNotFound {
			t.Errorf("?at=%s = %d, want 404", at, rr.Code)
		}
	}
}

// TestPushDiffShowsWhatShipped: a merged run's push page carries a Diff
// tab whose range comes from the merge and the pins, linked from the Push
// card; before the merge reaches the canonical repository the tab says
// so; a run not merged has no such tab; a merged run with no pins says
// its diff is not available on both tabs. Code comments are build's
// review: build's Diff lists them, push's carries no rail and no count.
func TestPushDiffShowsWhatShipped(t *testing.T) {
	f := newReviewFixture(t)
	gittest.WriteFile(t, filepath.Join(f.root, run.ContentFilePath("alpha", "fix-it", "build", "code.md")), "# Code\n\nWork.\n")
	gittest.WriteFile(t, filepath.Join(f.root, run.ContentPath("alpha", "fix-it", "push")), "# Push\n\nShipped.\n")
	gittest.Run(t, f.root, "add", "-A")
	gittest.Run(t, f.root, "commit", "-q", "-m", "build and push canvases")
	// pushCard is the push card's Diff line on the run page, or "".
	pushCard := func() string {
		t.Helper()
		page := getOK(t, f.s, "/run/alpha/fix-it")
		i := strings.Index(page, `href="`+pushDiffPage+`"`)
		if i < 0 {
			return ""
		}
		return page[i:min(len(page), i+200)]
	}
	rr := httptest.NewRecorder()
	f.s.Handler().ServeHTTP(rr, httptest.NewRequest("GET", pushDiffPage, nil))
	if rr.Code != http.StatusNotFound {
		t.Fatalf("push Diff of an unmerged run = %d", rr.Code)
	}
	if card := pushCard(); card != "" {
		t.Errorf("an unmerged run's push card links a Diff: %s", card)
	}

	pending := strings.Repeat("b", 40)
	f.merge(t, pending)
	page := getOK(t, f.s, pushDiffPage)
	if !strings.Contains(page, "The merge, "+git.ShortSHA(pending)+", is not in this box") || !strings.Contains(page, `<span class="badge mono">main</span>`) {
		t.Errorf("pending merge\n%s", page)
	}
	if card := pushCard(); !strings.Contains(card, "merge not fetched yet") {
		t.Errorf("pending push card: %q", card)
	}

	m := f.squash(t)
	f.merge(t, m)
	page = getOK(t, f.s, pushDiffPage)
	for _, want := range []string{
		`<span class="badge mono">main</span>`,
		git.ShortSHA(f.base) + ".." + git.ShortSHA(m),
		`href="/run/alpha/fix-it/canvas/push/diff">Diff`,
		`data-path="mod.go"`,
	} {
		if !strings.Contains(page, want) {
			i := strings.Index(page, "stage-tabs")
			t.Errorf("shipped page missing %q\n%s", want, page[max(i, 0):min(len(page), max(i, 0)+800)])
		}
	}
	if strings.Contains(page, `class="diff-kept"`) {
		t.Error("an exact shipped range carries a note")
	}
	if card := pushCard(); !strings.Contains(card, `<span class="diff-plus">+`) {
		t.Errorf("shipped push card: %q", card)
	}
	for _, unwanted := range []string{`data-comments=`, `class="comment-rail"`, "Brand new how?", `Diff<span class="n"`} {
		if strings.Contains(page, unwanted) {
			t.Errorf("the shipped diff carries code comments: %q", unwanted)
		}
	}
	if !strings.Contains(page, "<h1>Push</h1>") || !strings.Contains(page, "<title>Push · Diff") ||
		!strings.Contains(page, `<li><a href="/run/alpha/fix-it/canvas/push">Push</a></li><li><span>Diff</span></li>`) {
		t.Error("the shipped Diff tab is not titled and crumbed Push › Diff")
	}
	canvas := getOK(t, f.s, "/run/alpha/fix-it/canvas/push")
	if !strings.Contains(canvas, `href="/run/alpha/fix-it/canvas/push/diff"`) || strings.Contains(canvas, `Diff<span class="n"`) {
		t.Error("a merged run's push page has no Diff tab, or counts code comments on it")
	}
	if !strings.Contains(canvas, "<title>Push · Canvas") || !strings.Contains(canvas, `<li><a href="/run/alpha/fix-it/canvas/push">Push</a></li><li><span>Canvas</span></li>`) {
		t.Error("the push canvas tab is not titled and crumbed Push › Canvas")
	}
	if run := getOK(t, f.s, "/run/alpha/fix-it"); strings.Count(run, "3 comments") != 1 {
		t.Errorf("the run page counts the 3 code comments %d times, want once (build's card)", strings.Count(run, "3 comments"))
	}

	// No pins: the not-available message on both tabs; build's lists the
	// comments, push's does not.
	gittest.Run(t, f.src.Canonical, "update-ref", "-d", rundiff.ReviewRef("fix-it", rundiff.FinalPin))
	for _, p := range []string{diffPage, pushDiffPage} {
		page := getOK(t, f.s, p)
		listed := strings.Contains(page, "Code comments") && strings.Contains(page, "Brand new how?")
		if !strings.Contains(page, "The diff is not available: this run shipped before MoE kept a run&#39;s diff.") || listed != (p == diffPage) {
			t.Errorf("%s without pins (comments listed %v)\n%s", p, listed, page)
		}
	}
}

// TestRunPageHasNoStandaloneDiffCard: a run with a source tree and no
// build card shows no diff on its run page, with an empty branch and with
// changes and a code comment alike; with a build card the diff link and
// the code-comment count sit on that card.
func TestRunPageHasNoStandaloneDiffCard(t *testing.T) {
	empty := gittest.Init(t)
	gittest.Run(t, empty, "checkout", "-q", "-B", "main")
	gittest.WriteAndCommit(t, empty, "a.txt", "a\n", "base")
	gittest.Run(t, empty, "update-ref", "refs/remotes/origin/main", "HEAD")
	gittest.Run(t, empty, "branch", rundifftest.Branch)
	s, _ := diffServerFor(t, rundiff.Source{Dir: empty, Branch: rundifftest.Branch, Default: "main"})
	if page := getOK(t, s, "/run/alpha/fix-it"); strings.Contains(page, `class="canvases"`) || strings.Contains(page, "No changes yet") {
		t.Errorf("empty branch, no build card\n%s", page)
	}

	src := rundifftest.Repo(t)
	s2, root := diffServerFor(t, src)
	if _, err := input.AddWithOrigin(root, "alpha", "fix-it", "Why?", nil, codeAtFor(t, src, "code:mod.go:20")); err != nil {
		t.Fatal(err)
	}
	if page := getOK(t, s2, "/run/alpha/fix-it"); strings.Contains(page, `class="canvases"`) {
		t.Errorf("changes and a comment, no build card\n%s", page)
	}
	gittest.WriteFile(t, filepath.Join(root, run.ContentFilePath("alpha", "fix-it", "build", "code.md")), "# Code\n\nWork.\n")
	gittest.Run(t, root, "add", "-A")
	gittest.Run(t, root, "commit", "-q", "-m", "build canvas")
	page := getOK(t, s2, "/run/alpha/fix-it")
	if !strings.Contains(page, `<h2>Stages</h2>`) {
		t.Error("the stage cards are not headed Stages")
	}
	if !strings.Contains(page, `href="/run/alpha/fix-it/canvas/build/diff">Diff <span class="diff-plus">`) || !strings.Contains(page, "1 comment") {
		i := strings.Index(page, "canvas-cards")
		t.Errorf("build card\n%s", page[max(i, 0):min(len(page), max(i, 0)+3000)])
	}
}
