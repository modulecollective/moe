package rundiff

// A run's review, kept past its source tree. A run's commits live only in
// its source tree's object store until they ship, and every route that
// ends a run drops that tree, so the commits the review saw are pinned in
// the project's canonical repository under refs/moe/review/<run>/: one
// ref per head a code comment was made on, named by that head, and the
// run's final branch tip and its base, named final and base. Nothing
// pushes refs/moe/ anywhere and no fetch refspec touches it.

import (
	"errors"
	"fmt"
	"strconv"
	"strings"

	"github.com/modulecollective/moe/internal/git"
)

// Pin names under a run's review refs.
const (
	FinalPin = "final"
	BasePin  = "base"
)

// ReviewRef is the ref a run's pin of name lives at.
func ReviewRef(runID, name string) string {
	return "refs/moe/review/" + runID + "/" + name
}

// ErrNoCanonical reports a source with no canonical repository to pin in.
var ErrNoCanonical = errors.New("rundiff: no canonical repository")

// PinHead pins head, a commit of src's tree, in src's canonical
// repository under the run's review refs, named by the commit itself, so
// a commit later amended or rebased away survives gc and the tree's
// removal. A head already pinned costs one ref read.
func PinHead(src Source, runID, head string) error {
	if src.Canonical == "" {
		return ErrNoCanonical
	}
	ref := ReviewRef(runID, head)
	if got, err := git.ResolveCommit(src.Canonical, ref); err == nil && got == head {
		return nil
	}
	return fetchPins(src.Canonical, src.Dir, head+":"+ref)
}

// PinFinal pins what the run branch in src ends with: its tip as final
// and its merge base with the default branch as base. A branch with
// nothing past its base pins nothing and leaves earlier pins as they are,
// since a branch that has just merged into the default branch reads that
// way too. It reports whether it pinned. A source with no tree or no run
// branch is ErrNoTree or ErrNoBranch, as Ends reports them.
func PinFinal(src Source, runID string) (bool, error) {
	base, head, err := Ends(src)
	if err != nil {
		return false, err
	}
	if base == head {
		return false, nil
	}
	if src.Canonical == "" {
		return false, ErrNoCanonical
	}
	err = fetchPins(src.Canonical, src.Dir,
		"+"+head+":"+ReviewRef(runID, FinalPin), "+"+base+":"+ReviewRef(runID, BasePin))
	return err == nil, err
}

// fetchPins fetches commits from dir's repository into canonical's refs.
func fetchPins(canonical, dir string, specs ...string) error {
	args := append([]string{"fetch", "--quiet", "--no-tags", "--no-write-fetch-head", "--no-recurse-submodules", dir}, specs...)
	if out, err := git.Combined(canonical, args...); err != nil {
		return fmt.Errorf("rundiff: pin in %s: %w (%s)", canonical, err, out)
	}
	return nil
}

// Pins reads a run's final and base pins from canonical; ok is false
// unless both are there.
func Pins(canonical, runID string) (base, final string, ok bool) {
	if canonical == "" {
		return "", "", false
	}
	final, err := git.ResolveCommit(canonical, ReviewRef(runID, FinalPin))
	if err != nil {
		return "", "", false
	}
	base, err = git.ResolveCommit(canonical, ReviewRef(runID, BasePin))
	if err != nil {
		return "", "", false
	}
	return base, final, true
}

// HasCommit reports whether dir's repository holds commit id.
func HasCommit(dir, id string) bool {
	return dir != "" && id != "" && git.Probe(dir, "cat-file", "-e", id+"^{commit}")
}

// Shipped is the range a merged run shipped: Base..Head in the canonical
// repository. Exact is false for the one case with no exact range, where
// Base..Head is the merge's last commit alone.
type Shipped struct {
	Base, Head string
	Exact      bool
}

// ShippedRange finds what a merge shipped from the run's final and base
// pins and the merged commit, all in canonical. A merge that is the
// run's own tip (a fast-forward) shipped base..merged. Otherwise the base
// is found by content: for each k from 1 to the run's commit count past
// merged's first parent, Git merges final into merged~k without a
// working tree, and the largest k whose result is merged's tree is the
// base. A squash matches at k = 1 only, a rebase of n commits at every k
// up to n and a merge commit at its first parent; commit messages,
// parents and the default branch's own advance play no part. A k whose
// commit does not hold the run's base is never a candidate, so a range
// never reaches below the commit the run branched from. When no k
// matches, the merge's result was changed while merging, and the range
// is merged^1..merged, not exact.
func ShippedRange(canonical, merged, final, base string) (Shipped, error) {
	if merged == final {
		return Shipped{Base: base, Head: merged, Exact: true}, nil
	}
	parent, err := git.ResolveCommit(canonical, merged+"^1")
	if err != nil {
		return Shipped{}, fmt.Errorf("rundiff: first parent of %s: %w", merged, err)
	}
	fallback := Shipped{Base: parent, Head: merged}
	mb, err := git.OutputLocal(canonical, "merge-base", final, parent)
	if err != nil {
		return fallback, nil
	}
	out, err := git.OutputLocal(canonical, "rev-list", "--count", strings.TrimSpace(mb)+".."+final)
	if err != nil {
		return Shipped{}, err
	}
	n, _ := strconv.Atoi(strings.TrimSpace(out))
	want, err := git.ResolveCommit(canonical, merged)
	if err != nil {
		return Shipped{}, err
	}
	wantTree, err := git.OutputLocal(canonical, "rev-parse", want+"^{tree}")
	if err != nil {
		return Shipped{}, err
	}
	wantTree = strings.TrimSpace(wantTree)
	best := ""
	for k := 1; k <= n; k++ {
		at, err := git.ResolveCommit(canonical, fmt.Sprintf("%s~%d", merged, k))
		if err != nil {
			break
		}
		// Once merged~k no longer holds the run's base, no older one does.
		if !git.Probe(canonical, "merge-base", "--is-ancestor", base, at) {
			break
		}
		tree, err := git.OutputLocal(canonical, "merge-tree", "--write-tree", "--no-messages", at, final)
		if err != nil {
			continue // a conflicted merge is never the shipped one
		}
		if first, _, _ := strings.Cut(tree, "\n"); strings.TrimSpace(first) == wantTree {
			best = at
		}
	}
	if best == "" {
		return fallback, nil
	}
	return Shipped{Base: best, Head: merged, Exact: true}, nil
}
