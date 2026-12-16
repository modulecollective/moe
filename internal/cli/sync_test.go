package cli

import (
	"bytes"
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/modulecollective/moe/internal/agent/agenttest"
	"github.com/modulecollective/moe/internal/git"
	"github.com/modulecollective/moe/internal/git/gittest"
	"github.com/modulecollective/moe/internal/journal"
	"github.com/modulecollective/moe/internal/repolock"
	"github.com/modulecollective/moe/internal/run"
	"github.com/modulecollective/moe/internal/session"
	"github.com/modulecollective/moe/internal/sync"
	"github.com/modulecollective/moe/internal/trailers/trailerstest"
)

// syncFixture is a bureaucracy with one or more submodules mounted as
// fake projects. Each submodule has a bare "origin" repo on local disk
// so the test can advance it to simulate upstream activity.
type syncFixture struct {
	t           *testing.T
	root        string            // bureaucracy root
	originBySub map[string]string // submodule path -> bare remote dir
	origin      string            // bureaucracy bare remote (set by initBureaucracyOrigin)
}

func newSyncFixture(t *testing.T) *syncFixture {
	t.Helper()
	root := newTestBureaucracy(t)
	return &syncFixture{t: t, root: root, originBySub: map[string]string{}}
}

// addProjectSubmodule creates a bare "remote" repo with one seed commit,
// registers it as a submodule at projects/<id>/src, and writes a minimal
// projects/<id>/project.json so resolveTrackingBranch finds a
// default_branch. Returns the absolute path to the bare origin so the
// test can advance it independently.
func (f *syncFixture) addProjectSubmodule(id, branch string) string {
	f.t.Helper()
	origin := filepath.Join(f.t.TempDir(), id+".git")
	gittest.Run(f.t, "", "init", "--bare", "-b", branch, origin)

	// Seed the origin with one commit on <branch>.
	seed := f.t.TempDir()
	gittest.Run(f.t, "", "init", "-b", branch, seed)
	gittest.WriteFile(f.t, filepath.Join(seed, "README.md"), "seed\n")
	gittest.Run(f.t, seed, "add", "README.md")
	gittest.Run(f.t, seed, "commit", "-m", "seed")
	gittest.Run(f.t, seed, "remote", "add", "origin", origin)
	gittest.Run(f.t, seed, "push", "origin", branch)

	subPath := filepath.Join("projects", id, "src")
	// -c protocol.file.allow=always because `git submodule add` uses a
	// file:// URL in these tests and modern git rejects that by default.
	gittest.Run(f.t, f.root, "-c", "protocol.file.allow=always", "submodule", "add", "-b", branch, origin, subPath)

	projectJSON := filepath.Join(f.root, "projects", id, "project.json")
	gittest.WriteFile(f.t, projectJSON, `{"id":"`+id+`","default_branch":"`+branch+`"}`+"\n")
	gittest.Run(f.t, f.root, "add", projectJSON, ".gitmodules", subPath)
	gittest.Run(f.t, f.root, "commit", "-m", "Register project "+id)

	f.originBySub[subPath] = origin
	return origin
}

// advanceOrigin pushes a new commit to the submodule's bare origin on
// the given branch, without touching the bureaucracy's checkout. That
// simulates someone merging a PR on GitHub.
func (f *syncFixture) advanceOrigin(id, branch, content string) string {
	f.t.Helper()
	origin := f.originBySub[filepath.Join("projects", id, "src")]
	if origin == "" {
		f.t.Fatalf("no origin registered for project %s", id)
	}
	work := f.t.TempDir()
	gittest.Run(f.t, "", "clone", "-b", branch, origin, work)
	gittest.WriteFile(f.t, filepath.Join(work, "change.txt"), content)
	gittest.Run(f.t, work, "add", "change.txt")
	gittest.Run(f.t, work, "commit", "-m", "advance")
	gittest.Run(f.t, work, "push", "origin", branch)
	return gittest.HeadSHA(f.t, work)
}

func (f *syncFixture) bureaucracyHead() string {
	f.t.Helper()
	return gittest.HeadSHA(f.t, f.root)
}

func (f *syncFixture) gitlink(subPath string) string {
	f.t.Helper()
	sha, err := sync.GitlinkSHA(f.root, subPath)
	if err != nil {
		f.t.Fatalf("GitlinkSHA: %v", err)
	}
	return sha
}

// runBump invokes bumpProjectPointers directly against the fixture and
// returns its stdout capture and error. We test this helper
// rather than runSync end-to-end so we don't need an upstream for the
// bureaucracy.
func (f *syncFixture) runBump() (string, error) {
	f.t.Helper()
	var stdout bytes.Buffer
	err := sync.BumpProjectPointers(f.root, &stdout)
	return stdout.String(), err
}

func TestBumpProjectPointersHappyPath(t *testing.T) {
	f := newSyncFixture(t)
	f.addProjectSubmodule("proj", "main")
	before := f.bureaucracyHead()
	beforeLink := f.gitlink("projects/proj/src")

	newHead := f.advanceOrigin("proj", "main", "hello\n")

	out, err := f.runBump()
	if err != nil {
		t.Fatalf("bump: %v\nstdout=%s", err, out)
	}

	after := f.bureaucracyHead()
	if after == before {
		t.Fatalf("expected a pointer-bump commit on bureaucracy; HEAD unchanged at %s", after)
	}
	afterLink := f.gitlink("projects/proj/src")
	if afterLink != newHead {
		t.Fatalf("gitlink didn't advance: want %s, got %s (was %s)", newHead, afterLink, beforeLink)
	}

	// Commit message should list the bumped project by id with short SHAs.
	msg := lastCommitMessage(t, f.root)
	if !strings.Contains(msg, "Bump project pointers") {
		t.Fatalf("commit subject wrong:\n%s", msg)
	}
	if !strings.Contains(msg, "proj: "+git.ShortSHA(beforeLink)+".."+git.ShortSHA(newHead)) {
		t.Fatalf("commit body missing proj bump:\n%s", msg)
	}
}

func TestBumpProjectPointersNoopWhenCaughtUp(t *testing.T) {
	f := newSyncFixture(t)
	f.addProjectSubmodule("proj", "main")
	before := f.bureaucracyHead()
	beforeLink := f.gitlink("projects/proj/src")

	if _, err := f.runBump(); err != nil {
		t.Fatalf("bump: %v", err)
	}

	if after := f.bureaucracyHead(); after != before {
		t.Fatalf("no-op sync made a commit: %s -> %s", before, after)
	}
	if afterLink := f.gitlink("projects/proj/src"); afterLink != beforeLink {
		t.Fatalf("gitlink changed unexpectedly: %s -> %s", beforeLink, afterLink)
	}
}

func TestBumpProjectPointersAbortsOnDirtySubmodule(t *testing.T) {
	f := newSyncFixture(t)
	f.addProjectSubmodule("proj", "main")
	f.advanceOrigin("proj", "main", "hello\n")

	// Dirty the checkout. An untracked file is enough for `git status
	// --porcelain` to return non-empty.
	gittest.WriteFile(t, filepath.Join(f.root, "projects/proj/src", "scratch.txt"), "junk\n")

	before := f.bureaucracyHead()
	out, err := f.runBump()
	if err == nil {
		t.Fatalf("expected abort; stdout=%s", out)
	}
	if !strings.Contains(err.Error(), "uncommitted changes") {
		t.Fatalf("abort message wrong: %v", err)
	}
	if !strings.Contains(err.Error(), "Recovery:") {
		t.Fatalf("abort message missing recovery steps: %v", err)
	}
	if after := f.bureaucracyHead(); after != before {
		t.Fatalf("bureaucracy committed despite abort: %s -> %s", before, after)
	}
}

func TestBumpProjectPointersAbortsOnDivergedSubmodule(t *testing.T) {
	f := newSyncFixture(t)
	f.addProjectSubmodule("proj", "main")

	subAbs := filepath.Join(f.root, "projects/proj/src")
	// Start a local commit that's NOT on origin, then advance origin
	// separately so the two have diverged with no fast-forward path.
	gittest.Run(t, subAbs, "checkout", "main")
	gittest.WriteFile(t, filepath.Join(subAbs, "local.txt"), "local\n")
	gittest.Run(t, subAbs, "add", "local.txt")
	gittest.Run(t, subAbs, "commit", "-m", "local-only")
	f.advanceOrigin("proj", "main", "remote\n")

	before := f.bureaucracyHead()
	_, err := f.runBump()
	if err == nil {
		t.Fatal("expected abort on divergence")
	}
	if !strings.Contains(err.Error(), "diverged") {
		t.Fatalf("abort message wrong: %v", err)
	}
	if after := f.bureaucracyHead(); after != before {
		t.Fatalf("bureaucracy committed despite abort: %s -> %s", before, after)
	}
}

func TestBumpProjectPointersAbortsOnMissingOriginBranch(t *testing.T) {
	f := newSyncFixture(t)
	f.addProjectSubmodule("proj", "main")

	// Remove origin/main so rev-parse fails. Fetching would re-populate
	// it; we simulate a remote that doesn't have our branch by replacing
	// the remote URL with an empty bare repo.
	origin := filepath.Join(t.TempDir(), "empty.git")
	gittest.Run(t, "", "init", "--bare", "-b", "main", origin)
	subAbs := filepath.Join(f.root, "projects/proj/src")
	gittest.Run(t, subAbs, "remote", "set-url", "origin", origin)
	// Also blow away the locally cached origin/main ref so fetch must
	// establish it fresh from the (empty) remote.
	gittest.Run(t, subAbs, "update-ref", "-d", "refs/remotes/origin/main")

	_, err := f.runBump()
	if err == nil {
		t.Fatal("expected abort when origin has no main")
	}
	if !strings.Contains(err.Error(), "no origin/main") {
		t.Fatalf("abort message wrong: %v", err)
	}
}

func TestBumpProjectPointersAbortsOnFirstDirtyStopsSecond(t *testing.T) {
	f := newSyncFixture(t)
	// Alphabetical order matters: readGitmoduleEntries walks `.gitmodules`
	// in file order, and `git submodule add` appends at the bottom, so
	// "aaa" is visited before "bbb".
	f.addProjectSubmodule("aaa", "main")
	f.addProjectSubmodule("bbb", "main")
	f.advanceOrigin("aaa", "main", "aaa change\n")
	f.advanceOrigin("bbb", "main", "bbb change\n")

	// Make "aaa" dirty; "bbb" is clean and ready to bump.
	gittest.WriteFile(t, filepath.Join(f.root, "projects/aaa/src", "scratch.txt"), "junk\n")

	before := f.bureaucracyHead()
	bbbBeforeLink := f.gitlink("projects/bbb/src")

	_, err := f.runBump()
	if err == nil {
		t.Fatal("expected abort from dirty aaa")
	}
	if !strings.Contains(err.Error(), "projects/aaa/src") {
		t.Fatalf("abort doesn't name aaa: %v", err)
	}

	if after := f.bureaucracyHead(); after != before {
		t.Fatalf("bureaucracy committed despite abort: %s -> %s", before, after)
	}
	// bbb's gitlink should be untouched: we never got to it.
	if bbbAfter := f.gitlink("projects/bbb/src"); bbbAfter != bbbBeforeLink {
		t.Fatalf("bbb gitlink changed despite abort on aaa: %s -> %s", bbbBeforeLink, bbbAfter)
	}
}

func TestBumpProjectPointersMultipleBumpsOneCommit(t *testing.T) {
	f := newSyncFixture(t)
	f.addProjectSubmodule("alpha", "main")
	f.addProjectSubmodule("beta", "main")
	alphaNew := f.advanceOrigin("alpha", "main", "alpha\n")
	betaNew := f.advanceOrigin("beta", "main", "beta\n")

	before := f.bureaucracyHead()
	if _, err := f.runBump(); err != nil {
		t.Fatalf("bump: %v", err)
	}
	after := f.bureaucracyHead()
	if after == before {
		t.Fatal("expected one commit on bureaucracy")
	}

	// Exactly one new commit, carrying both bumps in the body.
	msg := lastCommitMessage(t, f.root)
	if !strings.Contains(msg, "alpha: ") || !strings.Contains(msg, "beta: ") {
		t.Fatalf("commit message missing one of the projects:\n%s", msg)
	}

	// Confirm both gitlinks moved to the new heads.
	if got := f.gitlink("projects/alpha/src"); got != alphaNew {
		t.Fatalf("alpha gitlink: want %s, got %s", alphaNew, got)
	}
	if got := f.gitlink("projects/beta/src"); got != betaNew {
		t.Fatalf("beta gitlink: want %s, got %s", betaNew, got)
	}
}

func TestBumpProjectPointersRecoversFromDetachedHead(t *testing.T) {
	f := newSyncFixture(t)
	f.addProjectSubmodule("proj", "main")
	newHead := f.advanceOrigin("proj", "main", "change\n")

	// Put the submodule in detached HEAD — git submodule update does
	// this after a pull, and our algorithm needs to handle it rather
	// than leaving a detached HEAD that git merge --ff-only refuses.
	subAbs := filepath.Join(f.root, "projects/proj/src")
	head, err := git.HEAD(subAbs)
	if err != nil {
		t.Fatal(err)
	}
	gittest.Run(t, subAbs, "checkout", "--detach", head)

	if _, err := f.runBump(); err != nil {
		t.Fatalf("bump: %v", err)
	}
	if got := f.gitlink("projects/proj/src"); got != newHead {
		t.Fatalf("gitlink: want %s, got %s", newHead, got)
	}
}

// If the operator has unrelated staged changes when sync runs, the
// pointer-bump commit must not sweep them in under a "sync: bump
// project pointers" subject. The commit is scoped to the gitlink paths
// and leaves anything else still staged for the operator to handle.
func TestBumpProjectPointersIgnoresUnrelatedStagedChanges(t *testing.T) {
	f := newSyncFixture(t)
	f.addProjectSubmodule("proj", "main")
	f.advanceOrigin("proj", "main", "change\n")

	scratch := filepath.Join(f.root, "scratch.txt")
	gittest.WriteFile(t, scratch, "operator's in-progress work\n")
	gittest.Run(t, f.root, "add", "scratch.txt")

	if _, err := f.runBump(); err != nil {
		t.Fatalf("bump: %v", err)
	}

	// The sync commit should touch only the submodule gitlink, not scratch.txt.
	out := gittest.Output(t, f.root, "show", "--name-only", "--format=", "HEAD")
	touched := strings.Fields(out)
	if len(touched) != 1 || touched[0] != "projects/proj/src" {
		t.Fatalf("sync commit touched unexpected paths: %v", touched)
	}
	// scratch.txt should still be staged, not committed.
	entries, err := git.Status(f.root)
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, e := range entries {
		if e.XY == "A " && e.Path == "scratch.txt" {
			found = true
			break
		}
	}
	if !found {
		t.Fatalf("scratch.txt should still be staged, status=%v", entries)
	}
}

// initBureaucracyOrigin sets up a bare remote for the bureaucracy and
// pushes main to it with -u so HasUpstream returns true and subsequent
// `git pull` / `git push` calls have somewhere to go. The bare repo
// lives under t.TempDir() so cleanup is automatic.
func (f *syncFixture) initBureaucracyOrigin() {
	f.t.Helper()
	f.origin = initBureaucracyOriginAt(f.t, f.root)
}

// initBureaucracyOriginAt is the fixture-free form, for tests that build
// their bureaucracy some other way and still need an upstream — the
// pulse's reconcile step, whose whole question is whether the journal
// push fired. Returns the bare repo's path.
func initBureaucracyOriginAt(t *testing.T, root string) string {
	t.Helper()
	bare := filepath.Join(t.TempDir(), "bureaucracy.git")
	gittest.Run(t, "", "init", "--bare", "-b", "main", bare)
	gittest.Run(t, root, "remote", "add", "origin", bare)
	gittest.Run(t, root, "push", "-u", "origin", "main")
	return bare
}

// advanceBureaucracyOrigin commits to the bare bureaucracy remote
// independently of f.root, simulating a sync from another machine.
// Returns the SHA of the new commit on origin/main.
func (f *syncFixture) advanceBureaucracyOrigin(path, content, msg string) string {
	f.t.Helper()
	if f.origin == "" {
		f.t.Fatal("initBureaucracyOrigin not called")
	}
	work := f.t.TempDir()
	gittest.Run(f.t, "", "clone", "-b", "main", f.origin, work)
	gittest.WriteFile(f.t, filepath.Join(work, path), content)
	gittest.Run(f.t, work, "add", path)
	gittest.Run(f.t, work, "commit", "-m", msg)
	gittest.Run(f.t, work, "push", "origin", "main")
	return gittest.HeadSHA(f.t, work)
}

// originHead returns the SHA at refs/heads/main in the bare remote.
func (f *syncFixture) originHead() string {
	f.t.Helper()
	return gittest.Output(f.t, f.origin, "rev-parse", "main")
}

func (f *syncFixture) divergeBureaucracy() {
	f.t.Helper()
	f.initBureaucracyOrigin()
	gittest.WriteFile(f.t, filepath.Join(f.root, "shared.txt"), "base\n")
	gittest.WriteFile(f.t, filepath.Join(f.root, "draft.txt"), "base draft\n")
	gittest.Run(f.t, f.root, "add", "shared.txt", "draft.txt")
	gittest.Run(f.t, f.root, "commit", "-m", "base: shared and draft")
	gittest.Run(f.t, f.root, "push", "origin", "main")
	gittest.WriteAndCommit(f.t, f.root, "shared.txt", "local\n", "local: rewrite shared.txt")
	f.advanceBureaucracyOrigin("shared.txt", "remote\n", "remote: rewrite shared.txt")
}

func TestDoSyncRebasesOverDivergedRemote(t *testing.T) {
	f := newSyncFixture(t)
	f.initBureaucracyOrigin()

	// Local: one turn-shaped commit with a MoE-Run trailer, to confirm
	// the trailer survives the rebase replay.
	gittest.WriteFile(t, filepath.Join(f.root, "local.txt"), "local\n")
	gittest.Run(t, f.root, "add", "local.txt")
	gittest.Run(t, f.root, "commit", "-m", "local: add local.txt\n\nMoE-Run: r-local\n")
	localSubject := lastCommitMessage(t, f.root)

	// Remote: a parallel commit, no path overlap.
	remoteSHA := f.advanceBureaucracyOrigin("remote.txt", "remote\n", "remote: add remote.txt")

	var stdout, stderr bytes.Buffer
	if err := doSync(f.root, &stdout, &stderr); err != nil {
		t.Fatalf("doSync: %v\nstdout=%s\nstderr=%s", err, stdout.String(), stderr.String())
	}

	// After rebase, the local commit sits on top of the remote tip.
	head := f.bureaucracyHead()
	parent := gittest.Output(t, f.root, "rev-parse", "HEAD^")
	if parent != remoteSHA {
		t.Fatalf("rebased HEAD doesn't sit on remote tip: want parent %s, got %s", remoteSHA, parent)
	}

	// Both files materialised.
	for _, p := range []string{"local.txt", "remote.txt"} {
		if _, err := os.Stat(filepath.Join(f.root, p)); err != nil {
			t.Fatalf("missing %s after rebase: %v", p, err)
		}
	}

	// Trailer ridden along on the replayed commit.
	replayed := lastCommitMessage(t, f.root)
	if !strings.Contains(replayed, "MoE-Run: r-local") {
		t.Fatalf("trailer not preserved on replay:\nbefore=%q\nafter=%q", localSubject, replayed)
	}

	// Sync also pushed: origin advanced to the new local HEAD.
	if got := f.originHead(); got != head {
		t.Fatalf("origin didn't receive rebased push: want %s, got %s", head, got)
	}
}

// TestDoSyncDedupesDuplicateBumpQuietly is the regression guard for
// bureaucracy-repo-sync-issue. When sync's rebasing pull drops a
// duplicate "sync: bump project pointers" commit — machine A and machine
// B independently recorded the same gitlink move, so the two bumps are
// patch-identical — git prints a "skipped previously applied commit"
// warning followed by two --reapply-cherry-picks hints. The hints are
// actively misleading here: reapplying would force an empty/conflicting
// duplicate bump back in. The -c advice.skippedCherryPicks=false on the
// pull suppresses the advice while leaving the bare warning as honest
// signal.
//
// The assertion is on the ABSENCE of the hint, not the presence of the
// warning. The warning is git's and we keep it deliberately; if a future
// git folds it under the same advice key and the output goes fully
// silent, that's still acceptable and still passes.
func TestDoSyncDedupesDuplicateBumpQuietly(t *testing.T) {
	f := newSyncFixture(t)
	f.addProjectSubmodule("proj", "main")
	fromSHA := f.gitlink("projects/proj/src")
	f.initBureaucracyOrigin()

	// A real new submodule commit the bump moves the gitlink to.
	// advanceOrigin pushes it to the submodule's origin, so the
	// post-pull BumpProjectPointers fast-forwards the submodule to it and
	// finds the gitlink already there — a clean no-op, leaving the
	// rebase's converged state as the only thing under test.
	toSHA := f.advanceOrigin("proj", "main", "dedup\n")

	// Two patch-identical bump commits — same gitlink move
	// fromSHA->toSHA — one on local main, one on origin/main. Identical
	// diff, distinct author/committer dates so they're different commits;
	// the rebase recognises local's as already applied upstream (as C2)
	// and skips it. cacheinfo writes the gitlink without needing the
	// submodule object present, which is all a pointer bump records.
	body := "sync: bump project pointers\n\nproj: " + git.ShortSHA(fromSHA) + ".." + git.ShortSHA(toSHA) + "\n"
	bumpCommit := func(dir, date string) {
		gittest.Run(t, dir, "update-index", "--cacheinfo", "160000,"+toSHA+",projects/proj/src")
		env := []string{"GIT_AUTHOR_DATE=" + date, "GIT_COMMITTER_DATE=" + date}
		gittest.RunWithEnv(t, dir, env, "commit", "-m", body)
	}

	// origin's bump lands first, on a throwaway clone of the bureaucracy
	// remote; then local's, with an earlier date so the two SHAs differ.
	originWork := t.TempDir()
	gittest.Run(t, "", "clone", "-b", "main", f.origin, originWork)
	bumpCommit(originWork, "2026-06-02T11:00:00")
	gittest.Run(t, originWork, "push", "origin", "main")

	bumpCommit(f.root, "2026-06-01T10:00:00")

	var stdout, stderr bytes.Buffer
	if err := doSync(f.root, &stdout, &stderr); err != nil {
		t.Fatalf("doSync: %v\nstdout=%s\nstderr=%s", err, stdout.String(), stderr.String())
	}

	// The gitlink converged to the shared target — nothing lost.
	if got := f.gitlink("projects/proj/src"); got != toSHA {
		t.Fatalf("gitlink didn't converge: want %s, got %s", toSHA, got)
	}

	// The misleading cherry-pick advice is gone. Check both the hint text
	// and the config key the hint names, so the test fails if someone
	// drops the -c flag and git's default advice comes back.
	out := stdout.String() + stderr.String()
	if strings.Contains(out, "reapply-cherry-picks") {
		t.Fatalf("cherry-pick hint leaked into sync output:\n%s", out)
	}
	if strings.Contains(out, "advice.skippedCherryPicks") {
		t.Fatalf("advice config hint leaked into sync output:\n%s", out)
	}
}

func TestDoSyncRebaseConflictHaltsWithRecovery(t *testing.T) {
	f := newSyncFixture(t)
	f.divergeBureaucracy()

	var stdout, stderr bytes.Buffer
	err := doSync(f.root, &stdout, &stderr)
	if err == nil {
		t.Fatalf("doSync: expected error\nstdout=%s\nstderr=%s", stdout.String(), stderr.String())
	}
	if !rebasePaused(t, f.root) {
		t.Fatal("expected worktree to be left in rebase-in-progress state")
	}
	msg := err.Error()
	if !strings.Contains(msg, "rebase --continue") {
		t.Fatalf("recovery hint missing from error: %v", err)
	}
	if !strings.Contains(msg, "shared.txt") {
		t.Fatalf("error doesn't name the conflicting path: %v", err)
	}
}

func TestDoSyncRefusesWhenRebaseInProgress(t *testing.T) {
	f := newSyncFixture(t)
	f.initBureaucracyOrigin()

	// Plant a rebase-merge directory directly. doSync should refuse
	// without touching the network.
	if err := os.MkdirAll(filepath.Join(f.root, ".git", "rebase-merge"), 0o755); err != nil {
		t.Fatal(err)
	}
	headBefore := f.bureaucracyHead()
	originBefore := f.originHead()

	var stdout, stderr bytes.Buffer
	err := doSync(f.root, &stdout, &stderr)
	if err == nil {
		t.Fatal("doSync: expected refusal")
	}
	if !strings.Contains(err.Error(), "rebase is in progress") {
		t.Fatalf("error wrong shape: %v", err)
	}
	if !strings.Contains(err.Error(), "rebase --continue") {
		t.Fatalf("error missing recovery hint: %v", err)
	}
	if f.bureaucracyHead() != headBefore {
		t.Fatal("HEAD moved despite refusal")
	}
	if f.originHead() != originBefore {
		t.Fatal("origin advanced despite refusal")
	}
}

func TestDoSyncNoopWhenUpToDate(t *testing.T) {
	f := newSyncFixture(t)
	f.initBureaucracyOrigin()
	headBefore := f.bureaucracyHead()

	var stdout, stderr bytes.Buffer
	if err := doSync(f.root, &stdout, &stderr); err != nil {
		t.Fatalf("doSync: %v\nstdout=%s\nstderr=%s", err, stdout.String(), stderr.String())
	}
	if f.bureaucracyHead() != headBefore {
		t.Fatalf("HEAD moved on no-op sync: %s -> %s", headBefore, f.bureaucracyHead())
	}
}

func TestDoSyncAheadOnlyPushes(t *testing.T) {
	f := newSyncFixture(t)
	f.initBureaucracyOrigin()

	gittest.WriteFile(t, filepath.Join(f.root, "local.txt"), "local\n")
	gittest.Run(t, f.root, "add", "local.txt")
	gittest.Run(t, f.root, "commit", "-m", "local: add local.txt")
	local := f.bureaucracyHead()

	var stdout, stderr bytes.Buffer
	if err := doSync(f.root, &stdout, &stderr); err != nil {
		t.Fatalf("doSync: %v\nstdout=%s\nstderr=%s", err, stdout.String(), stderr.String())
	}
	if f.bureaucracyHead() != local {
		t.Fatal("HEAD should be unchanged on ahead-only sync")
	}
	if got := f.originHead(); got != local {
		t.Fatalf("origin didn't receive push: want %s, got %s", local, got)
	}
}

// TestDoSyncRetriesWhenServePublishedItsBumpFirst is the reported
// failure end to end: sync commits a pointer bump, and while its push
// is in flight serve's pusher (PushMain, from the same repo) publishes
// the same commit. Sync's push is refused by origin's compare-and-swap;
// sync says why, retries once, and succeeds with origin at its HEAD.
func TestDoSyncRetriesWhenServePublishedItsBumpFirst(t *testing.T) {
	f := newSyncFixture(t)
	f.addProjectSubmodule("proj", "main")
	f.initBureaucracyOrigin()
	toSHA := f.advanceOrigin("proj", "main", "merged upstream\n")
	gate := gittest.HoldFirstPush(t, f.origin, false)

	var syncPushes atomic.Int32
	prev := git.Hook
	git.Hook = func(dir string, args []string, _ time.Duration, _ error) {
		if dir == f.root && len(args) > 0 && args[0] == "push" && slices.Contains(args, "--recurse-submodules=on-demand") {
			syncPushes.Add(1)
		}
	}
	t.Cleanup(func() { git.Hook = prev })

	var stdout, stderr bytes.Buffer
	done := make(chan error, 1)
	go func() { done <- doSync(f.root, &stdout, &stderr) }()
	gate.WaitHeld()
	// The rival is the pusher's own call, so its retry rule runs too: it
	// lands first and has nothing to retry.
	if err := sync.PushMain(t.Context(), f.root); err != nil {
		t.Fatalf("rival PushMain: %v", err)
	}
	gate.Release()
	var err error
	select {
	case err = <-done:
	case <-time.After(60 * time.Second):
		t.Fatal("doSync did not return within 60s of release")
	}

	if err != nil {
		t.Fatalf("doSync: %v\nstdout=%s\nstderr=%s", err, stdout.String(), stderr.String())
	}
	head := f.bureaucracyHead()
	if got := f.gitlink("projects/proj/src"); got != toSHA {
		t.Fatalf("sync did not bump the pointer: gitlink %s, want %s", got, toSHA)
	}
	if got := f.originHead(); got != head {
		t.Fatalf("origin main = %s, want HEAD %s", got, head)
	}
	if got := gittest.Output(t, f.root, "rev-parse", "refs/remotes/origin/main"); got != head {
		t.Fatalf("tracking ref = %s, want HEAD %s", got, head)
	}
	if got := syncPushes.Load(); got != 2 {
		t.Fatalf("sync push attempts = %d, want 2 (refused, then retried)\nstderr=%s", got, stderr.String())
	}
	want := "moe sync: origin moved to " + git.ShortSHA(head) + " during the push (another local push, usually moe serve) — retrying\n"
	if !strings.Contains(stdout.String(), want) {
		t.Fatalf("stdout missing the retry line %q:\n%s", want, stdout.String())
	}
}

// TestAutoPullPullsRebasedRemoteHead: remote advanced independently;
// AutoPull rebases local onto origin/main without any local divergence.
func TestAutoPullPullsRebasedRemoteHead(t *testing.T) {
	f := newSyncFixture(t)
	f.initBureaucracyOrigin()

	remoteSHA := f.advanceBureaucracyOrigin("remote.txt", "remote\n", "remote: add remote.txt")

	var stdout, stderr bytes.Buffer
	if err := sync.AutoPull(f.root, true, &stdout, &stderr); err != nil {
		t.Fatalf("AutoPull: %v\nstdout=%s\nstderr=%s", err, stdout.String(), stderr.String())
	}
	if got := f.bureaucracyHead(); got != remoteSHA {
		t.Fatalf("local HEAD didn't advance to remote: want %s, got %s", remoteSHA, got)
	}
}

// TestAutoPullNoUpstreamIsSilentNoop: brand-new branch with no @{u}.
func TestAutoPullNoUpstreamIsSilentNoop(t *testing.T) {
	f := newSyncFixture(t)

	headBefore := f.bureaucracyHead()
	var stdout, stderr bytes.Buffer
	if err := sync.AutoPull(f.root, true, &stdout, &stderr); err != nil {
		t.Fatalf("AutoPull: %v\nstderr=%s", err, stderr.String())
	}
	if f.bureaucracyHead() != headBefore {
		t.Fatal("AutoPull moved HEAD without an upstream configured")
	}
	if stderr.Len() != 0 || stdout.Len() != 0 {
		t.Fatalf("expected silent no-op, got stdout=%q stderr=%q", stdout.String(), stderr.String())
	}
}

// TestAutoPullRefusesWhenRebaseInProgress: a pre-existing rebase halts
// the auto-pull with the recovery prose, same contract as doSync.
func TestAutoPullRefusesWhenRebaseInProgress(t *testing.T) {
	f := newSyncFixture(t)
	f.initBureaucracyOrigin()

	if err := os.MkdirAll(filepath.Join(f.root, ".git", "rebase-merge"), 0o755); err != nil {
		t.Fatal(err)
	}
	headBefore := f.bureaucracyHead()

	var stdout, stderr bytes.Buffer
	err := sync.AutoPull(f.root, false, &stdout, &stderr)
	if err == nil {
		t.Fatal("AutoPull: expected refusal on pre-existing rebase")
	}
	if !strings.Contains(err.Error(), "rebase is in progress") {
		t.Fatalf("error shape wrong: %v", err)
	}
	if !strings.Contains(err.Error(), "rebase --continue") {
		t.Fatalf("error missing recovery hint: %v", err)
	}
	if f.bureaucracyHead() != headBefore {
		t.Fatal("HEAD moved despite refusal")
	}
}

// TestOpenStageSessionRunsAutoPullBeforeSessionOpen pins the
// session-open wiring: openStageSession must auto-pull from origin
// before it lays the session worktree down, so the agent's first turn
// starts from current state. Setup advances origin beyond what's local;
// after openStageSession, local main must have caught up.
func TestOpenStageSessionRunsAutoPullBeforeSessionOpen(t *testing.T) {
	f := newSyncFixture(t)
	f.initBureaucracyOrigin()
	remoteSHA := f.advanceBureaucracyOrigin("remote.txt", "remote\n", "remote: add remote.txt")

	in := stageTurnInputs{
		Project:     "moe",
		RunSlug:     "auto-pull-test",
		DocID:       "design",
		LockPurpose: "stage",
		Headless:    true,
	}
	var stdout, stderr bytes.Buffer
	sess, closeSess, _, err := openStageSession(f.root, in, &stdout, &stderr)
	if err != nil {
		t.Fatalf("openStageSession: %v\nstderr=%s", err, stderr.String())
	}
	// Tear the session worktree down. The session never produced a
	// commit, so closeSess will refuse via CanvasUnchangedError —
	// auto-push wouldn't have a turn to ride either way.
	t.Cleanup(func() {
		if err := closeSess(); err != nil {
			t.Logf("closeSess: %v", err)
		}
		_ = sess
	})

	mainSHA, err := git.RevParse(f.root, "main")
	if err != nil {
		t.Fatalf("rev-parse main: %v", err)
	}
	if mainSHA != remoteSHA {
		t.Fatalf("local main didn't pick up remote advance: want %s, got %s (auto-pull didn't fire?)", remoteSHA, mainSHA)
	}
}

// TestCloseSessLandsOnLocalMainWithoutPushing pins the close edge's new
// shape: session.Close fast-forwards local main and the verb returns
// with no network leg at all. Origin catches up on serve's pusher, not
// here — so a stage turn's cost is the rebase, not the round trip.
//
// This replaced a pair of okToPush tests (push on success, suppressed on
// failure). That gate only ever delayed a failed turn's commit until
// some later verb carried it; with a drain running every couple of
// seconds there is nothing left to delay.
func TestCloseSessLandsOnLocalMainWithoutPushing(t *testing.T) {
	f := newSyncFixture(t)
	f.initBureaucracyOrigin()
	originBefore := f.originHead()

	in := stageTurnInputs{
		Project:     "moe",
		RunSlug:     "close-is-local",
		DocID:       "review",
		LockPurpose: "stage",
	}
	var stdout, stderr bytes.Buffer
	sess, closeSess, _, err := openStageSession(f.root, in, &stdout, &stderr)
	if err != nil {
		t.Fatalf("openStageSession: %v\nstderr=%s", err, stderr.String())
	}

	// Land a canvas commit on the session branch so session.Close has a
	// non-trivial fast-forward to perform — without it
	// CanvasUnchangedError fires and the close never reaches the point
	// under test.
	canvasRel := run.ContentPath("moe", "close-is-local", "review")
	canvasAbs := filepath.Join(sess.WorktreePath, canvasRel)
	if err := os.MkdirAll(filepath.Dir(canvasAbs), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(canvasAbs, []byte("# canvas\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gittest.Run(t, sess.WorktreePath, "add", canvasRel)
	gittest.Run(t, sess.WorktreePath, "commit", "-m", "work: turn")

	sessionTip, err := git.RevParse(sess.WorktreePath, "HEAD")
	if err != nil {
		t.Fatal(err)
	}
	if err := closeSess(); err != nil {
		t.Fatalf("closeSess: %v\nstderr=%s", err, stderr.String())
	}

	// Local main took the turn commit…
	localMain, err := git.RevParse(f.root, "main")
	if err != nil {
		t.Fatal(err)
	}
	if localMain != sessionTip {
		t.Errorf("local main = %s, want the session tip %s", localMain, sessionTip)
	}
	// …and origin is untouched: the close no longer pushes.
	if got := f.originHead(); got != originBefore {
		t.Errorf("close pushed to origin: want %s unchanged, got %s", originBefore, got)
	}
}

func TestOpenStageSessionInteractivePreservesRebaseConflict(t *testing.T) {
	f := newSyncFixture(t)
	f.divergeBureaucracy()

	in := stageTurnInputs{
		Project:     "moe",
		RunSlug:     "auto-pull-conflict",
		DocID:       "design",
		LockPurpose: "stage",
	}
	err, _ := f.refusedStageOpen(in)
	requireSyncText(t, err.Error(), "rebase --continue", "rebase --abort", "shared.txt")
	f.assertHeadlessKeepsPausedRebase(in)
}

const autostashDraft = "local draft\n"

func newAutostashFixture(t *testing.T) (*syncFixture, stageTurnInputs) {
	t.Helper()
	f := newSyncFixture(t)
	f.addProjectSubmodule("moe", "main")
	md := seedParkedRun(t, f.root, "autostash")
	return f, stageTurnInputs{
		Project: md.Project, RunSlug: md.ID, DocID: "design", LockPurpose: "stage",
		ValidateEntry: sdlcSessionEntry,
	}
}

func (f *syncFixture) prepareAutostash(replay bool, draftPath string) string {
	t := f.t
	t.Helper()
	gittest.WriteAndCommit(t, f.root, "shared.txt", "base\n", "base shared file")
	gittest.WriteAndCommit(t, f.root, "draft.txt", "base draft\n", "base draft file")
	f.initBureaucracyOrigin()
	peer := f.advanceBureaucracyOrigin("shared.txt", "peer edit\n", "peer edits shared file")
	if replay {
		gittest.WriteAndCommit(t, f.root, "journal.txt", "local commit\n", "local journal entry")
	}
	gittest.WriteFile(t, filepath.Join(f.root, draftPath), autostashDraft)
	return peer
}

type journalPullTrace struct {
	pulls          []error
	aborts         int
	pushes         int
	projectFetches int
}

func (f *syncFixture) traceJournalPull() *journalPullTrace {
	f.t.Helper()
	trace := &journalPullTrace{}
	projectPath := filepath.Join(f.root, "projects", "moe", "src")
	previous := git.Hook
	f.t.Cleanup(func() { git.Hook = previous })
	git.Hook = func(dir string, args []string, _ time.Duration, err error) {
		switch {
		case dir == f.root && slices.Contains(args, "pull") && slices.Contains(args, "--autostash"):
			trace.pulls = append(trace.pulls, err)
		case dir == f.root && slices.Equal(args, []string{"rebase", "--abort"}):
			trace.aborts++
		case dir == f.root && len(args) > 0 && args[0] == "push":
			trace.pushes++
		case dir == projectPath && slices.Equal(args, []string{"fetch", "origin"}):
			trace.projectFetches++
		}
	}
	return trace
}

func (f *syncFixture) assertAutostashConflict(err error, output string, afterSuccess bool) {
	t := f.t
	t.Helper()
	if err == nil {
		t.Fatalf("expected unmerged-index refusal, got success\n%s", output)
	}
	msg := err.Error()
	requireSyncText(t, msg, f.root, "unmerged index", "git status", "git stash list",
		"resolve and mark", "retry the original command")
	if strings.Contains(msg, "Restoring a local draft can conflict") != afterSuccess {
		t.Errorf("unexpected diagnosis for successful pull=%t:\n%s", afterSuccess, msg)
	}
	for _, forbidden := range []string{"working offline", "git rebase --", "stash@{"} {
		if strings.Contains(msg, forbidden) || strings.Contains(output, forbidden) {
			t.Errorf("unexpected %q in refusal %q or output %q", forbidden, msg, output)
		}
	}
	paused, probeErr := git.PausedOperation(f.root)
	if probeErr != nil || paused != nil {
		t.Fatalf("expected a completed pull, got paused=%v, err=%v", paused, probeErr)
	}
}

func (f *syncFixture) assertAutostashStages() string {
	t := f.t
	t.Helper()
	if got := gittest.Output(t, f.root, "status", "--porcelain", "--", "shared.txt"); got != "UU shared.txt" {
		t.Fatalf("status = %q, want UU shared.txt", got)
	}
	for _, entry := range []struct{ rev, content string }{
		{":1:shared.txt", "base"},
		{":2:shared.txt", "peer edit"},
		{":3:shared.txt", strings.TrimSpace(autostashDraft)},
		{"refs/stash:shared.txt", strings.TrimSpace(autostashDraft)},
	} {
		if got := gittest.Output(t, f.root, "show", entry.rev); got != entry.content {
			t.Fatalf("git show %s = %q, want %q", entry.rev, got, entry.content)
		}
	}
	index := gittest.Output(t, f.root, "ls-files", "--unmerged")
	if strings.Count(index, "\n") != 2 {
		t.Fatalf("expected exactly three unmerged entries:\n%s", index)
	}
	return index
}

func (f *syncFixture) resolveAutostashConflict(stash string) {
	t := f.t
	t.Helper()
	const resolved = "peer edit and resolved local draft\n"
	gittest.WriteFile(t, filepath.Join(f.root, "shared.txt"), resolved)
	gittest.Run(t, f.root, "add", "shared.txt")
	gittest.Run(t, f.root, "restore", "--staged", "shared.txt")
	if got := gittest.Output(t, f.root, "ls-files", "--unmerged"); got != "" {
		t.Fatalf("resolution left unmerged index entries:\n%s", got)
	}
	f.assertRestoredDraft("shared.txt", resolved)
	if got := gittest.Output(t, f.root, "rev-parse", "refs/stash"); got != stash {
		t.Fatalf("manual resolution removed or replaced saved stash: %s", got)
	}
}

func (f *syncFixture) assertRestoredDraft(path, want string) {
	t := f.t
	t.Helper()
	if got, err := git.Output(f.root, "status", "--porcelain", "--", path); err != nil || got != " M "+path+"\n" {
		t.Fatalf("expected an unstaged %s draft: %q, %v", path, got, err)
	}
	if got, err := os.ReadFile(filepath.Join(f.root, path)); err != nil || string(got) != want {
		t.Fatalf("%s bytes = %q, err=%v, want %q", path, got, err, want)
	}
}

func TestOpenStageSessionRefusesAutostashConflict(t *testing.T) {
	for _, tc := range []struct {
		name     string
		headless bool
		replay   bool
	}{
		{"interactive-rebase", false, true},
		{"headless-rebase", true, true},
		{"headless-fast-forward", true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, in := newAutostashFixture(t)
			in.Headless = tc.headless
			validations := 0
			validate := in.ValidateEntry
			in.ValidateEntry = func(md *run.Metadata) error {
				validations++
				return validate(md)
			}
			peer := f.prepareAutostash(tc.replay, "shared.txt")
			local := f.bureaucracyHead()
			trace := f.traceJournalPull()

			err, output := f.refusedStageOpen(in)
			f.assertAutostashConflict(err, output, true)
			if !slices.Equal(trace.pulls, []error{nil}) || trace.aborts != 0 || validations != 0 {
				t.Fatalf("pulls=%v aborts=%d validations=%d", trace.pulls, trace.aborts, validations)
			}
			head := f.bureaucracyHead()
			if got := gittest.Output(t, f.root, "symbolic-ref", "--short", "HEAD"); got != "main" {
				t.Fatalf("attached branch = %q", got)
			}
			if tc.replay {
				if head == local || gittest.Output(t, f.root, "rev-parse", "HEAD^") != peer {
					t.Fatalf("local commit was not replayed directly over peer tip %s: HEAD=%s", peer, head)
				}
				if got := gittest.Output(t, f.root, "show", "HEAD:journal.txt"); got != "local commit" {
					t.Fatalf("replayed content = %q", got)
				}
			} else if head != peer {
				t.Fatalf("fast-forward HEAD=%s, want %s", head, peer)
			}
			index := f.assertAutostashStages()
			stash := gittest.Output(t, f.root, "rev-parse", "refs/stash")
			shared := filepath.Join(f.root, "shared.txt")
			conflict, err := os.ReadFile(shared)
			if err != nil {
				t.Fatal(err)
			}
			requireSyncText(t, string(conflict), "<<<<<<<", "peer edit\n", autostashDraft, ">>>>>>>")

			err, output = f.refusedStageOpen(in)
			f.assertAutostashConflict(err, output, false)
			if output != "" || len(trace.pulls) != 1 || trace.aborts != 0 || validations != 0 {
				t.Fatalf("unresolved retry pulled, aborted or validated: %+v validations=%d\n%s", trace, validations, output)
			}
			if f.bureaucracyHead() != head || f.assertAutostashStages() != index ||
				gittest.Output(t, f.root, "rev-parse", "refs/stash") != stash {
				t.Fatal("unresolved retry disturbed HEAD, index or stash")
			}
			if got, err := os.ReadFile(shared); err != nil || !bytes.Equal(got, conflict) {
				t.Fatalf("unresolved retry changed conflict bytes: %q, %v", got, err)
			}

			f.resolveAutostashConflict(stash)
			resolved, err := os.ReadFile(shared)
			if err != nil {
				t.Fatal(err)
			}
			sess := f.admitStage(in)
			if validations != 1 || !slices.Equal(trace.pulls, []error{nil, nil}) ||
				gittest.HeadSHA(t, sess.WorktreePath) != head {
				t.Fatalf("resolved retry did not admit from %s: pulls=%v validations=%d", head, trace.pulls, validations)
			}
			f.assertRestoredDraft("shared.txt", string(resolved))
			if got := gittest.Output(t, f.root, "rev-parse", "refs/stash"); got != stash {
				t.Fatalf("admission changed saved stash: %s", got)
			}
			t.Logf("Git pull exited 0 at %s with three unmerged stages. Retry preserved conflict and stash without pulling. Resolving admitted the stage with its draft intact.", head)
		})
	}
}

func (f *syncFixture) admitStage(in stageTurnInputs) *session.Session {
	f.t.Helper()
	var stdout, stderr bytes.Buffer
	sess, _, cancel, err := openStageSession(f.root, in, &stdout, &stderr)
	if err != nil {
		f.t.Fatalf("openStageSession: %v\nstdout=%s\nstderr=%s", err, &stdout, &stderr)
	}
	f.t.Cleanup(func() {
		if err := cancel(); err != nil {
			f.t.Error(err)
		}
	})
	return sess
}

func TestOpenStageSessionPreservesNonOverlappingAutostash(t *testing.T) {
	f, in := newAutostashFixture(t)
	in.Headless = true
	peer := f.prepareAutostash(true, "draft.txt")
	trace := f.traceJournalPull()
	sess := f.admitStage(in)
	if !slices.Equal(trace.pulls, []error{nil}) || trace.aborts != 0 ||
		gittest.Output(t, sess.WorktreePath, "rev-parse", "HEAD^") != peer ||
		gittest.Output(t, sess.WorktreePath, "show", "HEAD:journal.txt") != "local commit" {
		t.Fatalf("non-overlapping draft did not survive a real rebase: %+v", trace)
	}
	f.assertRestoredDraft("draft.txt", autostashDraft)
	if got := gittest.Output(t, f.root, "stash", "list"); got != "" {
		t.Fatalf("clean restoration left a saved stash: %s", got)
	}
	t.Log("real pull replayed the local journal commit and admitted the stage with the draft still unstaged")
}

func TestOpenStageSessionRefusesAutostashConflictOnResume(t *testing.T) {
	f, in := newAutostashFixture(t)
	in.Headless = true
	var released *session.Session
	if err := repolock.With(f.root, stageLockOptions(in, "open"), func() error {
		s, stop, err := session.Reserve(f.root, in.Project, in.RunSlug, in.DocID, false)
		if err != nil {
			return err
		}
		stop()
		released = s
		return session.ReleaseOwnership(s)
	}); err != nil {
		t.Fatal(err)
	}
	const saved = "saved session commit"
	tip := gittest.WriteAndCommit(t, released.WorktreePath, "saved.txt", saved+"\n", "save session work")
	claimPath := session.ClaimPath(f.root, in.Project, in.RunSlug, in.DocID)
	claim, err := os.ReadFile(claimPath)
	if err != nil {
		t.Fatal(err)
	}
	f.prepareAutostash(true, "shared.txt")
	trace := f.traceJournalPull()
	validations := 0
	in.ValidateEntry = func(md *run.Metadata) error {
		validations++
		return sdlcSessionEntry(md)
	}

	var output bytes.Buffer
	_, _, cancel, err := openStageSession(f.root, in, &output, &output)
	if err == nil {
		t.Fatal(errors.Join(errors.New("conflicted resume was admitted"), cancel()))
	}
	f.assertAutostashConflict(err, output.String(), true)
	if !slices.Equal(trace.pulls, []error{nil}) || trace.aborts != 0 || validations != 0 {
		t.Fatalf("resume refusal: %+v validations=%d", trace, validations)
	}
	if got := gittest.HeadSHA(t, released.WorktreePath); got != tip {
		t.Fatalf("resume refusal moved session tip to %s, want %s", got, tip)
	}
	if got, err := os.ReadFile(claimPath); err != nil || !bytes.Equal(got, claim) {
		t.Fatalf("resume refusal changed released claim: %s, %v", got, err)
	}
	f.resolveAutostashConflict(gittest.Output(t, f.root, "rev-parse", "refs/stash"))
	resumed := f.admitStage(in)
	if validations != 1 || resumed.WorktreePath != released.WorktreePath ||
		gittest.Output(t, resumed.WorktreePath, "show", "HEAD:saved.txt") != saved {
		t.Fatalf("recovered resume lost saved session work: %+v", resumed)
	}
	t.Log("conflict preserved the released claim and session tip. After resolution the same worktree resumed with its saved commit.")
}

func TestDoSyncRefusesAutostashConflictBeforeProjectWork(t *testing.T) {
	f, in := newAutostashFixture(t)
	const sub = "projects/moe/src"
	projectPath := filepath.Join(f.root, sub)
	projectBefore := gittest.HeadSHA(t, projectPath)
	gitlinkBefore := f.gitlink(sub)
	projectNext := f.advanceOrigin(in.Project, "main", "project updated\n")
	const prRun = "pushed-pr"
	trailerstest.SeedRun(t, f.root, in.Project, prRun, "sdlc", run.StatusPushed)
	trailerstest.CommitTrailer(t, f.root, "Record a pushed PR",
		"MoE-Run: "+prRun+"\nMoE-Project: "+in.Project+"\nMoE-Document: push\nMoE-PR: https://github.com/example/project/pull/1", time.Now())
	ghCalls := filepath.Join(t.TempDir(), "gh-calls")
	t.Setenv("TEST_AUTOSTASH_GH_CALLS", ghCalls)
	agenttest.FakeOnPath(t, "gh", "#!/bin/sh\nprintf '%s\\n' \"$*\" >>\"$TEST_AUTOSTASH_GH_CALLS\"\nprintf '%s\\n' '{\"state\":\"OPEN\"}'\n")
	peer := f.prepareAutostash(true, "shared.txt")
	trace := f.traceJournalPull()

	var output bytes.Buffer
	err := doSync(f.root, &output, &output)
	f.assertAutostashConflict(err, output.String(), true)
	index := f.assertAutostashStages()
	stash := gittest.Output(t, f.root, "rev-parse", "refs/stash")
	head := f.bureaucracyHead()
	if gittest.Output(t, f.root, "rev-parse", "HEAD^") != peer ||
		gittest.Output(t, f.root, "show", "HEAD:journal.txt") != "local commit" {
		t.Fatal("successful pull did not replay the local commit over peer history")
	}

	// A local-only branch with an unresolved index must refuse both callers.
	gittest.Run(t, f.root, "branch", "--unset-upstream")
	err, stageOutput := f.refusedStageOpen(in)
	f.assertAutostashConflict(err, stageOutput, false)
	output.Reset()
	err = doSync(f.root, &output, &output)
	f.assertAutostashConflict(err, output.String(), false)
	if !slices.Equal(trace.pulls, []error{nil}) || trace.aborts != 0 ||
		trace.projectFetches != 0 || trace.pushes != 0 {
		t.Fatalf("conflicted sync allowed a retry, abort, project fetch or push: %+v", trace)
	}
	if _, err := os.Stat(ghCalls); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("conflicted sync reached PR reconciliation: %v", err)
	}
	if f.originHead() != peer || f.gitlink(sub) != gitlinkBefore ||
		gittest.HeadSHA(t, projectPath) != projectBefore || f.bureaucracyHead() != head ||
		f.assertAutostashStages() != index || gittest.Output(t, f.root, "rev-parse", "refs/stash") != stash {
		t.Fatal("refusal changed project HEAD, gitlink, bureaucracy tips or draft evidence")
	}

	gittest.Run(t, f.root, "branch", "--set-upstream-to=origin/main")
	f.resolveAutostashConflict(stash)
	output.Reset()
	if err := doSync(f.root, &output, &output); err != nil {
		t.Fatalf("sync after resolution: %v\n%s", err, &output)
	}
	if trace.projectFetches != 1 || trace.pushes != 1 || !slices.Equal(trace.pulls, []error{nil, nil}) ||
		f.originHead() != f.bureaucracyHead() || f.originHead() == peer ||
		gittest.HeadSHA(t, projectPath) != projectNext || f.gitlink(sub) != projectNext {
		t.Fatalf("recovered sync did not advance and publish the project pointer: %+v\n%s", trace, &output)
	}
	if got, err := os.ReadFile(ghCalls); err != nil || !strings.Contains(string(got), "pr view") {
		t.Fatalf("recovered sync missed PR reconciliation: %q, %v", got, err)
	}
	t.Log("exit-zero pull stopped sync before fetch, PR reconciliation and push. Unresolved local-only retry refused both callers. After resolution sync advanced the checkout, wrote the gitlink and published it.")
}

func TestOpenStageSessionRefusesUnreadablePullIndex(t *testing.T) {
	for _, phase := range []string{"entry", "after-success", "after-transport-failure"} {
		t.Run(phase, func(t *testing.T) {
			f, in := newAutostashFixture(t)
			in.Headless = true
			t.Setenv("LC_ALL", "C")
			f.initBureaucracyOrigin()
			before := f.bureaucracyHead()
			peer := f.advanceBureaucracyOrigin("peer.txt", "peer\n", "peer update")
			if phase == "after-transport-failure" {
				gittest.Run(t, f.root, "remote", "set-url", "origin", filepath.Join(t.TempDir(), "missing.git"))
			}
			indexPath := filepath.Join(f.root, ".git", "index")
			var original []byte
			corruptIndex := func() {
				t.Helper()
				if original != nil {
					t.Fatal("unexpected second attempt to replace index")
				}
				var err error
				original, err = os.ReadFile(indexPath)
				if err != nil {
					t.Fatal(err)
				}
				gittest.WriteFile(t, indexPath, "bad index\n")
			}
			trace := f.traceJournalPull()
			observePull := git.Hook
			git.Hook = func(dir string, args []string, dur time.Duration, err error) {
				count := len(trace.pulls)
				observePull(dir, args, dur, err)
				if len(trace.pulls) != count {
					corruptIndex()
				}
			}
			if phase == "entry" {
				corruptIndex()
			}
			in.ValidateEntry = func(*run.Metadata) error {
				t.Error("entry validation ran despite an unreadable index")
				return nil
			}
			err, output := f.refusedStageOpen(in)
			exit, ok := errors.AsType[*exec.ExitError](err)
			if !ok || exit.ExitCode() != 128 {
				t.Fatalf("expected wrapped index probe exit 128, got %v", err)
			}
			requireSyncText(t, err.Error(), f.root, "cannot inspect the bureaucracy index", "git ls-files --unmerged", "index file smaller than expected")
			if strings.Contains(output, "working offline") || trace.aborts != 0 {
				t.Fatalf("index failure triggered abort or offline fallback: %+v\n%s", trace, output)
			}
			switch phase {
			case "entry":
				if len(trace.pulls) != 0 || f.bureaucracyHead() != before {
					t.Fatalf("preflight failure allowed a pull: %+v", trace)
				}
			case "after-success":
				if !slices.Equal(trace.pulls, []error{nil}) || f.bureaucracyHead() != peer {
					t.Fatalf("postflight did not follow a successful pull: %+v", trace)
				}
			case "after-transport-failure":
				if len(trace.pulls) != 1 || trace.pulls[0] == nil || f.bureaucracyHead() != before {
					t.Fatalf("expected one transport failure: %+v", trace)
				}
				if !errors.Is(err, trace.pulls[0]) {
					t.Fatalf("index refusal dropped the pull error: %v", err)
				}
				requireSyncText(t, err.Error(), "git pull failed")
				if !strings.Contains(output, "missing.git") {
					t.Fatalf("transport diagnostics did not stream:\n%s", output)
				}
			}
			git.Hook = observePull
			gittest.WriteFile(t, indexPath, string(original))
			in.ValidateEntry = sdlcSessionEntry
			if phase == "after-transport-failure" {
				var out bytes.Buffer
				if err := doSync(f.root, &out, &out); err == nil || !strings.Contains(err.Error(), "git pull:") {
					t.Fatalf("explicit sync with a usable index should return the transport failure: %v\n%s", err, &out)
				}
				_, _, cancel, err := openStageSession(f.root, in, &out, &out)
				if err != nil {
					t.Fatalf("stage should admit offline with a usable index: %v\n%s", err, &out)
				}
				if err := cancel(); err != nil {
					t.Fatal(err)
				}
				requireSyncText(t, out.String(), "working offline")
			} else {
				f.admitStage(in)
			}
			t.Logf("corrupt index refused admission at %s: %v", phase, err)
		})
	}
}

func TestOpenStageSessionHeadlessAbortsAndRetriesPull(t *testing.T) {
	for _, backend := range []string{"merge", "apply"} {
		t.Run(backend, func(t *testing.T) {
			f := newSyncFixture(t)
			in := stageTurnInputs{
				Project:     "moe",
				RunSlug:     "auto-pull-conflict",
				DocID:       "design",
				LockPurpose: "stage",
				Headless:    true,
			}
			trailerstest.SeedRun(t, f.root, in.Project, in.RunSlug, "sdlc", run.StatusInProgress)
			f.divergeBureaucracy()
			gittest.Run(t, f.root, "config", "rebase.backend", backend)
			t.Setenv("LC_ALL", "C")
			local, upstream := f.bureaucracyHead(), f.originHead()
			const draft = "unrelated unstaged draft\n"
			draftPath := filepath.Join(f.root, "draft.txt")
			gittest.WriteFile(t, draftPath, draft)
			validations := 0
			in.ValidateEntry = func(*run.Metadata) error {
				validations++
				return nil
			}

			for attempt := 1; attempt <= 2; attempt++ {
				err, output := f.refusedStageOpen(in)
				requireSyncText(t, err.Error(), "stage did not start", "conflicting pull was aborted", "next stage open will retry", "moe sync")
				requireSyncText(t, output, "CONFLICT", "shared.txt", "Applied autostash")
				if f.bureaucracyHead() != local || f.originHead() != upstream ||
					gittest.Output(t, f.root, "symbolic-ref", "--short", "HEAD") != "main" {
					t.Fatalf("attempt %d changed the original branch or tips", attempt)
				}
				if paused, err := git.RebaseInProgress(f.root); err != nil || paused {
					t.Fatalf("attempt %d left rebase state: paused=%v, err=%v", attempt, paused, err)
				}
				if got := gittest.Output(t, f.root, "ls-files", "-u"); got != "" {
					t.Fatalf("attempt %d left unmerged index entries: %s", attempt, got)
				}
				if got, err := git.Output(f.root, "status", "--porcelain", "--", "draft.txt"); err != nil || got != " M draft.txt\n" {
					t.Fatalf("attempt %d did not keep the draft unstaged: %q, %v", attempt, got, err)
				}
				if got, err := os.ReadFile(draftPath); err != nil || string(got) != draft {
					t.Fatalf("attempt %d lost the draft: %q, %v", attempt, got, err)
				}
			}
			if validations != 0 {
				t.Fatalf("entry validation ran on a failed pull %d times", validations)
			}

			// A real journal writer can land between the failed open and retry.
			if err := repolock.With(f.root, repolock.Options{Purpose: "test-journal"}, func() error {
				_, err := journal.Commit(f.root, journal.Change{
					Message: "Record unrelated journal entry",
					Files:   map[string][]byte{"note.txt": []byte("journal write survived\n")},
				})
				return err
			}); err != nil {
				t.Fatalf("journal write after abort: %v", err)
			}
			upstream = f.advanceBureaucracyOrigin("shared.txt", "local\n", "remote: reconcile shared.txt")
			var stdout, stderr bytes.Buffer
			sess, _, cancel, err := openStageSession(f.root, in, &stdout, &stderr)
			if err != nil {
				t.Fatalf("open after reconciliation: %v\nstdout=%s\nstderr=%s", err, &stdout, &stderr)
			}
			t.Cleanup(func() {
				if err := cancel(); err != nil {
					t.Error(err)
				}
			})
			if validations != 1 || !git.Probe(sess.WorktreePath, "merge-base", "--is-ancestor", upstream, "HEAD") {
				t.Fatalf("retry did not admit the reconciled stage: validations=%d", validations)
			}
			if got := gittest.Output(t, sess.WorktreePath, "show", "HEAD:note.txt"); got != "journal write survived" {
				t.Fatalf("unrelated journal entry missing from admitted session: %q", got)
			}
			if got, err := os.ReadFile(draftPath); err != nil || string(got) != draft {
				t.Fatalf("retry lost the draft: %q, %v", got, err)
			}
		})
	}
}

func TestOpenStageSessionHeadlessPullRecoveryFailures(t *testing.T) {
	for _, failure := range []string{"abort", "before-pull", "after-pull"} {
		t.Run(failure, func(t *testing.T) {
			f := newSyncFixture(t)
			f.divergeBureaucracy()
			gittest.Run(t, f.root, "config", "rebase.backend", "merge")
			t.Setenv("LC_ALL", "C")
			in := stageTurnInputs{
				Project:     "moe",
				RunSlug:     "auto-pull-conflict",
				DocID:       "design",
				LockPurpose: "stage",
				Headless:    true,
			}
			local := f.bureaucracyHead()
			attempts := failStagePullCommand(t, failure)
			err, output := f.refusedStageOpen(in)
			if failure == "abort" {
				requireSyncText(t, err.Error(), "git pull", "rebase conflict", "git rebase --abort", "injected abort failure", f.root, "git status", "rebase --continue")
				requireSyncText(t, output, "CONFLICT", "shared.txt")
				f.assertHeadlessKeepsPausedRebase(in)
				if got, err := os.ReadFile(attempts); err != nil || string(got) != "abort\n" {
					t.Fatalf("expected exactly one abort for two opens, got %q, %v", got, err)
				}
				return
			}

			requireSyncText(t, err.Error(), "cannot inspect rebase state", "injected state probe failure", f.root)
			if _, err := os.Stat(attempts); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("state probe failure authorized an abort: %v", err)
			}
			if failure == "before-pull" {
				if output != "" || f.bureaucracyHead() != local || rebasePaused(t, f.root) {
					t.Fatalf("preflight failure allowed a pull: %s", output)
				}
			} else {
				requireSyncText(t, err.Error(), "git pull failed")
				requireSyncText(t, output, "CONFLICT", "shared.txt")
				if !rebasePaused(t, f.root) {
					t.Fatal("post-pull probe failure lost the paused rebase")
				}
			}
		})
	}
}

func failStagePullCommand(t *testing.T, failure string) string {
	t.Helper()
	realGit, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	attempts := filepath.Join(dir, "abort-attempts")
	t.Setenv("TEST_STAGE_PULL_REAL_GIT", realGit)
	t.Setenv("TEST_STAGE_PULL_FAILURE", failure)
	t.Setenv("TEST_STAGE_PULL_ABORTS", attempts)
	shim := `#!/bin/sh
if [ "$1" = rebase ] && [ "$2" = --abort ]; then
  printf 'abort\n' >> "$TEST_STAGE_PULL_ABORTS"
  if [ "$TEST_STAGE_PULL_FAILURE" = abort ]; then
    printf 'injected abort failure\n' >&2
    exit 71
  fi
fi
if [ "$1" = rev-parse ] && [ "$4" = rebase-merge ]; then
  if [ "$TEST_STAGE_PULL_FAILURE" = before-pull ] ||
     { [ "$TEST_STAGE_PULL_FAILURE" = after-pull ] && [ -d .git/rebase-merge ]; }; then
    printf 'injected state probe failure\n' >&2
    exit 72
  fi
fi
exec "$TEST_STAGE_PULL_REAL_GIT" "$@"
`
	if err := os.WriteFile(filepath.Join(dir, "git"), []byte(shim), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	return attempts
}

// rebasePaused reads the rebase state through PausedOperation rather than
// git.RebaseInProgress: failStagePullCommand's shim fails exactly
// RebaseInProgress's probe, and the assertions must still see the state.
func rebasePaused(t *testing.T, dir string) bool {
	t.Helper()
	p, err := git.PausedOperation(dir)
	if err != nil {
		t.Fatal(err)
	}
	return p != nil && p.Op == "rebase"
}

func (f *syncFixture) refusedStageOpen(in stageTurnInputs) (error, string) {
	f.t.Helper()
	var stdout, stderr bytes.Buffer
	sess, _, cancel, err := openStageSession(f.root, in, &stdout, &stderr)
	if err == nil {
		if cancelErr := cancel(); cancelErr != nil {
			f.t.Error(cancelErr)
		}
		f.t.Fatalf("expected stage refusal, got session %+v\nstdout=%s\nstderr=%s", sess, &stdout, &stderr)
	}
	branch := session.BranchName(in.Project, in.RunSlug, in.DocID)
	if refs := gittest.Output(f.t, f.root, "for-each-ref", "refs/heads/"+branch); refs != "" {
		f.t.Fatalf("stage refusal left session refs: %s", refs)
	}
	if trees := gittest.Output(f.t, f.root, "worktree", "list", "--porcelain"); strings.Count("\n"+trees, "\nworktree ") != 1 {
		f.t.Fatalf("stage refusal left a session worktree:\n%s", trees)
	}
	if _, err := os.Stat(session.ClaimPath(f.root, in.Project, in.RunSlug, in.DocID)); !errors.Is(err, os.ErrNotExist) {
		f.t.Fatalf("stage refusal left a session claim: %v", err)
	}
	return err, stdout.String() + stderr.String()
}

func (f *syncFixture) assertHeadlessKeepsPausedRebase(in stageTurnInputs) {
	f.t.Helper()
	before := f.bureaucracyHead()
	unmerged := gittest.Output(f.t, f.root, "ls-files", "-u")
	if !rebasePaused(f.t, f.root) || unmerged == "" {
		f.t.Fatal("expected a paused rebase with unmerged index entries")
	}
	in.Headless = true
	err, output := f.refusedStageOpen(in)
	requireSyncText(f.t, err.Error(), "rebase is in progress", "rebase --continue", "rebase --abort", "shared.txt")
	if f.bureaucracyHead() != before || gittest.Output(f.t, f.root, "ls-files", "-u") != unmerged ||
		!rebasePaused(f.t, f.root) || output != "" {
		f.t.Fatalf("headless open disturbed the existing rebase: %s", output)
	}
}

func requireSyncText(t *testing.T, output string, fragments ...string) {
	t.Helper()
	for _, fragment := range fragments {
		if !strings.Contains(output, fragment) {
			t.Errorf("missing %q in:\n%s", fragment, output)
		}
	}
}

// TestAutoPullWarnsAndContinuesOnNetworkFailure: origin unreachable
// (path doesn't exist). AutoPull must warn and return nil so the turn
// continues offline.
func TestAutoPullWarnsAndContinuesOnNetworkFailure(t *testing.T) {
	f := newSyncFixture(t)
	f.initBureaucracyOrigin()
	bogus := filepath.Join(t.TempDir(), "does-not-exist.git")
	gittest.Run(t, f.root, "remote", "set-url", "origin", bogus)

	headBefore := f.bureaucracyHead()
	var stdout, stderr bytes.Buffer
	if err := sync.AutoPull(f.root, true, &stdout, &stderr); err != nil {
		t.Fatalf("AutoPull returned %v; should warn and continue on network failure", err)
	}
	if f.bureaucracyHead() != headBefore {
		t.Fatal("AutoPull mutated HEAD on a failure path")
	}
	if !strings.Contains(stderr.String(), "[auto-sync skipped]") {
		t.Fatalf("expected warn line on stderr, got %q", stderr.String())
	}
}

// ---- small test utilities ----

func lastCommitMessage(t *testing.T, root string) string {
	t.Helper()
	return gittest.Output(t, root, "log", "-1", "--format=%B")
}

// TestPushBumpStampsConsentOnlyInsideAWalk is the stamp rule at the one
// emit site whose commit body is built outside package cli.
//
// sync.BumpOne runs from the push merge path, so it lands inside a
// machine walk whenever a ride ships a run — and its commit is scoped to
// projects/<id>/src, which is exactly the path filter the heartbeat's
// ride-exit walk uses. Unstamped, a ride that shipped read its
// own bump as an operator act and froze both cursors. The operator
// direction matters as much: `moe push` by hand must leave the message
// byte-identical to what it was before the trailer existed.
func TestPushBumpStampsConsentOnlyInsideAWalk(t *testing.T) {
	for _, tc := range []struct {
		name string
		ride bool
	}{
		{name: "operator"},
		{name: "walk", ride: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newSyncFixture(t)
			f.addProjectSubmodule("proj", "main")
			f.advanceOrigin("proj", "main", "hello\n")
			if tc.ride {
				t.Cleanup(withRideMode(rideDynamic))
			}
			var stdout bytes.Buffer
			if err := sync.BumpOne(context.Background(), f.root, "proj", walkConsent(), &stdout, nil); err != nil {
				t.Fatalf("BumpOne: %v\nstdout=%s", err, stdout.String())
			}
			msg := lastCommitMessage(t, f.root)
			if !strings.Contains(msg, "Bump project pointers") {
				t.Fatalf("wrong commit landed:\n%s", msg)
			}
			switch {
			case tc.ride && !strings.Contains(msg, "MoE-Consent: dynamic"):
				t.Errorf("a ride's pointer bump is unmarked — the ride-exit walk reads it as the operator's:\n%s", msg)
			case !tc.ride && strings.Contains(msg, "MoE-Consent:"):
				t.Errorf("an operator's own push stamped its bump:\n%s", msg)
			}
			// The gate's own predicate, not just the trailer text.
			if got := machineAuthored(msg); got != tc.ride {
				t.Errorf("machineAuthored(bump) = %v, want %v:\n%s", got, tc.ride, msg)
			}
		})
	}
}
