package rundiff_test

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/modulecollective/moe/internal/git/gittest"
	"github.com/modulecollective/moe/internal/rundiff"
	"github.com/modulecollective/moe/internal/rundiff/rundifftest"
)

// TestPinsSurviveTheTree: a pinned head and the final and base pins hold
// their commits in the canonical repository after the run branch is
// amended away and the source tree deleted, through gc; pinning a head
// twice makes one ref; a branch with nothing past its base pins nothing
// and keeps earlier pins.
func TestPinsSurviveTheTree(t *testing.T) {
	src := rundifftest.WithCanonical(t, rundifftest.Repo(t))
	base, head, err := rundiff.Ends(src)
	if err != nil {
		t.Fatal(err)
	}
	if rundiff.HasCommit(src.Canonical, head) {
		t.Fatal("the canonical repository holds the run's head before any pin")
	}
	for range 2 {
		if err := rundiff.PinHead(src, "r", head); err != nil {
			t.Fatal(err)
		}
	}
	refs := gittest.Output(t, src.Canonical, "for-each-ref", "--format=%(refname)", "refs/moe/")
	if refs != rundiff.ReviewRef("r", head) {
		t.Fatalf("refs after two pins of one head = %q", refs)
	}
	if ok, err := rundiff.PinFinal(src, "r"); !ok || err != nil {
		t.Fatalf("PinFinal = %v, %v", ok, err)
	}
	gittest.Run(t, src.Dir, "commit", "-q", "--amend", "-m", "amended")
	if err := os.RemoveAll(src.Dir); err != nil {
		t.Fatal(err)
	}
	gittest.Run(t, src.Canonical, "reflog", "expire", "--expire=now", "--all")
	gittest.Run(t, src.Canonical, "gc", "-q", "--prune=now")
	if !rundiff.HasCommit(src.Canonical, head) {
		t.Fatal("the pinned head did not survive gc")
	}
	gotBase, gotFinal, ok := rundiff.Pins(src.Canonical, "r")
	if !ok || gotBase != base || gotFinal != head {
		t.Fatalf("Pins = %s %s %v, want %s %s", gotBase, gotFinal, ok, base, head)
	}
	d, err := rundiff.ReadBetween(src.Canonical, gotBase, gotFinal)
	if err != nil || len(d.Files) == 0 {
		t.Fatalf("read the pinned diff: %v, %d files", err, len(d.Files))
	}

	// A branch inside its default branch: nothing pinned, pins kept.
	merged := rundifftest.WithCanonical(t, rundifftest.Repo(t))
	if _, err := rundiff.PinFinal(merged, "m"); err != nil {
		t.Fatal(err)
	}
	_, before, _ := rundiff.Pins(merged.Canonical, "m")
	gittest.Run(t, merged.Dir, "update-ref", "refs/remotes/origin/main", "refs/heads/"+merged.Branch)
	if ok, err := rundiff.PinFinal(merged, "m"); ok || err != nil {
		t.Fatalf("PinFinal on a merged branch = %v, %v", ok, err)
	}
	if _, after, ok := rundiff.Pins(merged.Canonical, "m"); !ok || after != before {
		t.Fatalf("pins after a no-op PinFinal = %s %v, want %s", after, ok, before)
	}
	if _, err := rundiff.PinFinal(rundiff.Source{Dir: filepath.Join(t.TempDir(), "gone"), Branch: "moe/r", Default: "main"}, "r"); err == nil {
		t.Fatal("PinFinal with no tree did not fail")
	}
	if _, _, ok := rundiff.Pins(merged.Canonical, "nobody"); ok {
		t.Fatal("Pins for a run with none")
	}
}

// shipRepo is a canonical repository whose main advanced after the run
// branch was cut, with the advancing commit touching a file the run also
// changes. It returns the repo, the run's base and tip, and the change
// the run alone makes, per file, as added/removed counts.
func shipRepo(t *testing.T, commits int) (dir, base, final string, own map[string][2]int) {
	t.Helper()
	dir = gittest.Init(t)
	gittest.Run(t, dir, "checkout", "-q", "-B", "main")
	shared := "top\n" + strings.Repeat("middle\n", 10) + "bottom\n"
	gittest.WriteFile(t, filepath.Join(dir, "shared.txt"), shared)
	gittest.WriteFile(t, filepath.Join(dir, "other.txt"), "untouched\n")
	base = gittest.Commit(t, dir, "base")
	gittest.Run(t, dir, "checkout", "-q", "-b", "moe/r")
	for i := range commits {
		if i == 0 {
			gittest.WriteFile(t, filepath.Join(dir, "shared.txt"), "top, by the run\n"+strings.Repeat("middle\n", 10)+"bottom\n")
		}
		gittest.WriteFile(t, filepath.Join(dir, "run.txt"), strings.Repeat("run line\n", i+1))
		gittest.Commit(t, dir, "run "+string(rune('a'+i)))
	}
	final = gittest.HeadSHA(t, dir)
	own = map[string][2]int{"shared.txt": {1, 1}, "run.txt": {commits, 0}}
	gittest.Run(t, dir, "checkout", "-q", "main")
	gittest.WriteFile(t, filepath.Join(dir, "shared.txt"), "top\n"+strings.Repeat("middle\n", 10)+"bottom, advanced\n")
	gittest.WriteFile(t, filepath.Join(dir, "other.txt"), "advanced\n")
	gittest.Commit(t, dir, "advance main")
	return dir, base, final, own
}

// rebaseOnto replays the run's commits onto main as a rebase merge does,
// editing the first subject, and fast-forwards main to the result.
func rebaseOnto(t *testing.T, dir string) string {
	t.Helper()
	gittest.Run(t, dir, "checkout", "-q", "-b", "replay", "moe/r")
	gittest.Run(t, dir, "rebase", "-q", "main")
	first := gittest.Output(t, dir, "rev-list", "--reverse", "main..replay")
	if n := strings.Count(first, "\n") + 1; n > 1 {
		// Edit the oldest replayed commit's subject.
		gittest.Run(t, dir, "checkout", "-q", strings.Fields(first)[0])
		gittest.Run(t, dir, "commit", "-q", "--amend", "-m", "an edited subject")
		edited := gittest.HeadSHA(t, dir)
		gittest.Run(t, dir, "checkout", "-q", "replay")
		gittest.Run(t, dir, "rebase", "-q", "--onto", edited, strings.Fields(first)[0], "replay")
	}
	gittest.Run(t, dir, "checkout", "-q", "main")
	gittest.Run(t, dir, "merge", "-q", "--ff-only", "replay")
	return gittest.HeadSHA(t, dir)
}

// TestShippedRange: each merge shape onto an advanced main yields a range
// whose files and counts are the run's own change and exclude the
// advancing commit; a fast-forward ships base..tip; an altered merge
// result falls back to its last commit, not exact.
func TestShippedRange(t *testing.T) {
	check := func(t *testing.T, dir string, rng rundiff.Shipped, own map[string][2]int) {
		t.Helper()
		if !rng.Exact {
			t.Fatalf("range %+v is not exact", rng)
		}
		d, err := rundiff.ReadBetween(dir, rng.Base, rng.Head)
		if err != nil {
			t.Fatal(err)
		}
		got := map[string][2]int{}
		for _, f := range d.Files {
			got[f.Path()] = [2]int{f.Added, f.Removed}
		}
		if len(got) != len(own) {
			t.Fatalf("files = %v, want %v", got, own)
		}
		for p, n := range own {
			if got[p] != n {
				t.Fatalf("%s = %v, want %v (all %v)", p, got[p], n, got)
			}
		}
	}
	t.Run("fast-forward", func(t *testing.T) {
		dir, base, final, own := shipRepo(t, 3)
		gittest.Run(t, dir, "reset", "-q", "--hard", base) // main never advanced
		gittest.Run(t, dir, "merge", "-q", "--ff-only", "moe/r")
		rng, err := rundiff.ShippedRange(dir, final, final, base)
		if err != nil {
			t.Fatal(err)
		}
		if rng.Base != base || rng.Head != final {
			t.Fatalf("range %+v", rng)
		}
		check(t, dir, rng, own)
	})
	t.Run("merge commit", func(t *testing.T) {
		dir, base, final, own := shipRepo(t, 3)
		gittest.Run(t, dir, "merge", "-q", "--no-ff", "-m", "Merge", "moe/r")
		rng, err := rundiff.ShippedRange(dir, gittest.HeadSHA(t, dir), final, base)
		if err != nil {
			t.Fatal(err)
		}
		check(t, dir, rng, own)
	})
	t.Run("rebase of three, a subject edited", func(t *testing.T) {
		dir, base, final, own := shipRepo(t, 3)
		m := rebaseOnto(t, dir)
		rng, err := rundiff.ShippedRange(dir, m, final, base)
		if err != nil {
			t.Fatal(err)
		}
		if want := gittest.Output(t, dir, "rev-parse", m+"~3"); rng.Base != want {
			t.Fatalf("base = %s, want %s (M~3)", rng.Base, want)
		}
		check(t, dir, rng, own)
	})
	t.Run("squash of three", func(t *testing.T) {
		dir, base, final, own := shipRepo(t, 3)
		gittest.Run(t, dir, "merge", "-q", "--squash", "moe/r")
		m := gittest.Commit(t, dir, "squashed")
		rng, err := rundiff.ShippedRange(dir, m, final, base)
		if err != nil {
			t.Fatal(err)
		}
		check(t, dir, rng, own)
	})
	t.Run("single commit rebased", func(t *testing.T) {
		dir, base, final, own := shipRepo(t, 1)
		m := rebaseOnto(t, dir)
		rng, err := rundiff.ShippedRange(dir, m, final, base)
		if err != nil {
			t.Fatal(err)
		}
		check(t, dir, rng, own)
	})
	t.Run("squash with no advance", func(t *testing.T) {
		dir, base, final, own := shipRepo(t, 3)
		gittest.Run(t, dir, "reset", "-q", "--hard", base)
		gittest.Run(t, dir, "merge", "-q", "--squash", "moe/r")
		m := gittest.Commit(t, dir, "squashed")
		rng, err := rundiff.ShippedRange(dir, m, final, base)
		if err != nil {
			t.Fatal(err)
		}
		if rng.Base != base {
			t.Fatalf("base = %s, want the run's base %s", rng.Base, base)
		}
		check(t, dir, rng, own)
	})
	t.Run("altered merge", func(t *testing.T) {
		dir, base, final, _ := shipRepo(t, 3)
		gittest.Run(t, dir, "merge", "-q", "--squash", "moe/r")
		gittest.WriteFile(t, filepath.Join(dir, "extra.txt"), "slipped in while merging\n")
		m := gittest.Commit(t, dir, "squashed, with more")
		rng, err := rundiff.ShippedRange(dir, m, final, base)
		if err != nil {
			t.Fatal(err)
		}
		if rng.Exact || rng.Head != m || rng.Base != gittest.Output(t, dir, "rev-parse", m+"^1") {
			t.Fatalf("altered merge range = %+v", rng)
		}
		d, _ := rundiff.ReadBetween(dir, rng.Base, rng.Head)
		var paths []string
		for _, f := range d.Files {
			paths = append(paths, f.Path())
		}
		if !slices.Contains(paths, "extra.txt") {
			t.Fatalf("fallback range files = %v", paths)
		}
	})
}

// TestExcerptKeepsRowsNearTheComment: an excerpt holds three rows either
// side of the lines; past the row bound it keeps the rows nearest the
// first line; a line the side does not have is nil.
func TestExcerptKeepsRowsNearTheComment(t *testing.T) {
	src := rundifftest.Repo(t)
	d, err := rundiff.Read(src)
	if err != nil {
		t.Fatal(err)
	}
	f := d.FileOn(rundifftest.Modified, rundiff.Run)
	oldLines, _ := rundiff.Blob(src.Dir, f.OldBlob)
	newLines, _ := rundiff.Blob(src.Dir, f.NewBlob)
	h := rundiff.Excerpt(f, oldLines, newLines, rundiff.Run, 20, 20, 60, 8<<10)
	if h == nil || len(h.Rows) != 8 { // 3 above, the removed 20, the added 20, 3 below
		t.Fatalf("excerpt = %+v", h)
	}
	if h.Rows[0].New != 17 || h.Rows[len(h.Rows)-1].New != 23 || !strings.HasPrefix(h.Header(), "@@ -17,7 +17,7 @@") {
		t.Fatalf("excerpt bounds %s: %+v", h.Header(), h.Rows)
	}
	small := rundiff.Excerpt(f, oldLines, newLines, rundiff.Run, 10, 12, 3, 8<<10)
	if small == nil || len(small.Rows) != 3 || small.Rows[0].New != 10 {
		t.Fatalf("row-capped excerpt = %+v", small)
	}
	tiny := rundiff.Excerpt(f, oldLines, newLines, rundiff.Run, 10, 12, 60, 1)
	if tiny == nil || len(tiny.Rows) != 1 || tiny.Rows[0].New != 10 {
		t.Fatalf("byte-capped excerpt = %+v", tiny)
	}
	if rundiff.Excerpt(f, oldLines, newLines, rundiff.Base, 500, 500, 60, 8<<10) != nil {
		t.Fatal("an excerpt of a line the side does not have")
	}
}
