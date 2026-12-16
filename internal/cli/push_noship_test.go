package cli

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/modulecollective/moe/internal/git/gittest"
	"github.com/modulecollective/moe/internal/project"
	"github.com/modulecollective/moe/internal/run"
	"github.com/modulecollective/moe/internal/sandbox"
)

// noShipGate is a filled, ready build test.md declaring that the run
// deliberately ships no project-repo change.
const noShipGate = `# Test

## Gate

` + "```json" + `
{"status":"ready","ship":"none"}
` + "```" + `

## What was verified

the knowledge topic renders; ` + "`go test ./...`" + ` is green

## What wasn't verified

nothing — the run's whole deliverable is bureaucracy commits
`

// plainReadyGate is the same canvas without the declaration — today's
// behaviour, whatever the branch looks like.
var plainReadyGate = strings.Replace(noShipGate, `{"status":"ready","ship":"none"}`, `{"status":"ready"}`, 1)

var malformedNoShipGate = strings.Replace(noShipGate, `"ship":"none"`, `"ship":"none","ship":null`, 1)

// writeTestGate commits build's test.md into the run, the way a build
// turn would. Committing matters: close refuses a dirty
// bureaucracy tree, so a canvas left uncommitted would fail the close
// for the wrong reason.
func (f *pushFixture) writeTestGate(body string) {
	f.t.Helper()
	path := run.ContentFilePath(f.projectID, f.runID, "build", "test.md")
	gittest.WriteFile(f.t, filepath.Join(f.root, path), body)
	gittest.Run(f.t, f.root, "add", path)
	gittest.Run(f.t, f.root, "commit", "--only", "-m",
		"work: update build\n\nMoE-Run: "+f.runID+"\nMoE-Document: build\n", "--", path)
}

// rewindBranchToDefault drops the fixture's feature commit so moe/<run>
// sits exactly at the default branch — the shape of a run whose build
// stage attached a sandbox and committed nothing to it.
func (f *pushFixture) rewindBranchToDefault() {
	f.t.Helper()
	gittest.Run(f.t, f.clonePath, "reset", "--hard", "main")
}

func (f *pushFixture) onNoShipClose(body string) {
	f.t.Helper()
	f.t.Setenv("TEST_CLOSE_CLONE", f.clonePath)
	hook := filepath.Join(f.t.TempDir(), "post-commit")
	gittest.WriteFile(f.t, hook, `#!/bin/sh
set -eu
case "$(git log -1 --format=%s)" in
  *"no ship: no project change"*)
`+body+`
    ;;
esac
`)
	if err := os.Chmod(hook, 0o755); err != nil {
		f.t.Fatal(err)
	}
	gittest.Run(f.t, f.root, "config", "core.hooksPath", filepath.Dir(hook))
}

func TestPushNoShipComparesWithRegisteredDefault(t *testing.T) {
	for _, tc := range []struct {
		name                         string
		freshTracking, behind, ahead bool
	}{
		{name: "local default stale", freshTracking: true},
		{name: "both cached refs stale"},
		{name: "run behind upstream", behind: true},
		{name: "one run-only commit", ahead: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newPushFixture(t)
			f.writeTestGate(noShipGate)
			seed := f.originHead()
			upstream := t.TempDir()
			gittest.Run(t, "", "clone", f.origin, upstream)
			landed := gittest.WriteAndCommit(t, upstream, "landed.txt", "upstream work\n", "Land work upstream")
			gittest.Run(t, upstream, "push", "origin", "main")
			gittest.Run(t, f.clonePath, "fetch", "--refmap=", f.origin, "refs/heads/main")
			gittest.Run(t, f.clonePath, "reset", "--hard", landed)
			wantTracking, wantRun, wantDefault := seed, landed, landed
			if tc.freshTracking {
				wantTracking = landed
				gittest.Run(t, f.clonePath, "fetch", "--refmap=", f.origin, "refs/heads/main:refs/remotes/origin/main")
			}
			if tc.behind || tc.ahead {
				wantDefault = gittest.WriteAndCommit(t, upstream, "later.txt", "more upstream work\n", "Advance upstream again")
				gittest.Run(t, upstream, "push", "origin", "main")
			}
			if tc.ahead {
				wantRun = gittest.WriteAndCommit(t, f.clonePath, "run-only.txt", "local work\n", "Commit only on the run")
			}
			runRef := "refs/heads/" + f.branch
			for ref, want := range map[string]string{
				"refs/heads/main": seed, "refs/remotes/origin/main": wantTracking, runRef: wantRun,
			} {
				if got := gittest.Output(t, f.clonePath, "rev-parse", ref); got != want {
					t.Fatalf("fixture %s = %s, want %s", ref, got, want)
				}
			}
			origin := gittest.Output(t, f.clonePath, "remote", "get-url", "origin")
			if origin != filepath.Join(f.root, "projects", f.projectID, "src") || f.originHead() != wantDefault {
				t.Fatalf("fixture clone origin = %s, upstream main = %s", origin, f.originHead())
			}
			if tc.freshTracking || tc.behind {
				gittest.Run(t, f.clonePath, "config", "fetch.prune", "true")
				gittest.Run(t, f.clonePath, "config", "fetch.pruneTags", "true")
				gittest.Run(t, f.clonePath, "tag", "local-only")
			}
			refsBefore := gittest.Output(t, f.clonePath, "show-ref")
			inspectionPath := f.clonePath
			if !tc.ahead {
				// Record Git state after verification and before terminal disposal.
				inspectionPath = t.TempDir()
				t.Setenv("TEST_CLOSE_SNAPSHOT", inspectionPath)
				f.onNoShipClose(`cp -a "$TEST_CLOSE_CLONE/.git" "$TEST_CLOSE_SNAPSHOT/.git"`)
			}
			args := []string{"sdlc", "push", f.projectID + "/" + f.runID}
			out, errs, code := f.runInRoot(args...)
			t.Logf("moe %s exit %d\n%s%s", strings.Join(args, " "), code, out, errs)
			if tc.ahead {
				inspection := wantDefault + ".." + runRef
				if code != 1 || f.reloadRun().Status != run.StatusInProgress ||
					!strings.Contains(errs, "1 commit(s) ahead of registered default branch \"main\"") ||
					!strings.Contains(errs, "`git log "+inspection+"`") {
					t.Fatalf("expected a one-commit refusal with range %s", inspection)
				}
				if got := gittest.Output(t, f.clonePath, "log", "--format=%H", inspection); got != wantRun {
					t.Fatalf("inspection lists %s, want only %s", got, wantRun)
				}
			} else {
				if code != 0 || f.reloadRun().Status != run.StatusClosed ||
					!strings.Contains(out, "no project change to ship — closed "+f.branch) {
					t.Fatal("expected the no-ship close")
				}
				if _, err := os.Stat(f.clonePath); !os.IsNotExist(err) {
					t.Fatalf("closed clone remains: %v", err)
				}
			}
			if f.originHead() != wantDefault || f.originHasRef(runRef) {
				t.Fatal("no-ship verification changed the registered remote")
			}
			if gittest.Output(t, inspectionPath, "remote", "get-url", "origin") != origin ||
				gittest.Output(t, inspectionPath, "show-ref") != refsBefore ||
				gittest.Output(t, inspectionPath, "symbolic-ref", "HEAD") != runRef {
				t.Fatal("no-ship verification changed the clone origin, refs or checkout")
			}
			if got := gittest.Output(t, inspectionPath, "rev-parse", "FETCH_HEAD^{commit}"); got != wantDefault {
				t.Fatalf("FETCH_HEAD = %s, want registered default tip %s", got, wantDefault)
			}
		})
	}
}

func TestPushRefusesStoredRelativeProjectRemote(t *testing.T) {
	scratch := t.TempDir()
	firstRoot := filepath.Join(scratch, "first", "bureaucracy")
	secondRoot := filepath.Join(scratch, "second", "bureaucracy")
	for _, path := range []string{firstRoot, filepath.Dir(secondRoot)} {
		if err := os.MkdirAll(path, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	gittest.InitAt(t, firstRoot)
	gittest.Run(t, firstRoot, "config", "--global", "protocol.file.allow", "always")
	markBureaucracy(t, firstRoot)
	gittest.Commit(t, firstRoot, "Initialize bureaucracy")
	stubEditor(t)

	const registered = "../tele.git"
	origin := filepath.Join(filepath.Dir(firstRoot), "tele.git")
	decoy := filepath.Join(filepath.Dir(secondRoot), "tele.git")
	upstream := filepath.Join(scratch, "upstream")
	gittest.Run(t, firstRoot, "init", "--bare", "-b", "main", origin)
	gittest.Run(t, firstRoot, "clone", origin, upstream)
	seed := gittest.Commit(t, upstream, "Seed registered main")
	gittest.Run(t, upstream, "push", "origin", "main")
	gittest.Run(t, firstRoot, "clone", "--bare", origin, decoy)

	pj := &project.Metadata{
		ID: "tele", Ship: string(project.ShipMerge), Submodule: project.SubmoduleDir("tele"),
		Remote: registered, DefaultBranch: "main",
	}
	gittest.Run(t, firstRoot, "submodule", "add", "-b", "main", origin, pj.Submodule)
	writeProjectMetadata(t, firstRoot, pj)
	gittest.Commit(t, firstRoot, "Register project with legacy relative metadata")
	const id = "fix-it"
	if _, err := run.New(firstRoot, pj.ID, run.Options{ID: id, Workflow: "sdlc"}); err != nil {
		t.Fatal(err)
	}
	gittest.WriteAndCommit(t, firstRoot, run.ContentFilePath(pj.ID, id, "build", "code.md"), "# Code\n", "Write build canvas")
	gittest.Run(t, firstRoot, "clone", "--recurse-submodules", firstRoot, secondRoot)
	// Keep auto-pull from advancing the journal while the second checkout
	// edits its local build declaration for each push route.
	gittest.Run(t, secondRoot, "remote", "remove", "origin")
	t.Chdir(secondRoot)

	f := &pushFixture{t: t, root: secondRoot, projectID: pj.ID, origin: origin, runID: id, branch: branchPrefix + id}
	f.writeTestGate(noShipGate)
	var err error
	f.clonePath, err = sandbox.EnsureRetained(secondRoot, pj.ID, id)
	if err != nil {
		t.Fatal(err)
	}
	enrollTestClone(t, secondRoot, pj.ID, id)
	if err := sandbox.CheckoutBranch(f.clonePath, f.branch); err != nil {
		t.Fatal(err)
	}
	runRef := "refs/heads/" + f.branch
	landed := gittest.WriteAndCommit(t, f.clonePath, "feature.txt", "landed in sibling only\n", "Add run work")
	gittest.Run(t, f.clonePath, "push", decoy, runRef+":refs/heads/main")
	if f.originHead() != seed || gittest.Output(t, decoy, "rev-parse", "main") != landed {
		t.Fatal("expected only the second checkout's sibling to contain the run tip")
	}
	originRefs := gittest.Output(t, origin, "show-ref")
	decoyRefs := gittest.Output(t, decoy, "show-ref")
	cloneOrigin := gittest.Output(t, f.clonePath, "remote", "get-url", "origin")
	diagnostic := `update the remote in projects/tele/project.json: relative local repository path "../tele.git"`

	checkRefusal := func(args ...string) {
		journal := gittest.HeadSHA(t, secondRoot)
		cloneRefs := gittest.Output(t, f.clonePath, "show-ref")
		out, errs, code := f.runInRoot(args...)
		t.Logf("moe %s exit %d\n%s%s", strings.Join(args, " "), code, out, errs)
		if code != 1 || !strings.Contains(errs, diagnostic) ||
			!strings.Contains(errs, "Use an absolute local path or Git remote URL") {
			t.Fatal("expected an actionable refusal of the stored relative path")
		}
		if f.reloadRun().Status != run.StatusInProgress || gittest.HeadSHA(t, secondRoot) != journal {
			t.Fatal("refusal changed the run or journal")
		}
		if gittest.Output(t, origin, "show-ref") != originRefs || gittest.Output(t, decoy, "show-ref") != decoyRefs {
			t.Fatal("refusal changed the registered remote or the second checkout's sibling")
		}
		if gittest.Output(t, f.clonePath, "show-ref") != cloneRefs ||
			gittest.Output(t, f.clonePath, "remote", "get-url", "origin") != cloneOrigin {
			t.Fatal("refusal changed the clone refs or configured origin")
		}
		if _, err := os.Stat(filepath.Join(f.clonePath, ".git", "FETCH_HEAD")); !os.IsNotExist(err) {
			t.Fatalf("expected no fetch, stat FETCH_HEAD: %v", err)
		}
	}

	target := pj.ID + "/" + id
	checkRefusal("sdlc", "push", target)
	f.writeTestGate(plainReadyGate)
	shipTip := gittest.WriteAndCommit(t, f.clonePath, "ship.txt", "ready to ship\n", "Advance run beyond both remotes")
	checkRefusal("sdlc", "push", "--merge", target)
	checkRefusal("sdlc", "push", "--pr", target)

	pj.Remote = origin
	writeProjectMetadata(t, secondRoot, pj)
	gittest.Commit(t, secondRoot, "Correct the saved project remote")
	out, errs, code := f.runInRoot("sdlc", "push", "--merge", target)
	t.Logf("retry moe sdlc push --merge %s exit %d\n%s%s", target, code, out, errs)
	if code != 0 || f.reloadRun().Status != run.StatusMerged || f.originHead() != shipTip ||
		f.originHasRef(runRef) || gittest.Output(t, decoy, "show-ref") != decoyRefs {
		t.Fatal("expected the corrected registration to ship only to the intended repository")
	}
}

// TestPushNoShipGateClosesRun is the headline path: a bureaucracy-only
// run whose test gate declares `ship: none` and whose branch carries no
// commits gets closed by push instead of refused, exits 0 so a cascade
// counts it as shipped, and leaves nothing on origin.
func TestPushNoShipGateClosesRun(t *testing.T) {
	f := newPushFixture(t)
	f.writeReviewGate(blockedPushReview)
	f.rewindBranchToDefault()
	f.writeTestGate(noShipGate)
	installCloseResourceHooks(t, f.root, f.projectID)
	teardown := filepath.Join(f.root, "projects", f.projectID, "hooks", devEnvTeardownDirRel, "10-resources.sh")
	body, err := os.ReadFile(teardown)
	if err != nil {
		t.Fatal(err)
	}
	gittest.WriteFile(t, teardown, strings.Replace(string(body), "set -eu\n", "set -eu\ntest -f \"$MOE_SANDBOX/after-close\"\n", 1))
	gittest.Run(t, f.root, "add", teardown)
	gittest.Commit(t, f.root, "Require the untracked file from the close commit hook")
	resources := allocateCloseResources(t, f.root, f.projectID, f.runID)
	seedIgnoredDependencies(t, f.clonePath)
	gittest.WriteFile(t, filepath.Join(f.clonePath, "README.md"), "unpublished stash\n")
	gittest.Run(t, f.clonePath, "stash", "push", "--", "README.md")
	gittest.Run(t, f.clonePath, "rev-parse", "--verify", "refs/stash")
	gittest.RunFails(t, filepath.Join(f.root, "projects", f.projectID, "src"), "cat-file", "-e", f.tipSHA+"^{commit}")
	f.onNoShipClose(`touch "$TEST_CLOSE_CLONE/after-close"`)
	originBefore := gittest.Output(t, f.origin, "show-ref")

	stdout, stderr, code := f.runInRoot("sdlc", "push", f.projectID+"/"+f.runID)
	if code != 0 {
		t.Fatalf("exit=%d, want 0\nstdout=%s\nstderr=%s", code, stdout, stderr)
	}
	if !strings.Contains(stdout, "no project change to ship — closed "+f.branch) {
		t.Errorf("stdout = %q, want the no-ship close line naming the branch", stdout)
	}
	if md := f.reloadRun(); md.Status != run.StatusClosed {
		t.Fatalf("status = %s, want closed", md.Status)
	}
	resources.assertReleased(t)
	if got := gittest.Output(t, f.origin, "show-ref"); got != originBefore {
		t.Errorf("origin refs changed:\nbefore %s\nafter %s", originBefore, got)
	}
	t.Logf("moe sdlc push %s/%s exit %d: %s", f.projectID, f.runID, code, strings.TrimSpace(stdout))
	// The close commit subject is the run's record — it has to say the
	// run ended without a ship, not merely that it was closed.
	subject := gittest.Output(t, f.root, "log", "-1", "--format=%s")
	if !strings.Contains(subject, "no ship: no project change") {
		t.Errorf("close commit subject = %q, want it to name the no-ship ending", subject)
	}
}

func TestPushMalformedNoShipGateLeavesRunOpen(t *testing.T) {
	for _, ship := range []string{"merge", "pr"} {
		for _, ahead := range []string{"1", "0"} {
			t.Run(ship+"/ahead="+ahead, func(t *testing.T) {
				f := routeFixture(t, ship)
				if ahead == "0" {
					f.rewindBranchToDefault()
				}
				runRef := "refs/heads/" + f.branch
				if got := gittest.Output(t, f.clonePath, "rev-list", "--count", f.originHead()+".."+runRef); got != ahead {
					t.Fatalf("fixture is %s commits ahead, want %s", got, ahead)
				}
				f.writeReviewGate(readyPushReview)
				f.writeTestGate(malformedNoShipGate)
				hookLog := filepath.Join(t.TempDir(), "pre-push.log")
				writeHookScript(t, f.root, f.projectID, "pre-push", "10-observe", fmt.Sprintf("#!/bin/sh\necho hook >> %q\n", hookLog))
				ghLog := filepath.Join(t.TempDir(), "gh.log")
				ghObserver := filepath.Join(t.TempDir(), "observe-gh")
				gittest.WriteFile(t, ghObserver, fmt.Sprintf("echo gh >> %q\n", ghLog))
				t.Setenv("MOE_FAKE_GH_HOOK", ghObserver)

				id := f.projectID + "/" + f.runID
				args := []string{"sdlc", "push", id}
				head := gittest.HeadSHA(t, f.root)
				refs := gittest.Output(t, f.origin, "show-ref")
				cloneHead := gittest.HeadSHA(t, f.clonePath)
				assertRefusal := func(invocation, out, errs string, code int) {
					t.Helper()
					t.Logf("%s exit %d\n%s%s", invocation, code, out, errs)
					if f.reloadRun().Status != run.StatusInProgress || gittest.HeadSHA(t, f.root) != head ||
						gittest.Output(t, f.origin, "show-ref") != refs {
						t.Error("malformed test gate changed the run status, journal HEAD or remote refs")
					}
					if code != 1 || !strings.Contains(errs, "invalid test gate for "+id) ||
						!strings.Contains(errs, `duplicate gate field "ship"`) {
						t.Fatalf("expected a test gate refusal, got exit %d: %s", code, errs)
					}
					if gittest.HeadSHA(t, f.clonePath) != cloneHead {
						t.Fatal("malformed test gate changed the clone HEAD")
					}
					if len(readLogLines(hookLog)) != 0 || len(readLogLines(ghLog)) != 0 {
						t.Fatal("malformed test gate reached pre-push hooks or gh")
					}
				}
				out, errs, code := f.runInRoot(args...)
				assertRefusal("moe "+strings.Join(args, " "), out, errs, code)

				if ahead == "0" {
					f.writeTestGate(noShipGate)
					out, errs, code = f.runInRoot(args...)
					t.Logf("retry moe %s exit %d\n%s%s", strings.Join(args, " "), code, out, errs)
					if code != 0 || f.reloadRun().Status != run.StatusClosed ||
						!strings.Contains(out, "no project change to ship") ||
						gittest.Output(t, f.origin, "show-ref") != refs {
						t.Fatal("restamped test did not close the run without publishing")
					}
					return
				}

				out, errs, code = f.runInRoot("sdlc", "push", "--force", id)
				assertRefusal("moe sdlc push --force "+id, out, errs, code)
				var cascadeOut, cascadeErr bytes.Buffer
				code = dispatchCascade("!!", "push", f.root, f.reloadRun(), &cascadeOut, &cascadeErr)
				assertRefusal("dispatchCascade(!!, push, "+id+")", cascadeOut.String(), cascadeErr.String(), code)

				mainBefore := f.originHead()
				f.writeTestGate(plainReadyGate)
				out, errs, code = f.runInRoot(args...)
				t.Logf("retry moe %s exit %d\n%s%s", strings.Join(args, " "), code, out, errs)
				if code != 0 || len(readLogLines(hookLog)) != 1 {
					t.Fatal("restamped test did not pass pre-push and ship")
				}
				if ship == "merge" {
					if f.reloadRun().Status != run.StatusMerged || f.originHead() != f.tipSHA || f.originHasRef(runRef) {
						t.Fatal("restamped test did not merge the run tip")
					}
				} else if f.reloadRun().Status != run.StatusPushed || f.originHead() != mainBefore ||
					gittest.Output(t, f.origin, "rev-parse", runRef) != f.tipSHA || !strings.Contains(out, "opened PR: ") {
					t.Fatal("restamped test did not publish the run tip and record the PR")
				}
			})
		}
	}
}

// TestPushNoShipGateIsIdempotent: a re-run lands in the existing
// already-closed arm rather than erroring on a released sandbox.
func TestPushNoShipGateIsIdempotent(t *testing.T) {
	f := newPushFixture(t)
	f.rewindBranchToDefault()
	f.writeTestGate(noShipGate)

	if _, stderr, code := f.runInRoot("sdlc", "push", f.projectID+"/"+f.runID); code != 0 {
		t.Fatalf("first push exit=%d: %s", code, stderr)
	}
	stdout, stderr, code := f.runInRoot("sdlc", "push", f.projectID+"/"+f.runID)
	if code != 0 {
		t.Fatalf("re-run exit=%d, want 0\nstdout=%s\nstderr=%s", code, stdout, stderr)
	}
	if !strings.Contains(stdout, "already closed") {
		t.Errorf("stdout = %q, want `already closed`", stdout)
	}
}

// TestPushNoShipGateRefusesBranchWithCommits is the guard the second key
// buys: a gate that says "nothing to ship" while the branch carries
// commits is a contradiction, and closing would delete the clone holding
// them. Push refuses and leaves the run in progress.
func TestPushNoShipGateRefusesBranchWithCommits(t *testing.T) {
	f := newPushFixture(t) // fixture leaves one commit on moe/<run>
	f.writeReviewGate(blockedPushReview)
	f.writeTestGate(noShipGate)

	stdout, stderr, code := f.runInRoot("sdlc", "push", f.projectID+"/"+f.runID)
	if code == 0 {
		t.Fatalf("exit=0, want a refusal\nstdout=%s\nstderr=%s", stdout, stderr)
	}
	if !strings.Contains(stderr, "1 commit(s) ahead") {
		t.Errorf("stderr = %q, want the count that contradicts the gate", stderr)
	}
	t.Logf("moe sdlc push %s/%s exit %d: %s", f.projectID, f.runID, code, strings.TrimSpace(stderr))
	if md := f.reloadRun(); md.Status != run.StatusInProgress {
		t.Fatalf("status = %s, want in_progress — the refusal must not terminate the run", md.Status)
	}
	if !sandbox.Exists(f.root, f.projectID, f.runID) {
		t.Error("expected the sandbox kept: it holds the commits the gate disagrees with")
	}
	if got := f.originHead(); got == f.tipSHA {
		t.Error("origin/main advanced; a refused push must not ship")
	}
}

func TestPushRefusesMissingBuildTestCanvas(t *testing.T) {
	f := newPushFixture(t)
	f.rewindBranchToDefault()
	path := run.ContentFilePath(f.projectID, f.runID, "build", "test.md")
	gittest.Run(t, f.root, "rm", "--", path)
	gittest.Run(t, f.root, "commit", "--only", "-m", "Remove build test canvas", "--", path)
	f.requireCleanRoot()

	stdout, stderr, code := f.runInRoot("sdlc", "push", f.projectID+"/"+f.runID)
	if code != 1 || !strings.Contains(stderr, "build test.md not written yet") {
		t.Fatalf("want exit 1 and missing test canvas refusal, got exit %d\nstdout=%s\nstderr=%s", code, stdout, stderr)
	}
	t.Logf("moe sdlc push %s/%s exit %d: %s", f.projectID, f.runID, code, strings.TrimSpace(stderr))
	if md := f.reloadRun(); md.Status != run.StatusInProgress {
		t.Fatalf("status = %s, want in_progress", md.Status)
	}
	if !sandbox.Exists(f.root, f.projectID, f.runID) {
		t.Error("expected the sandbox kept on a refusal")
	}
}

// TestPushWithoutNoShipGateKeepsNothingToPushRefusal covers a present
// test canvas without a ship declaration on a branch with no commits ahead.
func TestPushWithoutNoShipGateKeepsNothingToPushRefusal(t *testing.T) {
	for _, tc := range []struct {
		name   string
		canvas string
	}{
		{"ready gate without ship", plainReadyGate},
		{"file without a gate", "# Test\n\n## What was verified\n\nThe branch has no project changes.\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newPushFixture(t)
			f.rewindBranchToDefault()
			f.writeTestGate(tc.canvas)
			f.requireCleanRoot()

			stdout, stderr, code := f.runInRoot("sdlc", "push", f.projectID+"/"+f.runID)
			if code != 1 || !strings.Contains(stderr, "no commits ahead") {
				t.Fatalf("want exit 1 and nothing-to-push refusal, got exit %d\nstdout=%s\nstderr=%s", code, stdout, stderr)
			}
			t.Logf("moe sdlc push %s/%s exit %d: %s", f.projectID, f.runID, code, strings.TrimSpace(stderr))
			if md := f.reloadRun(); md.Status != run.StatusInProgress {
				t.Fatalf("status = %s, want in_progress", md.Status)
			}
			if !sandbox.Exists(f.root, f.projectID, f.runID) {
				t.Error("expected the sandbox kept on a refusal")
			}
		})
	}
}

func TestPushNoShipMissingRegisteredDefaultCanBeRetried(t *testing.T) {
	f := newPushFixture(t)
	f.rewindBranchToDefault()
	f.writeTestGate(noShipGate)
	gittest.WriteAndCommit(t, f.root, filepath.Join("projects", f.projectID, "project.json"),
		`{"id":"`+f.projectID+`","submodule":"projects/`+f.projectID+`/src","remote":"`+f.origin+`","default_branch":"trunk"}`+"\n",
		"Configure the registered default branch")
	gittest.Run(t, f.clonePath, "fetch", "origin", "main")
	gittest.Run(t, f.clonePath, "branch", "trunk", "main")
	gittest.Run(t, f.clonePath, "update-ref", "refs/remotes/origin/trunk", "main")
	for _, base := range []string{"refs/heads/trunk", "refs/remotes/origin/trunk", "FETCH_HEAD"} {
		if got := gittest.Output(t, f.clonePath, "rev-list", "--count", base+"..refs/heads/"+f.branch); got != "0" {
			t.Fatalf("fixture count for %s = %s, want a locally plausible zero", base, got)
		}
	}
	args := []string{"sdlc", "push", f.projectID + "/" + f.runID}
	f.requireNoShipVerificationRefusal("fetch registered default refs/heads/trunk", args)
	gittest.Run(t, f.origin, "branch", "trunk", "main")
	out, errs, code := f.runInRoot(args...)
	t.Logf("retry moe %s exit %d\n%s%s", strings.Join(args, " "), code, out, errs)
	if code != 0 || f.reloadRun().Status != run.StatusClosed {
		t.Fatal("expected a fresh verification of trunk to close the same run")
	}
}

func TestPushNoShipExactRunRef(t *testing.T) {
	for _, tc := range []struct {
		name, diagnostic string
	}{
		{name: "absent branch"},
		{name: "lookup error", diagnostic: "look up run ref"},
		{name: "non-commit run ref", diagnostic: "resolve run ref"},
		{name: "count error", diagnostic: "git rev-list --count"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newPushFixture(t)
			f.writeTestGate(noShipGate)
			gittest.Run(t, f.clonePath, "checkout", "--detach", "main")
			gittest.Run(t, f.clonePath, "tag", f.branch, f.tipSHA)
			gittest.Run(t, f.clonePath, "branch", "-D", f.branch)
			args := []string{"sdlc", "push", f.projectID + "/" + f.runID}
			var refContents string
			switch tc.name {
			case "lookup error":
				refContents = "broken"
			case "non-commit run ref":
				refContents = gittest.Output(t, f.clonePath, "rev-parse", "main:README.md")
			case "count error":
				tree := gittest.Output(t, f.clonePath, "rev-parse", "main^{tree}")
				object := filepath.Join(t.TempDir(), "commit")
				gittest.WriteFile(t, object, "tree "+tree+"\nparent "+strings.Repeat("a", len(tree))+"\n"+
					"author Test <test@example.invalid> 0 +0000\ncommitter Test <test@example.invalid> 0 +0000\n\nMissing parent\n")
				refContents = gittest.Output(t, f.clonePath, "hash-object", "-t", "commit", "-w", object)
			}
			if refContents != "" {
				gittest.WriteFile(t, filepath.Join(f.clonePath, ".git", "refs", "heads", f.branch), refContents+"\n")
				f.requireNoShipVerificationRefusal(tc.diagnostic, args)
				return
			}
			pj, err := project.Load(f.root, f.projectID)
			if err != nil {
				t.Fatal(err)
			}
			pj.Remote = "../tele.git"
			writeProjectMetadata(t, f.root, pj)
			gittest.Commit(t, f.root, "Set a legacy relative remote")
			out, errs, code := f.runInRoot(args...)
			t.Logf("moe %s exit %d\n%s%s", strings.Join(args, " "), code, out, errs)
			if code != 0 || f.reloadRun().Status != run.StatusClosed {
				t.Fatal("expected an absent branch to close even with a legacy relative remote")
			}
		})
	}
}

func TestPushNoShipRefusesUnresolvableFetchedTip(t *testing.T) {
	f := newPushFixture(t)
	f.rewindBranchToDefault()
	f.writeTestGate(noShipGate)
	blob := gittest.Output(t, f.origin, "rev-parse", "main:README.md")
	// Simulate a corrupt remote branch ref. Git can fetch the object into
	// FETCH_HEAD without updating a local branch.
	gittest.WriteFile(t, filepath.Join(f.origin, "refs", "heads", "main"), blob+"\n")
	f.requireNoShipVerificationRefusal("resolve fetched default refs/heads/main", []string{"sdlc", "push", f.projectID + "/" + f.runID})
	if got := gittest.Output(t, f.clonePath, "rev-parse", "FETCH_HEAD"); got != blob {
		t.Fatalf("FETCH_HEAD = %s, want fetched object %s", got, blob)
	}
}

func (f *pushFixture) requireNoShipVerificationRefusal(diagnostic string, args []string) {
	f.t.Helper()
	previous := gittest.HeadSHA(f.t, f.root)
	out, errs, code := f.runInRoot(args...)
	f.t.Logf("moe %s exit %d\n%s%s", strings.Join(args, " "), code, out, errs)
	if code != 1 || !strings.Contains(errs, "could not be computed") || !strings.Contains(errs, diagnostic) {
		f.t.Fatalf("expected an unverifiable-count refusal with %q", diagnostic)
	}
	if f.reloadRun().Status != run.StatusInProgress || gittest.HeadSHA(f.t, f.root) != previous ||
		!sandbox.Exists(f.root, f.projectID, f.runID) {
		f.t.Fatal("verification refusal must retain the run, journal and clone")
	}
}

// TestPushNoShipGateClosesOnPRPath: `--pr` routes to the same close.
// There is nothing to open a PR for, and reaching GitHub at all would be
// wrong — the assertion that no PR was attempted is the point.
func TestPushNoShipGateClosesOnPRPath(t *testing.T) {
	f := newPushFixture(t)
	f.rewindBranchToDefault()
	f.writeTestGate(noShipGate)

	stdout, stderr, code := f.runInRoot("sdlc", "push", "--pr", f.projectID+"/"+f.runID)
	if code != 0 {
		t.Fatalf("exit=%d, want 0\nstdout=%s\nstderr=%s", code, stdout, stderr)
	}
	if md := f.reloadRun(); md.Status != run.StatusClosed {
		t.Fatalf("status = %s, want closed (not pushed)", md.Status)
	}
	if strings.Contains(stdout, "PR") {
		t.Errorf("stdout = %q, want no PR work on a run with nothing to ship", stdout)
	}
	if f.originHasRef("refs/heads/" + f.branch) {
		t.Errorf("expected %s never pushed to origin", f.branch)
	}
}

// TestPushNoShipGateSkipsPrePushHooks: the close routing sits ahead of
// the pre-push hook chain, so a project whose hooks would fail doesn't
// block a run with no tree to vet.
func TestPushNoShipGateSkipsPrePushHooks(t *testing.T) {
	f := newPushFixture(t)
	f.rewindBranchToDefault()
	f.writeTestGate(noShipGate)
	hookDir := filepath.Join(f.root, "projects", f.projectID, "hooks", "pre-push.d")
	if err := os.MkdirAll(hookDir, 0o755); err != nil {
		t.Fatal(err)
	}
	hook := filepath.Join(hookDir, "10-fail.sh")
	gittest.WriteFile(t, hook, "#!/bin/sh\necho 'hook ran' >&2\nexit 1\n")
	if err := os.Chmod(hook, 0o755); err != nil {
		t.Fatal(err)
	}
	gittest.Run(t, f.root, "add", filepath.Join("projects", f.projectID, "hooks"))
	gittest.Run(t, f.root, "commit", "-m", "add a failing pre-push hook")

	stdout, stderr, code := f.runInRoot("sdlc", "push", f.projectID+"/"+f.runID)
	if code != 0 {
		t.Fatalf("exit=%d, want 0\nstdout=%s\nstderr=%s", code, stdout, stderr)
	}
	if strings.Contains(stderr, "hook ran") {
		t.Errorf("stderr = %q, want the pre-push hooks skipped: there is no tree to vet", stderr)
	}
	if md := f.reloadRun(); md.Status != run.StatusClosed {
		t.Fatalf("status = %s, want closed", md.Status)
	}
}

// TestPushNoShipGateRefusesDirtySandbox: the clean-tree guard stays
// upstream of the routing. Uncommitted edits in the sandbox are exactly
// the work a close would delete, so they must still refuse.
func TestPushNoShipGateRefusesDirtySandbox(t *testing.T) {
	f := newPushFixture(t)
	f.rewindBranchToDefault()
	f.writeTestGate(noShipGate)
	gittest.WriteFile(t, filepath.Join(f.clonePath, "stray.txt"), "uncommitted work\n")

	stdout, stderr, code := f.runInRoot("sdlc", "push", f.projectID+"/"+f.runID)
	if code == 0 {
		t.Fatalf("exit=0, want a refusal\nstdout=%s\nstderr=%s", stdout, stderr)
	}
	if !strings.Contains(stderr, "uncommitted") {
		t.Fatalf("did not reach the clean-tree guard: %s", stderr)
	}
	t.Logf("moe sdlc push %s/%s exit %d: %s", f.projectID, f.runID, code, strings.TrimSpace(stderr))
	if md := f.reloadRun(); md.Status != run.StatusInProgress {
		t.Fatalf("status = %s, want in_progress — the uncommitted edits would have gone with the clone", md.Status)
	}
	if !sandbox.Exists(f.root, f.projectID, f.runID) {
		t.Error("expected the sandbox clone kept")
	}
}
