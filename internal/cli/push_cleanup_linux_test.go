package cli

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/modulecollective/moe/internal/git/gittest"
	"github.com/modulecollective/moe/internal/push"
	"github.com/modulecollective/moe/internal/run"
	"github.com/modulecollective/moe/internal/runcontrol"
)

func TestCascadeNoShipReportsCommittedCloseWhenCloneInventoryFails(t *testing.T) {
	f := newPushFixture(t)
	t.Setenv("MOE_HOME", f.root)
	f.rewindBranchToDefault()
	f.writeTestGate(noShipGate)
	installCloseResourceHooks(t, f.root, f.projectID)
	resources := allocateCloseResources(t, f.root, f.projectID, f.runID)
	// Preserve the unreachable fixture commit in canonical storage so
	// recovery can reclaim the clone after the inventory obstruction is gone.
	gittest.Run(t, filepath.Join(f.root, "projects", f.projectID, "src"), "fetch", f.clonePath, f.tipSHA+":refs/heads/preserved-fixture-tip")
	large := filepath.Join(f.clonePath, ".moe", "inventory")
	if err := os.Mkdir(large, 0o700); err != nil {
		t.Fatal(err)
	}
	for i := range 8193 {
		if err := os.WriteFile(filepath.Join(large, fmt.Sprint(i)), nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}

	origin := f.originHead()
	var out, errOut bytes.Buffer
	code := dispatchCascade("!!", "push", f.root, f.reloadRun(), &out, &errOut)
	assertCascadeCleanupReport(t, code, out.String(), errOut.String(),
		"cascade tele/fix-it: push ok — run closed (no project change to ship)",
		"cleanup failed for the retained clone of tele/fix-it:", "clone inventory limit exceeded",
		"; evidence: "+filepath.Join(f.root, ".moe", "clone-reclamation", "tele", "fix-it"),
		"`moe clone gc --apply tele/fix-it`")
	assertCloseRecorded(t, f.root, f.projectID, f.runID, "sdlc")
	if f.originHead() != origin || f.originHasRef("refs/heads/"+f.branch) {
		t.Fatal("no-ship close changed the project remote")
	}
	resources.assertRetained(t)

	head := gittest.HeadSHA(t, f.root)
	if stdout, stderr, code := f.runInRoot("clone", "gc", "--apply", "tele/fix-it"); code != 1 ||
		!strings.Contains(stdout, "tree_probe_failed") {
		t.Fatalf("GC before clearing inventory: %d\n%s\n%s", code, stdout, stderr)
	}
	if err := os.RemoveAll(large); err != nil {
		t.Fatal(err)
	}
	stdout, stderr, code := f.runInRoot("clone", "gc", "--apply", "tele/fix-it")
	if code != 0 || !strings.Contains(stdout, "tele/fix-it: removed") {
		t.Fatalf("GC after clearing inventory: %d\n%s\n%s", code, stdout, stderr)
	}
	t.Log(strings.TrimSpace(stdout))
	resources.assertReleased(t)
	if gittest.HeadSHA(t, f.root) != head {
		t.Fatal("GC changed the recorded close")
	}
}

func TestCascadeNoShipAfterReviewReportsCleanupPrerequisite(t *testing.T) {
	f := newPushFixture(t)
	t.Setenv("MOE_HOME", f.root)
	f.rewindBranchToDefault()
	f.writeTestGate(noShipGate)
	f.writeReviewGate(readyPushReview)
	installCloseResourceHooks(t, f.root, f.projectID)
	resources := allocateCloseResources(t, f.root, f.projectID, f.runID)
	script := filepath.Join(f.root, "projects", f.projectID, "hooks", devEnvTeardownDirRel, "10-resources.sh")
	original, err := os.ReadFile(script)
	if err != nil {
		t.Fatal(err)
	}
	writeFile(t, script, "#!/bin/sh\nexit 21\n")
	gittest.Run(t, f.root, "add", script)
	gittest.Commit(t, f.root, "Change recorded teardown hook")

	// Supply a completed review turn. The cascade, gate check and push
	// entry run unchanged.
	open := openSdlcStage
	t.Cleanup(func() { openSdlcStage = open })
	openSdlcStage = func(stage, _, _ string, headless bool, _, _ io.Writer) int {
		if stage != "review" || !headless {
			t.Fatalf("unexpected stage dispatch: %s (headless=%v)", stage, headless)
		}
		return 0
	}
	var out, errOut bytes.Buffer
	code := dispatchCascade("!!", "review", f.root, f.reloadRun(), &out, &errOut)
	assertCascadeCleanupReport(t, code, out.String(), errOut.String(),
		"cascade tele/fix-it: review ok · push ok — run closed (no project change to ship)",
		"teardown scripts missing or changed", "; retained evidence: ",
		"After resolving the reported issue, retry cleanup with `moe clone gc --apply tele/fix-it`.")
	assertCloseRecorded(t, f.root, f.projectID, f.runID, "sdlc")
	resources.assertRetained(t)
	if err := os.WriteFile(script, original, 0o755); err != nil {
		t.Fatal(err)
	}
	gittest.Run(t, f.root, "add", script)
	gittest.Commit(t, f.root, "Restore recorded teardown hook")
	// The fixture rewind left the feature objects in the clone. Preserve
	// those objects independently before asking GC to remove the clone.
	gittest.Run(t, filepath.Join(f.root, "projects", f.projectID, "src"), "fetch", f.clonePath, f.tipSHA+":refs/heads/preserved-fixture-tip")
	if stdout, stderr, code := f.runInRoot("clone", "gc", "--apply", "tele/fix-it"); code != 0 ||
		!strings.Contains(stdout, "tele/fix-it: removed") {
		t.Fatalf("GC after restoring hook: %d\n%s\n%s", code, stdout, stderr)
	}
	resources.assertReleased(t)
}

func TestCascadeNoShipCloseCommitFailureRemainsPushFailure(t *testing.T) {
	f := newPushFixture(t)
	t.Setenv("MOE_HOME", f.root)
	f.rewindBranchToDefault()
	f.writeTestGate(noShipGate)
	installCloseResourceHooks(t, f.root, f.projectID)
	resources := allocateCloseResources(t, f.root, f.projectID, f.runID)
	defer failCloseCommits(t, f.root)()
	before := gittest.HeadSHA(t, f.root)
	origin := f.originHead()
	var out, errOut bytes.Buffer
	code := dispatchCascade("!!", "push", f.root, f.reloadRun(), &out, &errOut)
	want := "cascade tele/fix-it: push failed (exit 1) — stopped"
	if code != 1 || !strings.Contains(out.String(), want) || !strings.Contains(errOut.String(), "git commit") ||
		strings.Contains(out.String()+errOut.String(), "moe clone gc") {
		t.Fatalf("failed close: %d\n%s\n%s", code, &out, &errOut)
	}
	t.Log(want)
	if f.reloadRun().Status != run.StatusInProgress || gittest.HeadSHA(t, f.root) != before || f.originHead() != origin {
		t.Fatal("failed close changed run status or Git heads")
	}
	resources.assertRetained(t)
}

func TestCascadeMergeCleanupFailureCompletesFinish(t *testing.T) {
	for _, resume := range []bool{false, true} {
		name := "fresh"
		if resume {
			name = "resumed"
		}
		t.Run(name, func(t *testing.T) {
			f := newPushFixture(t)
			t.Setenv("MOE_HOME", f.root)
			parent := installCloseResourceHooks(t, f.root, f.projectID)
			script := filepath.Join(f.root, "projects", f.projectID, "hooks", devEnvTeardownDirRel, "10-resources.sh")
			body, err := os.ReadFile(script)
			if err != nil {
				t.Fatal(err)
			}
			writeFile(t, script, strings.Replace(string(body), "set -eu\n", "set -eu\ntest -f \"$TEST_CLOSE_PARENT/allow\" || exit 21\n", 1))
			gittest.Run(t, f.root, "add", script)
			gittest.Commit(t, f.root, "Require a fixture file during teardown")
			resources := allocateCloseResources(t, f.root, f.projectID, f.runID)
			if _, err := runcontrol.Submit(f.root, f.projectID, f.runID, runcontrol.Request{ID: "finish-cleanup", Kind: runcontrol.KindFinish}); err != nil {
				t.Fatal(err)
			}

			var out, errOut bytes.Buffer
			if resume {
				lift := failMergeRecordCommits(t, f.root)
				code, err := runPushTypedWithOptions("sdlc", []string{"tele/fix-it"}, pushRunOptions{Headless: true}, &out, &errOut)
				if code != 1 || err != nil || !pendingRecordExists(f) || f.originHead() != f.tipSHA ||
					push.MergedSHA(f.root, f.projectID, f.runID) != "" {
					t.Fatalf("failed record: %d, %v\n%s\n%s", code, err, &out, &errOut)
				}
				resources.assertRetained(t)
				// A second refusal while settling the pending record is
				// still an ordinary failure even though origin moved.
				code, err = runPushTypedWithOptions("sdlc", []string{"tele/fix-it"}, pushRunOptions{Headless: true}, &out, &errOut)
				if code != 1 || err != nil || !pendingRecordExists(f) || !strings.Contains(errOut.String(), "record is still pending") {
					t.Fatalf("failed pending settlement: %d, %v\n%s\n%s", code, err, &out, &errOut)
				}
				t.Log("commit merge record refused twice; the remote advanced but the marker stayed pending")
				lift()
			}
			testMergeCleanupFinish(t, f, parent, resources)
		})
	}
}

func testMergeCleanupFinish(t *testing.T, f *pushFixture, parent string, resources closeResources) {
	t.Helper()
	before := pushFromCascade
	t.Cleanup(func() { pushFromCascade = before })
	calls := 0
	var out, errOut bytes.Buffer
	pushFromCascade = func(workflow string, args []string, opts pushRunOptions, stdout, stderr io.Writer) (int, error) {
		calls++
		code, err := before(workflow, args, opts, stdout, stderr)
		var cleanup *terminalCleanupError
		if !errors.As(err, &cleanup) || cleanup.Status != run.StatusMerged {
			t.Fatalf("typed push result: %d, %v, want committed merge cleanup error\n%s\n%s", code, err, &out, &errOut)
		}
		return code, err
	}
	code := promptPushCascadeShip(f.reloadRun(), &out, &errOut)
	assertCascadeCleanupReport(t, code, out.String(), errOut.String(),
		"cascade tele/fix-it: push ok — run merged", "teardown_failed:", "`moe clone gc --apply tele/fix-it`")
	if calls != 1 || f.originHead() != f.tipSHA || push.MergedSHA(f.root, f.projectID, f.runID) != f.tipSHA ||
		pendingRecordExists(f) {
		t.Fatalf("merge outcome: %d pushes, record %s, pending %v", calls, push.MergedSHA(f.root, f.projectID, f.runID), pendingRecordExists(f))
	}
	control, err := runcontrol.Load(f.root, f.projectID, f.runID)
	finish, _ := control.Find("finish-cleanup")
	if err != nil || finish.State != runcontrol.StateCompleted || finish.Boundary != "push" || finish.Outcome != "run merged" {
		t.Fatalf("finish: %+v (%v)", finish, err)
	}
	resources.assertRetained(t)
	writeFile(t, filepath.Join(parent, "allow"), "")
	if stdout, stderr, code := f.runInRoot("clone", "gc", "--apply", "tele/fix-it"); code != 0 ||
		!strings.Contains(stdout, "tele/fix-it: removed") {
		t.Fatalf("merge cleanup retry: %d\n%s\n%s", code, stdout, stderr)
	}
	resources.assertReleased(t)
}

func TestPushGateCascadeReportsNamedWorkspaceReleaseFailure(t *testing.T) {
	f := newPushFixture(t)
	t.Setenv("MOE_HOME", f.root)
	f.writeTestGate(noShipGate)
	md := f.reloadRun()
	md.Workspace = "dev"
	if err := run.Save(f.root, md); err != nil {
		t.Fatal(err)
	}
	gittest.Run(t, f.root, "add", run.Dir(f.projectID, f.runID))
	gittest.Commit(t, f.root, "Bind a named workspace")
	wp, err := attachTestRunWorkspace(t, f.root, md, f.branch)
	if err != nil {
		t.Fatal(err)
	}
	claim := filepath.Join(wp, ".moe", "claim.json")
	t.Setenv("TEST_NAMED_CLAIM", claim)
	hooks := t.TempDir()
	hook := filepath.Join(hooks, "commit-msg")
	// Break claim readback at the terminal commit, after push has
	// already admitted the workspace and checked its branch.
	if err := os.WriteFile(hook, []byte("#!/bin/sh\nif grep -q '^Close ' \"$1\"; then printf broken > \"$TEST_NAMED_CLAIM\"; fi\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	gittest.Run(t, f.root, "config", "core.hooksPath", hooks)
	var out, errOut bytes.Buffer
	code := promptPushCascadeShip(md, &out, &errOut)
	assertCascadeCleanupReport(t, code, out.String(), errOut.String(),
		"cascade tele/fix-it: push ok — run closed (no project change to ship)",
		"cleanup failed while releasing named workspace tele/dev for run tele/fix-it:", "workspace: parse claim:")
	if strings.Contains(out.String()+errOut.String(), "moe clone gc") {
		t.Fatal("named workspace received per-run clone recovery advice")
	}
	assertCloseRecorded(t, f.root, f.projectID, f.runID, "sdlc")
	if body, err := os.ReadFile(claim); err != nil || string(body) != "broken" {
		t.Fatalf("named workspace claim: %q (%v)", body, err)
	}
}

func assertCascadeCleanupReport(t *testing.T, code int, stdout, stderr, summary string, detail ...string) {
	t.Helper()
	prefix := summary + "\ncleanup failed "
	_, report, found := strings.Cut(stdout, summary+"\n")
	if code != 1 || !found || !strings.Contains(stdout, prefix) ||
		strings.Contains(stdout+stderr, "push failed") || strings.Contains(stdout+stderr, "— stopped") ||
		strings.Contains(stdout+stderr, "— shipped") || strings.Contains(stderr, "cleanup failed") {
		t.Fatalf("cleanup outcome: %d\n%s\n%s", code, stdout, stderr)
	}
	for _, want := range detail {
		if !strings.Contains(report, want) {
			t.Errorf("cleanup report missing %q: %s", want, report)
		}
	}
	t.Log(summary + "\n" + strings.TrimSpace(report))
}
