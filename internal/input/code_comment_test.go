package input

import (
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"testing"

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
		"code:a:b.png":        {Path: "a:b.png", Side: rundiff.Run},
		"code:12":             {Stage: "code", Start: 12, End: 12},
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
