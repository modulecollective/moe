package serve

import (
	"fmt"
	"html/template"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"reflect"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/modulecollective/moe/internal/git/gittest"
	"github.com/modulecollective/moe/internal/input"
	mdpkg "github.com/modulecollective/moe/internal/md"
	"github.com/modulecollective/moe/internal/run"
	"github.com/modulecollective/moe/internal/rundiff"
	"github.com/modulecollective/moe/internal/rundiff/rundifftest"
	"github.com/modulecollective/moe/internal/trailers/trailerstest"
)

// diffServer serves run alpha/fix-it with the rundifftest fixture as its
// source tree and build as its diff stage.
func diffServer(t *testing.T) (*server, rundiff.Source) {
	t.Helper()
	src := rundifftest.Repo(t)
	s, _ := diffServerFor(t, src)
	return s, src
}

// diffServerFor serves alpha/fix-it over src and returns the
// bureaucracy root too.
func diffServerFor(t *testing.T, src rundiff.Source) (*server, string) {
	t.Helper()
	root := seedInputRoot(t)
	return newTestServer(t, Options{
		Addr:           "127.0.0.1:0",
		Root:           root,
		CanvasCheckout: func(_, _, _ string) (string, error) { return root, nil },
		RunSource:      func(_, _ string) (rundiff.Source, error) { return src, nil },
		DiffStage:      func(_, _ string) string { return "build" },
		ShippedStage:   func(_, _ string) string { return "push" },
		RunStages:      func(_, _ string) ([]string, error) { return []string{"design", "build", "review", "push"}, nil },
		CanvasFiles: func(_, _, stage string) []string {
			if stage == "build" {
				return []string{"code.md", "test.md"}
			}
			return nil
		},
	}), root
}

const diffPage = "/run/alpha/fix-it/canvas/build/diff"

// TestDiffPageShowsPictureSides: a picture file shows its two sides as
// images in place of the binary note, each served from the diff's own
// blob with its picture type; other binaries keep the note, and a blob
// that is not a picture side of the diff is not served.
func TestDiffPageShowsPictureSides(t *testing.T) {
	s, src := diffServer(t)
	page := getOK(t, s, diffPage)
	d, err := rundiff.Read(src)
	if err != nil {
		t.Fatal(err)
	}
	img := d.FileOn(rundifftest.Image, rundiff.Run)
	for _, want := range []string{
		`<figcaption>Before</figcaption><a href="` + diffPage + `/blob/` + img.OldBlob + `">`,
		`<figcaption>After</figcaption><a href="` + diffPage + `/blob/` + img.NewBlob + `">`,
		`alt="logo.png"`,
	} {
		if !strings.Contains(page, want) {
			t.Errorf("page missing %q", want)
		}
	}
	if n := strings.Count(page, "Binary file: no lines to show."); n != 1 {
		t.Errorf("binary notes = %d, want 1 (bin.dat only)", n)
	}
	for id, want := range map[string]string{img.OldBlob: rundifftest.ImageBase, img.NewBlob: rundifftest.ImageRun} {
		rr := httptest.NewRecorder()
		s.Handler().ServeHTTP(rr, httptest.NewRequest("GET", diffPage+"/blob/"+id, nil))
		if rr.Code != http.StatusOK || rr.Body.String() != want {
			t.Fatalf("blob %s = %d %q", id, rr.Code, rr.Body.String())
		}
		h := rr.Header()
		if h.Get("Content-Type") != "image/png" || h.Get("X-Content-Type-Options") != "nosniff" || !strings.Contains(h.Get("Content-Security-Policy"), "sandbox") {
			t.Fatalf("blob %s headers = %v", id, h)
		}
	}
	bin := d.FileOn(rundifftest.Binary, rundiff.Run)
	mod := d.FileOn(rundifftest.Modified, rundiff.Run)
	for _, path := range []string{
		diffPage + "/blob/" + bin.NewBlob,                          // a binary, not a picture
		diffPage + "/blob/" + mod.NewBlob,                          // source text
		diffPage + "/blob/" + strings.Repeat("0", 40),              // nothing
		"/run/alpha/fix-it/canvas/design/diff/blob/" + img.NewBlob, // not the diff stage
	} {
		rr := httptest.NewRecorder()
		s.Handler().ServeHTTP(rr, httptest.NewRequest("GET", path, nil))
		if rr.Code != http.StatusNotFound {
			t.Errorf("%s = %d, want 404", path, rr.Code)
		}
	}
	if regexp.MustCompile(`<img[^>]+bin\.dat`).MatchString(page) {
		t.Error("bin.dat shown as a picture")
	}
}

// TestDiffPageTakesWholeFileComments: the page's comment route saves a
// comment on a file as a whole (lines 0-0, no quote), and the page places
// it at that file's header, counts it in the file index, and labels it
// the whole file. A picture takes one; a side the file is not on does not.
func TestDiffPageTakesWholeFileComments(t *testing.T) {
	s, src := diffServer(t)
	code, reply := postComment(t, s, "/run/alpha/fix-it/comments", url.Values{
		"path": {rundifftest.Image}, "start": {"0"}, "end": {"0"}, "text": {"New logo?"},
	})
	if code != http.StatusOK || reply.ID != 1 {
		t.Fatalf("save = %d %+v", code, reply)
	}
	code, reply = postComment(t, s, "/run/alpha/fix-it/comments", url.Values{
		"path": {rundifftest.Deleted}, "start": {"0"}, "end": {"0"}, "text": {"x"},
	})
	if code == http.StatusOK || !strings.Contains(reply.Error, "no run side") {
		t.Fatalf("run side of a deleted file = %d %+v", code, reply)
	}

	d, err := rundiff.Read(src)
	if err != nil {
		t.Fatal(err)
	}
	n := -1
	for i, f := range d.Files {
		if f.Path() == rundifftest.Image {
			n = i
		}
	}
	page := getOK(t, s, diffPage)
	for _, want := range []string{
		fmt.Sprintf(`data-path="logo.png" data-side="" data-row="%d:file" data-start="0" data-end="0"`, n),
		`logo.png (whole file)`,
		fmt.Sprintf(`<details class="diff-file" id="file-%d" open data-f="%d" data-status="M" data-path="logo.png"`, n, n),
	} {
		if !strings.Contains(page, want) {
			t.Errorf("page missing %q", want)
		}
	}
	if !regexp.MustCompile(`logo\.png</span><span class="diff-index-stat">binary</span><span class="n" title="1 comment">1</span>`).MatchString(page) {
		t.Error("file index does not count the whole-file comment")
	}
	if strings.Contains(page, "Not in the diff now") {
		t.Error("the whole-file comment fell to the away group")
	}
}

// fileSection is one file's <details> on the Diff page.
func fileSection(t *testing.T, page, path string) string {
	t.Helper()
	at := strings.Index(page, `data-path="`+template.HTMLEscapeString(path)+`"`)
	if at < 0 {
		t.Fatalf("no section for %s", path)
	}
	start := strings.LastIndex(page[:at], "<details")
	end := strings.Index(page[at:], "</details>")
	return page[start : at+end]
}

// rowAddresses is the set of side-and-line addresses a section's rows
// carry.
func rowAddresses(section string) map[string]bool {
	out := map[string]bool{}
	for _, m := range regexp.MustCompile(`data-([on])="(\d+)"`).FindAllStringSubmatch(section, -1) {
		out[m[1]+m[2]] = true
	}
	return out
}

func getWith(t *testing.T, s *server, path string, cookie *http.Cookie) string {
	t.Helper()
	req := httptest.NewRequest("GET", path, nil)
	if cookie != nil {
		req.AddCookie(cookie)
	}
	rr := httptest.NewRecorder()
	s.Handler().ServeHTTP(rr, req)
	if rr.Code != http.StatusOK {
		t.Fatalf("GET %s = %d %s", path, rr.Code, rr.Body.String())
	}
	return rr.Body.String()
}

// TestDiffPageRendersEveryFileKind: one section per file of the fixture,
// the index lines, the notes for the kinds with no lines, a rename's two
// paths, a mode change, and the status line's counts and identity.
func TestDiffPageRendersEveryFileKind(t *testing.T) {
	s, src := diffServer(t)
	page := getOK(t, s, diffPage)
	d, err := rundiff.Read(src)
	if err != nil {
		t.Fatal(err)
	}
	if n := strings.Count(page, `<details class="diff-file"`); n != len(d.Files) {
		t.Fatalf("%d sections, want %d", n, len(d.Files))
	}
	for path, want := range map[string]string{
		rundifftest.Binary:    "Binary file: no lines to show.",
		rundifftest.Submodule: "Submodule pointer: no lines to show.",
		rundifftest.MovedTo:   "Renamed without changes.",
		rundifftest.ModeOnly:  "Mode change only.",
		rundifftest.RenamedTo: "old name.txt → new name.txt",
		rundifftest.Modified:  `<div class="diff-hunk-head mono">@@ -17,`,
		rundifftest.Added:     `data-n="2"`,
		rundifftest.NoEOL:     `data-o="2"`,
	} {
		if sec := fileSection(t, page, path); !strings.Contains(sec, want) {
			t.Errorf("%s: missing %q\n%s", path, want, sec)
		}
	}
	if sec := fileSection(t, page, rundifftest.ModeOnly); !strings.Contains(sec, "100644 → 100755") {
		t.Errorf("mode change not shown\n%s", sec)
	}
	// A type change is a note and its mode arrow: no rows, no picture,
	// no whole-file link.
	sec := fileSection(t, page, rundifftest.Turned)
	for _, want := range []string{"Type changed: no lines to show.", "100644 → 120000", `title="type changed">T<`} {
		if !strings.Contains(sec, want) {
			t.Errorf("type change: missing %q\n%s", want, sec)
		}
	}
	for _, bad := range []string{"diff-rows", "diff-image", "Show whole file"} {
		if strings.Contains(sec, bad) {
			t.Errorf("type change: has %q\n%s", bad, sec)
		}
	}
	if sec := fileSection(t, page, rundifftest.Deleted); !strings.Contains(sec, `class="drow del"`) || strings.Contains(sec, `class="drow add"`) {
		t.Errorf("deleted file rows\n%s", sec)
	}
	added, removed := d.Totals()
	for _, want := range []string{
		`data-identity="` + d.Identity() + `"`,
		fmt.Sprintf(`2 commits · %d files · <span class="diff-plus">+%d</span> <span class="diff-minus">−%d</span>`, len(d.Files), added, removed),
		`<a href="#file-0">`,
	} {
		if !strings.Contains(page, want) {
			t.Errorf("page missing %q", want)
		}
	}
	if strings.Contains(page, "Uncommitted changes") {
		t.Error("a clean tree reads as dirty")
	}
}

// TestDiffPageViews: no cookie is inline, the cookie selects side by side
// and ?view= overrides it, and both views carry the same side-and-line
// addresses for every file.
func TestDiffPageViews(t *testing.T) {
	s, _ := diffServer(t)
	inline := getOK(t, s, diffPage)
	split := getWith(t, s, diffPage, &http.Cookie{Name: "moe-diff-view", Value: "split"})
	if !strings.Contains(inline, `data-view="inline"`) || strings.Contains(inline, `class="dpair"`) {
		t.Fatal("no cookie is not inline")
	}
	if !strings.Contains(split, `data-view="split"`) || !strings.Contains(split, `class="dpair"`) || strings.Contains(split, `class="drow `) {
		t.Fatal("the cookie does not select side by side")
	}
	if over := getWith(t, s, diffPage+"?view=inline", &http.Cookie{Name: "moe-diff-view", Value: "split"}); !strings.Contains(over, `data-view="inline"`) {
		t.Fatal("?view= does not override the cookie")
	}
	for _, path := range []string{rundifftest.Modified, rundifftest.Added, rundifftest.Deleted, rundifftest.RenamedTo, rundifftest.NoEOL} {
		a, b := rowAddresses(fileSection(t, inline, path)), rowAddresses(fileSection(t, split, path))
		if len(a) == 0 || fmt.Sprint(a) != fmt.Sprint(b) {
			t.Errorf("%s: inline %v, side by side %v", path, a, b)
		}
	}
	// An uneven pair leaves an empty cell on the short side.
	if !strings.Contains(fileSection(t, split, rundifftest.Modified), `<div class="dcell empty"></div>`) {
		t.Error("no empty cell beside an unpaired line")
	}
}

// TestDiffPageWholeFileQuery: ?full=<path> shows that file's unchanged
// lines and no other's, and its header link turns to "changes only".
func TestDiffPageWholeFileQuery(t *testing.T) {
	s, _ := diffServer(t)
	before := fileSection(t, getOK(t, s, diffPage), rundifftest.Modified)
	if strings.Contains(before, `data-n="1"`) {
		t.Fatal("line 1 shown before the query")
	}
	page := getOK(t, s, diffPage+"?full="+url.QueryEscape(rundifftest.Modified))
	sec := fileSection(t, page, rundifftest.Modified)
	for n := 1; n <= len(rundifftest.RunModLines()); n++ {
		if !strings.Contains(sec, fmt.Sprintf(`data-n="%d"`, n)) {
			t.Fatalf("whole file misses line %d", n)
		}
	}
	if !strings.Contains(sec, "Show changes only") {
		t.Error("no way back to changes only")
	}
	if other := fileSection(t, page, rundifftest.RenamedTo); strings.Contains(other, "Show changes only") {
		t.Error("the query widened another file")
	}
}

// TestDiffPageBounds: a file over MaxRows changed rows renders as a
// header with its reason, and a diff over MaxFiles renders the first
// MaxFiles and lists the rest by path.
func TestDiffPageBounds(t *testing.T) {
	dir := gittest.Init(t)
	gittest.Run(t, dir, "checkout", "-q", "-B", "main")
	gittest.WriteFile(t, filepath.Join(dir, "keep.txt"), "x\n")
	gittest.WriteFile(t, filepath.Join(dir, "many/f399.txt"), "original omitted file\n")
	gittest.Commit(t, dir, "base")
	gittest.Run(t, dir, "update-ref", "refs/remotes/origin/main", "HEAD")
	gittest.Run(t, dir, "checkout", "-q", "-b", rundifftest.Branch)
	gittest.WriteFile(t, filepath.Join(dir, "big.txt"), strings.Repeat("row\n", rundiff.MaxRows+1))
	for i := range rundiff.MaxFiles + 1 {
		gittest.WriteFile(t, filepath.Join(dir, fmt.Sprintf("many/f%03d.txt", i)), "x\n")
	}
	gittest.Commit(t, dir, "run")
	s, _ := diffServerFor(t, rundiff.Source{Dir: dir, Branch: rundifftest.Branch, Default: "main"})
	page := getOK(t, s, diffPage)
	if sec := fileSection(t, page, "big.txt"); !strings.Contains(sec, fmt.Sprintf("Over %d changed rows: not shown.", rundiff.MaxRows)) || strings.Contains(sec, "data-n=") {
		t.Errorf("big file\n%s", sec)
	}
	if n := strings.Count(page, `<details class="diff-file"`); n != rundiff.MaxFiles {
		t.Errorf("%d sections, want %d", n, rundiff.MaxFiles)
	}
	if !strings.Contains(page, "Patch omitted") || !strings.Contains(page, "many/f399.txt</span>") ||
		!strings.Contains(page, "file=many%2Ff399.txt") {
		t.Error("the file past the bound is not listed")
	}
	// A row keeps its eye without a patch: the changed file's is on its
	// base card too, and the added one has no card at all.
	wantPatchMarks(t, page)
	rows := readMarks(t, page)
	if len(rows) != rundiff.MaxFiles+2 || rows["many/f399.txt"] == "" || rows["many/f400.txt"] == "" || strings.Contains(page, "file=many%2Ff400.txt") {
		t.Errorf("%d rows, omitted marks %q %q", len(rows), rows["many/f399.txt"], rows["many/f400.txt"])
	}
	opened := getOK(t, s, diffPage+"?file=many%2Ff399.txt")
	requireBaseText(t, opened, "original omitted file")
	_, card, _ := strings.Cut(opened, `id="file-base"`)
	if _, id := cardMark(t, card); id != rows["many/f399.txt"] {
		t.Errorf("omitted file's base card has mark %q, its row %q", id, rows["many/f399.txt"])
	}
}

// TestDiffPageStates: no commits past the base, no source tree, a run
// branch missing, and uncommitted changes each say so; the no-tree page
// lists the run's code comments read-only.
func TestDiffPageStates(t *testing.T) {
	src := rundifftest.Repo(t)
	s, root := diffServerFor(t, src)
	if _, err := input.AddWithOrigin(root, "alpha", "fix-it", "Why?", nil, codeAtFor(t, src, "code:mod.go:20")); err != nil {
		t.Fatal(err)
	}
	gittest.WriteFile(t, filepath.Join(src.Dir, "mod.go"), "dirty\n")
	if page := getOK(t, s, diffPage); !strings.Contains(page, "Commits only") {
		t.Error("the Diff page does not say it shows commits only")
	}
	if status := getOK(t, s, diffPage+"?worktree=1"); !strings.Contains(status, `"dirty":true`) {
		t.Fatalf("working-tree status = %s", status)
	}

	empty := gittest.Init(t)
	gittest.Run(t, empty, "checkout", "-q", "-B", "main")
	gittest.WriteAndCommit(t, empty, "a.txt", "a\n", "base")
	gittest.Run(t, empty, "update-ref", "refs/remotes/origin/main", "HEAD")
	gittest.Run(t, empty, "branch", rundifftest.Branch)
	s2, _ := diffServerFor(t, rundiff.Source{Dir: empty, Branch: rundifftest.Branch, Default: "main"})
	if page := getOK(t, s2, diffPage); !strings.Contains(page, "No changes yet on <code>moe/r</code>.") {
		t.Errorf("empty diff\n%s", page)
	}

	s3, root3 := diffServerFor(t, rundiff.Source{Dir: filepath.Join(t.TempDir(), "gone"), Branch: rundifftest.Branch, Default: "main"})
	if _, err := input.AddWithOrigin(root3, "alpha", "fix-it", "Why?", nil, codeAtFor(t, src, "code:mod.go:20")); err != nil {
		t.Fatal(err)
	}
	page := getOK(t, s3, diffPage)
	if !strings.Contains(page, `class="empty"`) || !strings.Contains(page, "Code comments") || !strings.Contains(page, "mod.go L20") || strings.Contains(page, "data-comment-edit") && !strings.Contains(page, "Withdraw") {
		t.Errorf("no tree\n%s", page)
	}
	s4, _ := diffServerFor(t, rundiff.Source{Dir: src.Dir, Branch: "moe/elsewhere", Default: "main"})
	if page := getOK(t, s4, diffPage); !strings.Contains(page, `class="empty"`) || strings.Contains(page, "<details") {
		t.Errorf("no run branch\n%s", page)
	}
}

// codeAtFor is a code address against src.
func codeAtFor(t *testing.T, src rundiff.Source, spec string) *input.At {
	t.Helper()
	a, err := input.ParseAt(spec)
	if err != nil {
		t.Fatal(err)
	}
	a.Source = func() (rundiff.Source, error) { return src, nil }
	return &a
}

// TestDiffPageLiveCarriesIdentityAndRail: the live response is the
// status line with the diff's identity and the comment rail, never the
// body.
func TestDiffPageLiveCarriesIdentityAndRail(t *testing.T) {
	src := rundifftest.Repo(t)
	s, root := diffServerFor(t, src)
	if _, err := input.AddWithOrigin(root, "alpha", "fix-it", "Why?", nil, codeAtFor(t, src, "code:mod.go:20")); err != nil {
		t.Fatal(err)
	}
	d, _ := rundiff.Read(src)
	live := getOK(t, s, diffPage+"?live=1")
	for _, want := range []string{`id="diff-status"`, `data-identity="` + d.Identity() + `"`, `id="comment-1"`} {
		if !strings.Contains(live, want) {
			t.Errorf("live missing %q", want)
		}
	}
	if strings.Contains(live, `id="diff-body"`) {
		t.Error("live response carries the body")
	}
}

// TestDiffPagePostWritesTheCLIEntry: POST …/comments with path and side
// records the anchor `moe input add --at` records for the same lines.
func TestDiffPagePostWritesTheCLIEntry(t *testing.T) {
	src := rundifftest.Repo(t)
	s, root := diffServerFor(t, src)
	for _, tc := range []struct {
		form url.Values
		spec string
	}{
		{url.Values{"path": {"mod.go"}, "start": {"20"}, "end": {"21"}}, "code:mod.go:20-21"},
		{url.Values{"path": {"mod.go"}, "side": {"base"}, "start": {"35"}, "end": {"35"}}, "base:mod.go:35"},
	} {
		tc.form.Set("text", "same")
		code, reply := postComment(t, s, "/run/alpha/fix-it/comments", tc.form)
		if code != http.StatusOK {
			t.Fatalf("%s: %d %+v", tc.spec, code, reply)
		}
		cli, err := input.AddWithOrigin(root, "alpha", "fix-it", "same", nil, codeAtFor(t, src, tc.spec))
		if err != nil {
			t.Fatal(err)
		}
		f, err := input.Load(root, "alpha", "fix-it")
		if err != nil {
			t.Fatal(err)
		}
		var web input.Entry
		for _, e := range f.Notes {
			if e.ID == reply.ID {
				web = e
			}
		}
		if web.Anchor == nil || !reflect.DeepEqual(*web.Anchor, *cli.Anchor) || web.Anchor.Address() != tc.spec || web.Anchor.Hunk == nil {
			t.Fatalf("%s: page %+v, CLI %+v", tc.spec, web.Anchor, cli.Anchor)
		}
	}
}

// railItem is comment id's rail entry, from its <li> to its </li>.
func railItem(t *testing.T, page string, id int) string {
	t.Helper()
	at := strings.Index(page, fmt.Sprintf(`id="comment-%d"`, id))
	if at < 0 {
		t.Fatalf("no rail item for #%d", id)
	}
	start := strings.LastIndex(page[:at], "<li")
	return page[start : at+strings.Index(page[at:], "</li>")]
}

// modIndex is mod.go's index in the run's diff.
func modIndex(t *testing.T, src rundiff.Source) int {
	t.Helper()
	d, err := rundiff.Read(src)
	if err != nil {
		t.Fatal(err)
	}
	for i, f := range d.Files {
		if f.Path() == rundifftest.Modified {
			return i
		}
	}
	t.Fatal("mod.go not in the diff")
	return -1
}

// TestDiffPagePlacesCodeComments: a comment on its recorded blob sits on
// its lines, and a hunk widens to show one far from any change; an edit
// above moves it with its quote, unmarked; a rewrite of its line marks it
// changed at the clamped start; a file reverted out of the diff sends it
// to "Not in the diff now".
func TestDiffPagePlacesCodeComments(t *testing.T) {
	src := rundifftest.Repo(t)
	s, root := diffServerFor(t, src)
	say := func(spec string) {
		t.Helper()
		if _, err := input.AddWithOrigin(root, "alpha", "fix-it", "about "+spec, nil, codeAtFor(t, src, spec)); err != nil {
			t.Fatal(err)
		}
	}
	say("code:mod.go:5")  // #1, far above the first change at 20
	say("code:mod.go:20") // #2, the rewritten line
	n := modIndex(t, src)
	row := func(side string, line int) string { return fmt.Sprintf(`data-row="%d:%s:%d"`, n, side, line) }

	page := getOK(t, s, diffPage)
	if item := railItem(t, page, 1); !strings.Contains(item, row("n", 5)) || strings.Contains(item, "is-changed") {
		t.Fatalf("#1 on its blob\n%s", item)
	}
	if sec := fileSection(t, page, rundifftest.Modified); !strings.Contains(sec, `data-n="5"`) || !strings.Contains(sec, `data-n="2"`) {
		t.Fatal("the hunk did not widen to show #1 with its context")
	}

	// Two lines inserted at the top: both comments follow their quotes.
	lines := append([]string{"// one", "// two"}, rundifftest.RunModLines()...)
	gittest.WriteFile(t, filepath.Join(src.Dir, rundifftest.Modified), strings.Join(lines, "\n")+"\n")
	gittest.Commit(t, src.Dir, "insert above")
	page = getOK(t, s, diffPage)
	for id, line := range map[int]int{1: 7, 2: 22} {
		if item := railItem(t, page, id); !strings.Contains(item, row("n", line)) || strings.Contains(item, "is-changed") {
			t.Fatalf("#%d after an insertion, want line %d\n%s", id, line, item)
		}
	}

	// Line 20's text rewritten again: #2's quote is gone.
	lines[21] = "\tcompletely different"
	gittest.WriteFile(t, filepath.Join(src.Dir, rundifftest.Modified), strings.Join(lines, "\n")+"\n")
	gittest.Commit(t, src.Dir, "rewrite")
	page = getOK(t, s, diffPage)
	if item := railItem(t, page, 2); !strings.Contains(item, row("n", 20)) || !strings.Contains(item, "is-changed") {
		t.Fatalf("#2 after a rewrite, want changed at 20\n%s", item)
	}

	// mod.go back to its base: out of the diff.
	gittest.WriteFile(t, filepath.Join(src.Dir, rundifftest.Modified), strings.Join(rundifftest.ModLines(), "\n")+"\n")
	gittest.Commit(t, src.Dir, "revert")
	page = getOK(t, s, diffPage)
	away := page[strings.Index(page, "Not in the diff now"):]
	if !strings.Contains(away, `id="comment-1"`) || !strings.Contains(away, `id="comment-2"`) || !strings.Contains(away, "mod.go L5") {
		t.Fatalf("reverted file's comments not in the away group\n%s", away)
	}
}

// TestCodeCommentSurvivesPushRebase: after the run branch is rebased onto
// a moved default branch, the comment's blob still resolves in the
// source tree and the page places it on its line, unmarked.
func TestCodeCommentSurvivesPushRebase(t *testing.T) {
	src := rundifftest.Repo(t)
	s, root := diffServerFor(t, src)
	e, err := input.AddWithOrigin(root, "alpha", "fix-it", "why?", nil, codeAtFor(t, src, "code:mod.go:31-32"))
	if err != nil {
		t.Fatal(err)
	}
	head := gittest.HeadSHA(t, src.Dir)

	// main moves on in a file the run does not touch; the run rebases.
	gittest.Run(t, src.Dir, "checkout", "-q", "main")
	gittest.WriteAndCommit(t, src.Dir, "other.txt", "elsewhere\n", "main moves")
	gittest.Run(t, src.Dir, "update-ref", "refs/remotes/origin/main", "HEAD")
	gittest.Run(t, src.Dir, "checkout", "-q", rundifftest.Branch)
	gittest.Run(t, src.Dir, "rebase", "-q", "main")
	gittest.RunFails(t, src.Dir, "merge-base", "--is-ancestor", head, rundifftest.Branch)

	if got := gittest.Output(t, src.Dir, "cat-file", "-t", e.Anchor.Blob); strings.TrimSpace(got) != "blob" {
		t.Fatalf("blob %s does not resolve: %q", e.Anchor.Blob, got)
	}
	if got := strings.TrimSpace(gittest.Output(t, src.Dir, "rev-parse", rundifftest.Branch+":"+rundifftest.Modified)); got != e.Anchor.Blob {
		t.Fatalf("rebased mod.go is %s, comment recorded %s", got, e.Anchor.Blob)
	}
	item := railItem(t, getOK(t, s, diffPage), e.ID)
	if !strings.Contains(item, fmt.Sprintf(`data-row="%d:n:31"`, modIndex(t, src))) || strings.Contains(item, "is-changed") {
		t.Fatalf("after the rebase\n%s", item)
	}
}

// TestStageHeaderCountsEveryTab: on a tabbed stage the header's comment
// count is every tab's, on the Diff page and on each canvas file's page
// alike, and each tab carries its own count; the live response carries
// the tab row so the counts follow a save.
func TestStageHeaderCountsEveryTab(t *testing.T) {
	src := rundifftest.Repo(t)
	s, root := diffServerFor(t, src)
	writeCanvasFile(t, filepath.Join(root, run.ContentFilePath("alpha", "fix-it", "build", "code.md")), "# Code\n\nThe change.\n")
	gittest.Run(t, root, "add", "-A")
	gittest.Run(t, root, "commit", "-q", "-m", "build canvas")
	for _, spec := range []string{"code:mod.go:20", "base:mod.go:35"} {
		if _, err := input.AddWithOrigin(root, "alpha", "fix-it", "x", nil, codeAtFor(t, src, spec)); err != nil {
			t.Fatal(err)
		}
	}
	at, err := input.ParseAt("build/code.md:3")
	if err != nil {
		t.Fatal(err)
	}
	at.Locate = func(string) (string, error) { return root, nil }
	if _, err := input.AddWithOrigin(root, "alpha", "fix-it", "y", nil, &at); err != nil {
		t.Fatal(err)
	}
	head := `<h2>Comments<span class="n">3</span></h2>`
	for _, page := range []string{diffPage, "/run/alpha/fix-it/canvas/build/code.md", "/run/alpha/fix-it/canvas/build/test.md", diffPage + "?live=1"} {
		body := getOK(t, s, page)
		wants := []string{head}
		if strings.HasSuffix(page, "test.md") {
			wants = nil // not written yet: the page has no rail, only the tabs
		}
		for _, want := range append(wants,
			`code.md">Code<span class="n" title="1 comment">1</span>`,
			`>Diff<span class="n" title="2 comments">2</span>`,
		) {
			if !strings.Contains(body, want) {
				t.Errorf("%s: missing %q", page, want)
			}
		}
		if strings.Contains(body, `test.md">Test<span class="n"`) {
			t.Errorf("%s: test.md counts a comment it does not have", page)
		}
	}
	// The run page links the canvas comment to its own file's page, not
	// the stage's bare address, which redirects to the first file.
	if runPage := getOK(t, s, "/run/alpha/fix-it"); !strings.Contains(runPage, `/run/alpha/fix-it/canvas/build/code.md#comment-3`) {
		t.Error("run page: the canvas comment does not link to its file's page")
	}
}

// TestDiffPageMergedRunIsNotUnstarted: once a pushed run's branch is
// inside the default branch the diff is empty, and the page says the run
// merged rather than that nothing has changed yet; a merged run with no
// pins says its diff is not available. Both point at the recorded PR, in
// a new tab.
func TestDiffPageMergedRunIsNotUnstarted(t *testing.T) {
	const pr = "https://github.com/o/r/pull/9"
	prLink := `The PR is the record: <a href="` + pr + `"` + mdpkg.ExternalAttrs + `>` + pr + `</a>.`
	src := rundifftest.Repo(t)
	s, root := diffServerFor(t, src)
	trailerstest.CommitTrailer(t, root, "push: fix-it", "MoE-Run: fix-it\nMoE-Project: alpha\nMoE-PR: "+pr, time.Time{})
	gittest.Run(t, src.Dir, "checkout", "-q", "main")
	gittest.Run(t, src.Dir, "merge", "-q", "--ff-only", rundifftest.Branch)
	gittest.Run(t, src.Dir, "update-ref", "refs/remotes/origin/main", "HEAD")
	if page := getOK(t, s, diffPage); !strings.Contains(page, "No changes yet on <code>moe/r</code>.") {
		t.Fatalf("an in-progress run with nothing past its base\n%s", page)
	}
	md, err := run.Load(root, "alpha", "fix-it")
	if err != nil {
		t.Fatal(err)
	}
	md.Status = run.StatusPushed
	writeRunJSON(t, root, md)
	page := getOK(t, s, diffPage)
	if !strings.Contains(page, "<code>moe/r</code> has merged into <code>main</code>") || strings.Contains(page, "No changes yet") {
		t.Fatalf("pushed run\n%s", page)
	}
	if !strings.Contains(page, prLink) || strings.Count(page, mdpkg.ExternalAttrs) != 1 {
		t.Errorf("merged fallback: want one new-tab PR link %q\n%s", prLink, page)
	}
	// A merged run with no pins shipped before MoE kept a run's diff.
	md.Status = run.StatusMerged
	writeRunJSON(t, root, md)
	page = getOK(t, s, diffPage)
	if !strings.Contains(page, "The diff is not available: this run shipped before MoE kept a run&#39;s diff.") || strings.Contains(page, "has merged into") {
		t.Fatalf("merged run\n%s", page)
	}
	if !strings.Contains(page, prLink) || strings.Count(page, mdpkg.ExternalAttrs) != 1 {
		t.Errorf("unavailable fallback: want one new-tab PR link %q\n%s", prLink, page)
	}
}
