package input

import (
	"errors"
	"testing"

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
