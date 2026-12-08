// Package rundifftest builds a scratch source tree whose run branch
// changes one file of every kind the Diff page and the code-comment
// writer handle.
package rundifftest

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/modulecollective/moe/internal/git/gittest"
	"github.com/modulecollective/moe/internal/rundiff"
)

// Branch is the run branch Repo builds.
const Branch = "moe/r"

// Paths in the fixture.
const (
	Modified    = "mod.go"
	Added       = `new "quoted" ü.txt`
	Deleted     = "gone.txt"
	RenamedFrom = "old name.txt"
	RenamedTo   = "new name.txt"
	MovedFrom   = "same.txt"
	MovedTo     = "moved/same.txt"
	ModeOnly    = "script.sh"
	NoEOL       = "noeol.txt"
	Binary      = "bin.dat"
	Image       = "logo.png"
	Submodule   = "sub"
	// Turned is a regular file on main and a symlink to TurnedTarget on
	// the run branch: a type change. It sorts last, so the other files
	// keep their places.
	Turned       = "turned"
	TurnedTarget = Modified
)

// ImageBase and ImageRun are logo.png's two sides: a PNG signature and a
// byte that differs, enough for Git to call it binary.
const (
	ImageBase = "\x89PNG\r\n\x1a\n\x00base"
	ImageRun  = "\x89PNG\r\n\x1a\n\x00run"
)

// ModLines is mod.go on the base side: 40 numbered lines inside a func.
func ModLines() []string {
	lines := []string{"package mod", "", "func Mod() {"}
	for i := 4; i <= 39; i++ {
		lines = append(lines, fmt.Sprintf("\t_ = %d // line %d", i, i))
	}
	return append(lines, "}")
}

// RunModLines is mod.go on the run side: line 20 rewritten, two lines
// added after 30, line 35 removed.
func RunModLines() []string {
	base := ModLines()
	var out []string
	for i, l := range base {
		n := i + 1
		switch n {
		case 20:
			out = append(out, "\t_ = 20 // line twenty, rewritten")
			continue
		case 35:
			continue
		}
		out = append(out, l)
		if n == 30 {
			out = append(out, "\t_ = \"a\" // added one", "\t_ = \"b\" // added two")
		}
	}
	return out
}

func text(lines []string) string { return strings.Join(lines, "\n") + "\n" }

// Repo builds the fixture and returns its source: main holds the base
// files, origin/main points at it, and the run branch carries two
// commits of changes and is checked out with a clean tree.
func Repo(t *testing.T) rundiff.Source {
	t.Helper()
	dir := gittest.Init(t)
	gittest.Run(t, dir, "checkout", "-q", "-B", "main")
	gittest.WriteFile(t, filepath.Join(dir, Modified), text(ModLines()))
	gittest.WriteFile(t, filepath.Join(dir, Deleted), "one\ntwo\n")
	gittest.WriteFile(t, filepath.Join(dir, RenamedFrom), "alpha\nbeta\ngamma\ndelta\nepsilon\nzeta\neta\ntheta\n")
	gittest.WriteFile(t, filepath.Join(dir, MovedFrom), "unchanged content\nkept as is\n")
	gittest.WriteFile(t, filepath.Join(dir, ModeOnly), "#!/bin/sh\necho hi\n")
	gittest.WriteFile(t, filepath.Join(dir, NoEOL), "first\nlast without newline")
	gittest.WriteFile(t, filepath.Join(dir, Binary), "\x00\x01\x02binary")
	gittest.WriteFile(t, filepath.Join(dir, Image), ImageBase)
	gittest.WriteFile(t, filepath.Join(dir, Turned), "a regular file\nfor now\n")
	gittest.Commit(t, dir, "base")
	sub := gittest.HeadSHA(t, dir)
	gittest.Run(t, dir, "update-index", "--add", "--cacheinfo", "160000,"+sub+","+Submodule)
	// An empty directory is an unpopulated submodule, so `add -A` keeps
	// the pointer.
	if err := os.Mkdir(filepath.Join(dir, Submodule), 0o755); err != nil {
		t.Fatal(err)
	}
	gittest.Run(t, dir, "commit", "-q", "-m", "submodule")
	gittest.Run(t, dir, "update-ref", "refs/remotes/origin/main", "HEAD")

	gittest.Run(t, dir, "checkout", "-q", "-b", Branch)
	gittest.WriteFile(t, filepath.Join(dir, Modified), text(RunModLines()))
	gittest.WriteFile(t, filepath.Join(dir, Added), "brand new\nfile\n")
	gittest.Run(t, dir, "rm", "-q", Deleted)
	gittest.Commit(t, dir, "run: one")

	gittest.Run(t, dir, "mv", RenamedFrom, RenamedTo)
	gittest.WriteFile(t, filepath.Join(dir, RenamedTo), "alpha\nbeta\ngamma\nDELTA\nepsilon\nzeta\neta\ntheta\n")
	if err := os.MkdirAll(filepath.Join(dir, filepath.Dir(MovedTo)), 0o755); err != nil {
		t.Fatal(err)
	}
	gittest.Run(t, dir, "mv", MovedFrom, MovedTo)
	if err := os.Chmod(filepath.Join(dir, ModeOnly), 0o755); err != nil {
		t.Fatal(err)
	}
	gittest.WriteFile(t, filepath.Join(dir, NoEOL), "first\nlast, still without newline")
	gittest.WriteFile(t, filepath.Join(dir, Binary), "\x00\x01\x03binary")
	gittest.WriteFile(t, filepath.Join(dir, Image), ImageRun)
	if err := os.Remove(filepath.Join(dir, Turned)); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(TurnedTarget, filepath.Join(dir, Turned)); err != nil {
		t.Fatal(err)
	}
	gittest.Run(t, dir, "update-index", "--cacheinfo", "160000,"+gittest.HeadSHA(t, dir)+","+Submodule)
	gittest.Commit(t, dir, "run: two")
	return rundiff.Source{Dir: dir, Branch: Branch, Default: "main"}
}

// WithCanonical gives src a canonical repository of its own, as
// projects/<p>/src is to a run's clone: it holds the default branch and
// none of the run branch's objects, so a pin is what brings them there.
func WithCanonical(t *testing.T, src rundiff.Source) rundiff.Source {
	t.Helper()
	canon := gittest.Init(t)
	gittest.Run(t, canon, "fetch", "-q", "--update-head-ok", "--no-tags", src.Dir, "refs/heads/"+src.Default+":refs/heads/"+src.Default)
	src.Canonical = canon
	return src
}
