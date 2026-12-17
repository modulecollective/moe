package serve

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/modulecollective/moe/internal/dash"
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
	noCards := func(page string) bool {
		return !strings.Contains(page, `class="canvas-card`) && strings.Contains(page, `id="run-stages" aria-label="Stages" data-live hidden>`)
	}
	if page := getOK(t, s, "/run/alpha/fix-it"); !noCards(page) || strings.Contains(page, "No changes yet") {
		t.Errorf("empty branch, no build card\n%s", page)
	}

	src := rundifftest.Repo(t)
	s2, root := diffServerFor(t, src)
	if _, err := input.AddWithOrigin(root, "alpha", "fix-it", "Why?", nil, codeAtFor(t, src, "code:mod.go:20")); err != nil {
		t.Fatal(err)
	}
	if page := getOK(t, s2, "/run/alpha/fix-it"); !noCards(page) {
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

// stageCards is the run page's Stages cards, keyed by stage name, each
// the card's HTML; order lists the stages as rendered.
func stageCards(t *testing.T, page string) (cards map[string]string, order []string) {
	t.Helper()
	_, region, ok := strings.Cut(page, `id="run-stages"`)
	if !ok {
		t.Fatalf("no Stages region\n%s", page)
	}
	region, _, _ = strings.Cut(region, "</section>")
	cards = map[string]string{}
	for i, card := range strings.Split(region, `<li class="canvas-card`) {
		if i == 0 {
			continue
		}
		_, after, _ := strings.Cut(card, `class="stage" href="`)
		_, after, _ = strings.Cut(after, `">`)
		name, _, _ := strings.Cut(after, "</a>")
		cards[name] = card
		order = append(order, name)
	}
	return cards, order
}

// TestRunPageEarlyBuildCard: once Design's gate nominates files and the
// run's Diff has a comparison, the run page shows a Build card before
// Build has a canvas, linking both its stage and its Diff straight to
// the Diff, counting distinct nominated paths and the code comments once.
// It stays off for no or malformed nominations, no comparison and a
// closed run, follows the run row's next stage for its highlight, rides
// the live response, and gives way to the ordinary card once Build writes.
func TestRunPageEarlyBuildCard(t *testing.T) {
	src := baseReviewSource(t)
	s, root := diffServerFor(t, src)
	const runPage = "/run/alpha/fix-it"
	nominations := []rundiff.ReviewFile{{Path: literalBasePath, Reason: "Read the unit."}}
	status := "ready"
	s.opts.CanvasGate = func(stage, file, body string) CanvasGate {
		if stage != "design" {
			return CanvasGate{Status: "ready"}
		}
		return CanvasGate{Status: status, ReviewFiles: nominations}
	}
	next := "design"
	s.opts.GatherRunRow = func(_, _ string) (dash.Row, bool, error) {
		return dash.Row{Project: "alpha", Run: "fix-it", Workflow: "sdlc", Stage: next, Bucket: dash.BucketBacklog}, true, nil
	}
	journal := gittest.HeadSHA(t, root)

	// No Design canvas: no nominations, no cards.
	if cards, _ := stageCards(t, getOK(t, s, runPage)); len(cards) != 0 {
		t.Fatalf("cards before Design wrote: %v", cards)
	}
	writeCanvas(t, root, "alpha", "fix-it", "design", "# Design\n\nReview the unit.\n")

	for _, live := range []string{"", "?live=1"} {
		page := getOK(t, s, runPage+live)
		cards, order := stageCards(t, page)
		if !slices.Equal(order, []string{"Design", "Build"}) {
			t.Fatalf("%q: stage order %v", live, order)
		}
		build := cards["Build"]
		for _, want := range []string{
			`" href="` + diffPage + `">Build</a>`,
			`<a class="canvas-card-file" href="` + diffPage + `">Diff · Review 1 file</a>`,
			"No comments",
		} {
			if !strings.Contains(`"`+build, want) {
				t.Errorf("%q: Build card missing %q\n%s", live, want, build)
			}
		}
		for _, unwanted := range []string{"no changes yet", "<time", "Code", "Test", "transcript", "badge", "canvas-card-lede", "/canvas/build\"", "/canvas/build/code.md"} {
			if strings.Contains(build, unwanted) {
				t.Errorf("%q: Build card carries %q\n%s", live, unwanted, build)
			}
		}
		if strings.HasPrefix(build, " is-current") || !strings.HasPrefix(cards["Design"], " is-current") {
			t.Errorf("%q: Design should keep the highlight while it is next", live)
		}
	}
	if gittest.HeadSHA(t, root) != journal {
		t.Fatal("reading the run page moved the journal")
	}
	if _, err := os.Stat(filepath.Join(root, run.ContentFilePath("alpha", "fix-it", "build", "code.md"))); !os.IsNotExist(err) {
		t.Fatalf("reading the run page created a Build canvas: %v", err)
	}

	// Duplicate paths with different reasons and a path the base lacks
	// count once each; a blocked gate's nominations still count.
	nominations = []rundiff.ReviewFile{
		{Path: literalBasePath, Reason: "Read the unit."},
		{Path: literalBasePath, Reason: "And again, differently."},
		{Path: "gone/stale.go", Reason: "No longer at the base."},
	}
	status = "blocked"
	cards, _ := stageCards(t, getOK(t, s, runPage))
	if !strings.Contains(cards["Build"], "Diff · Review 2 files</a>") {
		t.Errorf("distinct paths on a blocked gate\n%s", cards["Build"])
	}
	stale := getOK(t, s, baseFileHref(diffPage, nil, "gone/stale.go"))
	requireBaseText(t, stale, "Cannot open this file at the base.")

	// Held and sent code comments count on the card, once.
	for _, at := range []string{"base:" + literalBasePath + ":1", "base:wide.txt:1"} {
		if _, err := input.AddWithOrigin(root, "alpha", "fix-it", "Look here", nil, codeAtFor(t, src, at)); err != nil {
			t.Fatal(err)
		}
	}
	page := getOK(t, s, runPage)
	cards, _ = stageCards(t, page)
	if !strings.Contains(cards["Build"], "2 comments · 2 saved, not sent") || strings.Count(page, "2 comments") != 1 {
		t.Errorf("comment counts on the early card\n%s", cards["Build"])
	}

	// Build next: the early card takes the highlight.
	next = "build"
	for _, live := range []string{"", "?live=1"} {
		cards, _ = stageCards(t, getOK(t, s, runPage+live))
		if !strings.HasPrefix(cards["Build"], " is-current") || strings.HasPrefix(cards["Design"], " is-current") {
			t.Errorf("%q: Build next should hold the highlight\n%v", live, cards)
		}
	}

	// Real changes keep their totals beside the nomination count.
	gittest.WriteAndCommit(t, src.Dir, "added.txt", "one\ntwo\n", "a change")
	cards, _ = stageCards(t, getOK(t, s, runPage))
	if !strings.Contains(cards["Build"], `Diff · Review 2 files <span class="diff-plus">+2</span> <span class="diff-minus">−0</span>`) {
		t.Errorf("patch totals beside the review count\n%s", cards["Build"])
	}

	// Removal: no nominations, no card; malformed likewise.
	for _, gate := range []CanvasGate{{Status: "ready"}, {Status: "malformed"}} {
		s.opts.CanvasGate = func(string, string, string) CanvasGate { return gate }
		if cards, order := stageCards(t, getOK(t, s, runPage+"?live=1")); len(cards) != 1 || order[0] != "Design" {
			t.Errorf("gate %+v: cards %v", gate, order)
		}
	}
	s.opts.CanvasGate = func(stage, file, body string) CanvasGate {
		return CanvasGate{Status: status, ReviewFiles: nominations}
	}

	// No comparison: an unavailable source, then a missing tree with
	// comments (the comments-only fallback), offer no early card.
	realSource := s.opts.RunSource
	s.opts.RunSource = func(_, _ string) (rundiff.Source, error) { return rundiff.Source{}, errors.New("no clone") }
	if _, order := stageCards(t, getOK(t, s, runPage)); len(order) != 1 {
		t.Errorf("unavailable source: %v", order)
	}
	s.opts.RunSource = func(_, _ string) (rundiff.Source, error) {
		return rundiff.Source{Dir: filepath.Join(t.TempDir(), "gone"), Branch: src.Branch, Default: src.Default}, nil
	}
	if _, order := stageCards(t, getOK(t, s, runPage)); len(order) != 1 {
		t.Errorf("missing tree with comments: %v", order)
	}
	s.opts.RunSource = realSource

	// A closed run shows no early card.
	md, err := run.Load(root, "alpha", "fix-it")
	if err != nil {
		t.Fatal(err)
	}
	md.Status = run.StatusClosed
	writeRunJSON(t, root, md)
	if _, order := stageCards(t, getOK(t, s, runPage)); len(order) != 1 {
		t.Errorf("closed run: %v", order)
	}
	md.Status = run.StatusInProgress
	writeRunJSON(t, root, md)

	// Build's first canvas file: the ordinary card, same place.
	gittest.WriteFile(t, filepath.Join(root, run.ContentFilePath("alpha", "fix-it", "build", "code.md")), "# Code\n\nWork.\n")
	cards, order := stageCards(t, getOK(t, s, runPage))
	if !slices.Equal(order, []string{"Design", "Build"}) {
		t.Fatalf("order after Build wrote: %v", order)
	}
	build := cards["Build"]
	if !strings.Contains(build, `href="/run/alpha/fix-it/canvas/build">Build</a>`) || !strings.Contains(build, `/canvas/build/code.md">Code`) ||
		strings.Contains(build, "Review") || !strings.Contains(build, `Diff <span class="diff-plus">+2</span>`) || !strings.Contains(build, "2 comments") {
		t.Errorf("ordinary Build card\n%s", build)
	}
}
