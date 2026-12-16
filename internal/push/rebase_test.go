package push

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/modulecollective/moe/internal/git"
	"github.com/modulecollective/moe/internal/git/gittest"
)

// rebaseFixture is a bare origin, a clone on moe/run and a second clone
// that advances origin's main independently.
type rebaseFixture struct {
	t                    *testing.T
	origin, clone, work  string
	branch, defaultAtCut string
}

func newRebaseFixture(t *testing.T) *rebaseFixture {
	t.Helper()
	gittest.SetupEnv(t)
	origin := gittest.InitBare(t)
	seed := t.TempDir()
	gittest.InitAt(t, seed)
	gittest.WriteAndCommit(t, seed, "README.md", "seed\n", "seed")
	gittest.Run(t, seed, "remote", "add", "origin", origin)
	gittest.Run(t, seed, "push", "origin", "main")

	clone := t.TempDir()
	gittest.Run(t, "", "clone", "-q", "-b", "main", origin, clone)
	gittest.Run(t, clone, "checkout", "-q", "-b", "moe/run")
	work := t.TempDir()
	gittest.Run(t, "", "clone", "-q", "-b", "main", origin, work)
	return &rebaseFixture{t: t, origin: origin, clone: clone, work: work, branch: "moe/run",
		defaultAtCut: gittest.HeadSHA(t, seed)}
}

// advanceDefault commits on origin's main from the second clone.
func (f *rebaseFixture) advanceDefault(path, content, msg string) string {
	f.t.Helper()
	gittest.Run(f.t, f.work, "pull", "-q", "--ff-only", "origin", "main")
	sha := gittest.WriteAndCommit(f.t, f.work, path, content, msg)
	gittest.Run(f.t, f.work, "push", "-q", "origin", "main")
	return sha
}

func (f *rebaseFixture) commit(path, content, msg string) string {
	f.t.Helper()
	return gittest.WriteAndCommit(f.t, f.clone, path, content, msg)
}

// mergeDefault merges the current origin/main into the run branch.
func (f *rebaseFixture) mergeDefault() string {
	f.t.Helper()
	gittest.Run(f.t, f.clone, "fetch", "-q", "origin", "main")
	gittest.Run(f.t, f.clone, "merge", "-q", "--no-ff", "--no-edit", "origin/main")
	return f.tip()
}

func (f *rebaseFixture) tip() string {
	f.t.Helper()
	return gittest.Output(f.t, f.clone, "rev-parse", "refs/heads/"+f.branch)
}

func (f *rebaseFixture) originMain() string {
	f.t.Helper()
	return gittest.Output(f.t, f.origin, "rev-parse", "main")
}

func (f *rebaseFixture) ensure() (string, error) {
	f.t.Helper()
	var out bytes.Buffer
	err := (RemoteGit{}).EnsureRebasedOntoDefault(f.clone, f.branch, "main", &out)
	return out.String(), err
}

// buriedMerge is the incident's shape: a topic commit, a merge of an
// independently advanced default, then one more topic commit.
func (f *rebaseFixture) buriedMerge() (tip, merged string) {
	f.t.Helper()
	f.commit("feature.txt", "feature\n", "add feature")
	f.advanceDefault("other.txt", "other\n", "default advance")
	f.mergeDefault()
	f.commit("feature2.txt", "feature two\n", "add feature two")
	return f.tip(), f.originMain()
}

// requireLinearAbove checks the attached, clean run branch descends from
// base with no merges in base..tip, and returns base..tip's subjects.
func (f *rebaseFixture) requireLinearAbove(base string) []string {
	f.t.Helper()
	f.requireAttachedClean(f.tip())
	tip := f.tip()
	if !git.Probe(f.clone, "merge-base", "--is-ancestor", base, tip) {
		f.t.Fatalf("%s does not descend from %s", tip, base)
	}
	if merges := gittest.Output(f.t, f.clone, "rev-list", "--merges", base+".."+tip); merges != "" {
		f.t.Fatalf("merges above %s: %s", base, merges)
	}
	return strings.Split(gittest.Output(f.t, f.clone, "log", "--format=%s", base+".."+tip), "\n")
}

// requireAttachedClean checks HEAD is attached to the run branch at
// want, with a clean index and no rebase state.
func (f *rebaseFixture) requireAttachedClean(want string) {
	f.t.Helper()
	if got := gittest.Output(f.t, f.clone, "symbolic-ref", "HEAD"); got != "refs/heads/"+f.branch {
		f.t.Fatalf("HEAD = %s, want refs/heads/%s", got, f.branch)
	}
	if got := f.tip(); got != want {
		f.t.Fatalf("%s = %s, want %s", f.branch, got, want)
	}
	if st := gittest.Output(f.t, f.clone, "status", "--porcelain"); st != "" {
		f.t.Fatalf("checkout not clean:\n%s", st)
	}
	if paused, err := git.RebaseInProgress(f.clone); err != nil || paused {
		f.t.Fatalf("rebase in progress = %v (%v)", paused, err)
	}
}

func (f *rebaseFixture) tree(rev string) string {
	f.t.Helper()
	return gittest.Output(f.t, f.clone, "rev-parse", rev+"^{tree}")
}

// TestEnsureRebasedKeepsLinearTip: a linear branch that contains the
// fetched default keeps its exact SHA, including when the default's own
// history has a merge.
func TestEnsureRebasedKeepsLinearTip(t *testing.T) {
	f := newRebaseFixture(t)
	gittest.Run(t, f.work, "checkout", "-q", "-b", "side")
	gittest.WriteAndCommit(t, f.work, "side.txt", "side\n", "side work")
	gittest.Run(t, f.work, "checkout", "-q", "main")
	gittest.WriteAndCommit(t, f.work, "main.txt", "main\n", "main work")
	gittest.Run(t, f.work, "merge", "-q", "--no-ff", "--no-edit", "side")
	gittest.Run(t, f.work, "push", "-q", "origin", "main")
	gittest.Run(t, f.clone, "fetch", "-q", "origin", "main")
	gittest.Run(t, f.clone, "reset", "-q", "--hard", "origin/main")
	f.commit("feature.txt", "feature\n", "add feature")
	before := f.tip()

	out, err := f.ensure()
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(out, "rebasing") || strings.Contains(out, "replaying") {
		t.Fatalf("linear tip was rewritten:\n%s", out)
	}
	f.requireAttachedClean(before)
}

// TestEnsureRebasedReplaysBuriedMerge reproduces the incident: a merge of
// default buried under a later topic commit is replayed without it, with
// an unchanged default and after default advanced again.
func TestEnsureRebasedReplaysBuriedMerge(t *testing.T) {
	for _, advanced := range []bool{false, true} {
		name := "default-unchanged"
		if advanced {
			name = "default-advanced-again"
		}
		t.Run(name, func(t *testing.T) {
			f := newRebaseFixture(t)
			original, base := f.buriedMerge()
			if advanced {
				base = f.advanceDefault("third.txt", "third\n", "default advances again")
			}
			wantTree := f.tree(original)
			if advanced {
				gittest.Run(t, f.clone, "fetch", "-q", "origin", "main")
				wantTree = strings.SplitN(gittest.Output(t, f.clone, "merge-tree", "--write-tree", base, original), "\n", 2)[0]
			}

			out, err := f.ensure()
			if err != nil {
				t.Fatalf("%v\n%s", err, out)
			}
			if !strings.Contains(out, "replaying it without them") {
				t.Fatalf("no replay line:\n%s", out)
			}
			subjects := f.requireLinearAbove(base)
			if !slices.Equal(subjects, []string{"add feature two", "add feature"}) {
				t.Fatalf("replayed subjects = %q", subjects)
			}
			if got := f.tree(f.tip()); got != wantTree {
				t.Fatalf("tree = %s, want %s", got, wantTree)
			}
			if f.tip() == original {
				t.Fatal("tip was not rewritten")
			}
			t.Logf("%s -> %s above %s, tree %s", original, f.tip(), base, wantTree)
		})
	}
}

// TestEnsureRebasedReplaysSideMerge: a merge of a side branch counts too.
func TestEnsureRebasedReplaysSideMerge(t *testing.T) {
	f := newRebaseFixture(t)
	f.commit("feature.txt", "feature\n", "add feature")
	gittest.Run(t, f.clone, "checkout", "-q", "-b", "side", f.defaultAtCut)
	f.commit("side.txt", "side\n", "side work")
	gittest.Run(t, f.clone, "checkout", "-q", f.branch)
	gittest.Run(t, f.clone, "merge", "-q", "--no-ff", "--no-edit", "side")
	f.commit("feature2.txt", "two\n", "add feature two")
	original := f.tip()

	if out, err := f.ensure(); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	subjects := f.requireLinearAbove(f.originMain())
	slices.Sort(subjects)
	if !slices.Equal(subjects, []string{"add feature", "add feature two", "side work"}) {
		t.Fatalf("replayed subjects = %q", subjects)
	}
	if f.tree(f.tip()) != f.tree(original) {
		t.Fatal("side-merge replay changed the tree")
	}
}

// TestEnsureRebasedIgnoresRebaseConfig: rebase.rebaseMerges cannot keep
// the merge and rebase.updateRefs cannot move a sibling branch, on the
// replay path and the linear rebase path.
func TestEnsureRebasedIgnoresRebaseConfig(t *testing.T) {
	for _, shape := range []string{"buried-merge", "linear-behind"} {
		t.Run(shape, func(t *testing.T) {
			f := newRebaseFixture(t)
			gittest.Run(t, f.clone, "config", "rebase.rebaseMerges", "true")
			gittest.Run(t, f.clone, "config", "rebase.updateRefs", "true")
			first := f.commit("feature.txt", "feature\n", "add feature")
			gittest.Run(t, f.clone, "branch", "sibling", first)
			var base string
			if shape == "buried-merge" {
				_, base = f.buriedMerge2()
			} else {
				f.commit("feature2.txt", "two\n", "add feature two")
				base = f.advanceDefault("other.txt", "other\n", "default advance")
			}
			if out, err := f.ensure(); err != nil {
				t.Fatalf("%v\n%s", err, out)
			}
			f.requireLinearAbove(base)
			if got := gittest.Output(t, f.clone, "rev-parse", "refs/heads/sibling"); got != first {
				t.Fatalf("sibling moved from %s to %s", first, got)
			}
		})
	}
}

// buriedMerge2 is buriedMerge after the first topic commit already exists.
func (f *rebaseFixture) buriedMerge2() (tip, merged string) {
	f.t.Helper()
	f.advanceDefault("other.txt", "other\n", "default advance")
	f.mergeDefault()
	f.commit("feature2.txt", "feature two\n", "add feature two")
	return f.tip(), f.originMain()
}

// TestEnsureRebasedConflictRestoresOriginalBranch recreates a same-file
// conflict the merge already resolved. The replay conflicts again; the
// branch comes back attached and clean at its original tip, and a rebase
// resolution then passes unchanged.
func TestEnsureRebasedConflictRestoresOriginalBranch(t *testing.T) {
	f := newRebaseFixture(t)
	f.commit("feature.txt", "topic\n", "topic feature")
	base := f.advanceDefault("feature.txt", "default\n", "default feature")
	gittest.Run(t, f.clone, "fetch", "-q", "origin", "main")
	gittest.RunFails(t, f.clone, "merge", "--no-edit", "origin/main")
	gittest.WriteFile(t, filepath.Join(f.clone, "feature.txt"), "resolved\n")
	gittest.Run(t, f.clone, "add", "feature.txt")
	gittest.Run(t, f.clone, "commit", "-q", "--no-edit")
	f.commit("later.txt", "later\n", "later topic work")
	original := f.tip()

	out, err := f.ensure()
	conflict, ok := errors.AsType[*RebaseConflictError](err)
	if !ok {
		t.Fatalf("want *RebaseConflictError, got %T %v\n%s", err, err, out)
	}
	if !slices.Contains(conflict.Conflicts, "feature.txt") || conflict.OriginalTip != original || conflict.DefaultTip != base {
		t.Fatalf("conflict = %+v, want feature.txt, tip %s, default %s", conflict, original, base)
	}
	f.requireAttachedClean(original)

	// Recovery: resolve on rebase, then push checks again.
	gittest.RunFails(t, f.clone, "rebase", "--no-rebase-merges", "origin/main")
	gittest.WriteFile(t, filepath.Join(f.clone, "feature.txt"), "resolved\n")
	gittest.Run(t, f.clone, "add", "feature.txt")
	gittest.RunWithEnv(t, f.clone, []string{"GIT_EDITOR=true"}, "rebase", "--continue")
	resolved := f.tip()
	if out, err := f.ensure(); err != nil {
		t.Fatalf("resolved branch refused: %v\n%s", err, out)
	}
	f.requireAttachedClean(resolved)
	f.requireLinearAbove(base)
	if f.tree(resolved) != f.tree(original) {
		t.Fatal("resolution lost the merge's tree")
	}
}

// TestEnsureRebasedRefusesReplayThatLosesMergeEdit: a file added only in
// the merge vanishes from a clean replay. Each shape defers with the
// original tip restored, and a retry checks again.
func TestEnsureRebasedRefusesReplayThatLosesMergeEdit(t *testing.T) {
	for _, tc := range []struct{ name, advancePath, want string }{
		{"default-unchanged", "", "differs from the original tip's tree"},
		{"default-advanced-unrelated", "third.txt", "differs from the merge of the default and original tips"},
		{"default-advanced-same-path", "evil.txt", "do not merge cleanly"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newRebaseFixture(t)
			f.commit("feature.txt", "feature\n", "add feature")
			base := f.advanceDefault("other.txt", "other\n", "default advance")
			gittest.Run(t, f.clone, "fetch", "-q", "origin", "main")
			gittest.Run(t, f.clone, "merge", "-q", "--no-ff", "--no-commit", "origin/main")
			gittest.WriteFile(t, filepath.Join(f.clone, "evil.txt"), "only in the merge\n")
			gittest.Run(t, f.clone, "add", "evil.txt")
			gittest.Run(t, f.clone, "commit", "-q", "--no-edit")
			f.commit("feature2.txt", "two\n", "add feature two")
			original := f.tip()
			if tc.advancePath != "" {
				base = f.advanceDefault(tc.advancePath, "different bytes\n", "default advances again")
			}

			for attempt := 1; attempt <= 2; attempt++ {
				out, err := f.ensure()
				replay, ok := errors.AsType[*LinearReplayError](err)
				if !ok {
					t.Fatalf("attempt %d: want *LinearReplayError, got %T %v\n%s", attempt, err, err, out)
				}
				if !strings.Contains(replay.Check, tc.want) || replay.OriginalTip != original ||
					replay.DefaultTip != base || replay.Candidate == "" || replay.Candidate == original {
					t.Fatalf("attempt %d: replay error = %+v", attempt, replay)
				}
				f.requireAttachedClean(original)
				if _, err := os.Stat(filepath.Join(f.clone, "evil.txt")); err != nil {
					t.Fatalf("merge-only file missing after restore: %v", err)
				}
				t.Logf("attempt %d: %v", attempt, err)
			}
		})
	}
}

// TestEnsureRebasedRefusesEmptyReplay: the topic's only commit carries
// the same patch as a distinct default commit, so the replay keeps
// nothing and would publish the default itself.
func TestEnsureRebasedRefusesEmptyReplay(t *testing.T) {
	f := newRebaseFixture(t)
	f.commit("feature.txt", "same\n", "topic adds feature")
	base := f.advanceDefault("feature.txt", "same\n", "default adds the same feature")
	original := f.mergeDefault()

	out, err := f.ensure()
	replay, ok := errors.AsType[*LinearReplayError](err)
	if !ok {
		t.Fatalf("want *LinearReplayError, got %T %v\n%s", err, err, out)
	}
	if !strings.Contains(replay.Check, "no commits above the default tip") || replay.Candidate != base {
		t.Fatalf("replay error = %+v", replay)
	}
	f.requireAttachedClean(original)
}

// TestEnsureRebasedStopsOnUnreadableHistory: a history probe that fails
// stops with Git's diagnostic and touches nothing.
func TestEnsureRebasedStopsOnUnreadableHistory(t *testing.T) {
	f := newRebaseFixture(t)
	original, _ := f.buriedMerge()
	merge := gittest.Output(t, f.clone, "rev-parse", original+"^")
	if err := os.Remove(filepath.Join(f.clone, ".git", "objects", merge[:2], merge[2:])); err != nil {
		t.Fatal(err)
	}
	out, err := f.ensure()
	if err == nil {
		t.Fatalf("missing merge object passed:\n%s", out)
	}
	if _, ok := errors.AsType[*RebaseConflictError](err); ok {
		t.Fatalf("history failure read as a conflict: %v", err)
	}
	if _, ok := errors.AsType[*LinearReplayError](err); ok {
		t.Fatalf("history failure read as a replay check: %v", err)
	}
	if strings.Contains(out, "replaying") || strings.Contains(out, "rebasing") {
		t.Fatalf("rebase started after a failed probe:\n%s", out)
	}
	if got := gittest.Output(t, f.clone, "symbolic-ref", "HEAD"); got != "refs/heads/"+f.branch || f.tip() != original {
		t.Fatalf("refs moved: HEAD %s, branch %s", got, f.tip())
	}
	t.Logf("stopped: %v", err)
}

// installPostRewrite runs script in the clone's post-rewrite hook, which
// Git runs after the replay finished and before promotion.
func (f *rebaseFixture) installPostRewrite(script string) {
	f.t.Helper()
	hook := filepath.Join(f.clone, ".git", "hooks", "post-rewrite")
	if err := os.MkdirAll(filepath.Dir(hook), 0o755); err != nil {
		f.t.Fatal(err)
	}
	if err := os.WriteFile(hook, []byte("#!/bin/sh\n"+script+"\n"), 0o755); err != nil {
		f.t.Fatal(err)
	}
}

// TestEnsureRebasedStopsOnFailedPromotion: a locked run branch refuses
// the ref update; the original branch is reattached and the stop names
// the candidate.
func TestEnsureRebasedStopsOnFailedPromotion(t *testing.T) {
	f := newRebaseFixture(t)
	original, _ := f.buriedMerge()
	lock := filepath.Join(f.clone, ".git", "refs", "heads", "moe", "run.lock")
	f.installPostRewrite(": > " + lock)
	t.Cleanup(func() { _ = os.Remove(lock) })

	out, err := f.ensure()
	if err == nil || !strings.Contains(err.Error(), "promote the replay") || !strings.Contains(err.Error(), "candidate ") {
		t.Fatalf("want a promotion stop, got %v\n%s", err, out)
	}
	if _, ok := errors.AsType[*LinearReplayError](err); ok {
		t.Fatalf("promotion failure read as a replay check: %v", err)
	}
	f.requireAttachedClean(original)
	t.Logf("stopped: %v", err)
}

// TestEnsureRebasedStopsOnFailedReattach: a locked HEAD refuses the
// reattachment after promotion. The stop is loud and names the commits.
func TestEnsureRebasedStopsOnFailedReattach(t *testing.T) {
	f := newRebaseFixture(t)
	original, _ := f.buriedMerge()
	lock := filepath.Join(f.clone, ".git", "HEAD.lock")
	f.installPostRewrite(": > " + lock)
	t.Cleanup(func() { _ = os.Remove(lock) })

	out, err := f.ensure()
	if err == nil || !strings.Contains(err.Error(), "reattach HEAD") || !strings.Contains(err.Error(), original) {
		t.Fatalf("want a reattach stop naming %s, got %v\n%s", original, err, out)
	}
	if _, ok := errors.AsType[*RebaseConflictError](err); ok {
		t.Fatalf("reattach failure read as a conflict: %v", err)
	}
	t.Logf("stopped: %v", err)
}

// TestEnsureRebasedRefusesDetachedOrWrongBranch: the gate needs HEAD on
// the run branch, and a refusal leaves both refs where they were.
func TestEnsureRebasedRefusesDetachedOrWrongBranch(t *testing.T) {
	for _, start := range []string{"detached", "other-branch"} {
		t.Run(start, func(t *testing.T) {
			f := newRebaseFixture(t)
			original, base := f.buriedMerge()
			if start == "detached" {
				gittest.Run(t, f.clone, "checkout", "-q", "--detach")
			} else {
				gittest.Run(t, f.clone, "checkout", "-q", "-b", "other")
			}
			head := gittest.HeadSHA(t, f.clone)
			out, err := f.ensure()
			if err == nil || !strings.Contains(err.Error(), "must have moe/run checked out") {
				t.Fatalf("want a checkout refusal, got %v\n%s", err, out)
			}
			if f.tip() != original || gittest.HeadSHA(t, f.clone) != head ||
				gittest.Output(t, f.clone, "rev-parse", "refs/remotes/origin/main") != base {
				t.Fatal("refusal moved a ref")
			}
		})
	}
}
