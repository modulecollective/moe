package cli

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/modulecollective/moe/internal/activity"
	"github.com/modulecollective/moe/internal/git"
	"github.com/modulecollective/moe/internal/git/gittest"
	"github.com/modulecollective/moe/internal/project"
	"github.com/modulecollective/moe/internal/push"
	"github.com/modulecollective/moe/internal/run"
	"github.com/modulecollective/moe/internal/rundiff"
	"github.com/modulecollective/moe/internal/sandbox"
	"github.com/modulecollective/moe/internal/trailers/trailerstest"
)

// pushFixture wires together the moving pieces runPush expects:
// a registered project pointing at a bare origin, a seeded run in
// StatusInProgress, a sandbox clone on moe/<run> with one commit
// ahead of the default branch, and both build canvases on disk.
type pushFixture struct {
	t         *testing.T
	root      string
	origin    string
	projectID string
	runID     string
	branch    string
	clonePath string
	tipSHA    string
}

func newPushFixture(t *testing.T) *pushFixture {
	t.Helper()
	f := newPushFixtureWithRealSynthesis(t)
	stubSynthesisWritesCanvas(t, f.root, f.projectID, f.runID, "# Push\n\n## PR body\n\nSynthesized body for review.\n\n## Ship readiness\n\nGreen.\n\n## Conflicts surfaced\n\n")
	return f
}

func newPushFixtureWithRealSynthesis(t *testing.T) *pushFixture {
	t.Helper()
	// Push's merge path now pops $EDITOR on followups.md before
	// harvest (matching close — both are operator-initiated termination
	// decisions). Stub it to a no-op binary so the harvest pre-flight
	// succeeds without dropping the test into vi. Tests that explicitly
	// exercise the no-editor failure can override with noEditor(t).
	stubEditor(t)
	root := newTestBureaucracy(t)
	markBureaucracy(t, root)
	projectID := "tele"
	runID := "fix-it"

	// Bare "remote" with one seed commit on main — the push/merge
	// flow FF-pushes on top of this.
	origin := filepath.Join(t.TempDir(), projectID+".git")
	gittest.Run(t, "", "init", "--bare", "-b", "main", origin)
	seed := t.TempDir()
	gittest.Run(t, "", "init", "-b", "main", seed)
	gittest.WriteFile(t, filepath.Join(seed, "README.md"), "seed\n")
	gittest.Run(t, seed, "add", "README.md")
	gittest.Run(t, seed, "commit", "-m", "seed")
	gittest.Run(t, seed, "remote", "add", "origin", origin)
	gittest.Run(t, seed, "push", "origin", "main")

	// Register as submodule so project.Load / sandbox.EnsureRetained find it.
	subPath := filepath.Join("projects", projectID, "src")
	gittest.Run(t, root, "-c", "protocol.file.allow=always",
		"submodule", "add", "-b", "main", origin, subPath)

	// Seed the run first — seedRun writes a minimal project.json, so
	// we overwrite it afterwards with the fields push/project.Load need.
	trailerstest.SeedRun(t, root, projectID, runID, "sdlc", run.StatusInProgress)
	// `"ship":"merge"` is explicit, not incidental: the project default
	// is pr, and most tests below exercise the merge path against a
	// non-GitHub origin. Saying it once here beats repeating `--merge` at
	// every call site — and the route-selection matrix
	// (TestPushRouteSelection) overwrites this field per case, so the
	// default is still pinned.
	gittest.WriteFile(t, filepath.Join(root, "projects", projectID, "project.json"),
		`{"id":"`+projectID+`","ship":"merge","submodule":"`+subPath+`","remote":"`+origin+`","default_branch":"main"}`+"\n")
	// bureaucracy.conf rides along here: markBureaucracy only writes the
	// marker, and run.New refuses a dirty tree — so any test that chains
	// push into a run-opening path (runopen.Open, pulseMinter.mint)
	// would fail on the stray marker instead of on the behaviour it tests.
	gittest.Run(t, root, "add", "bureaucracy.conf", ".gitmodules", subPath,
		filepath.Join("projects", projectID, "project.json"))
	gittest.Run(t, root, "commit", "-m", "Register project "+projectID)
	for _, name := range []string{"code.md", "test.md"} {
		gittest.WriteFile(t, filepath.Join(root, run.ContentFilePath(projectID, runID, "build", name)), "# build "+name+"\n")
	}
	gittest.Run(t, root, "add", filepath.Join("projects", projectID, "runs", runID, "documents", "build"))
	gittest.Run(t, root, "commit", "-m", "work: update build\n\nMoE-Run: "+runID+"\nMoE-Document: build\n")

	// Bring the sandbox up — mirrors what `moe sdlc build` does.
	clonePath, err := sandbox.EnsureRetained(root, projectID, runID)
	if err != nil {
		t.Fatal(err)
	}
	enrollTestClone(t, root, projectID, runID)
	branch := branchPrefix + runID
	if err := sandbox.CheckoutBranch(clonePath, branch); err != nil {
		t.Fatal(err)
	}
	// Put a single commit on moe/<run> so checkBranchHasCommits
	// passes and FF-merge has something to ship.
	gittest.WriteFile(t, filepath.Join(clonePath, "feature.txt"), "hello\n")
	gittest.Run(t, clonePath, "add", "feature.txt")
	gittest.Run(t, clonePath, "commit", "-m", "add feature")
	tipSHA := gittest.HeadSHA(t, clonePath)

	// Lock the invariant: a stray file here turns into "working tree has
	// uncommitted changes" from run.New far downstream, which reads like
	// a product defect. Fail in the fixture, naming the paths.
	if entries, err := git.Status(root); err != nil {
		t.Fatal(err)
	} else if len(entries) > 0 {
		var stray []string
		for _, e := range entries {
			stray = append(stray, e.XY+" "+e.Path)
		}
		t.Fatalf("push fixture left the bureaucracy root dirty: %s", strings.Join(stray, ", "))
	}

	return &pushFixture{
		t:         t,
		root:      root,
		origin:    origin,
		projectID: projectID,
		runID:     runID,
		branch:    branch,
		clonePath: clonePath,
		tipSHA:    tipSHA,
	}
}

// originHasRef reports whether the bare origin has a given ref.
func (f *pushFixture) originHasRef(ref string) bool {
	f.t.Helper()
	return git.HasRef(f.origin, ref)
}

// originHead returns the SHA at origin's main.
func (f *pushFixture) originHead() string {
	f.t.Helper()
	return gittest.Output(f.t, f.origin, "rev-parse", "main")
}

// reloadRun returns the run's on-disk metadata — tests check it as a
// proxy for "push committed the status flip."
func (f *pushFixture) reloadRun() *run.Metadata {
	f.t.Helper()
	md, err := run.Load(f.root, f.projectID, f.runID)
	if err != nil {
		f.t.Fatal(err)
	}
	return md
}

// runInRoot invokes the CLI against f.root as MOE_HOME.
func (f *pushFixture) runInRoot(args ...string) (string, string, int) {
	f.t.Helper()
	f.t.Setenv("MOE_HOME", f.root)
	f.t.Setenv("NO_COLOR", "1")
	var stdout, stderr bytes.Buffer
	code := Run(args, &stdout, &stderr)
	return stdout.String(), stderr.String(), code
}

// TestPushMergeFFAdvancesOriginAndMarksMerged is the happy-path
// default-merge test: origin/main moves to moe/<run>'s tip, the run
// flips to StatusMerged, the sandbox is gone, the remote branch is
// deleted, and the merge path leaves a deterministic push note.
func TestPushMergeFFAdvancesOriginAndMarksMerged(t *testing.T) {
	f := newPushFixture(t)

	stdout, stderr, code := f.runInRoot("sdlc", "push", f.projectID+"/"+f.runID)
	if code != 0 {
		t.Fatalf("exit=%d\nstdout=%s\nstderr=%s", code, stdout, stderr)
	}

	if got := f.originHead(); got != f.tipSHA {
		t.Fatalf("origin/main: want %s, got %s", f.tipSHA, got)
	}
	if f.originHasRef("refs/heads/" + f.branch) {
		t.Fatalf("expected %s deleted on origin", f.branch)
	}
	if sandbox.Exists(f.root, f.projectID, f.runID) {
		t.Fatalf("expected independently preserved sandbox removed")
	}
	md := f.reloadRun()
	if md.Status != run.StatusMerged {
		t.Fatalf("status: want %s, got %s", run.StatusMerged, md.Status)
	}
	// Two commits land under the push-merge lock: the merge record
	// (HEAD~1) and the auto-bump that advances projects/<id>/src to
	// the new origin tip (HEAD).
	mergeBody := gittest.Output(t, f.root, "log", "-1", "--format=%B", "HEAD~1")
	if !strings.Contains(mergeBody, "MoE-Merged: "+f.tipSHA) {
		t.Fatalf("MoE-Merged trailer missing tip SHA on HEAD~1:\n%s", mergeBody)
	}
	feed, err := projectActivity(f.root, activity.Query{Project: f.projectID, Source: activity.MoE})
	if err != nil || len(feed.Entries) != 1 || feed.Entries[0].Landing != f.tipSHA {
		t.Fatalf("direct push activity: %+v %v", feed, err)
	}
	// An operator's own `moe sdlc push` is not a machine turn, so the
	// merge record must not wear the machine marker.
	if strings.Contains(mergeBody, "MoE-Consent") {
		t.Fatalf("operator merge push stamped MoE-Consent:\n%s", mergeBody)
	}
	bumpBody := lastCommitMessage(t, f.root)
	if !strings.Contains(bumpBody, "Bump project pointers") {
		t.Fatalf("expected sync bump commit at HEAD, got:\n%s", bumpBody)
	}
	if !strings.Contains(bumpBody, f.projectID+":") {
		t.Fatalf("bump commit should name project %q:\n%s", f.projectID, bumpBody)
	}
	// Gitlink in bureaucracy's HEAD now matches origin's new default-branch tip.
	gitlinkSHA := gittest.Output(t, f.root, "ls-tree", "HEAD", "projects/"+f.projectID+"/src")
	if !strings.Contains(gitlinkSHA, f.tipSHA) {
		t.Fatalf("gitlink at HEAD should record tip SHA %s, got:\n%s", f.tipSHA, gitlinkSHA)
	}
	canvas, err := os.ReadFile(filepath.Join(f.root, run.ContentPath(f.projectID, f.runID, "push")))
	if err != nil {
		t.Fatalf("read push canvas: %v", err)
	}
	gotCanvas := string(canvas)
	for _, want := range []string{
		"Shipped by fast-forward merge. No push synthesis was run for this path.",
		"No design-stage canvas was present at `projects/tele/runs/fix-it/documents/design/content.md`.",
		"Build-stage record: `projects/tele/runs/fix-it/documents/build/content/code.md`.",
		"Build-stage record: `projects/tele/runs/fix-it/documents/build/content/test.md`.",
		"No review-stage canvas was present at `projects/tele/runs/fix-it/documents/review/content.md`.",
	} {
		if !strings.Contains(gotCanvas, want) {
			t.Fatalf("merge push canvas missing %q:\n%s", want, canvas)
		}
	}
	if strings.Contains(gotCanvas, "Synthesized body") {
		t.Fatalf("merge path should not synthesize push canvas, got:\n%s", canvas)
	}
	// The run's review is pinned before the ff-push moves the clone's
	// origin/main to the tip, after which the release finds nothing past
	// the base: final is the shipped tip, base the commit it sat on.
	f.assertReviewPins(gittest.Output(t, f.origin, "rev-parse", f.tipSHA+"^"), f.tipSHA)
}

// assertReviewPins checks the run's final and base pins in the canonical
// repository.
func (f *pushFixture) assertReviewPins(base, final string) {
	f.t.Helper()
	canonical := filepath.Join(f.root, project.SubmoduleDir(f.projectID))
	gotBase, gotFinal, ok := rundiff.Pins(canonical, f.runID)
	if !ok || gotBase != base || gotFinal != final {
		f.t.Fatalf("review pins = base %s final %s (%v), want base %s final %s", gotBase, gotFinal, ok, base, final)
	}
}

// TestPushRebasesAndMergesWhenDefaultMovedCleanly: when origin/main
// has advanced past the merge-base but the divergent commits don't
// conflict with moe/<run>, the pre-push hook rebases the run branch
// onto origin/main and the ff-merge proceeds. The original
// "default moved" path used to bail with a manual-rebase nudge — the
// hook is the bail's replacement.
func TestPushRebasesAndMergesWhenDefaultMovedCleanly(t *testing.T) {
	f := newPushFixture(t)

	// Advance origin/main independently so the run branch is behind it.
	// The divergent file (`other.txt`) doesn't overlap with `feature.txt`
	// so the rebase is clean.
	work := t.TempDir()
	gittest.Run(t, "", "clone", "-b", "main", f.origin, work)
	gittest.WriteFile(t, filepath.Join(work, "other.txt"), "other\n")
	gittest.Run(t, work, "add", "other.txt")
	gittest.Run(t, work, "commit", "-m", "divergent")
	gittest.Run(t, work, "push", "origin", "main")
	movedBaseSHA := gittest.HeadSHA(t, work)

	stdout, stderr, code := f.runInRoot("sdlc", "push", f.projectID+"/"+f.runID)
	if code != 0 {
		t.Fatalf("exit=%d\nstdout=%s\nstderr=%s", code, stdout, stderr)
	}
	if !strings.Contains(stdout, "rebasing "+f.branch+" onto origin/main") {
		t.Fatalf("expected rebase status line in stdout, got:\n%s", stdout)
	}

	// origin/main now contains both the divergent commit and the run's
	// `feature.txt` commit, in that order. We don't pin the exact tip
	// SHA — the rebase rewrote the run commit — but we do assert the
	// merge happened (run flipped to merged, sandbox gone, branch deleted)
	// and the divergent commit is still in origin's history.
	headOut := gittest.Output(t, f.origin, "rev-parse", "main")
	if headOut == movedBaseSHA {
		t.Fatalf("origin/main should have advanced past the divergent commit after the rebased ff-push, still at %s", movedBaseSHA)
	}
	if !git.Probe(f.origin, "merge-base", "--is-ancestor", movedBaseSHA, "main") {
		t.Fatalf("origin/main should still contain the divergent commit %s", movedBaseSHA)
	}
	if f.originHasRef("refs/heads/" + f.branch) {
		t.Fatalf("expected %s deleted on origin", f.branch)
	}
	// A recorded merge makes the old pre-rebase objects disposable too.
	if sandbox.Exists(f.root, f.projectID, f.runID) {
		t.Fatalf("merged rebased clone should be removed immediately")
	}
	if md := f.reloadRun(); md.Status != run.StatusMerged {
		t.Fatalf("status: want %s, got %s", run.StatusMerged, md.Status)
	}
	f.assertReviewPins(movedBaseSHA, headOut)
}

// TestPushRetriesWhenOriginAdvancesDuringChecks: origin/main advances
// after the pre-push hooks ran but before the ff-push (a concurrent
// cascade's merge landing in the checks window), so the ff-push is
// rejected. The retry loop rebases onto the new origin, re-vets, and
// ff-pushes again — the second attempt merges. A pre-push.d script
// fires the advance exactly once (a marker gates it) so attempt 2's
// hook is a no-op and the push can finally fast-forward. The script
// sorts after the rebase built-in, so the advance lands post-rebase —
// the exact race the retry closes.
func TestPushRetriesWhenOriginAdvancesDuringChecks(t *testing.T) {
	f := newPushFixture(t)

	// Prepare a divergent commit but don't push it yet — the hook pushes
	// it on its first (and only) run, advancing origin/main out from
	// under the just-rebased branch. `other.txt` doesn't overlap
	// `feature.txt`, so attempt 2's rebase is clean.
	advanceRepo := t.TempDir()
	gittest.Run(t, "", "clone", "-b", "main", f.origin, advanceRepo)
	gittest.WriteFile(t, filepath.Join(advanceRepo, "other.txt"), "other\n")
	gittest.Run(t, advanceRepo, "add", "other.txt")
	gittest.Run(t, advanceRepo, "commit", "-m", "divergent")
	divergentSHA := gittest.HeadSHA(t, advanceRepo)

	marker := filepath.Join(t.TempDir(), "advanced")
	writeHookScript(t, f.root, f.projectID, "pre-push", "50-advance.sh", fmt.Sprintf(`#!/bin/sh
if [ ! -f %q ]; then
  git -C %q push origin main
  touch %q
fi
`, marker, advanceRepo, marker))

	setPushGitBudget(t)
	logPath := installPushGitShim(t, f, "passthrough")
	t.Setenv("MOE_HOME", f.root)
	var stdout, stderr bytes.Buffer
	code, err := runPushTypedWithOptions("sdlc", []string{f.projectID + "/" + f.runID}, pushRunOptions{Headless: true}, &stdout, &stderr)
	if code != 0 || err != nil {
		t.Fatalf("ship returned (%d, %v)\nstdout=%s\nstderr=%s", code, err, &stdout, &stderr)
	}
	if !strings.Contains(stdout.String(), "rebasing and retrying (attempt 2/3)") {
		t.Fatalf("expected retry line in stdout, got:\n%s", &stdout)
	}
	calls := pushTransferArgs(f)
	requirePushGitCalls(t, f, logPath, []string{calls[0], calls[1], calls[2], calls[3],
		calls[0], calls[0], "rebase --no-rebase-merges --no-update-refs --no-autosquash " + divergentSHA, calls[1],
		"push -u --force-with-lease origin " + f.branch, calls[3], calls[4]})
	if md := f.reloadRun(); md.Status != run.StatusMerged {
		t.Fatalf("status: want %s, got %s", run.StatusMerged, md.Status)
	}
	if f.originHasRef("refs/heads/" + f.branch) {
		t.Fatalf("expected %s deleted on origin after the retry merged", f.branch)
	}
	if sandbox.Exists(f.root, f.projectID, f.runID) {
		t.Fatalf("merged retry clone should be removed immediately")
	}
	// origin/main carries both the divergent commit and the rebased run
	// commit on top of it.
	if !git.Probe(f.origin, "merge-base", "--is-ancestor", divergentSHA, "main") {
		t.Fatalf("origin/main should contain the divergent commit %s after the retry", divergentSHA)
	}
	if got := f.originHead(); got == divergentSHA {
		t.Fatalf("origin/main should have advanced past the divergent commit, still at %s", got)
	}
	// The retry's push replaced the first attempt's pins with the rebased
	// head and the base it was rebased onto.
	f.assertReviewPins(divergentSHA, f.originHead())
}

// TestPushDoesNotRetryWhenFFFailsWithoutAdvance: an ff-push that's
// rejected for a reason other than origin advancing (here a bare-origin
// pre-receive hook that locks refs/heads/main) must not retry — a retry
// can't fix auth, protected-branch, or network rejections, and looping
// on them would spin forever. The DefaultAdvanced probe sees origin/main
// unmoved and the push fails once with today's re-run hint.
func TestPushDoesNotRetryWhenFFFailsWithoutAdvance(t *testing.T) {
	f := newPushFixture(t)

	// Lock main on the bare origin: the moe/<run> branch push still
	// lands (only main is rejected), so the failure surfaces on the
	// ff-push, with origin/main unmoved.
	hookPath := filepath.Join(f.origin, "hooks", "pre-receive")
	gittest.WriteFile(t, hookPath, `#!/bin/sh
while read old new ref; do
  if [ "$ref" = "refs/heads/main" ]; then
    echo "pre-receive: main is locked" >&2
    exit 1
  fi
done
exit 0
`)
	if err := os.Chmod(hookPath, 0o755); err != nil {
		t.Fatal(err)
	}
	mainBefore := f.originHead()

	stdout, stderr, code := f.runInRoot("sdlc", "push", f.projectID+"/"+f.runID)
	if code != 1 {
		t.Fatalf("exit=%d, want 1\nstdout=%s\nstderr=%s", code, stdout, stderr)
	}
	if strings.Contains(stdout, "rebasing and retrying") {
		t.Fatalf("must not retry on a non-advance ff failure, got:\n%s", stdout)
	}
	if !strings.Contains(stderr, "may have advanced between the pre-push rebase and ff-push — re-run") {
		t.Fatalf("expected today's re-run hint on stderr, got:\n%s", stderr)
	}
	if got := f.originHead(); got != mainBefore {
		t.Fatalf("origin/main must not advance on a locked-main failure: want %s, got %s", mainBefore, got)
	}
	assertRejectedMergeLeftNothing(t, f)
}

// assertRejectedMergeLeftNothing pins the on-disk state after an
// ff-push that never landed: run.json still reads its pre-merge status
// (there is no flip to revert any more) and the root is clean.
func assertRejectedMergeLeftNothing(t *testing.T, f *pushFixture) {
	t.Helper()
	if md := f.reloadRun(); md.Status != run.StatusInProgress {
		t.Fatalf("status: want %s, got %s", run.StatusInProgress, md.Status)
	}
	if dirty, err := run.WorkingTreeDirty(f.root); err != nil || dirty {
		t.Fatalf("root dirty after a rejected ff-push (err=%v):\n%s", err, gittest.Output(t, f.root, "status", "--porcelain"))
	}
}

// TestPushExhaustsRetriesWhenOriginAdvancesEveryAttempt: origin/main
// advances on every pre-push pass, so no attempt can ever fast-forward.
// The loop tries three times, then gives up with the exhaustion message
// and leaves the run un-merged. The hook records its invocation count so
// the test can pin "exactly three attempts."
func TestPushExhaustsRetriesWhenOriginAdvancesEveryAttempt(t *testing.T) {
	f := newPushFixture(t)

	counter := filepath.Join(t.TempDir(), "n")
	scratch := t.TempDir()
	// Each hook run clones origin fresh, adds a uniquely-named file, and
	// ff-pushes it to main — so origin advances every attempt and the
	// per-attempt rebase stays conflict-free.
	writeHookScript(t, f.root, f.projectID, "pre-push", "50-advance.sh", fmt.Sprintf(`#!/bin/sh
n=$(cat %q 2>/dev/null || echo 0)
n=$((n+1))
echo "$n" > %q
d=%q/adv-$n
git clone -q -b main %q "$d"
echo "advance $n" > "$d/advance-$n.txt"
git -C "$d" add .
git -C "$d" commit -q -m "advance $n"
git -C "$d" push -q origin main
`, counter, counter, scratch, f.origin))

	stdout, stderr, code := f.runInRoot("sdlc", "push", f.projectID+"/"+f.runID)
	if code != 1 {
		t.Fatalf("exit=%d, want 1\nstdout=%s\nstderr=%s", code, stdout, stderr)
	}
	if !strings.Contains(stdout, "rebasing and retrying (attempt 2/3)") ||
		!strings.Contains(stdout, "rebasing and retrying (attempt 3/3)") {
		t.Fatalf("expected retry lines for attempts 2 and 3, got:\n%s", stdout)
	}
	if !strings.Contains(stderr, "advanced during checks on all 3 attempts") {
		t.Fatalf("expected exhaustion message on stderr, got:\n%s", stderr)
	}
	assertRejectedMergeLeftNothing(t, f)
	if !sandbox.Exists(f.root, f.projectID, f.runID) {
		t.Fatalf("expected sandbox kept after exhaustion (nothing merged)")
	}
	got, err := os.ReadFile(counter)
	if err != nil {
		t.Fatalf("read hook counter: %v", err)
	}
	if strings.TrimSpace(string(got)) != "3" {
		t.Fatalf("hook should have run exactly 3 times, counter=%q", got)
	}
}

// TestPushRebaseConflictOpensBuildSession: when the pre-push rebase
// hits real conflicts (origin's divergent commit touches the same
// file), push aborts the rebase, hands control to the chain-back
// (a fresh build session), and exits non-zero. Origin is untouched
// and the run stays in_progress so the operator's re-run after
// the agent commits the resolution is the merge-trigger.
func TestPushRebaseConflictOpensBuildSession(t *testing.T) {
	f := newPushFixture(t)

	// Advance origin/main with a commit that touches the SAME file
	// the run branch added — guarantees a rebase conflict.
	work := t.TempDir()
	gittest.Run(t, "", "clone", "-b", "main", f.origin, work)
	gittest.WriteFile(t, filepath.Join(work, "feature.txt"), "from-default\n")
	gittest.Run(t, work, "add", "feature.txt")
	gittest.Run(t, work, "commit", "-m", "default-side feature")
	gittest.Run(t, work, "push", "origin", "main")
	movedHead := gittest.HeadSHA(t, work)

	// Stub the chain-back: capture the conflict context, do not actually
	// launch Claude (the test process has no terminal/agent).
	var captured *push.RebaseConflictError
	var capturedRun *run.Metadata
	var capturedHeadless bool
	prev := openCodeSessionForRebaseConflict
	openCodeSessionForRebaseConflict = func(md *run.Metadata, c *push.RebaseConflictError, headless bool, _, _ io.Writer) (int, error) {
		capturedRun = md
		captured = c
		capturedHeadless = headless
		return 1, &pushDeferredError{Recovery: "rebase-conflict", Project: md.Project, Run: md.ID}
	}
	t.Cleanup(func() { openCodeSessionForRebaseConflict = prev })

	stdout, stderr, code := f.runInRoot("sdlc", "push", f.projectID+"/"+f.runID)
	if code == 0 {
		t.Fatalf("expected non-zero exit on rebase conflict; stdout=%s stderr=%s", stdout, stderr)
	}
	if captured == nil {
		t.Fatal("expected chain-back to be invoked with conflict context")
	}
	if capturedRun == nil || capturedRun.ID != f.runID {
		t.Fatalf("chain-back run.Metadata: want id=%s, got %#v", f.runID, capturedRun)
	}
	if capturedHeadless {
		t.Fatalf("standalone push recovery should be interactive, got headless=true")
	}
	if captured.Branch != f.branch || captured.DefaultBranch != "main" {
		t.Fatalf("chain-back conflict context: branch=%q default=%q", captured.Branch, captured.DefaultBranch)
	}
	if len(captured.Conflicts) == 0 {
		t.Fatalf("chain-back conflict list should name at least one path; got empty")
	}
	foundFeature := slices.Contains(captured.Conflicts, "feature.txt")
	if !foundFeature {
		t.Fatalf("expected feature.txt in conflict list, got %v", captured.Conflicts)
	}

	// Origin untouched — operator must re-run push after resolution.
	if got := f.originHead(); got != movedHead {
		t.Fatalf("origin/main must not advance on rebase conflict: want %s, got %s", movedHead, got)
	}
	if !sandbox.Exists(f.root, f.projectID, f.runID) {
		t.Fatalf("sandbox must remain on rebase conflict so the agent can resolve")
	}
	if md := f.reloadRun(); md.Status != run.StatusInProgress {
		t.Fatalf("status should remain in_progress on rebase conflict, got %s", md.Status)
	}

	// Sandbox should be back to a clean working tree (rebase was --abort'd).
	entries, err := git.Status(f.clonePath)
	if err != nil {
		t.Fatalf("git status sandbox: %v", err)
	}
	if len(entries) != 0 {
		t.Fatalf("sandbox should be clean after rebase --abort, got %d entries", len(entries))
	}

	// The kickoff records the aborted rebase and the recovery outcome.
	kickoff := buildRebaseConflictKickoff("sdlc", captured)
	if !strings.Contains(kickoff, "feature.txt") {
		t.Fatalf("kickoff prompt missing feature.txt: %s", kickoff)
	}
	if !strings.Contains(kickoff, "origin/main") {
		t.Fatalf("kickoff prompt missing origin/main: %s", kickoff)
	}
	if !strings.Contains(kickoff, "moe sdlc push") {
		t.Fatalf("kickoff prompt missing `moe sdlc push`: %s", kickoff)
	}
	for _, want := range []string{"resolution committed and verified against the design", "the harness offers or retries push"} {
		if !strings.Contains(kickoff, want) {
			t.Fatalf("kickoff missing %q: %s", want, kickoff)
		}
	}
}

// TestPushFailsLoudOnWedgedMidRebase: a recovery turn that resolved a
// conflict but couldn't finalize `git rebase --continue` leaves the
// clone mid-rebase (codex-rebase-weirdness). The push preflight must
// catch that state and abort with the manual unblock commands instead
// of re-running the rebase against a wedged clone or misreading the
// staged resolution as an uncommitted-edit lapse. Origin stays
// untouched and the sandbox is left in place for the operator.
func TestPushFailsLoudOnWedgedMidRebase(t *testing.T) {
	f := newPushFixture(t)

	// Simulate the wedge: a stopped rebase leaves .git/rebase-merge.
	if err := os.MkdirAll(filepath.Join(f.clonePath, ".git", "rebase-merge"), 0o755); err != nil {
		t.Fatal(err)
	}

	mainBefore := f.originHead()
	stdout, stderr, code := f.runInRoot("sdlc", "push", f.projectID+"/"+f.runID)
	if code == 0 {
		t.Fatalf("expected non-zero exit on a wedged mid-rebase clone; stdout=%s stderr=%s", stdout, stderr)
	}
	if !strings.Contains(stderr, "mid-rebase") {
		t.Fatalf("expected a mid-rebase diagnostic; stderr=%s", stderr)
	}
	if !strings.Contains(stderr, "rebase --abort") || !strings.Contains(stderr, "rebase --continue") {
		t.Fatalf("expected the manual finish/abort commands in the error; stderr=%s", stderr)
	}
	if got := f.originHead(); got != mainBefore {
		t.Fatalf("origin/main must not advance on a wedged clone: want %s, got %s", mainBefore, got)
	}
	if !sandbox.Exists(f.root, f.projectID, f.runID) {
		t.Fatalf("sandbox must remain so the operator can unblock the rebase")
	}
	if md := f.reloadRun(); md.Status != run.StatusInProgress {
		t.Fatalf("status should remain in_progress, got %s", md.Status)
	}
}

// TestRunPushReturnsDeferredOnRebaseRecovery pins the typed-error
// contract added in cascade-message-was-a-lie: when push hands off to
// a recovery session and that session exits cleanly (exit 0), the
// caller still gets a *pushDeferredError back through runPushTyped so
// the cascade can render "deferred to recovery (rebase conflict) —
// stopped" instead of mistaking the clean recovery for a successful
// ship. The standalone CLI (pushCmd.Run) discards the error to
// preserve the command.Run int contract — so exit 0 still flows
// through to the shell, but the cascade reads the typed channel.
//
// Subtest "rebase-conflict" covers openCodeSessionForRebaseConflict;
// "hook-failure" covers openCodeSessionForHookFailure. Both pin
// the same shape: clean inner exit + typed error.
func TestRunPushReturnsDeferredOnRebaseRecovery(t *testing.T) {
	t.Run("rebase-conflict", func(t *testing.T) {
		f := newPushFixture(t)

		// Advance origin/main with a commit that conflicts with the run
		// branch's feature.txt commit, so the pre-push rebase hits a
		// real conflict.
		work := t.TempDir()
		gittest.Run(t, "", "clone", "-b", "main", f.origin, work)
		gittest.WriteFile(t, filepath.Join(work, "feature.txt"), "from-default\n")
		gittest.Run(t, work, "add", "feature.txt")
		gittest.Run(t, work, "commit", "-m", "default-side feature")
		gittest.Run(t, work, "push", "origin", "main")

		// Stub the recovery helper to return (0, *pushDeferredError) —
		// the "agent resolved and exited cleanly" case.
		prev := openCodeSessionForRebaseConflict
		openCodeSessionForRebaseConflict = func(md *run.Metadata, _ *push.RebaseConflictError, headless bool, _, _ io.Writer) (int, error) {
			if headless {
				t.Fatalf("runPushTyped without options should open interactive recovery")
			}
			return 0, &pushDeferredError{
				Recovery: "rebase-conflict",
				Project:  md.Project,
				Run:      md.ID,
			}
		}
		t.Cleanup(func() { openCodeSessionForRebaseConflict = prev })

		// Call runPushTyped directly to assert both returns. MOE_HOME
		// is what bureaucracy.Find consults, so the test can run from
		// any cwd.
		t.Setenv("MOE_HOME", f.root)
		t.Setenv("NO_COLOR", "1")
		var stdout, stderr bytes.Buffer
		code, err := runPushTyped("sdlc", []string{f.projectID + "/" + f.runID}, &stdout, &stderr)
		if code != 0 {
			t.Fatalf("runPushTyped exit: want 0 (recovery exited cleanly), got %d; stderr=%s", code, stderr.String())
		}
		var deferred *pushDeferredError
		if !errors.As(err, &deferred) {
			t.Fatalf("runPushTyped error: want *pushDeferredError, got %T (%v)", err, err)
		}
		if deferred.Recovery != "rebase-conflict" {
			t.Fatalf("deferred.Recovery: want %q, got %q", "rebase-conflict", deferred.Recovery)
		}
		if deferred.Project != f.projectID || deferred.Run != f.runID {
			t.Fatalf("deferred identity: want (%s,%s), got (%s,%s)",
				f.projectID, f.runID, deferred.Project, deferred.Run)
		}

		// The standalone CLI contract: pushCmd.Run wraps runPushTyped
		// and discards the error. Exit 0 flows through; the typed
		// signal is invisible at the shell boundary.
		stdoutBuf, stderrBuf, cliCode := f.runInRoot("sdlc", "push", f.projectID+"/"+f.runID)
		if cliCode != 0 {
			t.Fatalf("pushCmd.Run (clean recovery) exit: want 0, got %d; stdout=%s stderr=%s",
				cliCode, stdoutBuf, stderrBuf)
		}
	})

	t.Run("hook-failure", func(t *testing.T) {
		f := newPushFixture(t)

		writeHookScript(t, f.root, f.projectID, "pre-push", "10-fail.sh", `#!/bin/sh
echo "intentional hook output"
exit 7
`)

		prev := openCodeSessionForHookFailure
		openCodeSessionForHookFailure = func(md *run.Metadata, _ *hookFailure, headless bool, _, _ io.Writer) (int, error) {
			if headless {
				t.Fatalf("runPushTyped without options should open interactive recovery")
			}
			return 0, &pushDeferredError{
				Recovery: "hook-failure",
				Project:  md.Project,
				Run:      md.ID,
			}
		}
		t.Cleanup(func() { openCodeSessionForHookFailure = prev })

		t.Setenv("MOE_HOME", f.root)
		t.Setenv("NO_COLOR", "1")
		var stdout, stderr bytes.Buffer
		code, err := runPushTyped("sdlc", []string{f.projectID + "/" + f.runID}, &stdout, &stderr)
		if code != 0 {
			t.Fatalf("runPushTyped exit: want 0 (recovery exited cleanly), got %d; stderr=%s", code, stderr.String())
		}
		var deferred *pushDeferredError
		if !errors.As(err, &deferred) {
			t.Fatalf("runPushTyped error: want *pushDeferredError, got %T (%v)", err, err)
		}
		if deferred.Recovery != "hook-failure" {
			t.Fatalf("deferred.Recovery: want %q, got %q", "hook-failure", deferred.Recovery)
		}
		if deferred.Project != f.projectID || deferred.Run != f.runID {
			t.Fatalf("deferred identity: want (%s,%s), got (%s,%s)",
				f.projectID, f.runID, deferred.Project, deferred.Run)
		}

		stdoutBuf, stderrBuf, cliCode := f.runInRoot("sdlc", "push", f.projectID+"/"+f.runID)
		if cliCode != 0 {
			t.Fatalf("pushCmd.Run (clean recovery) exit: want 0, got %d; stdout=%s stderr=%s",
				cliCode, stdoutBuf, stderrBuf)
		}
	})
}

func TestRunPushHeadlessRecoveryOptionReachesRebaseChainBack(t *testing.T) {
	f := newPushFixture(t)

	work := t.TempDir()
	gittest.Run(t, "", "clone", "-b", "main", f.origin, work)
	gittest.WriteFile(t, filepath.Join(work, "feature.txt"), "from-default\n")
	gittest.Run(t, work, "add", "feature.txt")
	gittest.Run(t, work, "commit", "-m", "default-side feature")
	gittest.Run(t, work, "push", "origin", "main")

	var capturedHeadless *bool
	prev := openCodeSessionForRebaseConflict
	openCodeSessionForRebaseConflict = func(md *run.Metadata, _ *push.RebaseConflictError, headless bool, _, _ io.Writer) (int, error) {
		capturedHeadless = &headless
		return 0, &pushDeferredError{
			Recovery: "rebase-conflict",
			Project:  md.Project,
			Run:      md.ID,
		}
	}
	t.Cleanup(func() { openCodeSessionForRebaseConflict = prev })

	t.Setenv("MOE_HOME", f.root)
	t.Setenv("NO_COLOR", "1")
	var stdout, stderr bytes.Buffer
	code, err := runPushTypedWithOptions("sdlc", []string{f.projectID + "/" + f.runID}, pushRunOptions{
		Headless: true,
	}, &stdout, &stderr)
	if code != 0 {
		t.Fatalf("runPushTypedWithOptions exit: want 0, got %d; stderr=%s", code, stderr.String())
	}
	var deferred *pushDeferredError
	if !errors.As(err, &deferred) {
		t.Fatalf("runPushTypedWithOptions error: want *pushDeferredError, got %T (%v)", err, err)
	}
	if capturedHeadless == nil {
		t.Fatal("expected rebase recovery helper to be invoked")
	}
	if !*capturedHeadless {
		t.Fatalf("rebase recovery headless flag = false, want true")
	}
}

func TestRunPushHeadlessRecoveryOptionReachesHookFailureChainBack(t *testing.T) {
	f := newPushFixture(t)

	writeHookScript(t, f.root, f.projectID, "pre-push", "10-fail.sh", `#!/bin/sh
echo "intentional hook output"
exit 7
`)

	var capturedHeadless *bool
	prev := openCodeSessionForHookFailure
	openCodeSessionForHookFailure = func(md *run.Metadata, _ *hookFailure, headless bool, _, _ io.Writer) (int, error) {
		capturedHeadless = &headless
		return 0, &pushDeferredError{
			Recovery: "hook-failure",
			Project:  md.Project,
			Run:      md.ID,
		}
	}
	t.Cleanup(func() { openCodeSessionForHookFailure = prev })

	t.Setenv("MOE_HOME", f.root)
	t.Setenv("NO_COLOR", "1")
	var stdout, stderr bytes.Buffer
	code, err := runPushTypedWithOptions("sdlc", []string{f.projectID + "/" + f.runID}, pushRunOptions{
		Headless: true,
	}, &stdout, &stderr)
	if code != 0 {
		t.Fatalf("runPushTypedWithOptions exit: want 0, got %d; stderr=%s", code, stderr.String())
	}
	var deferred *pushDeferredError
	if !errors.As(err, &deferred) {
		t.Fatalf("runPushTypedWithOptions error: want *pushDeferredError, got %T (%v)", err, err)
	}
	if capturedHeadless == nil {
		t.Fatal("expected hook recovery helper to be invoked")
	}
	if !*capturedHeadless {
		t.Fatalf("hook recovery headless flag = false, want true")
	}
}

// TestPushNoRebaseNeededFastPath: when origin/main hasn't moved past
// the run branch's merge-base, the pre-push hook short-circuits with
// no rebase and the merge proceeds as before. Asserts no rebase was
// attempted (no "rebasing ..." line in stdout) so the fast path stays
// fast.
func TestPushNoRebaseNeededFastPath(t *testing.T) {
	f := newPushFixture(t)

	stdout, stderr, code := f.runInRoot("sdlc", "push", f.projectID+"/"+f.runID)
	if code != 0 {
		t.Fatalf("exit=%d\nstdout=%s\nstderr=%s", code, stdout, stderr)
	}
	if strings.Contains(stdout, "rebasing ") {
		t.Fatalf("expected no rebase when origin hasn't moved, got:\n%s", stdout)
	}
	if got := f.originHead(); got != f.tipSHA {
		t.Fatalf("origin/main: want %s, got %s", f.tipSHA, got)
	}
}

// TestPushIgnoresLegacyFollowupsFile: push reads no scratch file. A run
// from before ideas were filed directly may still carry an unchecked
// followups.md; the merge proceeds, the file is byte-identical, and no
// idea opens from it.
func TestPushIgnoresLegacyFollowupsFile(t *testing.T) {
	f := newPushFixture(t)
	noEditor(t)
	rel := filepath.Join(run.Dir(f.projectID, f.runID), "followups.md")
	body := "- [ ] `cleanup-foo` — Clean up foo helper\n\n  Why: foo's internals leak.\n"
	gittest.WriteAndCommit(t, f.root, rel, body, "work: an old followups file")

	stdout, stderr, code := f.runInRoot("sdlc", "push", f.projectID+"/"+f.runID)
	if code != 0 {
		t.Fatalf("exit=%d\nstdout=%s\nstderr=%s", code, stdout, stderr)
	}
	if md := f.reloadRun(); md.Status != run.StatusMerged {
		t.Fatalf("status: want %s, got %s", run.StatusMerged, md.Status)
	}
	if got, err := os.ReadFile(filepath.Join(f.root, rel)); err != nil || string(got) != body {
		t.Fatalf("followups.md changed (err=%v):\n%s", err, got)
	}
	if _, err := os.Stat(filepath.Join(f.root, run.Dir(f.projectID, "cleanup-foo"))); !os.IsNotExist(err) {
		t.Fatalf("push opened an idea from followups.md: %v", err)
	}
}

// TestCascadePushStampsConsentOnMergeRecord: the merge path is the one
// `!!`/`!!!` cascades ship through, so it — not just the --pr record —
// must carry MoE-Consent when a machine walk is in flight. The
// operator-path negative lives in TestPushMergeFFAdvancesOriginAndMarksMerged.
func TestCascadePushStampsConsentOnMergeRecord(t *testing.T) {
	f := newPushFixture(t)
	defer withRideMode(rideDynamic)()

	t.Setenv("MOE_HOME", f.root)
	t.Setenv("NO_COLOR", "1")
	var stdout, stderr bytes.Buffer
	code, err := runPushTypedWithOptions("sdlc", []string{f.projectID + "/" + f.runID}, pushRunOptions{
		Headless: true,
	}, &stdout, &stderr)
	if err != nil {
		t.Fatalf("runPushTypedWithOptions error: %v", err)
	}
	if code != 0 {
		t.Fatalf("exit=%d\nstdout=%s\nstderr=%s", code, stdout.String(), stderr.String())
	}
	mergeBody := gittest.Output(t, f.root, "log", "-1", "--format=%B", "HEAD~1")
	if !strings.Contains(mergeBody, "Push "+f.projectID+"/"+f.runID+" — merged") {
		t.Fatalf("HEAD~1 is not the merge record:\n%s", mergeBody)
	}
	if !strings.Contains(mergeBody, "MoE-Consent: dynamic") {
		t.Fatalf("cascade merge record missing MoE-Consent: dynamic:\n%s", mergeBody)
	}
}

// TestPushPRPathOpensPRAndKeepsSandbox regresses today's --pr flow:
// the branch is pushed, a PR opens via gh, the run flips to
// StatusPushed with a MoE-PR trailer, and the sandbox stays put.
// origin/main must NOT move — --pr is the opt-in "wait for review"
// path.
//
// Uses a `url.<ghHost>.insteadOf = <localBare>` rewrite so project.json
// can name a GitHub-shaped URL (which ghRepoSpec parses) while git push
// still hits the local bare repo the fixture set up.
func TestPushPRPathOpensPRAndKeepsSandbox(t *testing.T) {
	f := newPushFixture(t)
	const fakeRemote = "https://github.com/owner/repo.git"
	addInsteadOfRewrite(t, fakeRemote, f.origin)
	gittest.WriteFile(t, filepath.Join(f.root, "projects", f.projectID, "project.json"),
		`{"id":"`+f.projectID+`","submodule":"projects/`+f.projectID+`/src","remote":"`+fakeRemote+`","default_branch":"main"}`+"\n")
	gittest.Run(t, f.root, "add", filepath.Join("projects", f.projectID, "project.json"))
	gittest.Run(t, f.root, "commit", "-m", "use GitHub-shaped remote for --pr test")

	fakeGh(t, nil)
	stubSynthesisWritesCanvas(t, f.root, f.projectID, f.runID,
		"# Push\n\n## PR body\n\nSynthesized body for review.\n\n## Ship readiness\n\nGreen.\n")

	mainBefore := f.originHead()

	stdout, stderr, code := f.runInRoot("sdlc", "push", "--pr", f.projectID+"/"+f.runID)
	if code != 0 {
		t.Fatalf("exit=%d\nstdout=%s\nstderr=%s", code, stdout, stderr)
	}

	// origin/main untouched — --pr leaves the merge to the human.
	if got := f.originHead(); got != mainBefore {
		t.Fatalf("origin/main must not advance on --pr path: want %s, got %s", mainBefore, got)
	}
	// Remote branch is still there for the reviewer.
	if !f.originHasRef("refs/heads/" + f.branch) {
		t.Fatalf("%s should still exist on origin after --pr", f.branch)
	}
	// Sandbox stays — iteration via `moe sdlc build` remains a one-liner.
	if !sandbox.Exists(f.root, f.projectID, f.runID) {
		t.Fatalf("sandbox must be preserved on --pr path")
	}
	md := f.reloadRun()
	if md.Status != run.StatusPushed {
		t.Fatalf("status: want pushed, got %s", md.Status)
	}
	body := lastCommitMessage(t, f.root)
	if !strings.Contains(body, "MoE-PR: https://github.com/owner/repo/pull/99") {
		t.Fatalf("MoE-PR trailer missing:\n%s", body)
	}
	if !strings.Contains(stdout, "opened PR: https://github.com/owner/repo/pull/99") {
		t.Fatalf("expected PR URL in stdout, got:\n%s", stdout)
	}
	// The push pins the run's review: final is the head that reached
	// origin, base the default tip it sat on.
	if got := gittest.Output(t, f.origin, "rev-parse", f.branch); got != f.tipSHA {
		t.Fatalf("origin %s = %s, want %s", f.branch, got, f.tipSHA)
	}
	f.assertReviewPins(mainBefore, f.tipSHA)
}

// TestPushPRPinFailureWarnsAndReleaseRepins: a pin that fails at push
// warns and the push still ships, since the branch has already reached
// the remote; once the cause is gone, the release pins the run.
func TestPushPRPinFailureWarnsAndReleaseRepins(t *testing.T) {
	f := newPushFixture(t)
	const fakeRemote = "https://github.com/owner/repo.git"
	addInsteadOfRewrite(t, fakeRemote, f.origin)
	gittest.WriteFile(t, filepath.Join(f.root, "projects", f.projectID, "project.json"),
		`{"id":"`+f.projectID+`","submodule":"projects/`+f.projectID+`/src","remote":"`+fakeRemote+`","default_branch":"main"}`+"\n")
	gittest.Run(t, f.root, "add", filepath.Join("projects", f.projectID, "project.json"))
	gittest.Run(t, f.root, "commit", "-m", "use GitHub-shaped remote for --pr test")
	fakeGh(t, nil)
	stubSynthesisWritesCanvas(t, f.root, f.projectID, f.runID,
		"# Push\n\n## PR body\n\nSynthesized body for review.\n\n## Ship readiness\n\nGreen.\n")

	// A file where the run's ref directory goes makes the pin fail.
	canonical := filepath.Join(f.root, project.SubmoduleDir(f.projectID))
	dir := filepath.Join(gittest.Output(t, canonical, "rev-parse", "--absolute-git-dir"), "refs", "moe", "review")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	blocker := filepath.Join(dir, f.runID)
	if err := os.WriteFile(blocker, []byte("not a directory\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	base := f.originHead()
	stdout, stderr, code := f.runInRoot("sdlc", "push", "--pr", f.projectID+"/"+f.runID)
	if code != 0 {
		t.Fatalf("exit=%d\nstdout=%s\nstderr=%s", code, stdout, stderr)
	}
	if md := f.reloadRun(); md.Status != run.StatusPushed {
		t.Fatalf("status: want pushed, got %s", md.Status)
	}
	if _, _, ok := rundiff.Pins(canonical, f.runID); ok {
		t.Fatal("pins present though the pin was made to fail")
	}

	if err := os.Remove(blocker); err != nil {
		t.Fatal(err)
	}
	md := f.reloadRun()
	md.Status = run.StatusMerged
	if err := run.Save(f.root, md); err != nil {
		t.Fatal(err)
	}
	gittest.Run(t, f.root, "add", run.Dir(f.projectID, f.runID))
	gittest.Run(t, f.root, "commit", "-q", "-m", "merged\n\nMoE-Project: "+f.projectID+"\nMoE-Run: "+f.runID+"\nMoE-Workflow: sdlc\n")
	if err := releaseTestRunWorkspace(t, f.root, md); err != nil {
		t.Fatalf("release: %v", err)
	}
	f.assertReviewPins(base, f.tipSHA)
}

// TestPushPRPinsSurviveMergeCommitBeforeSync is the sequence the PR
// route's pin exists for: the PR merges on the remote as a merge commit,
// a stage opened before `moe sync` freshens the branch onto the merge,
// and the release then finds nothing past the base. The pins the push
// took still name the pushed head and its base, and the push Diff's
// range from them is exact.
func TestPushPRPinsSurviveMergeCommitBeforeSync(t *testing.T) {
	f := newPushFixture(t)
	const fakeRemote = "https://github.com/owner/repo.git"
	addInsteadOfRewrite(t, fakeRemote, f.origin)
	gittest.WriteFile(t, filepath.Join(f.root, "projects", f.projectID, "project.json"),
		`{"id":"`+f.projectID+`","submodule":"projects/`+f.projectID+`/src","remote":"`+fakeRemote+`","default_branch":"main"}`+"\n")
	gittest.Run(t, f.root, "add", filepath.Join("projects", f.projectID, "project.json"))
	gittest.Run(t, f.root, "commit", "-m", "use GitHub-shaped remote for --pr test")
	fakeGh(t, nil)
	stubSynthesisWritesCanvas(t, f.root, f.projectID, f.runID,
		"# Push\n\n## PR body\n\nSynthesized body for review.\n\n## Ship readiness\n\nGreen.\n")

	base := f.originHead()
	if stdout, stderr, code := f.runInRoot("sdlc", "push", "--pr", f.projectID+"/"+f.runID); code != 0 {
		t.Fatalf("exit=%d\nstdout=%s\nstderr=%s", code, stdout, stderr)
	}

	// GitHub merges the PR with a merge commit; main moves past the run.
	work := t.TempDir()
	gittest.Run(t, "", "clone", "-b", "main", f.origin, work)
	gittest.Run(t, work, "merge", "--no-ff", "-m", "Merge pull request #99", "origin/"+f.branch)
	gittest.Run(t, work, "push", "origin", "main")
	merge := gittest.HeadSHA(t, work)

	// A stage opened before sync freshens the branch onto the merge.
	freshenRunBranch(f.clonePath, f.branch, "main")
	if got := gittest.Output(t, f.clonePath, "rev-parse", f.branch); got != merge {
		t.Fatalf("freshen left %s at %s, want the merge %s", f.branch, got, merge)
	}

	// Sync reconciles the merged PR and releases the tree.
	md := f.reloadRun()
	md.Status = run.StatusMerged
	if err := run.Save(f.root, md); err != nil {
		t.Fatal(err)
	}
	gittest.Run(t, f.root, "add", run.Dir(f.projectID, f.runID))
	gittest.Run(t, f.root, "commit", "-q", "-m", "merged\n\nMoE-Project: "+f.projectID+"\nMoE-Run: "+f.runID+"\nMoE-Workflow: sdlc\n")
	if err := releaseTestRunWorkspace(t, f.root, md); err != nil {
		t.Fatalf("release: %v", err)
	}
	f.assertReviewPins(base, f.tipSHA)

	canonical := filepath.Join(f.root, project.SubmoduleDir(f.projectID))
	gittest.Run(t, canonical, "fetch", f.origin, "main")
	got, err := rundiff.ShippedRange(canonical, merge, f.tipSHA, base)
	if err != nil {
		t.Fatal(err)
	}
	if want := (rundiff.Shipped{Base: base, Head: merge, Exact: true}); got != want {
		t.Fatalf("shipped range = %+v, want %+v", got, want)
	}
}

// TestPushPRPathSynthesizesBeforeExistingPR pins the re-run behavior:
// even when GitHub already has an open PR and `gh pr create` will not
// run, push still refreshes the push canvas before recording/reusing
// the PR.
func TestPushPRPathSynthesizesBeforeExistingPR(t *testing.T) {
	f := newPushFixture(t)
	const fakeRemote = "https://github.com/owner/repo.git"
	const existingURL = "https://github.com/owner/repo/pull/77"
	addInsteadOfRewrite(t, fakeRemote, f.origin)
	gittest.WriteFile(t, filepath.Join(f.root, "projects", f.projectID, "project.json"),
		`{"id":"`+f.projectID+`","submodule":"projects/`+f.projectID+`/src","remote":"`+fakeRemote+`","default_branch":"main"}`+"\n")
	gittest.Run(t, f.root, "add", filepath.Join("projects", f.projectID, "project.json"))
	gittest.Run(t, f.root, "commit", "-m", "use GitHub-shaped remote for existing PR test")

	var synthCalls int
	prev := runStageSession
	runStageSession = func(_, _, docID string, _ stageSessionOpts, _, _ io.Writer) int {
		if docID != "push" {
			t.Fatalf("unexpected docID %q", docID)
		}
		synthCalls++
		canvasPath := filepath.Join(f.root, run.ContentPath(f.projectID, f.runID, "push"))
		if err := os.MkdirAll(filepath.Dir(canvasPath), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(canvasPath, []byte("# Push\n\n## PR body\n\nRefreshed existing PR body.\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		return 0
	}
	t.Cleanup(func() { runStageSession = prev })
	fakeGhExistingPR(t, existingURL)

	stdout, stderr, code := f.runInRoot("sdlc", "push", "--pr", f.projectID+"/"+f.runID)
	if code != 0 {
		t.Fatalf("exit=%d\nstdout=%s\nstderr=%s", code, stdout, stderr)
	}
	if synthCalls != 1 {
		t.Fatalf("synthesis calls = %d, want 1", synthCalls)
	}
	if !strings.Contains(stdout, "existing PR: "+existingURL) {
		t.Fatalf("expected existing PR URL in stdout, got:\n%s", stdout)
	}
	body := lastCommitMessage(t, f.root)
	if !strings.Contains(body, "MoE-PR: "+existingURL) {
		t.Fatalf("MoE-PR trailer should record existing PR:\n%s", body)
	}
	canvas, err := os.ReadFile(filepath.Join(f.root, run.ContentPath(f.projectID, f.runID, "push")))
	if err != nil {
		t.Fatalf("read push canvas: %v", err)
	}
	if !strings.Contains(string(canvas), "Refreshed existing PR body.") {
		t.Fatalf("existing PR path should refresh push canvas, got:\n%s", canvas)
	}
}

// TestExtractMarkdownSection pins the slicing helper writePRBodyFile
// uses to pull `## PR body` out of the push canvas. The skeleton has
// a fixed shape, so the helper doesn't need a real markdown parser —
// but the line-by-line semantics ("section ends at next `## ` or
// EOF, contents trimmed") have to stay honest, since they're what
// ends up on the PR.
func TestExtractMarkdownSection(t *testing.T) {
	const canvas = `# Push

## PR body

Body line 1.

Body line 2.

## Ship readiness

Green.

## Conflicts surfaced
`
	if got, want := extractMarkdownSection(canvas, "PR body"), "Body line 1.\n\nBody line 2."; got != want {
		t.Fatalf("PR body section = %q, want %q", got, want)
	}
	if got, want := extractMarkdownSection(canvas, "Ship readiness"), "Green."; got != want {
		t.Fatalf("Ship readiness section = %q, want %q", got, want)
	}
	// Final section: extends to EOF and trims trailing whitespace.
	if got, want := extractMarkdownSection(canvas, "Conflicts surfaced"), ""; got != want {
		t.Fatalf("empty trailing section = %q, want %q", got, want)
	}
	// Missing section returns "".
	if got := extractMarkdownSection(canvas, "Nope"); got != "" {
		t.Fatalf("missing section = %q, want \"\"", got)
	}
}

// TestWritePRBodyFile exercises the helper openPRPath uses after
// synthesis writes the push canvas: read push/content.md, slice out
// `## PR body`, drop the content in a tempfile gh pr create can pass
// to --body-file.
func TestWritePRBodyFile(t *testing.T) {
	root := t.TempDir()
	md := &run.Metadata{Project: "tele", ID: "fix-it"}
	canvasPath := filepath.Join(root, run.ContentPath(md.Project, md.ID, "push"))
	if err := os.MkdirAll(filepath.Dir(canvasPath), 0o755); err != nil {
		t.Fatal(err)
	}
	const canvas = "# Push\n\n## PR body\n\nFinal body for the reviewer.\n\n## Ship readiness\n\nGreen.\n"
	if err := os.WriteFile(canvasPath, []byte(canvas), 0o644); err != nil {
		t.Fatal(err)
	}

	path, cleanup, err := writePRBodyFile(root, md)
	if err != nil {
		t.Fatalf("writePRBodyFile: %v", err)
	}
	defer cleanup()
	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read tempfile: %v", err)
	}
	if want := "Final body for the reviewer."; string(got) != want {
		t.Fatalf("body file = %q, want %q", string(got), want)
	}
	cleanup()
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("cleanup did not remove tempfile %s: stat err=%v", path, err)
	}
}

// TestWritePRBodyFileSeededTemplate: the body a new PR would publish
// is refused only when the whole trimmed `## PR body` section is the
// skeleton's seed. Other nonempty Markdown — a parenthetical summary,
// prose quoting the seed on its own line — passes through as the exact
// trimmed bytes, with later sections left out.
func TestWritePRBodyFileSeededTemplate(t *testing.T) {
	seed := extractMarkdownSection(pushCanvasSkeleton, "PR body")
	if seed == "" || !strings.HasPrefix(seed, "(agent fills:") {
		t.Fatalf("skeleton seed = %q", seed)
	}
	quoted := "Refuse the seeded body.\n\nThe template line was:\n\n" + seed + "\n\nIt no longer reaches GitHub."
	for _, tc := range []struct {
		name, canvas, want, err string
	}{
		{name: "real skeleton", canvas: pushCanvasSkeleton, err: "still holds the seeded template"},
		{name: "seed with surrounding whitespace",
			canvas: "# Push\n\n## PR body\n\n\n   " + seed + "  \t\n\n\n## Ship readiness\n\nGreen.\n",
			err:    "still holds the seeded template"},
		{name: "blank section", canvas: "# Push\n\n## PR body\n\n   \n\n## Ship readiness\n\nGreen.\n", err: "has no `## PR body` section"},
		{name: "parenthetical description",
			canvas: "# Push\n\n## PR body\n\n(Refuses the seeded push body before gh pr create.)\n\n## Ship readiness\n\nGreen.\n",
			want:   "(Refuses the seeded push body before gh pr create.)"},
		{name: "multiline description quoting the seed",
			canvas: "# Push\n\n## PR body\n\n" + quoted + "\n\n## Ship readiness\n\n" + seed + "\n\n## Conflicts surfaced\n\nNone.\n",
			want:   quoted},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			t.Setenv("TMPDIR", t.TempDir())
			md := &run.Metadata{Project: "tele", ID: "fix-it", Workflow: "sdlc"}
			canvasPath := filepath.Join(root, run.ContentPath(md.Project, md.ID, "push"))
			if err := os.MkdirAll(filepath.Dir(canvasPath), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(canvasPath, []byte(tc.canvas), 0o644); err != nil {
				t.Fatal(err)
			}
			path, cleanup, err := writePRBodyFile(root, md)
			if tc.err != "" {
				if err == nil {
					cleanup()
					t.Fatalf("expected %q, got body file %s", tc.err, path)
				}
				for _, want := range []string{tc.err, canvasPath} {
					if !strings.Contains(err.Error(), want) {
						t.Fatalf("error %q missing %q", err, want)
					}
				}
				if tc.err == "still holds the seeded template" {
					for _, want := range []string{"already published", "no PR was opened", "`moe sdlc push --pr tele/fix-it`"} {
						if !strings.Contains(err.Error(), want) {
							t.Fatalf("error %q missing %q", err, want)
						}
					}
				}
				if left, _ := filepath.Glob(filepath.Join(os.TempDir(), "moe-pr-body-*")); len(left) != 0 {
					t.Fatalf("refusal left tempfiles: %v", left)
				}
				return
			}
			if err != nil {
				t.Fatalf("writePRBodyFile: %v", err)
			}
			defer cleanup()
			got, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			if string(got) != tc.want {
				t.Fatalf("body file = %q, want %q", got, tc.want)
			}
		})
	}
}

// TestWritePRBodyFileMissingCanvas: synthesis was supposed to write
// the push canvas just above; if it's missing the helper surfaces a
// clear error instead of silently degrading to an empty PR body.
func TestWritePRBodyFileMissingCanvas(t *testing.T) {
	root := t.TempDir()
	md := &run.Metadata{Project: "tele", ID: "fix-it"}
	_, _, err := writePRBodyFile(root, md)
	if err == nil {
		t.Fatal("expected error when push canvas is missing")
	}
	if !strings.Contains(err.Error(), "push canvas") {
		t.Fatalf("expected error to mention push canvas, got: %v", err)
	}
}

// TestWritePRBodyFileMissingSection: a push canvas without a `## PR
// body` heading (degenerate synthesis output) is an error, not a
// soft fallback. The PR opens with whatever synthesis produced or it
// doesn't open at all — silently shipping a blank body is the worst
// case.
func TestWritePRBodyFileMissingSection(t *testing.T) {
	root := t.TempDir()
	md := &run.Metadata{Project: "tele", ID: "fix-it"}
	canvasPath := filepath.Join(root, run.ContentPath(md.Project, md.ID, "push"))
	if err := os.MkdirAll(filepath.Dir(canvasPath), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(canvasPath, []byte("# Push\n\n## Ship readiness\n\nGreen.\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	_, _, err := writePRBodyFile(root, md)
	if err == nil {
		t.Fatal("expected error when `## PR body` section is missing")
	}
	if !strings.Contains(err.Error(), "PR body") {
		t.Fatalf("expected error to mention PR body, got: %v", err)
	}
}

// TestWriteMechanicalPushNoteNamesEachBuildCanvas: build is
// directory-form, so the note carries one line per declared file — a
// present test.md reads as a record, a missing code.md says so.
func TestWriteMechanicalPushNoteNamesEachBuildCanvas(t *testing.T) {
	root := t.TempDir()
	md := &run.Metadata{Project: "tele", ID: "fix-it", Workflow: "sdlc"}
	testPath := filepath.Join(root, run.ContentFilePath(md.Project, md.ID, "build", "test.md"))
	if err := os.MkdirAll(filepath.Dir(testPath), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(testPath, []byte("## What was verified\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	rel, err := writeMechanicalPushNote(root, md)
	if err != nil {
		t.Fatalf("writeMechanicalPushNote: %v", err)
	}
	if rel != run.ContentPath(md.Project, md.ID, "push") {
		t.Fatalf("rel path = %q, want push content path", rel)
	}
	canvas, err := os.ReadFile(filepath.Join(root, rel))
	if err != nil {
		t.Fatalf("read push note: %v", err)
	}
	got := string(canvas)
	if !strings.Contains(got, "Build-stage record: `projects/tele/runs/fix-it/documents/build/content/test.md`.") {
		t.Fatalf("push note should name present test.md, got:\n%s", got)
	}
	if !strings.Contains(got, "No build-stage canvas was present at `projects/tele/runs/fix-it/documents/build/content/code.md`.") {
		t.Fatalf("push note should name the missing code.md, got:\n%s", got)
	}
}

// TestWriteMechanicalPushNoteEnumeratesWorkflowStages is the regression
// this run closes: the records block is sourced from the workflow's own
// stages, so the design and review canvases get named instead of being
// silently omitted. Present stages render as "record" lines; the push
// doc itself is skipped.
func TestWriteMechanicalPushNoteEnumeratesWorkflowStages(t *testing.T) {
	root := t.TempDir()
	md := &run.Metadata{Project: "tele", ID: "fix-it", Workflow: "sdlc"}
	writeBuildCanvas(t, root, md, "code.md", "# code\n")
	for _, stage := range []string{"design", "review"} {
		p := filepath.Join(root, run.ContentPath(md.Project, md.ID, stage))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte("# "+stage+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	rel, err := writeMechanicalPushNote(root, md)
	if err != nil {
		t.Fatalf("writeMechanicalPushNote: %v", err)
	}
	canvas, err := os.ReadFile(filepath.Join(root, rel))
	if err != nil {
		t.Fatalf("read push note: %v", err)
	}
	got := string(canvas)
	for _, want := range []string{
		"Design-stage record: `projects/tele/runs/fix-it/documents/design/content.md`.",
		"Build-stage record: `projects/tele/runs/fix-it/documents/build/content/code.md`.",
		"Review-stage record: `projects/tele/runs/fix-it/documents/review/content.md`.",
		"No build-stage canvas was present at `projects/tele/runs/fix-it/documents/build/content/test.md`.",
	} {
		if !strings.Contains(got, want) {
			t.Fatalf("push note missing %q:\n%s", want, got)
		}
	}
	// The push doc itself is never listed as one of its own records.
	if strings.Contains(got, "Push-stage record") {
		t.Fatalf("push note should not list the push stage as a record, got:\n%s", got)
	}
}

// TestRunPushSynthesisSessionLeavesModelToAgentDefault asserts the
// headless synthesis session no longer carries a push-specific cheap
// model override. PR synthesis uses the same agent model policy as
// normal build/review execution.
func TestRunPushSynthesisSessionLeavesModelToAgentDefault(t *testing.T) {
	t.Setenv("MOE_HOME", newTestBureaucracy(t))

	var captured stageSessionOpts
	prev := runStageSession
	runStageSession = func(_, _, docID string, opts stageSessionOpts, _, _ io.Writer) int {
		if docID != "push" {
			t.Fatalf("unexpected docID %q", docID)
		}
		captured = opts
		return 0
	}
	t.Cleanup(func() { runStageSession = prev })

	if code, _ := runPushSynthesisSession("tele", "fix-it", pushSynthesisPin{}, io.Discard, io.Discard); code != 0 {
		t.Fatalf("synthesis session exit=%d, want 0", code)
	}
	if captured.Model != "" {
		t.Fatalf("Model = %q, want empty agent default", captured.Model)
	}
	if !captured.Headless {
		t.Errorf("Headless: want true")
	}
}

// stubSynthesisWritesCanvas swaps runStageSession for a stub that
// writes the given canvas content to push/content.md and returns 0 —
// what `runPushSynthesisSession` does on the happy path, minus the
// actual claude turn. Tests that drive push through runPush use this so
// PR-only synthesis produces the canvas writePRBodyFile expects
// without spinning up a real session worktree.
// Restores the original on cleanup. Canvas content should be a full
// canvas including `## PR body` so writePRBodyFile finds a section to
// extract.
func stubSynthesisWritesCanvas(t *testing.T, root, projectID, runID, canvas string) {
	t.Helper()
	prev := runStageSession
	runStageSession = func(_, _, docID string, _ stageSessionOpts, _, _ io.Writer) int {
		if docID != "push" {
			t.Fatalf("stubSynthesisWritesCanvas: unexpected docID %q (only push expected)", docID)
		}
		canvasPath := filepath.Join(root, run.ContentPath(projectID, runID, "push"))
		if err := os.MkdirAll(filepath.Dir(canvasPath), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(canvasPath, []byte(canvas), 0o644); err != nil {
			t.Fatal(err)
		}
		return 0
	}
	t.Cleanup(func() { runStageSession = prev })
}

// addInsteadOfRewrite appends a `url.<real>.insteadOf = <fake>` to the
// scoped GIT_CONFIG_GLOBAL newTestBureaucracy set up. Lets tests use
// GitHub-shaped URLs in project.json while git actually pushes to a
// local bare repo.
func addInsteadOfRewrite(t *testing.T, fake, real string) {
	t.Helper()
	cfg := os.Getenv("GIT_CONFIG_GLOBAL")
	if cfg == "" {
		t.Fatal("GIT_CONFIG_GLOBAL not set — newTestBureaucracy should have set it")
	}
	f, err := os.OpenFile(cfg, os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	fmt.Fprintf(f, "[url \"%s\"]\n\tinsteadOf = %s\n", real, fake)
}

func fakeGhExistingPR(t *testing.T, url string) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("shell shim gh fake only works on unix-y OSes")
	}
	dir := t.TempDir()
	script := `#!/bin/sh
set -e
if [ "$1" = "pr" ] && [ "$2" = "list" ]; then
  echo '[{"url":"` + url + `"}]'
  exit 0
fi
if [ "$1" = "pr" ] && [ "$2" = "create" ]; then
  echo "unexpected gh pr create" >&2
  exit 9
fi
# A pushed run's walk pins its ship to the recorded PR, read here.
if [ "$1" = "pr" ] && [ "$2" = "view" ] && [ "$3" = "` + url + `" ]; then
  echo '{"state":"OPEN","url":"` + url + `","headRefOid":"fake-pr-head","statusCheckRollup":[]}'
  exit 0
fi
echo "fake gh existing PR: unsupported invocation: $*" >&2
exit 2
`
	ghPath := filepath.Join(dir, "gh")
	if err := os.WriteFile(ghPath, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	origPath := os.Getenv("PATH")
	t.Setenv("PATH", dir+string(os.PathListSeparator)+origPath)
}

// TestPushIdempotentOnMergedRun: a rerun on a merged run is a no-op
// that prints the MoE-Merged SHA and exits 0. Mirrors today's
// "existing PR" pattern.
func TestPushIdempotentOnMergedRun(t *testing.T) {
	f := newPushFixture(t)
	f.writeReviewGate(blockedPushReview)

	stdout, stderr, code := f.runInRoot("sdlc", "push", "--force", f.projectID+"/"+f.runID)
	if code != 0 {
		t.Fatalf("first push: exit=%d stderr=%s", code, stderr)
	}
	_ = stdout

	stdout, stderr, code = f.runInRoot("sdlc", "push", f.projectID+"/"+f.runID)
	if code != 0 {
		t.Fatalf("rerun: exit=%d stderr=%s", code, stderr)
	}
	if !strings.Contains(stdout, "already merged") {
		t.Fatalf("expected 'already merged' notice, got: %s", stdout)
	}
	if !strings.Contains(stdout, git.ShortSHA(f.tipSHA)) {
		t.Fatalf("expected merge SHA in rerun output, got: %s", stdout)
	}
}

// TestPushIdempotentOnClosedRun: a rerun on a closed run prints
// "already closed" and exits 0.
func TestPushIdempotentOnClosedRun(t *testing.T) {
	f := newPushFixture(t)
	f.writeReviewGate(blockedPushReview)

	// Fake a StatusClosed by writing run.json directly and committing.
	md := f.reloadRun()
	md.Status = run.StatusClosed
	if err := run.Save(f.root, md); err != nil {
		t.Fatal(err)
	}
	gittest.Run(t, f.root, "add", filepath.Join("projects", f.projectID, "runs", f.runID, "run.json"))
	gittest.Run(t, f.root, "commit", "-m", "sync: close\n\nMoE-Run: "+f.runID+"\nMoE-Closed: https://example.com/pr/1\n")

	stdout, stderr, code := f.runInRoot("sdlc", "push", f.projectID+"/"+f.runID)
	if code != 0 {
		t.Fatalf("rerun: exit=%d stderr=%s", code, stderr)
	}
	if !strings.Contains(stdout, "already closed") {
		t.Fatalf("expected 'already closed' notice, got: %s", stdout)
	}
}

// TestPushPRSynthesisFailureBlocksPRCreation: PR-only synthesis runs
// after the branch is pushed but before PR creation. A failed synthesis
// must leave origin/main untouched and keep the run in progress.
func TestPushPRSynthesisFailureBlocksPRCreation(t *testing.T) {
	f := newPushFixture(t)

	canary := filepath.Join(t.TempDir(), "hook-ran")
	writeHookScript(t, f.root, f.projectID, "pre-push", "10-canary.sh", `#!/bin/sh
touch "`+canary+`"
`)

	prev := runStageSession
	runStageSession = func(_, _, docID string, _ stageSessionOpts, _, _ io.Writer) int {
		if docID != "push" {
			t.Fatalf("unexpected docID %q", docID)
		}
		return 42
	}
	t.Cleanup(func() { runStageSession = prev })

	mainBefore := f.originHead()
	stdout, stderr, code := f.runInRoot("sdlc", "push", "--pr", f.projectID+"/"+f.runID)
	if code != 42 {
		t.Fatalf("exit=%d, want synthesis exit 42\nstdout=%s\nstderr=%s", code, stdout, stderr)
	}
	if got := f.originHead(); got != mainBefore {
		t.Fatalf("origin/main must not advance when PR synthesis fails: want %s, got %s", mainBefore, got)
	}
	if _, err := os.Stat(canary); err != nil {
		t.Fatalf("pre-push hook should run before PR synthesis; stat err=%v", err)
	}
	if md := f.reloadRun(); md.Status != run.StatusInProgress {
		t.Fatalf("status should remain in_progress after synthesis failure, got %s", md.Status)
	}
}

// TestPromptPushNextStageAcceptsMergeChoice: feeding "m\n" on stdin
// runs push with --merge.
//
// The flag is the regression pin. Bare push follows the project's ship
// setting, so an unflagged dispatch here would open a PR on a
// pr-default project — the exact inversion of the key the operator
// pressed, and silent.
func TestPromptPushNextStageAcceptsMergeChoice(t *testing.T) {
	got := capturePromptDispatch(t, "m\n")
	if !got.ran {
		t.Fatalf("expected push to be dispatched")
	}
	if len(got.args) != 2 || got.args[0] != "--merge" || got.args[1] != "tele/fix-it" {
		t.Fatalf("merge path: expected [--merge, project/run], got %v", got.args)
	}
}

// TestPromptPushNextStageAcceptsPRChoice: "p\n" invokes push with
// --pr prepended.
func TestPromptPushNextStageAcceptsPRChoice(t *testing.T) {
	got := capturePromptDispatch(t, "p\n")
	if !got.ran {
		t.Fatalf("expected push to be dispatched")
	}
	if len(got.args) != 2 || got.args[0] != "--pr" || got.args[1] != "tele/fix-it" {
		t.Fatalf("pr path: expected [--pr, project/run], got %v", got.args)
	}
}

// TestPromptPushNextStageCaseInsensitive: uppercase M and P behave
// identically to lowercase.
func TestPromptPushNextStageCaseInsensitive(t *testing.T) {
	for _, in := range []string{"M\n", "P\n"} {
		got := capturePromptDispatch(t, in)
		if !got.ran {
			t.Fatalf("input %q: expected dispatch", in)
		}
	}
}

// TestPromptPushNextStageBlankDeclines: Enter / blank input / "n"
// all decline — no dispatch.
func TestPromptPushNextStageBlankDeclines(t *testing.T) {
	for _, in := range []string{"\n", "n\n", "N\n", "garbage\n"} {
		got := capturePromptDispatch(t, in)
		if got.ran {
			t.Fatalf("input %q: expected decline, but push ran with args %v", in, got.args)
		}
	}
}

// TestPromptPushNextStagePrintsReviewCanvas: the canvas printed above
// the [N/m/p] prompt is the freshest layer on disk, verbatim (no
// header, no decoration), and the chain is review → build. Review wins
// because it is the last gate before push and its verdict is what the
// ship decision is about; build stands in when review never landed. This is the operator's one chance to
// read a canvas at the merge decision.
func TestPromptPushNextStagePrintsReviewCanvas(t *testing.T) {
	// Each case writes every canvas named in `on disk`, then asserts
	// which one the prompt chose — so the later cases pin the fallback
	// order, not just "some canvas prints".
	bodies := map[string]string{
		"review": "## Gate\n\n```json\n{\"status\":\"ready\"}\n```\n",
		"build":  "## What was verified\n\n`go test ./...` passes.\n",
	}
	for _, tc := range []struct {
		name    string
		onDisk  []string
		printed string
	}{
		{"review wins", []string{"review", "build"}, "review"},
		{"build when review is missing", []string{"build"}, "build"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			next := &command{
				Name: "push",
				Run:  func(args []string, _, _ io.Writer) int { return 0 },
			}
			md := &run.Metadata{ID: "fix-it", Project: "tele", Workflow: "sdlc", Status: run.StatusInProgress}

			root := t.TempDir()
			for _, stage := range tc.onDisk {
				if stage == "build" {
					writeBuildCanvas(t, root, md, "test.md", bodies[stage])
					continue
				}
				canvas := filepath.Join(root, run.ContentPath("tele", "fix-it", stage))
				if err := os.MkdirAll(filepath.Dir(canvas), 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(canvas, []byte(bodies[stage]), 0o644); err != nil {
					t.Fatal(err)
				}
			}

			r, w, err := os.Pipe()
			if err != nil {
				t.Fatal(err)
			}
			defer r.Close()
			if _, err := io.WriteString(w, "\n"); err != nil {
				t.Fatal(err)
			}
			w.Close()
			oldStdin := os.Stdin
			os.Stdin = r
			t.Cleanup(func() { os.Stdin = oldStdin })

			var stdout, stderr bytes.Buffer
			if code := promptPushNextStage(next, nil, nil, root, md, "moe sdlc push tele fix-it", &stdout, &stderr); code != 0 {
				t.Fatalf("exit=%d stderr=%s", code, stderr.String())
			}
			got := stdout.String()
			want := bodies[tc.printed]
			if !strings.Contains(got, want) {
				t.Errorf("expected the %s canvas printed verbatim; got:\n%s", tc.printed, got)
			}
			if i, j := strings.Index(got, want), strings.Index(got, "[N/m/p]"); i < 0 || j < 0 || i >= j {
				t.Errorf("canvas should appear above the prompt label; canvas=%d prompt=%d", i, j)
			}
			for stage, body := range bodies {
				if stage != tc.printed && strings.Contains(got, body) {
					t.Errorf("%s canvas leaked into the prompt alongside %s:\n%s", stage, tc.printed, got)
				}
			}
		})
	}
}

// TestPromptPushNextStageMissingCanvasFallsThrough: a missing canvas
// is silent — no header, no error, just the bare prompt. Robust
// against runs that reach the merge gate without a build stage having
// committed (the run was opened against an old layout, or the agent
// truly produced no canvas).
func TestPromptPushNextStageMissingCanvasFallsThrough(t *testing.T) {
	rec := &promptDispatchRecord{}
	next := &command{
		Name: "push",
		Run: func(args []string, _, _ io.Writer) int {
			rec.ran = true
			return 0
		},
	}
	md := &run.Metadata{ID: "fix-it", Project: "tele", Workflow: "sdlc", Status: run.StatusInProgress}

	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	if _, err := io.WriteString(w, "\n"); err != nil {
		t.Fatal(err)
	}
	w.Close()
	oldStdin := os.Stdin
	os.Stdin = r
	t.Cleanup(func() { os.Stdin = oldStdin })

	var stdout, stderr bytes.Buffer
	if code := promptPushNextStage(next, nil, nil, t.TempDir(), md, "moe sdlc push tele fix-it", &stdout, &stderr); code != 0 {
		t.Fatalf("exit=%d stderr=%s", code, stderr.String())
	}
	got := stdout.String()
	if !strings.HasPrefix(strings.TrimLeft(got, "\n"), "next: ") {
		t.Errorf("expected the bare prompt to be the only output; got:\n%s", got)
	}
}

// TestPromptPushNextStageWhitespaceCanvasFallsThrough: a canvas with
// only whitespace is treated the same as missing — the agent didn't
// say anything worth surfacing, so don't decorate the prompt with
// blank lines.
func TestPromptPushNextStageWhitespaceCanvasFallsThrough(t *testing.T) {
	rec := &promptDispatchRecord{}
	next := &command{
		Name: "push",
		Run: func(args []string, _, _ io.Writer) int {
			rec.ran = true
			return 0
		},
	}
	md := &run.Metadata{ID: "fix-it", Project: "tele", Workflow: "sdlc", Status: run.StatusInProgress}

	root := t.TempDir()
	canvas := filepath.Join(root, run.ContentPath("tele", "fix-it", "review"))
	if err := os.MkdirAll(filepath.Dir(canvas), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(canvas, []byte("\n\n   \n"), 0o644); err != nil {
		t.Fatal(err)
	}

	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	if _, err := io.WriteString(w, "\n"); err != nil {
		t.Fatal(err)
	}
	w.Close()
	oldStdin := os.Stdin
	os.Stdin = r
	t.Cleanup(func() { os.Stdin = oldStdin })

	var stdout, stderr bytes.Buffer
	if code := promptPushNextStage(next, nil, nil, root, md, "moe sdlc push tele fix-it", &stdout, &stderr); code != 0 {
		t.Fatalf("exit=%d stderr=%s", code, stderr.String())
	}
	got := stdout.String()
	if strings.HasPrefix(got, "\n") {
		t.Errorf("whitespace canvas should not pad the prompt with blank lines; got:\n%q", got)
	}
}

// promptDispatchRecord captures whether promptPushNextStage invoked
// next.Run and with what args.
type promptDispatchRecord struct {
	ran  bool
	args []string
}

// capturePromptDispatch pipes stdin through promptPushNextStage with a
// stub next command so the test asserts the dispatch shape (or lack
// thereof) without hitting the real push flow.
func capturePromptDispatch(t *testing.T, input string) *promptDispatchRecord {
	t.Helper()
	rec := &promptDispatchRecord{}
	next := &command{
		Name: "push",
		Run: func(args []string, _, _ io.Writer) int {
			rec.ran = true
			rec.args = append([]string(nil), args...)
			return 0
		},
	}
	md := &run.Metadata{ID: "fix-it", Project: "tele", Workflow: "sdlc", Status: run.StatusInProgress}

	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	if _, err := io.WriteString(w, input); err != nil {
		t.Fatal(err)
	}
	w.Close()

	oldStdin := os.Stdin
	os.Stdin = r
	t.Cleanup(func() { os.Stdin = oldStdin })

	var stdout, stderr bytes.Buffer
	// Empty root → no canvas on disk → the prompt skips the cat
	// and falls through to the bare [N/m/p] line, which is what the
	// dispatch-shape assertions below expect.
	code := promptPushNextStage(next, nil, nil, t.TempDir(), md, "moe sdlc push tele fix-it", &stdout, &stderr)
	if code != 0 {
		t.Fatalf("promptPushNextStage exit=%d stderr=%s", code, stderr.String())
	}
	if !strings.Contains(stdout.String(), "[N/m/p]") {
		t.Fatalf("expected [N/m/p] label in prompt, got: %s", stdout.String())
	}
	return rec
}

// TestPromptPushNextStageOffersBackWhenJustFinished: a non-nil back at
// the push prompt grows the label to [N/m/p/b] and the legend to
// "N = decline · m = fast-forward merge · p = open PR · b = back to review".
// Typing `b` dispatches back.Run with [project, run]. Pins the rule that
// the new option is appended (so the existing N-as-default stays).
func TestPromptPushNextStageOffersBackWhenJustFinished(t *testing.T) {
	rec := &promptDispatchRecord{}
	next := &command{
		Name: "push",
		Run: func(args []string, _, _ io.Writer) int {
			rec.ran = true
			rec.args = append([]string(nil), args...)
			return 0
		},
	}
	var backRan bool
	var backArgs []string
	back := &command{
		Name: "review",
		Run: func(args []string, _, _ io.Writer) int {
			backRan = true
			backArgs = append([]string(nil), args...)
			return 0
		},
	}
	md := &run.Metadata{ID: "fix-it", Project: "tele", Workflow: "sdlc", Status: run.StatusInProgress}

	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	if _, err := io.WriteString(w, "b\n"); err != nil {
		t.Fatal(err)
	}
	w.Close()
	oldStdin := os.Stdin
	os.Stdin = r
	t.Cleanup(func() { os.Stdin = oldStdin })

	var stdout, stderr bytes.Buffer
	if code := promptPushNextStage(next, []*command{back}, nil, t.TempDir(), md, "moe sdlc push tele fix-it", &stdout, &stderr); code != 0 {
		t.Fatalf("exit=%d stderr=%s", code, stderr.String())
	}
	got := stdout.String()
	if !strings.Contains(got, "[N/m/p/b]") {
		t.Fatalf("expected [N/m/p/b] label in prompt, got: %q", got)
	}
	if !strings.Contains(got, "N = decline · m = fast-forward merge · p = open PR · b = back to review") {
		t.Fatalf("expected legend with back target in prompt, got: %q", got)
	}
	if rec.ran {
		t.Errorf("`b` must not dispatch push: rec.args=%v", rec.args)
	}
	if !backRan {
		t.Fatalf("expected back to be dispatched, but it was not")
	}
	if got, want := strings.Join(backArgs, " "), "tele/fix-it"; got != want {
		t.Fatalf("back args = %q, want %q", got, want)
	}
}

// TestPromptPushNextStageNoBackWhenNil: a nil back collapses the
// label back to [N/m/p] (no /b) and the legend omits the b row.
// Mirrors TestPromptStageNextStageNoBackWhenNil for the push prompt.
func TestPromptPushNextStageNoBackWhenNil(t *testing.T) {
	rec := &promptDispatchRecord{}
	next := &command{
		Name: "push",
		Run: func(args []string, _, _ io.Writer) int {
			rec.ran = true
			return 0
		},
	}
	md := &run.Metadata{ID: "fix-it", Project: "tele", Workflow: "sdlc", Status: run.StatusInProgress}

	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	if _, err := io.WriteString(w, "b\n"); err != nil {
		t.Fatal(err)
	}
	w.Close()
	oldStdin := os.Stdin
	os.Stdin = r
	t.Cleanup(func() { os.Stdin = oldStdin })

	var stdout, stderr bytes.Buffer
	if code := promptPushNextStage(next, nil, nil, t.TempDir(), md, "moe sdlc push tele fix-it", &stdout, &stderr); code != 0 {
		t.Fatalf("exit=%d stderr=%s", code, stderr.String())
	}
	got := stdout.String()
	if !strings.Contains(got, "[N/m/p]") {
		t.Fatalf("expected [N/m/p] label without /b, got: %q", got)
	}
	if strings.Contains(got, "/b]") {
		t.Fatalf("expected no /b in label, got: %q", got)
	}
	if strings.Contains(got, "b = back") {
		t.Fatalf("expected legend without back entry, got: %q", got)
	}
	if rec.ran {
		t.Errorf("`b` with nil back must not dispatch anything")
	}
}

// TestPromptPushNextStageOffersScuttleWhenRegistered: a non-nil scuttle
// at the push prompt grows the label to [N/x/m/p] (scuttle adjacent to
// the decline default), the legend names "scuttle (close)", and typing
// `x\n` dispatches scuttle.Run([project, run]). Pins the "abandon ship"
// affordance one keystroke from the merge gate, where the design says
// the intent most often forms.
func TestPromptPushNextStageOffersScuttleWhenRegistered(t *testing.T) {
	rec := &promptDispatchRecord{}
	next := &command{
		Name: "push",
		Run: func(args []string, _, _ io.Writer) int {
			rec.ran = true
			rec.args = append([]string(nil), args...)
			return 0
		},
	}
	var scuttleRan bool
	var scuttleArgs []string
	scuttle := &command{
		Name: "close",
		Run: func(args []string, _, _ io.Writer) int {
			scuttleRan = true
			scuttleArgs = append([]string(nil), args...)
			return 0
		},
	}
	md := &run.Metadata{ID: "fix-it", Project: "tele", Workflow: "sdlc", Status: run.StatusInProgress}

	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	if _, err := io.WriteString(w, "x\n"); err != nil {
		t.Fatal(err)
	}
	w.Close()
	oldStdin := os.Stdin
	os.Stdin = r
	t.Cleanup(func() { os.Stdin = oldStdin })

	var stdout, stderr bytes.Buffer
	if code := promptPushNextStage(next, nil, scuttle, t.TempDir(), md, "moe sdlc push tele fix-it", &stdout, &stderr); code != 0 {
		t.Fatalf("exit=%d stderr=%s", code, stderr.String())
	}
	got := stdout.String()
	if !strings.Contains(got, "[N/x/m/p]") {
		t.Fatalf("expected [N/x/m/p] label, got: %q", got)
	}
	if !strings.Contains(got, "x = scuttle (close)") {
		t.Fatalf("expected legend entry for scuttle, got: %q", got)
	}
	if rec.ran {
		t.Errorf("`x` must not dispatch push: rec.args=%v", rec.args)
	}
	if !scuttleRan {
		t.Fatalf("expected scuttle to dispatch on `x`")
	}
	if got, want := strings.Join(scuttleArgs, " "), "tele/fix-it"; got != want {
		t.Fatalf("scuttle args = %q, want %q", got, want)
	}
}

// TestPromptPushNextStageScuttleWithBack: scuttle and back both
// registered produce [N/x/m/p/b] — scuttle adjacent to N, back at the
// tail — and the legend lists both in that order.
func TestPromptPushNextStageScuttleWithBack(t *testing.T) {
	next := &command{
		Name: "push",
		Run:  func(_ []string, _, _ io.Writer) int { return 0 },
	}
	back := &command{
		Name: "review",
		Run:  func(_ []string, _, _ io.Writer) int { return 0 },
	}
	scuttle := &command{
		Name: "close",
		Run:  func(_ []string, _, _ io.Writer) int { return 0 },
	}
	md := &run.Metadata{ID: "fix-it", Project: "tele", Workflow: "sdlc", Status: run.StatusInProgress}

	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	if _, err := io.WriteString(w, "\n"); err != nil {
		t.Fatal(err)
	}
	w.Close()
	oldStdin := os.Stdin
	os.Stdin = r
	t.Cleanup(func() { os.Stdin = oldStdin })

	var stdout, stderr bytes.Buffer
	if code := promptPushNextStage(next, []*command{back}, scuttle, t.TempDir(), md, "moe sdlc push tele fix-it", &stdout, &stderr); code != 0 {
		t.Fatalf("exit=%d stderr=%s", code, stderr.String())
	}
	got := stdout.String()
	if !strings.Contains(got, "[N/x/m/p/b]") {
		t.Fatalf("expected [N/x/m/p/b] label, got: %q", got)
	}
	if !strings.Contains(got, "N = decline · x = scuttle (close) · m = fast-forward merge · p = open PR · b = back to review") {
		t.Fatalf("expected full legend with scuttle adjacent to decline, got: %q", got)
	}
}

// TestPromptPushNextStageNoScuttleWhenNil: a nil scuttle keeps the
// label at [N/m/p] and the legend free of any `x=` entry. `x\n` on
// stdin must not dispatch anything — it falls into the decline arm
// like any other unrecognised input.
func TestPromptPushNextStageNoScuttleWhenNil(t *testing.T) {
	rec := &promptDispatchRecord{}
	next := &command{
		Name: "push",
		Run: func(args []string, _, _ io.Writer) int {
			rec.ran = true
			rec.args = append([]string(nil), args...)
			return 0
		},
	}
	md := &run.Metadata{ID: "fix-it", Project: "tele", Workflow: "sdlc", Status: run.StatusInProgress}

	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	if _, err := io.WriteString(w, "x\n"); err != nil {
		t.Fatal(err)
	}
	w.Close()
	oldStdin := os.Stdin
	os.Stdin = r
	t.Cleanup(func() { os.Stdin = oldStdin })

	var stdout, stderr bytes.Buffer
	if code := promptPushNextStage(next, nil, nil, t.TempDir(), md, "moe sdlc push tele fix-it", &stdout, &stderr); code != 0 {
		t.Fatalf("exit=%d stderr=%s", code, stderr.String())
	}
	got := stdout.String()
	if !strings.Contains(got, "[N/m/p]") {
		t.Fatalf("expected [N/m/p] label without /x, got: %q", got)
	}
	if strings.Contains(got, "/x/") || strings.Contains(got, "/x]") {
		t.Fatalf("expected no /x in label, got: %q", got)
	}
	if strings.Contains(got, "x = scuttle") {
		t.Fatalf("expected legend without scuttle entry, got: %q", got)
	}
	if rec.ran {
		t.Errorf("`x` with nil scuttle must not dispatch push: args=%v", rec.args)
	}
}

// TestPushSynthesisDispatchesHeadlessStage verifies the headless
// push-synthesis session is wired with the right stageSessionOpts
// shape: headless, sandboxed, post-turn chain prompt suppressed, canvas
// skeleton seeded, and no push-specific model override. Stubs runStageSession at the
// seam runPushSynthesisSession goes through.
func TestPushSynthesisDispatchesHeadlessStage(t *testing.T) {
	t.Setenv("MOE_HOME", newTestBureaucracy(t))

	var capturedDoc string
	var capturedOpts stageSessionOpts
	prev := runStageSession
	runStageSession = func(_, _, docID string, opts stageSessionOpts, _, _ io.Writer) int {
		capturedDoc = docID
		capturedOpts = opts
		return 0
	}
	t.Cleanup(func() { runStageSession = prev })

	var stdout, stderr bytes.Buffer
	pin := pushSynthesisPin{head: "pinned", workspace: "/published"}
	if code, _ := runPushSynthesisSession("tele", "fix-it", pin, &stdout, &stderr); code != 0 {
		t.Fatalf("exit=%d stderr=%s", code, stderr.String())
	}
	if capturedDoc != "push" {
		t.Fatalf("docID: want push, got %q", capturedDoc)
	}
	if !capturedOpts.Headless {
		t.Errorf("Headless: want true (synthesis is headless-only)")
	}
	if !capturedOpts.NeedsSandbox {
		t.Errorf("NeedsSandbox: want true (synthesis runs in the run sandbox)")
	}
	if !capturedOpts.EnforceSandboxBoundary || capturedOpts.BoundaryAllowsCommits ||
		capturedOpts.pushSynthesis == nil || *capturedOpts.pushSynthesis != pin {
		t.Errorf("synthesis did not receive strict boundary and pin: %+v", capturedOpts)
	}
	if !capturedOpts.SkipNextStage {
		t.Errorf("SkipNextStage: want true (synthesis sits inside a larger flow)")
	}
	if capturedOpts.CanvasSkeleton == "" {
		t.Errorf("CanvasSkeleton: want non-empty (push canvas seeded with structural headings)")
	}
	if capturedOpts.Model != "" {
		t.Errorf("Model: want empty agent default, got %q", capturedOpts.Model)
	}
}

// TestPromptPushNextStageIgnoresPushCanvas pins the rule that the
// ship gate's preamble doesn't fall back to push/content.md.
// Synthesis runs inside the chosen push command, not at chain-prompt
// time, so by the time the operator reads this preamble the push canvas
// (if any) may be left over from a prior push attempt — stale relative
// to whatever the operator's about to do. Review → build is the live story.
func TestPromptPushNextStageIgnoresPushCanvas(t *testing.T) {
	next := &command{
		Name: "push",
		Run:  func(_ []string, _, _ io.Writer) int { return 0 },
	}
	md := &run.Metadata{ID: "fix-it", Project: "tele", Workflow: "sdlc", Status: run.StatusInProgress}

	root := t.TempDir()
	const testBody = "## What was verified\n\nLive build test.md — this is what should appear.\n"
	writeBuildCanvas(t, root, md, "test.md", testBody)
	pushCanvas := filepath.Join(root, run.ContentPath("tele", "fix-it", "push"))
	if err := os.MkdirAll(filepath.Dir(pushCanvas), 0o755); err != nil {
		t.Fatal(err)
	}
	const pushBody = "## PR body\n\nStale push canvas — should NOT appear above the gate.\n"
	if err := os.WriteFile(pushCanvas, []byte(pushBody), 0o644); err != nil {
		t.Fatal(err)
	}

	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	if _, err := io.WriteString(w, "\n"); err != nil {
		t.Fatal(err)
	}
	w.Close()
	oldStdin := os.Stdin
	os.Stdin = r
	t.Cleanup(func() { os.Stdin = oldStdin })

	var stdout, stderr bytes.Buffer
	if code := promptPushNextStage(next, nil, nil, root, md, "moe sdlc push tele fix-it", &stdout, &stderr); code != 0 {
		t.Fatalf("exit=%d stderr=%s", code, stderr.String())
	}
	got := stdout.String()
	if !strings.Contains(got, testBody) {
		t.Errorf("build test.md body should appear above the gate:\n%s", got)
	}
	if strings.Contains(got, pushBody) {
		t.Errorf("push canvas body must not appear at the ship gate:\n%s", got)
	}
}

// writeHookScript drops an executable script into
// projects/<p>/hooks/<event>.d/. Returns the absolute path.
func writeHookScript(t *testing.T, root, projectID, event, name, body string) string {
	t.Helper()
	dir := filepath.Join(root, "projects", projectID, "hooks", event+".d")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, name)
	if err := os.WriteFile(path, []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}
	return path
}

// TestPushProjectHookSeesSandboxAndEnv drops a pre-push.d script
// that snapshots its CWD-evidence and key MOE_* env vars, then runs
// push. The canary file confirms the script ran with CWD = sandbox
// clone (it observes feature.txt, the run-branch's only added file)
// and the dispatcher exported the documented env contract.
func TestPushProjectHookSeesSandboxAndEnv(t *testing.T) {
	f := newPushFixture(t)

	canary := filepath.Join(t.TempDir(), "canary.txt")
	body := fmt.Sprintf(`#!/bin/sh
{
  echo "feature_seen=$([ -f feature.txt ] && echo 1 || echo 0)"
  echo "MOE_PROJECT=$MOE_PROJECT"
  echo "MOE_RUN=$MOE_RUN"
  echo "MOE_DOCUMENT=$MOE_DOCUMENT"
  echo "MOE_WORKFLOW=$MOE_WORKFLOW"
  echo "MOE_SANDBOX=$MOE_SANDBOX"
  echo "MOE_BUREAUCRACY=$MOE_BUREAUCRACY"
  echo "MOE_TARGET_BRANCH=$MOE_TARGET_BRANCH"
} > %q
`, canary)
	writeHookScript(t, f.root, f.projectID, "pre-push", "10-canary.sh", body)

	stdout, stderr, code := f.runInRoot("sdlc", "push", f.projectID+"/"+f.runID)
	if code != 0 {
		t.Fatalf("exit=%d\nstdout=%s\nstderr=%s", code, stdout, stderr)
	}

	got, err := os.ReadFile(canary)
	if err != nil {
		t.Fatalf("read canary: %v", err)
	}
	canaryStr := string(got)
	if !strings.Contains(canaryStr, "feature_seen=1") {
		t.Errorf("hook CWD: feature.txt not observable from $PWD, canary:\n%s", canaryStr)
	}
	for _, want := range []string{
		"MOE_PROJECT=" + f.projectID,
		"MOE_RUN=" + f.runID,
		"MOE_DOCUMENT=push",
		"MOE_WORKFLOW=sdlc",
		"MOE_SANDBOX=" + f.clonePath,
		"MOE_BUREAUCRACY=" + f.root,
		"MOE_TARGET_BRANCH=main",
	} {
		if !strings.Contains(canaryStr, want) {
			t.Errorf("hook env: want %q in canary:\n%s", want, canaryStr)
		}
	}
	if !strings.Contains(stdout, "pre-push hooks:") {
		t.Errorf("stdout missing pre-push section header:\n%s", stdout)
	}
	if !strings.Contains(stdout, "→ 10-canary.sh") {
		t.Errorf("stdout missing per-script start marker:\n%s", stdout)
	}
}

// TestPushRunsBuiltinsBeforeProjectHooks pins the post-rebase ordering:
// built-ins fire first, then project scripts. The motivating bug — a
// concurrent edit to reorderFlags's signature passing local `go vet`
// against the pre-rebase tree, then breaking CI on the post-rebase one
// — only stays fixed if scripts vet what's about to be pushed.
//
// Both kinds of hook append a tag to the same file; the tag order is
// the assertion.
func TestPushRunsBuiltinsBeforeProjectHooks(t *testing.T) {
	f := newPushFixture(t)

	orderFile := filepath.Join(t.TempDir(), "order.txt")

	prev := builtinHooks[hookEventPrePush]
	tracker := builtinHook{
		Name: "test-tracker",
		Run: func(_ hookEnv, _, _ io.Writer) (map[string]string, error) {
			fh, err := os.OpenFile(orderFile, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
			if err != nil {
				return nil, err
			}
			defer fh.Close()
			_, err = fh.WriteString("builtin\n")
			return nil, err
		},
	}
	// Prepend so the tracker fires before the real rebase built-in. We
	// only need to record one builtin tag — the assertion is "any
	// builtin before any script."
	builtinHooks[hookEventPrePush] = append([]builtinHook{tracker}, prev...)
	t.Cleanup(func() { builtinHooks[hookEventPrePush] = prev })

	writeHookScript(t, f.root, f.projectID, "pre-push", "10-tracker.sh", fmt.Sprintf(`#!/bin/sh
echo "script" >> %q
`, orderFile))

	stdout, stderr, code := f.runInRoot("sdlc", "push", f.projectID+"/"+f.runID)
	if code != 0 {
		t.Fatalf("exit=%d\nstdout=%s\nstderr=%s", code, stdout, stderr)
	}

	contents, err := os.ReadFile(orderFile)
	if err != nil {
		t.Fatalf("read order file: %v", err)
	}
	got := strings.TrimSpace(string(contents))
	want := "builtin\nscript"
	if got != want {
		t.Fatalf("hook order: want %q, got %q", want, got)
	}
}

func TestPrePushBuiltinsRebaseThenDevEnv(t *testing.T) {
	hooks := builtinHooks[hookEventPrePush]
	if len(hooks) < 2 {
		t.Fatalf("pre-push builtins = %v", hooks)
	}
	if hooks[0].Name != "rebase-onto-default" || hooks[1].Name != "dev-env" {
		t.Fatalf("pre-push builtin order = %q, %q", hooks[0].Name, hooks[1].Name)
	}
}

func TestPushRefreshesDevEnvBeforeProjectHooks(t *testing.T) {
	f := newPushFixture(t)

	setup := filepath.Join(f.root, project.Dir(f.projectID), "hooks", devEnvDirRel, "10-env.sh")
	gittest.WriteFile(t, setup, "#!/bin/sh\nprintf 'GEN=v2\\n'\n")
	if err := os.Chmod(setup, 0o755); err != nil {
		t.Fatal(err)
	}
	writeHookScript(t, f.root, f.projectID, "dev-env-teardown", "10-env.sh", "#!/bin/sh\nexit 0\n")
	gittest.Run(t, f.root, "add", "-A")
	gittest.Run(t, f.root, "commit", "-m",
		"update dev env\n\nMoE-Project: "+f.projectID+"\nMoE-Run: "+f.runID+"\n")

	receipt := filepath.Join(t.TempDir(), "receipt")
	writeHookScript(t, f.root, f.projectID, "pre-push", "10-read-env.sh", fmt.Sprintf(`#!/bin/sh
printf 'project-hook:%%s\n' "$GEN" > %q
`, receipt))
	gittest.Run(t, f.root, "add", "-A")
	gittest.Run(t, f.root, "commit", "-m", "add project gate")

	stdout, stderr, code := f.runInRoot("sdlc", "push", f.projectID+"/"+f.runID)
	if code != 0 {
		t.Fatalf("exit=%d\nstdout=%s\nstderr=%s", code, stdout, stderr)
	}
	body, err := os.ReadFile(receipt)
	if err != nil {
		t.Fatal(err)
	}
	if got, want := string(body), "project-hook:v2\n"; got != want {
		t.Fatalf("project hook receipt = %q, want %q", got, want)
	}
}

func TestPushDevEnvFailureStopsProjectHooksAndPublication(t *testing.T) {
	f := newPushFixture(t)

	setup := filepath.Join(f.root, project.Dir(f.projectID), "hooks", devEnvDirRel, "10-fail.sh")
	gittest.WriteFile(t, setup, "#!/bin/sh\nexit 7\n")
	if err := os.Chmod(setup, 0o755); err != nil {
		t.Fatal(err)
	}
	receipt := filepath.Join(t.TempDir(), "receipt")
	writeHookScript(t, f.root, f.projectID, "pre-push", "10-must-not-run.sh", "#!/bin/sh\ntouch "+receipt+"\n")
	gittest.Run(t, f.root, "add", "-A")
	gittest.Run(t, f.root, "commit", "-m",
		"break dev env\n\nMoE-Project: "+f.projectID+"\nMoE-Run: "+f.runID+"\n")
	mainBefore := f.originHead()

	stdout, stderr, code := f.runInRoot("sdlc", "push", f.projectID+"/"+f.runID)
	if code == 0 {
		t.Fatalf("push should fail\nstdout=%s\nstderr=%s", stdout, stderr)
	}
	if _, err := os.Stat(receipt); !os.IsNotExist(err) {
		t.Fatalf("project hook ran after dev-env failure: %v", err)
	}
	if got := f.originHead(); got != mainBefore {
		t.Fatalf("origin main advanced: got %s want %s", got, mainBefore)
	}
}

// TestPushHookFailureChainsBackToBuildSession asserts a non-zero
// project hook halts push, surfaces the captured output via the
// generic chain-back, leaves origin / sandbox / run state untouched,
// and exits non-zero.
func TestPushHookFailureChainsBackToBuildSession(t *testing.T) {
	f := newPushFixture(t)
	f.writeReviewGate(blockedPushReview)

	writeHookScript(t, f.root, f.projectID, "pre-push", "10-fail.sh", `#!/bin/sh
printf 'intentional hook output\n  continued output\n\n'
exit 7
`)

	var captured *hookFailure
	var capturedRun *run.Metadata
	prev := openCodeSessionForHookFailure
	openCodeSessionForHookFailure = func(md *run.Metadata, fail *hookFailure, headless bool, _, _ io.Writer) (int, error) {
		if headless {
			t.Fatalf("standalone push should open interactive hook recovery")
		}
		capturedRun = md
		captured = fail
		return 1, &pushDeferredError{Recovery: "hook-failure", Project: md.Project, Run: md.ID}
	}
	t.Cleanup(func() { openCodeSessionForHookFailure = prev })

	mainBefore := f.originHead()
	stdout, stderr, code := f.runInRoot("sdlc", "push", "--force", f.projectID+"/"+f.runID)
	if code == 0 {
		t.Fatalf("expected non-zero exit on hook failure; stdout=%s stderr=%s", stdout, stderr)
	}
	if captured == nil {
		t.Fatal("expected chain-back to be invoked with hook failure context")
	}
	if capturedRun == nil || capturedRun.ID != f.runID {
		t.Fatalf("chain-back run.Metadata: want id=%s, got %#v", f.runID, capturedRun)
	}
	if captured.event != hookEventPrePush {
		t.Fatalf("event: want %q, got %q", hookEventPrePush, captured.event)
	}
	if !strings.HasSuffix(captured.script, "10-fail.sh") {
		t.Fatalf("script: want suffix 10-fail.sh, got %q", captured.script)
	}
	const output = "intentional hook output\n  continued output\n\n"
	if captured.output != output {
		t.Fatalf("captured output = %q, want %q", captured.output, output)
	}

	if got := f.originHead(); got != mainBefore {
		t.Fatalf("origin/main must not advance on hook failure: want %s, got %s", mainBefore, got)
	}
	if f.originHasRef("refs/heads/" + f.branch) {
		t.Fatal("run branch must not reach origin on hook failure")
	}
	if !sandbox.Exists(f.root, f.projectID, f.runID) {
		t.Fatalf("sandbox must remain on hook failure so the agent can fix")
	}
	if md := f.reloadRun(); md.Status != run.StatusInProgress {
		t.Fatalf("status should remain in_progress on hook failure, got %s", md.Status)
	}

	kickoff := buildHookFailureKickoff("sdlc", captured)
	if !strings.Contains(kickoff, "10-fail.sh") {
		t.Fatalf("kickoff missing script name: %s", kickoff)
	}
	if !strings.Contains(kickoff, output) {
		t.Fatalf("kickoff missing captured output: %s", kickoff)
	}
	if !strings.Contains(kickoff, "moe sdlc push") {
		t.Fatalf("kickoff missing `moe sdlc push`: %s", kickoff)
	}
	for _, want := range []string{"committed fix in the sandbox", "the harness offers or retries push"} {
		if !strings.Contains(kickoff, want) {
			t.Fatalf("kickoff missing %q: %s", want, kickoff)
		}
	}
}

// TestChainBackPropagatesStageExitAndChainsForward verifies the
// design contract for both chain-backs: drop the inner runStageSession's
// exit code straight through, and chain forward to push next — so a
// clean interactive fix-and-commit lets the workflow's `next: moe <wf>
// push` prompt fire (NextStageOverride: "push"), while a headless
// recovery suppresses the prompt (SkipNextStage: headless) and returns
// to the cascade's push retry loop.
//
// Stubs runStageSession so the chain-back closures can be exercised
// without spinning a real session worktree, and asserts the opts the
// closure passes through (SkipNextStage tracks headless,
// NextStageOverride="push", docID="build", sandbox on). A headless
// recovery also has to leave build stamped before it hands back.
func TestChainBackPropagatesStageExitAndChainsForward(t *testing.T) {
	cases := []struct {
		name         string
		invoke       func(md *run.Metadata) (int, error)
		stubReturns  int
		wantRecovery string
		unstamped    bool
		wantHeadless bool
	}{
		{
			name: "hook failure",
			invoke: func(md *run.Metadata) (int, error) {
				return openCodeSessionForHookFailure(md, &hookFailure{
					event:  hookEventPrePush,
					script: "10-fail.sh",
					output: "boom\n",
				}, false, io.Discard, io.Discard)
			},
			stubReturns:  0,
			wantRecovery: "hook-failure",
		},
		{
			name: "hook failure (inner non-zero)",
			invoke: func(md *run.Metadata) (int, error) {
				return openCodeSessionForHookFailure(md, &hookFailure{
					event:  hookEventPrePush,
					script: "10-fail.sh",
					output: "boom\n",
				}, false, io.Discard, io.Discard)
			},
			stubReturns:  1,
			wantRecovery: "hook-failure",
		},
		{
			name: "hook failure headless",
			invoke: func(md *run.Metadata) (int, error) {
				return openCodeSessionForHookFailure(md, &hookFailure{
					event:  hookEventPrePush,
					script: "10-fail.sh",
					output: "boom\n",
				}, true, io.Discard, io.Discard)
			},
			stubReturns:  0,
			wantRecovery: "hook-failure",
			wantHeadless: true,
		},
		{
			name: "hook failure headless, build left unstamped",
			invoke: func(md *run.Metadata) (int, error) {
				return openCodeSessionForHookFailure(md, &hookFailure{
					event:  hookEventPrePush,
					script: "10-fail.sh",
					output: "boom\n",
				}, true, io.Discard, io.Discard)
			},
			stubReturns:  0,
			wantRecovery: "hook-failure",
			wantHeadless: true,
			unstamped:    true,
		},
		{
			name: "rebase conflict",
			invoke: func(md *run.Metadata) (int, error) {
				return openCodeSessionForRebaseConflict(md, &push.RebaseConflictError{
					Branch:        "moe/fix-it",
					DefaultBranch: "main",
					Conflicts:     []string{"feature.txt"},
				}, false, io.Discard, io.Discard)
			},
			stubReturns:  0,
			wantRecovery: "rebase-conflict",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var capturedDoc string
			var capturedOpts stageSessionOpts
			prev := runStageSession
			runStageSession = func(_, _, docID string, opts stageSessionOpts, _, _ io.Writer) int {
				capturedDoc = docID
				capturedOpts = opts
				return tc.stubReturns
			}
			t.Cleanup(func() { runStageSession = prev })

			md := &run.Metadata{
				ID:       "fix-it",
				Project:  "tele",
				Workflow: "sdlc",
			}
			root := isolateCascadeMoeHome(t)
			if !tc.unstamped {
				writeStampedBuild(t, root, md)
			}
			want := tc.stubReturns
			if tc.unstamped {
				want = 1 // the readiness check refuses the hand-back
			}
			got, err := tc.invoke(md)
			if got != want {
				t.Fatalf("chain-back exit code: want %d, got %d", want, got)
			}
			// The typed-error contract: every chain-back surfaces a
			// *pushDeferredError tagged with the recovery flavour and
			// the run identity, regardless of whether the inner
			// session exited cleanly or not. The cascade reads this
			// to render `push deferred to recovery (...)` instead of
			// claiming a ship that never happened.
			var deferred *pushDeferredError
			if !errors.As(err, &deferred) {
				t.Fatalf("chain-back error: want *pushDeferredError, got %T (%v)", err, err)
			}
			if deferred.Recovery != tc.wantRecovery {
				t.Fatalf("recovery tag: want %q, got %q", tc.wantRecovery, deferred.Recovery)
			}
			if deferred.Project != md.Project || deferred.Run != md.ID {
				t.Fatalf("deferred identity: want (%s,%s), got (%s,%s)",
					md.Project, md.ID, deferred.Project, deferred.Run)
			}
			if capturedDoc != "build" {
				t.Fatalf("docID: want %q, got %q", "build", capturedDoc)
			}
			if !capturedOpts.NeedsSandbox {
				t.Fatalf("NeedsSandbox: want true (chain-back is a build stage)")
			}
			// Headless recovery suppresses the post-turn prompt so the
			// cascade's push retry loop regains control; interactive
			// recovery keeps it so the operator is offered the retry. That
			// suppression is structural now — the post-turn guard skips on
			// opts.Headless (asserted below) — so the recovery opener no
			// longer sets SkipNextStage itself.
			if capturedOpts.SkipNextStage {
				t.Fatalf("SkipNextStage: want false (headless suppression rides on opts.Headless), got true")
			}
			// Either flavour overrides build's usual successor, review,
			// with push. The prompt only fires for interactive recovery, but
			// the override is set unconditionally and is the load-bearing
			// bit for the interactive case.
			if capturedOpts.NextStageOverride != "push" {
				t.Fatalf("NextStageOverride: want %q so the prompt offers the push retry, got %q", "push", capturedOpts.NextStageOverride)
			}
			if capturedOpts.Headless != tc.wantHeadless {
				t.Fatalf("Headless: want %v, got %v", tc.wantHeadless, capturedOpts.Headless)
			}
			if capturedOpts.InitialPrompt == "" {
				t.Fatalf("InitialPrompt: want non-empty kickoff, got blank")
			}
		})
	}
}

// TestPushNoHooksDirectoryIsNoOp asserts that the absence of a hooks
// dir is a clean no-op: push succeeds with no "running ..." notice
// and no missing-dir errors logged.
func TestPushNoHooksDirectoryIsNoOp(t *testing.T) {
	f := newPushFixture(t)

	hooksDir := filepath.Join(f.root, "projects", f.projectID, "hooks")
	if _, err := os.Stat(hooksDir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("fixture should not have a hooks dir; stat err=%v", err)
	}

	stdout, stderr, code := f.runInRoot("sdlc", "push", f.projectID+"/"+f.runID)
	if code != 0 {
		t.Fatalf("exit=%d\nstdout=%s\nstderr=%s", code, stdout, stderr)
	}
	if strings.Contains(stdout, "pre-push hooks:") || strings.Contains(stderr, "pre-push hooks:") {
		t.Fatalf("no scripts to run, but saw pre-push section header in output:\n%s\n%s", stdout, stderr)
	}
}

// routeFixture is newPushFixture plus a GitHub-shaped remote (rewritten
// back to the local bare repo) and a fake gh, so both routes are
// reachable from one fixture. ship is written verbatim into
// project.json — "" leaves the key absent, which is the case that
// matters most.
func routeFixture(t *testing.T, ship string) *pushFixture {
	t.Helper()
	f := newPushFixture(t)
	const fakeRemote = "https://github.com/owner/repo.git"
	addInsteadOfRewrite(t, fakeRemote, f.origin)
	shipField := ""
	if ship != "" {
		shipField = `"ship":"` + ship + `",`
	}
	gittest.WriteFile(t, filepath.Join(f.root, "projects", f.projectID, "project.json"),
		`{"id":"`+f.projectID+`",`+shipField+`"submodule":"projects/`+f.projectID+`/src",`+
			`"remote":"`+fakeRemote+`","default_branch":"main"}`+"\n")
	gittest.Run(t, f.root, "add", filepath.Join("projects", f.projectID, "project.json"))
	gittest.Run(t, f.root, "commit", "-m", "route fixture: ship="+ship)
	fakeGh(t, nil)
	return f
}

// TestPushRouteSelection is the whole contract in one table: an
// explicit flag wins, and with no flag the project's ship setting
// decides. Absent and unrecognised both read as pr — the reversible
// route is the fail-safe, since a PR can be closed unmerged and a merge
// has landed.
func TestPushRouteSelection(t *testing.T) {
	for _, tc := range []struct {
		name      string
		ship      string
		flag      string
		wantMerge bool
	}{
		{"absent defaults to pr", "", "", false},
		{"explicit pr", "pr", "", false},
		{"explicit merge", "merge", "", true},
		{"garbage reads as pr", "yolo", "", false},
		{"--pr overrides merge", "merge", "--pr", false},
		{"--merge overrides pr", "pr", "--merge", true},
		{"--merge overrides absent", "", "--merge", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := routeFixture(t, tc.ship)
			mainBefore := f.originHead()

			args := []string{"sdlc", "push"}
			if tc.flag != "" {
				args = append(args, tc.flag)
			}
			args = append(args, f.projectID+"/"+f.runID)
			stdout, stderr, code := f.runInRoot(args...)
			if code != 0 {
				t.Fatalf("exit=%d\nstdout=%s\nstderr=%s", code, stdout, stderr)
			}

			md := f.reloadRun()
			if tc.wantMerge {
				if md.Status != run.StatusMerged {
					t.Fatalf("status = %s, want merged\nstdout=%s", md.Status, stdout)
				}
				if got := f.originHead(); got != f.tipSHA {
					t.Fatalf("origin/main = %s, want the branch tip %s", got, f.tipSHA)
				}
				if sandbox.Exists(f.root, f.projectID, f.runID) {
					t.Fatalf("merge route should have removed the sandbox")
				}
				return
			}
			if md.Status != run.StatusPushed {
				t.Fatalf("status = %s, want pushed\nstdout=%s", md.Status, stdout)
			}
			if got := f.originHead(); got != mainBefore {
				t.Fatalf("origin/main advanced on the PR route: %s -> %s", mainBefore, got)
			}
			if !sandbox.Exists(f.root, f.projectID, f.runID) {
				t.Fatalf("PR route must keep the sandbox")
			}
			if !strings.Contains(stdout, "opened PR: ") {
				t.Fatalf("expected a PR URL in stdout, got:\n%s", stdout)
			}
		})
	}
}

// TestPushRejectsBothRouteFlags: --pr and --merge pick opposite routes,
// so asking for both is a usage error rather than a silent precedence
// rule nobody can remember.
func TestPushRejectsBothRouteFlags(t *testing.T) {
	f := newPushFixture(t)
	stdout, stderr, code := f.runInRoot("sdlc", "push", "--pr", "--merge", f.projectID+"/"+f.runID)
	if code != 2 {
		t.Fatalf("exit=%d, want 2\nstdout=%s\nstderr=%s", code, stdout, stderr)
	}
	if !strings.Contains(stderr, "opposite routes") {
		t.Fatalf("expected a conflicting-flags message, got:\n%s", stderr)
	}
	if md := f.reloadRun(); md.Status != run.StatusInProgress {
		t.Fatalf("status = %s, want untouched in_progress", md.Status)
	}
}

// TestCascadeShipStepFollowsProjectShip: the bangs, `moe chain kick`
// and the heartbeat's rides all funnel through cascadeShipStep, which
// dispatches push with no route flag. That unflagged dispatch is what
// makes the project setting bind machine-driven work — pin both sides
// of it.
func TestCascadeShipStepFollowsProjectShip(t *testing.T) {
	for _, tc := range []struct {
		name      string
		ship      string
		wantMerge bool
	}{
		{"absent rides to a PR", "", false},
		{"merge rides to a merge", "merge", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := routeFixture(t, tc.ship)
			defer withRideMode(rideDynamic)()
			t.Setenv("MOE_HOME", f.root)
			t.Setenv("NO_COLOR", "1")

			md := f.reloadRun()
			mainBefore := f.originHead()
			var stdout, stderr bytes.Buffer
			steps, shipped, code := cascadeShipStep("sdlc", md, &stdout, &stderr)
			if code != 0 || !shipped {
				t.Fatalf("cascadeShipStep: code=%d shipped=%v steps=%+v\nstdout=%s\nstderr=%s",
					code, shipped, steps, stdout.String(), stderr.String())
			}

			got := f.reloadRun()
			if tc.wantMerge {
				if got.Status != run.StatusMerged {
					t.Fatalf("status = %s, want merged", got.Status)
				}
				if head := f.originHead(); head != f.tipSHA {
					t.Fatalf("origin/main = %s, want tip %s", head, f.tipSHA)
				}
				return
			}
			if got.Status != run.StatusPushed {
				t.Fatalf("status = %s, want pushed", got.Status)
			}
			if head := f.originHead(); head != mainBefore {
				t.Fatalf("origin/main advanced on a PR-route cascade ship: %s -> %s", mainBefore, head)
			}
			if !strings.Contains(stdout.String(), "opened PR: ") {
				t.Fatalf("expected a PR URL in stdout, got:\n%s", stdout.String())
			}
		})
	}
}
