package rundiff_test

import (
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/modulecollective/moe/internal/git/gittest"
	"github.com/modulecollective/moe/internal/rundiff"
	"github.com/modulecollective/moe/internal/rundiff/rundifftest"
)

func TestReadParsesEveryFileKind(t *testing.T) {
	src := rundifftest.Repo(t)
	d, err := rundiff.Read(src)
	if err != nil {
		t.Fatal(err)
	}
	if d.Commits != 2 {
		t.Errorf("commits = %d, want 2", d.Commits)
	}
	byPath := map[string]*rundiff.File{}
	for _, f := range d.Files {
		byPath[f.Path()] = f
	}
	want := map[string]byte{
		rundifftest.Modified: 'M', rundifftest.Added: 'A', rundifftest.Deleted: 'D',
		rundifftest.RenamedTo: 'R', rundifftest.MovedTo: 'R', rundifftest.ModeOnly: 'M',
		rundifftest.NoEOL: 'M', rundifftest.Binary: 'M', rundifftest.Image: 'M', rundifftest.Submodule: 'M',
		rundifftest.Turned: 'T',
	}
	if len(d.Files) != len(want) {
		var got []string
		for _, f := range d.Files {
			got = append(got, string(f.Status)+" "+f.Path())
		}
		t.Fatalf("files = %q", got)
	}
	for path, status := range want {
		f := byPath[path]
		if f == nil {
			t.Fatalf("no file %q", path)
		}
		if f.Status != status {
			t.Errorf("%s: status %c, want %c", path, f.Status, status)
		}
	}
	if f := byPath[rundifftest.RenamedTo]; f.OldPath != rundifftest.RenamedFrom || len(f.Hunks) == 0 {
		t.Errorf("rename with edits: old %q, %d hunks", f.OldPath, len(f.Hunks))
	}
	if f := byPath[rundifftest.MovedTo]; f.OldPath != rundifftest.MovedFrom || len(f.Hunks) != 0 || f.Similarity != 100 {
		t.Errorf("pure rename: old %q, %d hunks, similarity %d", f.OldPath, len(f.Hunks), f.Similarity)
	}
	if f := byPath[rundifftest.ModeOnly]; f.OldMode != "100644" || f.NewMode != "100755" || len(f.Hunks) != 0 {
		t.Errorf("mode change: %s → %s, %d hunks", f.OldMode, f.NewMode, len(f.Hunks))
	}
	if f := byPath[rundifftest.Binary]; !f.Binary || f.Lines() {
		t.Errorf("binary: %+v", f)
	}
	if f := byPath[rundifftest.Submodule]; !f.Submodule || f.Lines() || f.Hunks != nil {
		t.Errorf("submodule: %+v", f)
	}
	if f := byPath[rundifftest.Turned]; f.OldMode != "100644" || f.NewMode != "120000" || f.OldBlob == "" || f.NewBlob == "" ||
		f.Lines() || f.Hunks != nil || f.Added != 1 || f.Removed != 2 {
		t.Errorf("type change: %+v", f)
	}
	if f := byPath[rundifftest.Added]; f.OldPath != "" || f.OldBlob != "" || f.NewBlob == "" || f.Added != 2 {
		t.Errorf("added: %+v", f)
	}
	if f := byPath[rundifftest.Deleted]; f.NewPath != "" || f.NewBlob != "" || f.Removed != 2 {
		t.Errorf("deleted: %+v", f)
	}
	if f := byPath[rundifftest.NoEOL]; f.Added != 1 || f.Removed != 1 {
		t.Errorf("no final newline: +%d -%d", f.Added, f.Removed)
	}
	if f := byPath[rundifftest.Modified]; f.Added != 3 || f.Removed != 2 {
		t.Errorf("modified: +%d -%d", f.Added, f.Removed)
	}
	// Every row's numbers name the line of the blob it came from.
	for _, f := range d.Files {
		oldLines, err := rundiff.Blob(src.Dir, f.OldBlob)
		if err != nil && f.Lines() {
			t.Fatal(err)
		}
		newLines, _ := rundiff.Blob(src.Dir, f.NewBlob)
		for _, h := range f.Hunks {
			for _, r := range h.Rows {
				if r.Old > 0 && oldLines[r.Old-1] != r.Text {
					t.Errorf("%s: old line %d is %q, row says %q", f.Path(), r.Old, oldLines[r.Old-1], r.Text)
				}
				if r.New > 0 && newLines[r.New-1] != r.Text {
					t.Errorf("%s: new line %d is %q, row says %q", f.Path(), r.New, newLines[r.New-1], r.Text)
				}
			}
		}
		if f.OldBlob != "" && !f.Submodule {
			if got := strings.TrimSpace(gittest.Output(t, src.Dir, "rev-parse", d.Base+":"+f.OldPath)); got != f.OldBlob {
				t.Errorf("%s: old blob %s, rev-parse %s", f.Path(), f.OldBlob, got)
			}
		}
		if f.NewBlob != "" && !f.Submodule {
			if got := strings.TrimSpace(gittest.Output(t, src.Dir, "rev-parse", d.Head+":"+f.NewPath)); got != f.NewBlob {
				t.Errorf("%s: new blob %s, rev-parse %s", f.Path(), f.NewBlob, got)
			}
		}
	}
	if dirty, err := rundiff.WorktreeDirty(t.Context(), src); dirty || err != nil {
		t.Errorf("fresh fixture dirty = %t, %v", dirty, err)
	}
	gittest.WriteFile(t, filepath.Join(src.Dir, "scratch.txt"), "x")
	if dirty, err := rundiff.WorktreeDirty(t.Context(), src); !dirty || err != nil {
		t.Errorf("untracked file dirty = %t, %v", dirty, err)
	}
}

// TestReadTypeChanges: a type change Git prints as two patch sections
// reads as one file with no lines, in each shape besides the fixture's
// file → symlink, and a modified file sorting after it keeps its own
// rows, so the sections after it did not shift.
func TestReadTypeChanges(t *testing.T) {
	const path, after = "kind", "later.txt"
	regular := func(content string) func(t *testing.T, dir string) {
		return func(t *testing.T, dir string) {
			gittest.WriteFile(t, filepath.Join(dir, path), content)
		}
	}
	link := func(t *testing.T, dir string) {
		if err := os.Symlink(after, filepath.Join(dir, path)); err != nil {
			t.Fatal(err)
		}
	}
	gitlink := func(t *testing.T, dir string) {
		gittest.Run(t, dir, "update-index", "--add", "--cacheinfo", "160000,"+gittest.HeadSHA(t, dir)+","+path)
		if err := os.Mkdir(filepath.Join(dir, path), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	for _, tc := range []struct {
		name            string
		base, run       func(t *testing.T, dir string)
		oldMode, newMod string
		submodule       bool
	}{
		{"symlink to file", link, regular("now a file\n"), "120000", "100644", false},
		{"empty file to symlink", regular(""), link, "100644", "120000", false},
		{"symlink to empty file", link, regular(""), "120000", "100644", false},
		{"file to gitlink", regular("a file\n"), gitlink, "100644", "160000", true},
		{"symlink to gitlink", link, gitlink, "120000", "160000", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := gittest.Init(t)
			gittest.Run(t, dir, "checkout", "-q", "-B", "main")
			gittest.WriteFile(t, filepath.Join(dir, after), "one\ntwo\nthree\n")
			tc.base(t, dir)
			gittest.Commit(t, dir, "base")
			gittest.Run(t, dir, "checkout", "-q", "-b", "moe/r")
			if err := os.RemoveAll(filepath.Join(dir, path)); err != nil {
				t.Fatal(err)
			}
			gittest.Run(t, dir, "rm", "-q", "--cached", path)
			tc.run(t, dir)
			gittest.WriteFile(t, filepath.Join(dir, after), "one\nTWO\nthree\n")
			gittest.Commit(t, dir, "run")
			d, err := rundiff.Read(rundiff.Source{Dir: dir, Branch: "moe/r", Default: "main"})
			if err != nil {
				t.Fatal(err)
			}
			if len(d.Files) != 2 {
				t.Fatalf("%d files, want 2", len(d.Files))
			}
			f, later := d.Files[0], d.Files[1]
			if f.Path() != path || f.Status != 'T' || f.OldMode != tc.oldMode || f.NewMode != tc.newMod ||
				f.Submodule != tc.submodule || f.Lines() || f.Hunks != nil {
				t.Errorf("type change: %+v", f)
			}
			if later.Path() != after || later.Status != 'M' || later.Added != 1 || later.Removed != 1 || len(later.Hunks) != 1 {
				t.Fatalf("file after the type change: %+v", later)
			}
			var rows []string
			for _, r := range later.Hunks[0].Rows {
				rows = append(rows, string(r.Kind)+r.Text)
			}
			if got := strings.Join(rows, "|"); got != " one|-two|+TWO| three" {
				t.Errorf("rows after the type change: %q", got)
			}
		})
	}
}

// TestPairSectionsRefusesMiscount: a type change with one section, or any
// other file with two, is the whole diff's error, as is a T file whose
// second section is missing at the end of the list.
func TestPairSectionsRefusesMiscount(t *testing.T) {
	section := []string{"diff --git a/x b/x", "--- a/x", "+++ b/x", "@@ -1 +1 @@", "-a", "+b"}
	for name, tc := range map[string]struct {
		status   []byte
		sections int
	}{
		"T with one section":   {[]byte{'T'}, 1},
		"M with two sections":  {[]byte{'M'}, 2},
		"T then M, two in all": {[]byte{'T', 'M'}, 2},
	} {
		var files []*rundiff.File
		for _, st := range tc.status {
			files = append(files, &rundiff.File{Status: st, OldPath: "x", NewPath: "x"})
		}
		var sections [][]string
		for range tc.sections {
			sections = append(sections, section)
		}
		err := rundiff.PairSectionsForTest(files, sections)
		if err == nil || !strings.Contains(err.Error(), "files listed") || !strings.Contains(err.Error(), "in the patch") {
			t.Errorf("%s: %v, want the count refusal", name, err)
		}
	}
	files := []*rundiff.File{{Status: 'T', OldPath: "x", NewPath: "x"}, {Status: 'M', OldPath: "y", NewPath: "y"}}
	if err := rundiff.PairSectionsForTest(files, [][]string{section, section, section}); err != nil {
		t.Fatal(err)
	}
	if files[0].Hunks != nil || files[0].Added != 2 || files[0].Removed != 2 || len(files[1].Hunks) != 1 || files[1].Added != 1 {
		t.Errorf("paired: %+v %+v", files[0], files[1])
	}
}

func TestReadEmptyAndMissing(t *testing.T) {
	dir := gittest.Init(t)
	gittest.Run(t, dir, "checkout", "-q", "-B", "main")
	gittest.WriteAndCommit(t, dir, "a.txt", "a\n", "base")
	gittest.Run(t, dir, "update-ref", "refs/remotes/origin/main", "HEAD")
	gittest.Run(t, dir, "branch", "moe/r")
	d, err := rundiff.Read(rundiff.Source{Dir: dir, Branch: "moe/r", Default: "main"})
	if err != nil {
		t.Fatal(err)
	}
	if len(d.Files) != 0 || d.Commits != 0 || d.Base != d.Head {
		t.Errorf("empty diff: %+v", d)
	}
	if _, err := rundiff.Read(rundiff.Source{Dir: dir, Branch: "moe/gone", Default: "main"}); !errors.Is(err, rundiff.ErrNoBranch) {
		t.Errorf("missing branch: %v", err)
	}
	if _, err := rundiff.Read(rundiff.Source{Dir: t.TempDir(), Branch: "moe/r", Default: "main"}); !errors.Is(err, rundiff.ErrNoTree) {
		t.Errorf("no tree: %v", err)
	}
}

func TestParseHunkCountsBoundTheHunk(t *testing.T) {
	// A removed line whose text is "-- a" reads as "--- a" in the patch;
	// the header's counts keep it a row.
	f := &rundiff.File{}
	d := []string{"diff --git a/x b/x", "--- a/x", "+++ b/x", "@@ -1,2 +1,1 @@ func f()", "--- a", " keep"}
	if err := rundiff.ParseSectionForTest(f, d); err != nil {
		t.Fatal(err)
	}
	if len(f.Hunks) != 1 || len(f.Hunks[0].Rows) != 2 || f.Hunks[0].Rows[0].Text != "-- a" || f.Hunks[0].Context != "func f()" {
		t.Fatalf("%+v", f.Hunks)
	}
}

func TestFullAndSelect(t *testing.T) {
	src := rundifftest.Repo(t)
	d, err := rundiff.Read(src)
	if err != nil {
		t.Fatal(err)
	}
	f := d.FileOn(rundifftest.Modified, rundiff.Run)
	oldLines, _ := rundiff.Blob(src.Dir, f.OldBlob)
	newLines, _ := rundiff.Blob(src.Dir, f.NewBlob)
	full := rundiff.Full(f, oldLines, newLines)
	if full == nil {
		t.Fatal("full layout refused")
	}
	news, olds := 0, 0
	for _, r := range full {
		if r.New > 0 {
			news++
			if newLines[r.New-1] != r.Text {
				t.Errorf("new %d: %q vs %q", r.New, r.Text, newLines[r.New-1])
			}
		}
		if r.Old > 0 {
			olds++
		}
	}
	if news != len(newLines) || olds != len(oldLines) {
		t.Errorf("full covers %d/%d new, %d/%d old", news, len(newLines), olds, len(oldLines))
	}
	// With nothing kept, Select reproduces Git's hunks.
	got := rundiff.Select(full, f.Hunks, nil)
	if len(got) != len(f.Hunks) {
		t.Fatalf("select made %d hunks, git %d", len(got), len(f.Hunks))
	}
	for i := range got {
		if got[i].Header() != f.Hunks[i].Header() {
			t.Errorf("hunk %d: %q, git %q", i, got[i].Header(), f.Hunks[i].Header())
		}
	}
	// A comment far from any change widens the view to show it.
	keep := func(r rundiff.Row) bool { return r.New >= 4 && r.New <= 8 }
	widened := rundiff.Select(full, f.Hunks, keep)
	if len(widened) != len(f.Hunks)+1 || widened[0].NewStart != 4 || widened[0].NewCount != 5 {
		t.Errorf("widened: %v", headers(widened))
	}
	whole := rundiff.Select(full, f.Hunks, func(rundiff.Row) bool { return true })
	if len(whole) != 1 || len(whole[0].Rows) != len(full) {
		t.Errorf("whole file: %v", headers(whole))
	}
}

func headers(hs []rundiff.Hunk) []string {
	var out []string
	for _, h := range hs {
		out = append(out, h.Header())
	}
	return out
}

func rows(kinds string) []rundiff.Row {
	var out []rundiff.Row
	for i, k := range kinds {
		out = append(out, rundiff.Row{Kind: byte(k), Text: string(k) + string(rune('a'+i))})
	}
	return out
}

func TestPairs(t *testing.T) {
	cases := []struct {
		kinds string
		want  []rundiff.Pair
	}{
		{" --++ ", []rundiff.Pair{{0, 0}, {1, 3}, {2, 4}, {5, 5}}},
		{"---+", []rundiff.Pair{{0, 3}, {1, -1}, {2, -1}}},
		{"-+++", []rundiff.Pair{{0, 1}, {-1, 2}, {-1, 3}}},
		{"++", []rundiff.Pair{{-1, 0}, {-1, 1}}},
		{"--", []rundiff.Pair{{0, -1}, {1, -1}}},
		{"-+-+", []rundiff.Pair{{0, 1}, {2, 3}}},
	}
	for _, c := range cases {
		got := rundiff.Pairs(rows(c.kinds))
		if len(got) != len(c.want) {
			t.Errorf("%q: %v, want %v", c.kinds, got, c.want)
			continue
		}
		for i := range got {
			if got[i] != c.want[i] {
				t.Errorf("%q: %v, want %v", c.kinds, got, c.want)
				break
			}
		}
	}
}

func TestMarks(t *testing.T) {
	a, b, ok := rundiff.Marks("return cache.Get(key)", "return store.Get(key)")
	// "cache" and "store" share their final e.
	if !ok || a != (rundiff.Span{7, 11}) || b != (rundiff.Span{7, 11}) {
		t.Errorf("word: %v %v %v", a, b, ok)
	}
	// A multi-byte character at the boundary is not split: é and è share
	// their first UTF-8 byte, and the mark still starts at the rune.
	a, b, ok = rundiff.Marks("café au lait", "cafè au lait")
	if !ok || a != (rundiff.Span{3, 4}) || b != (rundiff.Span{3, 4}) {
		t.Errorf("rune boundary: %v %v %v", a, b, ok)
	}
	// Offsets count UTF-16 units: an emoji before the change is two.
	a, _, ok = rundiff.Marks("😀 x = 1", "😀 x = 2")
	if !ok || a != (rundiff.Span{7, 8}) {
		t.Errorf("utf-16 offsets: %v %v", a, ok)
	}
	if _, _, ok := rundiff.Marks("completely different", "nothing alike here"); ok {
		t.Error("a pair sharing under a third is marked")
	}
	if _, _, ok := rundiff.Marks("same", "same"); ok {
		t.Error("identical lines are marked")
	}
	marks := rundiff.RowMarks([]rundiff.Row{
		{Kind: '-', Text: "x := 1"}, {Kind: '+', Text: "x := 2"}, {Kind: '+', Text: "y := 3"},
	})
	if len(marks) != 2 {
		t.Errorf("an unpaired line is marked: %v", marks)
	}
}

// TestBlobBytesReadsStoredBytesWithinLimit: a blob comes back byte for
// byte, and one over the limit is refused before it is read.
func TestBlobBytesReadsStoredBytesWithinLimit(t *testing.T) {
	src := rundifftest.Repo(t)
	d, err := rundiff.Read(src)
	if err != nil {
		t.Fatal(err)
	}
	f := d.FileOn(rundifftest.Image, rundiff.Run)
	if f == nil || !f.Binary {
		t.Fatalf("logo.png = %+v", f)
	}
	got, err := rundiff.BlobBytes(src.Dir, f.NewBlob, rundiff.MaxImageBytes)
	if err != nil || string(got) != rundifftest.ImageRun {
		t.Fatalf("run side = %q, %v", got, err)
	}
	if _, err := rundiff.BlobBytes(src.Dir, f.OldBlob, 4); !errors.Is(err, rundiff.ErrTooBig) {
		t.Fatalf("over the limit: %v", err)
	}
}

func TestBaseExcerptMatchesFullPatch(t *testing.T) {
	src := rundifftest.Repo(t)
	d, err := rundiff.Read(src)
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range d.Files {
		if !f.Lines() || f.OldPath == "" {
			continue
		}
		old, err := rundiff.Blob(src.Dir, f.OldBlob)
		if err != nil {
			t.Fatal(err)
		}
		next, err := rundiff.Blob(src.Dir, f.NewBlob)
		if err != nil {
			t.Fatal(err)
		}
		for i := range old {
			start, end := i+1, min(i+3, len(old))
			var rows []rundiff.Row
			for n := max(1, start-rundiff.ContextLines); n <= min(len(old), end+rundiff.ContextLines); n++ {
				rows = append(rows, rundiff.Row{Kind: rundiff.Context, Old: n, Text: old[n-1]})
			}
			want := rundiff.Excerpt(f, old, next, rundiff.Base, start, end, 60, 8192)
			got := rundiff.BaseExcerpt(f, rows, start, end, 60, 8192)
			if !reflect.DeepEqual(got, want) {
				t.Fatalf("%s:%d-%d, streamed=%+v full=%+v", f.OldPath, start, end, got, want)
			}
		}
	}
}
