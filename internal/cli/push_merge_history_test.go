package cli

import (
	"bytes"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/modulecollective/moe/internal/git"
	"github.com/modulecollective/moe/internal/git/gittest"
	"github.com/modulecollective/moe/internal/push"
	"github.com/modulecollective/moe/internal/run"
)

// advanceOrigin commits path on origin's main from a separate clone and
// returns the new default tip. The sandbox clone is pointed at the same
// origin push will use, so its fetches see the advance.
func (f *pushFixture) advanceOrigin(path, content, msg string) string {
	f.t.Helper()
	gittest.Run(f.t, f.clonePath, "remote", "set-url", "origin", f.origin)
	work := f.t.TempDir()
	gittest.Run(f.t, "", "clone", "-q", "-b", "main", f.origin, work)
	sha := gittest.WriteAndCommit(f.t, work, path, content, msg)
	gittest.Run(f.t, work, "push", "-q", "origin", "main")
	return sha
}

// buryMerge merges origin's current main into the run branch and adds
// one more topic commit above it, the incident's history.
func (f *pushFixture) buryMerge() string {
	f.t.Helper()
	f.advanceOrigin("other.txt", "other\n", "default advance")
	gittest.Run(f.t, f.clonePath, "fetch", "-q", "origin", "main")
	gittest.Run(f.t, f.clonePath, "merge", "-q", "--no-ff", "--no-edit", "origin/main")
	gittest.WriteAndCommit(f.t, f.clonePath, "feature2.txt", "two\n", "add feature two")
	return gittest.HeadSHA(f.t, f.clonePath)
}

// installHookProbe records what the project's pre-push script sees: the
// attached ref and the commit it vets. The returned path exists only
// once the script ran.
func (f *pushFixture) installHookProbe() string {
	f.t.Helper()
	marker := filepath.Join(f.t.TempDir(), "hook-saw")
	f.t.Setenv("MOE_TEST_HOOK_SAW", marker)
	writeHookScript(f.t, f.root, f.projectID, "pre-push", "10-probe.sh", `#!/bin/sh
{ git symbolic-ref HEAD; git rev-parse HEAD; } > "$MOE_TEST_HOOK_SAW"
`)
	return marker
}

// failRecovery makes any recovery session a test failure.
func failRecovery(t *testing.T) {
	t.Helper()
	prevConflict, prevReplay, prevHook := openCodeSessionForRebaseConflict, openCodeSessionForLinearReplay, openCodeSessionForHookFailure
	openCodeSessionForRebaseConflict = func(*run.Metadata, *push.RebaseConflictError, bool, io.Writer, io.Writer) (int, error) {
		t.Fatal("rebase recovery opened")
		return 0, nil
	}
	openCodeSessionForLinearReplay = func(*run.Metadata, *push.LinearReplayError, bool, io.Writer, io.Writer) (int, error) {
		t.Fatal("merge replay recovery opened")
		return 0, nil
	}
	openCodeSessionForHookFailure = func(*run.Metadata, *hookFailure, bool, io.Writer, io.Writer) (int, error) {
		t.Fatal("hook recovery opened")
		return 0, nil
	}
	t.Cleanup(func() {
		openCodeSessionForRebaseConflict, openCodeSessionForLinearReplay, openCodeSessionForHookFailure = prevConflict, prevReplay, prevHook
	})
}

// requireLinearShip checks the published tip descends from base with
// no merges above it, both topic commits survive, and the tree matches.
func requireLinearShip(t *testing.T, repo, base, shipped, wantTree string) {
	t.Helper()
	if !git.Probe(repo, "merge-base", "--is-ancestor", base, shipped) {
		t.Fatalf("shipped %s does not descend from saved default %s", shipped, base)
	}
	if merges := gittest.Output(t, repo, "rev-list", "--merges", base+".."+shipped); merges != "" {
		t.Fatalf("shipped merges above default: %s", merges)
	}
	subjects := strings.Split(gittest.Output(t, repo, "log", "--format=%s", base+".."+shipped), "\n")
	if !slices.Equal(subjects, []string{"add feature two", "add feature"}) {
		t.Fatalf("shipped subjects = %q", subjects)
	}
	if got := gittest.Output(t, repo, "rev-parse", shipped+"^{tree}"); got != wantTree {
		t.Fatalf("shipped tree %s, want %s", got, wantTree)
	}
}

// TestPushReplaysBuriedMergeOnBothRoutes: a merge of default buried under
// a later commit used to ship as is. Both routes now vet and publish a
// linear replay above the saved default.
func TestPushReplaysBuriedMergeOnBothRoutes(t *testing.T) {
	for _, route := range []string{"merge", "pr"} {
		t.Run(route, func(t *testing.T) {
			f := newPushFixture(t)
			original := f.buryMerge()
			wantTree := gittest.Output(t, f.clonePath, "rev-parse", original+"^{tree}")
			base := f.originHead()
			marker := f.installHookProbe()
			args := []string{"sdlc", "push", f.projectID + "/" + f.runID}
			if route == "pr" {
				const fakeRemote = "https://github.com/owner/repo.git"
				addInsteadOfRewrite(t, fakeRemote, f.origin)
				gittest.WriteFile(t, filepath.Join(f.root, "projects", f.projectID, "project.json"),
					`{"id":"`+f.projectID+`","submodule":"projects/`+f.projectID+`/src","remote":"`+fakeRemote+`","default_branch":"main"}`+"\n")
				gittest.Run(t, f.root, "add", filepath.Join("projects", f.projectID, "project.json"))
				gittest.Run(t, f.root, "commit", "-m", "use GitHub-shaped remote")
				fakeGh(t, nil)
				args = []string{"sdlc", "push", "--pr", f.projectID + "/" + f.runID}
			}

			stdout, stderr, code := f.runInRoot(args...)
			if code != 0 {
				t.Fatalf("exit=%d\nstdout=%s\nstderr=%s", code, stdout, stderr)
			}
			if !strings.Contains(stdout, "replaying it without them") {
				t.Fatalf("no replay line:\n%s", stdout)
			}
			saw, err := os.ReadFile(marker)
			if err != nil {
				t.Fatalf("project hook did not run: %v", err)
			}
			hookRef, hookTip, _ := strings.Cut(strings.TrimSpace(string(saw)), "\n")
			if hookRef != "refs/heads/"+f.branch || hookTip == original {
				t.Fatalf("hook saw %q at %s, want the attached rewritten tip", hookRef, hookTip)
			}
			var shipped string
			if route == "merge" {
				shipped = f.originHead()
				if body := gittest.Output(t, f.root, "log", "-1", "--format=%B", "HEAD~1"); !strings.Contains(body, "MoE-Merged: "+hookTip) {
					t.Fatalf("merged record does not name %s:\n%s", hookTip, body)
				}
			} else {
				shipped = gittest.Output(t, f.origin, "rev-parse", "refs/heads/"+f.branch)
				if got := f.originHead(); got != base {
					t.Fatalf("PR route moved default from %s to %s", base, got)
				}
				idx, err := run.BuildJournalIndex(f.root)
				if err != nil {
					t.Fatal(err)
				}
				if got := idx.PRHead[f.projectID+"/"+f.runID]; got != hookTip {
					t.Fatalf("PR head record = %s, want %s", got, hookTip)
				}
			}
			if shipped != hookTip {
				t.Fatalf("published %s, hook vetted %s", shipped, hookTip)
			}
			requireLinearShip(t, f.origin, base, shipped, wantTree)
			f.assertReviewPins(base, shipped)
			t.Logf("%s route: %s (merge above %s) shipped as linear %s", route, original, base, shipped)
		})
	}
}

// TestPushMergeReplayConflictDefersAndRecoveryShips: the replay hits the
// conflict the merge already resolved. Push restores the branch and
// defers to build before any script or remote write; a rebase resolution
// then ships linear.
func TestPushMergeReplayConflictDefersAndRecoveryShips(t *testing.T) {
	f := newPushFixture(t)
	base := f.advanceOrigin("feature.txt", "from-default\n", "default-side feature")
	gittest.Run(t, f.clonePath, "fetch", "-q", "origin", "main")
	gittest.RunFails(t, f.clonePath, "merge", "--no-edit", "origin/main")
	gittest.WriteFile(t, filepath.Join(f.clonePath, "feature.txt"), "resolved\n")
	gittest.Run(t, f.clonePath, "add", "feature.txt")
	gittest.Run(t, f.clonePath, "commit", "-q", "--no-edit")
	gittest.WriteAndCommit(t, f.clonePath, "feature2.txt", "two\n", "add feature two")
	original := gittest.HeadSHA(t, f.clonePath)
	wantTree := gittest.Output(t, f.clonePath, "rev-parse", original+"^{tree}")
	marker := f.installHookProbe()

	var captured *push.RebaseConflictError
	prev := openCodeSessionForRebaseConflict
	openCodeSessionForRebaseConflict = func(md *run.Metadata, c *push.RebaseConflictError, _ bool, _, _ io.Writer) (int, error) {
		captured = c
		// What recovery starts from: the original branch, attached and clean.
		if ref := gittest.Output(t, f.clonePath, "symbolic-ref", "HEAD"); ref != "refs/heads/"+f.branch {
			t.Fatalf("recovery started on %s", ref)
		}
		if tip := gittest.HeadSHA(t, f.clonePath); tip != original {
			t.Fatalf("recovery started at %s, want %s", tip, original)
		}
		if st := gittest.Output(t, f.clonePath, "status", "--porcelain"); st != "" {
			t.Fatalf("recovery started dirty:\n%s", st)
		}
		if paused, err := git.RebaseInProgress(f.clonePath); err != nil || paused {
			t.Fatalf("recovery started mid-rebase: %v %v", paused, err)
		}
		// The recovery turn: resolve on rebase.
		gittest.RunFails(t, f.clonePath, "rebase", "--no-rebase-merges", "origin/main")
		gittest.WriteFile(t, filepath.Join(f.clonePath, "feature.txt"), "resolved\n")
		gittest.Run(t, f.clonePath, "add", "feature.txt")
		gittest.RunWithEnv(t, f.clonePath, []string{"GIT_EDITOR=true"}, "rebase", "--continue")
		return 0, &pushDeferredError{Recovery: "rebase-conflict", Project: md.Project, Run: md.ID}
	}
	t.Cleanup(func() { openCodeSessionForRebaseConflict = prev })

	t.Setenv("MOE_HOME", f.root)
	t.Setenv("NO_COLOR", "1")
	var stdout, stderr bytes.Buffer
	code, err := runPushTyped("sdlc", []string{f.projectID + "/" + f.runID}, &stdout, &stderr)
	var deferred *pushDeferredError
	if code != 0 || !errors.As(err, &deferred) || deferred.Recovery != "rebase-conflict" {
		t.Fatalf("code=%d err=%v; stderr=%s", code, err, &stderr)
	}
	if captured == nil || !slices.Contains(captured.Conflicts, "feature.txt") ||
		captured.OriginalTip != original || captured.DefaultTip != base {
		t.Fatalf("conflict context = %+v", captured)
	}
	kickoff := buildRebaseConflictKickoff("sdlc", captured)
	for _, want := range []string{"feature.txt", "Pre-rebase tip: " + original, "Target (origin/main): " + base} {
		if !strings.Contains(kickoff, want) {
			t.Fatalf("kickoff missing %q:\n%s", want, kickoff)
		}
	}
	if _, err := os.Stat(marker); err == nil {
		t.Fatal("project script ran before the conflict deferral")
	}
	if got := f.originHead(); got != base || f.originHasRef("refs/heads/"+f.branch) {
		t.Fatalf("conflict wrote to origin: main %s (want %s), branch present %v", got, base, f.originHasRef("refs/heads/"+f.branch))
	}

	// The retry after recovery ships the resolved linear tip unchanged.
	resolved := gittest.HeadSHA(t, f.clonePath)
	out, errOut, code := f.runInRoot("sdlc", "push", f.projectID+"/"+f.runID)
	if code != 0 {
		t.Fatalf("retry exit=%d\nstdout=%s\nstderr=%s", code, out, errOut)
	}
	if got := f.originHead(); got != resolved {
		t.Fatalf("retry shipped %s, want resolved tip %s", got, resolved)
	}
	requireLinearShip(t, f.origin, base, resolved, wantTree)
}

// TestPushMergeReplayCheckDefersToBuild: a merge-only file would vanish
// from the replay. Push restores the original tip and opens build
// recovery under its own reason; a retry checks again.
func TestPushMergeReplayCheckDefersToBuild(t *testing.T) {
	f := newPushFixture(t)
	base := f.advanceOrigin("other.txt", "other\n", "default advance")
	gittest.Run(t, f.clonePath, "fetch", "-q", "origin", "main")
	gittest.Run(t, f.clonePath, "merge", "-q", "--no-ff", "--no-commit", "origin/main")
	gittest.WriteFile(t, filepath.Join(f.clonePath, "evil.txt"), "only in the merge\n")
	gittest.Run(t, f.clonePath, "add", "evil.txt")
	gittest.Run(t, f.clonePath, "commit", "-q", "--no-edit")
	gittest.WriteAndCommit(t, f.clonePath, "feature2.txt", "two\n", "add feature two")
	original := gittest.HeadSHA(t, f.clonePath)
	marker := f.installHookProbe()

	type turn struct {
		doc  string
		opts stageSessionOpts
	}
	var turns []turn
	prev := runStageSession
	runStageSession = func(_, _, doc string, opts stageSessionOpts, _, _ io.Writer) int {
		turns = append(turns, turn{doc, opts})
		return 0
	}
	t.Cleanup(func() { runStageSession = prev })

	t.Setenv("MOE_HOME", f.root)
	t.Setenv("NO_COLOR", "1")
	for attempt := 1; attempt <= 2; attempt++ {
		var stdout, stderr bytes.Buffer
		code, err := runPushTyped("sdlc", []string{f.projectID + "/" + f.runID}, &stdout, &stderr)
		var deferred *pushDeferredError
		if code != 0 || !errors.As(err, &deferred) || deferred.Recovery != "merge-replay" {
			t.Fatalf("attempt %d: code=%d err=%v; stderr=%s", attempt, code, err, &stderr)
		}
		if !strings.Contains(stderr.String(), "failed a check") {
			t.Fatalf("attempt %d: stderr does not name the failed check:\n%s", attempt, &stderr)
		}
		if len(turns) != attempt {
			t.Fatalf("attempt %d: %d recovery turns", attempt, len(turns))
		}
		got := turns[attempt-1]
		if got.doc != "build" || got.opts.NextStageOverride != "push" {
			t.Fatalf("attempt %d: recovery opened %s -> %s", attempt, got.doc, got.opts.NextStageOverride)
		}
		for _, want := range []string{
			"found merge commits on " + f.branch + " above origin/main",
			"differs from the original tip's tree",
			"Original tip: " + original,
			"Target (origin/main): " + base,
			"The replay was discarded",
			"no merge commits of its own",
		} {
			if !strings.Contains(got.opts.InitialPrompt, want) {
				t.Fatalf("attempt %d: kickoff missing %q:\n%s", attempt, want, got.opts.InitialPrompt)
			}
		}
		if strings.Contains(got.opts.InitialPrompt, "aborted") {
			t.Fatalf("kickoff claims an abort:\n%s", got.opts.InitialPrompt)
		}
		if ref := gittest.Output(t, f.clonePath, "symbolic-ref", "HEAD"); ref != "refs/heads/"+f.branch || gittest.HeadSHA(t, f.clonePath) != original {
			t.Fatalf("attempt %d: clone left on %s at %s", attempt, ref, gittest.HeadSHA(t, f.clonePath))
		}
		if st := gittest.Output(t, f.clonePath, "status", "--porcelain"); st != "" {
			t.Fatalf("attempt %d: clone dirty:\n%s", attempt, st)
		}
	}
	if _, err := os.Stat(marker); err == nil {
		t.Fatal("project script ran before the replay deferral")
	}
	if got := f.originHead(); got != base || f.originHasRef("refs/heads/"+f.branch) {
		t.Fatalf("deferral wrote to origin: main %s, branch present %v", got, f.originHasRef("refs/heads/"+f.branch))
	}
	if got := deferredLabel("merge-replay"); got != "merge replay" {
		t.Fatalf("cascade label = %q", got)
	}
}

// TestPushStopsBeforeScriptsWhenHistoryGateFails: a wrong checkout, an
// unreadable history and a failed reattachment each stop push loudly
// with no project script, recovery or remote write.
func TestPushStopsBeforeScriptsWhenHistoryGateFails(t *testing.T) {
	for _, tc := range []struct{ name, want string }{
		{"detached", "must have moe/fix-it checked out"},
		{"unreadable-history", "descends from"},
		{"failed-reattach", "reattach HEAD"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newPushFixture(t)
			original := f.buryMerge()
			base := f.originHead()
			marker := f.installHookProbe()
			failRecovery(t)
			gitPath := func(p string) string {
				rel := gittest.Output(t, f.clonePath, "rev-parse", "--git-path", p)
				if filepath.IsAbs(rel) {
					return rel
				}
				return filepath.Join(f.clonePath, rel)
			}
			switch tc.name {
			case "detached":
				gittest.Run(t, f.clonePath, "checkout", "-q", "--detach")
			case "unreadable-history":
				merge := gittest.Output(t, f.clonePath, "rev-parse", original+"^")
				if err := os.Remove(gitPath(filepath.Join("objects", merge[:2], merge[2:]))); err != nil {
					t.Fatal(err)
				}
			case "failed-reattach":
				lock := gitPath("HEAD.lock")
				hook := gitPath("hooks/post-rewrite")
				if err := os.MkdirAll(filepath.Dir(hook), 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(hook, []byte("#!/bin/sh\n: > "+lock+"\n"), 0o755); err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = os.Remove(lock) })
			}

			stdout, stderr, code := f.runInRoot("sdlc", "push", f.projectID+"/"+f.runID)
			if code == 0 || !strings.Contains(stderr, tc.want) {
				t.Fatalf("want a loud stop naming %q; exit=%d\nstdout=%s\nstderr=%s", tc.want, code, stdout, stderr)
			}
			if _, err := os.Stat(marker); err == nil {
				t.Fatal("project script ran after the history gate failed")
			}
			if got := f.originHead(); got != base || f.originHasRef("refs/heads/"+f.branch) {
				t.Fatalf("stop wrote to origin: main %s, branch present %v", got, f.originHasRef("refs/heads/"+f.branch))
			}
			if md := f.reloadRun(); md.Status != run.StatusInProgress {
				t.Fatalf("status = %s", md.Status)
			}
			t.Logf("%s: %s", tc.name, strings.TrimSpace(stderr))
		})
	}
}
