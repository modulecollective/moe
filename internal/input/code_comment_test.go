package input

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/modulecollective/moe/internal/git/gittest"
	"github.com/modulecollective/moe/internal/rundiff"
	"github.com/modulecollective/moe/internal/rundiff/rundifftest"
)

// TestParseAtCodeForms: the code address forms, the whole-file one
// included, and the one-colon canvas address they must not swallow.
func TestParseAtCodeForms(t *testing.T) {
	for spec, want := range map[string]At{
		"code:mod.go:20":      {Path: "mod.go", Side: rundiff.Run, Start: 20, End: 20},
		"base:mod.go:3-5":     {Path: "mod.go", Side: rundiff.Base, Start: 3, End: 5},
		"code:a:b.go:7":       {Path: "a:b.go", Side: rundiff.Run, Start: 7, End: 7},
		"code:logo.png":       {Path: "logo.png", Side: rundiff.Run},
		"base:gone.txt":       {Path: "gone.txt", Side: rundiff.Base},
		"base: README.md ":    {Path: " README.md ", Side: rundiff.Base},
		"base: README.md :2":  {Path: " README.md ", Side: rundiff.Base, Start: 2, End: 2},
		"code:a:b.png":        {Path: "a:b.png", Side: rundiff.Run},
		"code:12":             {Stage: "code" /* retired-stage: parser treats code:12 as a stage-qualified line range */, Start: 12, End: 12},
		"design/notes.md:2-3": {Stage: "design", File: "notes.md", Start: 2, End: 3},
		" code:dir/x y.go:1 ": {Path: "dir/x y.go", Side: rundiff.Run, Start: 1, End: 1},
	} {
		got, err := ParseAt(spec)
		if err != nil {
			t.Errorf("ParseAt(%q): %v", spec, err)
			continue
		}
		if got.Path != want.Path || got.Side != want.Side || got.Stage != want.Stage || got.File != want.File || got.Start != want.Start || got.End != want.End {
			t.Errorf("ParseAt(%q) = %+v, want %+v", spec, got, want)
		}
	}
	for _, spec := range []string{"base:README.md:0", "base:README.md:0-0", "base:README.md:0-2", "base:README.md:2-0", "base:README.md:4-3", "code:mod.go:0"} {
		if _, err := ParseAt(spec); !errors.Is(err, ErrBadAnchor) {
			t.Errorf("ParseAt(%q) = %v, want invalid address", spec, err)
		}
	}
}

// codeAt is spec against the fixture's source tree.
func codeAt(t *testing.T, src rundiff.Source, spec string) *At {
	t.Helper()
	a, err := ParseAt(spec)
	if err != nil {
		t.Fatal(err)
	}
	a.Source = func() (rundiff.Source, error) { return src, nil }
	return &a
}

// TestWholeFileCodeComment: a comment on a file as a whole records the
// side's blob with no lines and no quote, takes a picture or other binary
// a line comment refuses, round-trips its address, and still refuses a
// side the file is not on.
func TestWholeFileCodeComment(t *testing.T) {
	root := seedRoot(t)
	seedRun(t, root, "cache")
	src := rundifftest.Repo(t)
	d, err := rundiff.Read(src)
	if err != nil {
		t.Fatal(err)
	}

	e, err := AddWithOrigin(root, "moe", "cache", "New logo?", nil, codeAt(t, src, "code:"+rundifftest.Image))
	if err != nil {
		t.Fatal(err)
	}
	a := *e.Anchor
	img := d.FileOn(rundifftest.Image, rundiff.Run)
	if !a.IsWholeFile() || a.Start != 0 || a.End != 0 || a.Quote != "" || a.Blob != img.NewBlob {
		t.Fatalf("anchor = %+v, want whole file at %s", a, img.NewBlob)
	}
	if a.Address() != "code:"+rundifftest.Image || a.Lines() != "(whole file)" {
		t.Fatalf("address = %q, lines = %q", a.Address(), a.Lines())
	}

	e, err = AddWithOrigin(root, "moe", "cache", "Why drop it?", nil, codeAt(t, src, "base:"+rundifftest.Deleted))
	if err != nil {
		t.Fatal(err)
	}
	if gone := d.FileOn(rundifftest.Deleted, rundiff.Base); e.Anchor.Blob != gone.OldBlob || e.Anchor.Address() != "base:"+rundifftest.Deleted {
		t.Fatalf("deleted anchor = %+v", e.Anchor)
	}

	f, err := Load(root, "moe", "cache")
	if err != nil {
		t.Fatalf("the record with whole-file anchors does not load: %v", err)
	}
	if len(f.Held()) != 2 {
		t.Fatalf("held = %d", len(f.Held()))
	}

	for _, spec := range []string{
		"code:" + rundifftest.Deleted,      // not on the run side
		"code:nowhere.txt",                 // not in the diff
		"code:" + rundifftest.Image + ":1", // a picture has no lines
	} {
		if _, err := AddWithOrigin(root, "moe", "cache", "x", nil, codeAt(t, src, spec)); !errors.Is(err, ErrBadAnchor) {
			t.Errorf("%s: %v, want ErrBadAnchor", spec, err)
		}
	}
}

func TestBaseCommentExcerptLimits(t *testing.T) {
	for _, tc := range []struct {
		name         string
		rowTextBytes int
		wantEnd      int
	}{
		{"rows", 60, 64},
		{"bytes", 256, 36},
		{"overlong row", maxHunkBytes + 1, 5},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := seedRoot(t)
			seedRun(t, root, "cache")
			dir := gittest.Init(t)
			src := rundiff.Source{Dir: dir, Branch: "moe/cache", Default: "main"}
			const path = "passage.txt"
			const start, end = 5, 64
			lines := make([]string, 80)
			for i := range lines {
				lines[i] = fmt.Sprintf("%02d %s", i+1, strings.Repeat("x", tc.rowTextBytes-3))
			}
			if tc.rowTextBytes > maxHunkBytes {
				lines[start-1] = strings.Repeat("x", maxHunkBytes-2) + "—"
				lines[start] = "x"
			}
			base := gittest.WriteAndCommit(t, dir, path, strings.Join(lines, "\n")+"\n", "full base passage")
			gittest.Run(t, dir, "update-ref", "refs/remotes/origin/main", base)
			gittest.Run(t, dir, "checkout", "-qb", src.Branch)
			spec := fmt.Sprintf("base:%s:%d-%d", path, start, end)
			save := func() *Hunk {
				t.Helper()
				entry, err := AddWithOrigin(root, "moe", "cache", "Review the passage", nil, codeAt(t, src, spec))
				if err != nil {
					t.Fatal(err)
				}
				record, err := Load(root, "moe", "cache")
				if err != nil {
					t.Fatal(err)
				}
				a := record.Notes[len(record.Notes)-1].Anchor
				if a.Start != start || a.End != end || a.Base != base || a.Hunk == nil || entry.Anchor.Blob != a.Blob {
					t.Fatalf("saved anchor = %+v", a)
				}
				return a.Hunk
			}

			checkSpan := func(h *Hunk) {
				t.Helper()
				if got := len(h.Rows); got != tc.wantEnd-start+1 {
					t.Errorf("excerpt has %d rows, want %d", got, tc.wantEnd-start+1)
				}
				for i, row := range h.Rows {
					if row.Old != start+i || row.Text != clip(lines[start+i-1], maxHunkBytes) {
						t.Errorf("excerpt row %d has base line %d, want %d", i, row.Old, start+i)
						break
					}
				}
			}
			unchanged := save()
			checkSpan(unchanged)
			for _, row := range unchanged.Rows {
				if row.New != 0 || row.Kind != string(rundiff.Context) {
					t.Fatalf("unchanged excerpt row = %+v", row)
				}
			}

			next := append(append([]string(nil), lines...), "edit at EOF")
			head := gittest.WriteAndCommit(t, dir, path, strings.Join(next, "\n")+"\n", "change after passage")
			d, err := rundiff.ReadBetween(dir, base, head)
			if err != nil {
				t.Fatal(err)
			}
			f := d.FileOn(path, rundiff.Base)
			got := save()
			checkSpan(got)
			want := storedHunk(rundiff.Excerpt(f, lines, next, rundiff.Base, start, end, maxHunkRows, maxHunkBytes))
			if !reflect.DeepEqual(got, want) {
				t.Errorf("streamed patch excerpt has header %q and %d rows, want %q and %d rows", got.Header, len(got.Rows), want.Header, len(want.Rows))
			}
		})
	}
}

// TestTypeChangedFileComments: a diff holding a type change still takes
// comments. A whole-file comment on the type-changed path resolves on
// each side with that side's object. The original regular text also
// accepts ranges while the changed side takes whole-file comments.
func TestTypeChangedFileComments(t *testing.T) {
	root := seedRoot(t)
	seedRun(t, root, "cache")
	src := rundifftest.Repo(t)
	d, err := rundiff.Read(src)
	if err != nil {
		t.Fatal(err)
	}
	turned := d.FileOn(rundifftest.Turned, rundiff.Run)
	if turned == nil || turned.Status != 'T' {
		t.Fatalf("fixture's type change = %+v", turned)
	}
	for spec, blob := range map[string]string{
		"code:" + rundifftest.Turned: turned.NewBlob,
		"base:" + rundifftest.Turned: turned.OldBlob,
	} {
		e, err := AddWithOrigin(root, "moe", "cache", "Why a link?", nil, codeAt(t, src, spec))
		if err != nil {
			t.Fatalf("%s: %v", spec, err)
		}
		if !e.Anchor.IsWholeFile() || e.Anchor.Blob != blob || e.Anchor.Address() != spec {
			t.Errorf("%s: anchor = %+v, want whole file at %s", spec, e.Anchor, blob)
		}
	}
	spec := "code:" + rundifftest.Turned + ":1"
	if _, err := AddWithOrigin(root, "moe", "cache", "x", nil, codeAt(t, src, spec)); !errors.Is(err, ErrBadAnchor) || !strings.Contains(err.Error(), "changed type and has no lines") {
		t.Errorf("%s: %v, want the type-change refusal", spec, err)
	}
	spec = "base:" + rundifftest.Turned + ":1-2"
	entry, err := AddWithOrigin(root, "moe", "cache", "Original text", nil, codeAt(t, src, spec))
	if err != nil || entry.Anchor.Blob != turned.OldBlob || entry.Anchor.Hunk == nil || entry.Anchor.Start != 1 || entry.Anchor.End != 2 {
		t.Fatalf("%s: %+v, %v", spec, entry, err)
	}
	e, err := AddWithOrigin(root, "moe", "cache", "And this?", nil, codeAt(t, src, "code:mod.go:20"))
	if err != nil {
		t.Fatalf("a line comment beside a type change: %v", err)
	}
	if e.Anchor.Start != 20 || e.Anchor.Hunk == nil {
		t.Errorf("line anchor beside a type change = %+v", e.Anchor)
	}
}

// TestCodeCommentRecord: a run-side line records the path, no side and
// the blob `rev-parse <head>:<path>` gives, quoting the lines; a removed
// line records side base and the base blob. Each address round-trips.
// The refusals carry a reason and add no commit. A code comment is held,
// not pending, and released by the same Send as a canvas comment held
// beside it, in one commit.
func TestCodeCommentRecord(t *testing.T) {
	root := seedRoot(t)
	seedRun(t, root, "cache")
	seedCanvas(t, root, "cache", designBody)
	src := rundifftest.Repo(t)

	e, err := AddWithOrigin(root, "moe", "cache", "Why?", nil, codeAt(t, src, "code:mod.go:20-21"))
	if err != nil {
		t.Fatal(err)
	}
	a := *e.Anchor
	want := gittest.Output(t, src.Dir, "rev-parse", "HEAD:mod.go")
	run := rundifftest.RunModLines()
	if a.Path != "mod.go" || a.Side != "" || a.Stage != "" || a.Blob != want || a.Quote != strings.TrimSpace(run[19]+"\n"+run[20]) {
		t.Fatalf("run-side anchor = %+v, want blob %s", a, want)
	}
	if !e.Held || e.Pending() {
		t.Fatalf("code comment = %+v, want held and not pending", e)
	}

	b, err := AddWithOrigin(root, "moe", "cache", "Gone?", nil, codeAt(t, src, "base:mod.go:35"))
	if err != nil {
		t.Fatal(err)
	}
	baseBlob := gittest.Output(t, src.Dir, "rev-parse", "main:mod.go")
	if b.Anchor.Side != rundiff.Base || b.Anchor.Blob != baseBlob || b.Anchor.Quote != strings.TrimSpace(rundifftest.ModLines()[34]) {
		t.Fatalf("base anchor = %+v, want blob %s", b.Anchor, baseBlob)
	}
	for _, x := range []Anchor{a, *b.Anchor} {
		back, err := ParseAt(x.Address())
		if err != nil || back.Path != x.Path || back.Side != x.Side || back.Start != x.Start || back.End != x.End {
			t.Fatalf("%s does not round-trip: %+v %v", x.Address(), back, err)
		}
	}

	head := gittest.HeadSHA(t, root)
	noTree := codeAt(t, rundiff.Source{Dir: filepath.Join(t.TempDir(), "none"), Branch: rundifftest.Branch, Default: "main"}, "code:mod.go:1")
	for spec, at := range map[string]*At{
		"no source tree":          noTree,
		"outside the diff":        codeAt(t, src, "code:nowhere.go:1"),
		"run side of a deleted":   codeAt(t, src, "code:"+rundifftest.Deleted+":1"),
		"base side of an added":   codeAt(t, src, "base:"+rundifftest.Added+":1"),
		"binary lines":            codeAt(t, src, "code:"+rundifftest.Binary+":1"),
		"submodule lines":         codeAt(t, src, "code:"+rundifftest.Submodule+":1"),
		"lines past the file end": codeAt(t, src, "code:mod.go:40-90"),
	} {
		_, err := AddWithOrigin(root, "moe", "cache", "x", nil, at)
		if !errors.Is(err, ErrBadAnchor) || strings.Contains(err.Error(), "canvas") {
			t.Errorf("%s: %v, want a code refusal", spec, err)
		}
	}
	if got := gittest.HeadSHA(t, root); got != head {
		t.Fatal("a refusal committed")
	}

	canvas := comment(t, root, "cache", "design:3-4", "And this?")
	before := gittest.HeadSHA(t, root)
	ids, err := Send(root, "moe", "cache")
	if err != nil {
		t.Fatal(err)
	}
	if fmt.Sprint(ids) != fmt.Sprint([]int{e.ID, b.ID, canvas.ID}) {
		t.Fatalf("sent %v", ids)
	}
	if n := strings.TrimSpace(gittest.Output(t, root, "rev-list", "--count", before+"..HEAD")); n != "1" {
		t.Fatalf("Send made %s commits, want 1", n)
	}
}

// TestCodeAnchorValidation: a record with both stage and path, or
// neither, or a side beside a stage, or a code anchor with no blob, is
// refused on load; a whole-file anchor with a quote is too.
func TestCodeAnchorValidation(t *testing.T) {
	ok := Anchor{Path: "mod.go", Start: 1, End: 1, Quote: "x", Blob: "b"}
	for name, a := range map[string]Anchor{
		"both":            {Stage: "design", Path: "mod.go", Start: 1, End: 1, Quote: "x", Blob: "b"},
		"neither":         {Start: 1, End: 1, Quote: "x", Blob: "b"},
		"side on a stage": {Stage: "design", Side: "base", Start: 1, End: 1, Quote: "x", Blob: "b"},
		"run side named":  {Path: "mod.go", Side: "run", Start: 1, End: 1, Quote: "x", Blob: "b"},
		"no blob":         {Path: "mod.go", Start: 1, End: 1, Quote: "x", Commit: "c"},
		"whole, quoted":   {Path: "mod.go", Quote: "x", Blob: "b"},
		"whole, half":     {Path: "mod.go", End: 3, Blob: "b"},
	} {
		e := Entry{ID: 1, Text: "t", Held: true, Anchor: &a}
		if err := e.validateComment(); err == nil {
			t.Errorf("%s: accepted %+v", name, a)
		}
	}
	for _, a := range []Anchor{ok, {Path: "logo.png", Blob: "b"}, {Path: "gone.txt", Side: "base", Blob: "b"}} {
		e := Entry{ID: 1, Text: "t", Held: true, Anchor: &a}
		if err := e.validateComment(); err != nil {
			t.Errorf("refused %+v: %v", a, err)
		}
	}
}

// TestCodeCommentKeepsItsReview: a line comment records its diff's ends
// and a copy of the rows around it, and pins its head in the canonical
// repository, one ref for two comments on one head, which survives an
// amend, the tree's removal and gc; a whole-file comment stores no hunk;
// a pin that cannot be made still saves the comment and says why.
func TestCodeCommentKeepsItsReview(t *testing.T) {
	root := seedRoot(t)
	seedRun(t, root, "cache")
	src := rundifftest.WithCanonical(t, rundifftest.Repo(t))
	base, head, err := rundiff.Ends(src)
	if err != nil {
		t.Fatal(err)
	}

	at := codeAt(t, src, "code:mod.go:20")
	e, err := AddWithOrigin(root, "moe", "cache", "Why?", nil, at)
	if err != nil || at.PinErr != nil {
		t.Fatalf("add: %v, pin: %v", err, at.PinErr)
	}
	a := e.Anchor
	if a.Base != base || a.Head != head || a.Hunk == nil {
		t.Fatalf("anchor = %+v", a)
	}
	if a.Hunk.Header != "@@ -17,7 +17,7 @@" || len(a.Hunk.Rows) != 8 {
		t.Fatalf("hunk = %+v", a.Hunk)
	}
	var kinds string
	for _, r := range a.Hunk.Rows {
		kinds += r.Kind
	}
	if kinds != "   -+   " || a.Hunk.Rows[4].New != 20 || a.Hunk.Rows[4].Text != "\t_ = 20 // line twenty, rewritten" {
		t.Fatalf("hunk rows = %q %+v", kinds, a.Hunk.Rows)
	}

	baseAt := codeAt(t, src, "base:mod.go:35")
	e2, err := AddWithOrigin(root, "moe", "cache", "Gone?", nil, baseAt)
	if err != nil || e2.Anchor.Hunk == nil || e2.Anchor.Hunk.Rows[3].Kind != "-" || e2.Anchor.Hunk.Rows[3].Old != 35 {
		t.Fatalf("base-side hunk: %v %+v", err, e2.Anchor.Hunk)
	}
	whole, err := AddWithOrigin(root, "moe", "cache", "Logo?", nil, codeAt(t, src, "code:"+rundifftest.Image))
	if err != nil || whole.Anchor.Hunk != nil || whole.Anchor.Head != head {
		t.Fatalf("whole-file anchor: %v %+v", err, whole.Anchor)
	}
	refs := gittest.Output(t, src.Canonical, "for-each-ref", "--format=%(refname)", "refs/moe/")
	if refs != rundiff.ReviewRef("cache", head) {
		t.Fatalf("refs = %q, want one pin of %s", refs, head)
	}

	// The record round-trips the hunk.
	f, err := Load(root, "moe", "cache")
	if err != nil {
		t.Fatal(err)
	}
	if got := f.Notes[e.ID-1].Anchor.Hunk; got == nil || len(got.Rows) != 8 || got.Header != a.Hunk.Header {
		t.Fatalf("loaded hunk = %+v", got)
	}

	gittest.Run(t, src.Dir, "commit", "-q", "--amend", "-m", "amended")
	if err := os.RemoveAll(src.Dir); err != nil {
		t.Fatal(err)
	}
	gittest.Run(t, src.Canonical, "reflog", "expire", "--expire=now", "--all")
	gittest.Run(t, src.Canonical, "gc", "-q", "--prune=now")
	if !rundiff.HasCommit(src.Canonical, head) {
		t.Fatal("the commented head did not survive gc")
	}

	// An unwritable canonical repository: saved, with the failure on PinErr.
	src2 := rundifftest.Repo(t)
	src2.Canonical = filepath.Join(t.TempDir(), "not-a-repo")
	at2 := codeAt(t, src2, "code:mod.go:20")
	e3, err := AddWithOrigin(root, "moe", "cache", "Still saved?", nil, at2)
	if err != nil || at2.PinErr == nil || e3.Anchor.Hunk == nil || e3.Anchor.Head == "" {
		t.Fatalf("unpinned comment: %v, pin err %v, %+v", err, at2.PinErr, e3.Anchor)
	}
}

// TestStoredHunkBounds: a stored hunk keeps at most maxHunkRows rows and
// clips a row past maxHunkBytes.
func TestStoredHunkBounds(t *testing.T) {
	h := &rundiff.Hunk{OldStart: 1, OldCount: 1, NewStart: 1, NewCount: 1,
		Rows: []rundiff.Row{{Kind: rundiff.Context, Old: 1, New: 1, Text: strings.Repeat("é", maxHunkBytes)}}}
	got := storedHunk(h)
	if len(got.Rows) != 1 || len(got.Rows[0].Text) > maxHunkBytes || !utf8.ValidString(got.Rows[0].Text) {
		t.Fatalf("clipped row = %d bytes", len(got.Rows[0].Text))
	}
	if storedHunk(nil) != nil {
		t.Fatal("a nil excerpt stored a hunk")
	}
	src := rundifftest.Repo(t)
	d, _ := rundiff.Read(src)
	f := d.FileOn(rundifftest.Modified, rundiff.Run)
	oldLines, _ := rundiff.Blob(src.Dir, f.OldBlob)
	newLines, _ := rundiff.Blob(src.Dir, f.NewBlob)
	if ex := rundiff.Excerpt(f, oldLines, newLines, rundiff.Run, 1, 41, maxHunkRows, maxHunkBytes); ex == nil || len(ex.Rows) > maxHunkRows {
		t.Fatalf("a whole-file range kept %d rows", len(ex.Rows))
	}
}
