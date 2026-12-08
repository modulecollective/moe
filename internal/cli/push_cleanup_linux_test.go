package cli

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/modulecollective/moe/internal/git/gittest"
	"github.com/modulecollective/moe/internal/push"
	"github.com/modulecollective/moe/internal/run"
	"github.com/modulecollective/moe/internal/runcontrol"
)

func TestCascadeNoShipReportsCommittedCloseWhenTeardownFails(t *testing.T) {
	f := newPushFixture(t)
	t.Setenv("MOE_HOME", f.root)
	f.rewindBranchToDefault()
	f.writeTestGate(noShipGate)
	allowTeardown := installRetryableCloseResourceHooks(t, f)
	resources := allocateCloseResources(t, f.root, f.projectID, f.runID)

	origin := f.originHead()
	var out, errOut bytes.Buffer
	code := dispatchCascade("!!", "push", f.root, f.reloadRun(), &out, &errOut)
	assertCascadeCleanupReport(t, code, out.String(), errOut.String(),
		"cascade tele/fix-it: push ok — run closed (no project change to ship)",
		"cleanup failed for the retained clone of tele/fix-it:", "teardown_failed: teardown exited 21",
		"; evidence: "+filepath.Join(f.root, ".moe", "clone-reclamation", "tele", "fix-it"),
		"Retry cleanup with `moe clone gc --apply tele/fix-it`.")
	if strings.Contains(out.String()+errOut.String(), "moe clone recover") {
		t.Fatal("a recorded teardown failure received stopped-worker recovery advice")
	}
	assertCloseRecorded(t, f.root, f.projectID, f.runID, "sdlc")
	if f.originHead() != origin || f.originHasRef("refs/heads/"+f.branch) {
		t.Fatal("no-ship close changed the project remote")
	}
	resources.assertRetained(t)

	head := gittest.HeadSHA(t, f.root)
	stdout, stderr, code := f.runInRoot("clone", "gc", "--apply", "tele/fix-it")
	if code != 1 || !strings.Contains(stdout, "tele/fix-it: failed (teardown_failed) — teardown exited 21") {
		t.Fatalf("GC before allowing teardown: %d\n%s\n%s", code, stdout, stderr)
	}
	t.Log(strings.TrimSpace(stdout))
	resources.assertRetained(t)
	gittest.WriteFile(t, allowTeardown, "")
	stdout, stderr, code = f.runInRoot("clone", "gc", "--apply", "tele/fix-it")
	if code != 0 || !strings.Contains(stdout, "tele/fix-it: removed") {
		t.Fatalf("GC after allowing teardown: %d\n%s\n%s", code, stdout, stderr)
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
	gittest.WriteFile(t, script, "#!/bin/sh\nexit 21\n")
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

func installRetryableCloseResourceHooks(t *testing.T, f *pushFixture) string {
	t.Helper()
	parent := installCloseResourceHooks(t, f.root, f.projectID)
	script := filepath.Join(f.root, "projects", f.projectID, "hooks", devEnvTeardownDirRel, "10-resources.sh")
	body, err := os.ReadFile(script)
	if err != nil {
		t.Fatal(err)
	}
	gittest.WriteFile(t, script, strings.Replace(string(body), "set -eu\n", "set -eu\ntest -f \"$TEST_CLOSE_PARENT/allow\" || exit 21\n", 1))
	gittest.Run(t, f.root, "add", script)
	gittest.Commit(t, f.root, "Require a fixture file during teardown")
	return filepath.Join(parent, "allow")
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
			allowTeardown := installRetryableCloseResourceHooks(t, f)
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
			testMergeCleanupFinish(t, f, allowTeardown, resources)
		})
	}
}

func testMergeCleanupFinish(t *testing.T, f *pushFixture, allowTeardown string, resources closeResources) {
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
		"cascade tele/fix-it: push ok — run merged", "teardown_failed: teardown exited 21",
		"Retry cleanup with `moe clone gc --apply tele/fix-it`.")
	if strings.Contains(out.String()+errOut.String(), "moe clone recover") {
		t.Fatal("a recorded teardown failure received stopped-worker recovery advice")
	}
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
	gittest.WriteFile(t, allowTeardown, "")
	if stdout, stderr, code := f.runInRoot("clone", "gc", "--apply", "tele/fix-it"); code != 0 ||
		!strings.Contains(stdout, "tele/fix-it: removed") {
		t.Fatalf("merge cleanup retry: %d\n%s\n%s", code, stdout, stderr)
	}
	resources.assertReleased(t)
}

func TestPushCleanupFailureReportsStoppedWorkerRecovery(t *testing.T) {
	for _, mode := range []string{"cascade", "standalone"} {
		for _, route := range []string{"no-ship", "fresh-merge", "resumed-merge"} {
			t.Run(mode+"/"+route, func(t *testing.T) {
				testPushStoppedWorkerRecovery(t, mode, route)
			})
		}
	}
}

func testPushStoppedWorkerRecovery(t *testing.T, mode, route string) {
	t.Helper()
	f := newPushFixture(t)
	t.Setenv("MOE_HOME", f.root)
	if route == "no-ship" {
		f.rewindBranchToDefault()
		f.writeTestGate(noShipGate)
	}
	parent := installCloseResourceHooks(t, f.root, f.projectID)
	script := filepath.Join(f.root, "projects", f.projectID, "hooks", devEnvTeardownDirRel, "10-resources.sh")
	body, err := os.ReadFile(script)
	if err != nil {
		t.Fatal(err)
	}
	// Exceed the supervisor's output limit, then stay in the process group
	// until it is killed. Ignore SIGPIPE so the hook cannot exit and have
	// its failure recorded during the cancellation.
	gittest.WriteFile(t, script, strings.Replace(string(body), "set -eu\n", `set -eu
if [ ! -f "$TEST_CLOSE_PARENT/allow" ]; then
    trap '' PIPE
    printf '%3145728s' '' || :
    sleep 15
    exit 22
fi
`, 1))
	gittest.Run(t, f.root, "add", script)
	gittest.Commit(t, f.root, "Interrupt teardown by exceeding the worker output limit")
	resources := allocateCloseResources(t, f.root, f.projectID, f.runID)
	origin := f.originHead()
	if mode == "cascade" {
		if _, err := runcontrol.Submit(f.root, f.projectID, f.runID, runcontrol.Request{ID: "finish-cleanup", Kind: runcontrol.KindFinish}); err != nil {
			t.Fatal(err)
		}
	}
	if route == "resumed-merge" {
		lift := failMergeRecordCommits(t, f.root)
		code, err := runPushTypedWithOptions("sdlc", []string{"tele/fix-it"}, pushRunOptions{Headless: true}, io.Discard, io.Discard)
		lift()
		if code != 1 || err != nil || !pendingRecordExists(f) {
			t.Fatalf("failed merge record: %d, %v (pending=%v)", code, err, pendingRecordExists(f))
		}
		resources.assertRetained(t)
	}
	var report string
	status, outcome := run.StatusMerged, "run merged"
	if route == "no-ship" {
		status, outcome = run.StatusClosed, "run closed (no project change to ship)"
	}
	if mode == "cascade" {
		var out, errOut bytes.Buffer
		var code int
		if route == "no-ship" {
			code = dispatchCascade("!!", "push", f.root, f.reloadRun(), &out, &errOut)
		} else {
			code = promptPushCascadeShip(f.reloadRun(), &out, &errOut)
		}
		summary := "cascade tele/fix-it: push ok — " + outcome
		assertCascadeCleanupReport(t, code, out.String(), errOut.String(), summary)
		assertTeardownPadding(t, out.String(), errOut.String())
		_, report, _ = strings.Cut(out.String(), summary+"\n")
		control, err := runcontrol.Load(f.root, f.projectID, f.runID)
		finish, _ := control.Find("finish-cleanup")
		if err != nil || finish.State != runcontrol.StateCompleted || finish.Boundary != "push" || finish.Outcome != outcome {
			t.Fatalf("finish: %+v (%v)", finish, err)
		}
	} else {
		out, errOut, code := f.runInRoot("sdlc", "push", "tele/fix-it")
		if code != 1 || !strings.Contains(errOut, "run tele/fix-it is "+status+"; cleanup failed") {
			t.Fatalf("standalone push: %d\n%s\n%s", code, collapseSpaces(out), collapseSpaces(errOut))
		}
		assertTeardownPadding(t, out, errOut)
		report = errOut
		t.Log(strings.TrimSpace(report))
	}
	attempts, err := filepath.Glob(filepath.Join(f.root, ".moe", "clone-reclamation", "tele", "fix-it", "*", "resources", "*", "attempts", "*", "intent.json"))
	if err != nil || len(attempts) != 1 {
		t.Fatalf("expected one cleanup intent, got %v (%v)", attempts, err)
	}
	attempt := filepath.Dir(attempts[0])
	if _, err := os.Stat(filepath.Join(attempt, "teardown-complete.json")); !os.IsNotExist(err) {
		t.Fatalf("interrupted teardown has a completion receipt: %v", err)
	}
	want := "Stop any processes still using this clone or its resources, including shells and their descendants. " +
		"In an interactive terminal on the host, run `moe clone recover tele/fix-it` and type `tele/fix-it stopped` when prompted. " +
		"When recovery reports `clone retained`, run `moe clone gc --apply tele/fix-it`. " +
		"Look for `removed` on the run's output line. A `held` result leaves cleanup pending."
	if !strings.Contains(report, "interrupted teardown needs stopped-worker recovery") || !strings.Contains(report, attempt) ||
		!strings.Contains(report, want) || strings.Count(report, "moe clone gc --apply") != 1 {
		t.Fatalf("bad interrupted teardown report: %s", collapseSpaces(report))
	}
	if route == "no-ship" {
		closeSubject := gitLog(t, f.root, "-1", "--format=%s", "--", filepath.Join(run.Dir(f.projectID, f.runID), "run.json"))
		if f.reloadRun().Status != run.StatusClosed || !strings.Contains(closeSubject, "Close sdlc run tele/fix-it — no ship") {
			t.Fatalf("no-ship close did not record: %s", closeSubject)
		}
		if f.originHead() != origin || f.originHasRef("refs/heads/"+f.branch) {
			t.Fatal("no-ship close changed the project remote")
		}
	} else if f.originHead() != f.tipSHA || push.MergedSHA(f.root, f.projectID, f.runID) != f.tipSHA || pendingRecordExists(f) {
		t.Fatal("merge record did not settle")
	}
	resources.assertRetained(t)

	// The reported prerequisite is necessary even for explicit exact-run GC.
	gittest.WriteFile(t, filepath.Join(parent, "allow"), "")
	out, errOut, code := f.runInRoot("clone", "gc", "--apply", "tele/fix-it")
	if code != 0 || !strings.Contains(out, "held (cleanup_recovery_required)") {
		t.Fatalf("GC before recovery: %d\n%s\n%s", code, out, errOut)
	}
	t.Log(strings.TrimSpace(out))
	resources.assertRetained(t)
	recoverPushClone(t, f)
	if _, err := os.Stat(filepath.Join(attempt, "stopped.json")); err != nil {
		t.Fatalf("missing stopped-worker receipt: %v", err)
	}
	out, errOut, code = f.runInRoot("clone", "gc", "--apply", "tele/fix-it")
	if code != 0 || !strings.Contains(out, "tele/fix-it: removed") {
		t.Fatalf("GC after recovery: %d\n%s\n%s", code, out, errOut)
	}
	t.Log(strings.TrimSpace(out))
	resources.assertReleased(t)
}

func recoverPushClone(t *testing.T, f *pushFixture) {
	t.Helper()
	t.Setenv("MOE_SERVE_AGENT", "")
	t.Setenv("MOE_SESSION_ROOT", "")
	master, terminal := cooldownPTY(t)
	if _, err := io.WriteString(master, "tele/fix-it stopped\n"); err != nil {
		t.Fatal(err)
	}
	old := os.Stdin
	os.Stdin = terminal
	defer func() { os.Stdin = old }()
	out, stderr, code := f.runInRoot("clone", "recover", "tele/fix-it")
	if code != 0 || !strings.Contains(out, "recovered tele/fix-it; clone retained") {
		t.Fatalf("recovery: %d\n%s\n%s", code, out, stderr)
	}
	t.Log(strings.TrimSpace(out))
}

func TestPushGateCascadeReportsNamedWorkspaceReleaseFailure(t *testing.T) {
	f := newPushFixture(t)
	t.Setenv("MOE_HOME", f.root)
	f.writeTestGate(noShipGate)
	claim := corruptNamedClaimOnClose(t, f)
	md := f.reloadRun()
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

// Make the claim unreadable at the terminal commit, after any admission
// checks, so the real workspace release encounters the malformed claim.
func corruptNamedClaimOnClose(t *testing.T, f *pushFixture) string {
	t.Helper()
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
	if err := os.WriteFile(hook, []byte("#!/bin/sh\nif grep -q '^Close ' \"$1\"; then printf broken > \"$TEST_NAMED_CLAIM\"; fi\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	gittest.Run(t, f.root, "config", "core.hooksPath", hooks)
	return claim
}

func assertCascadeCleanupReport(t *testing.T, code int, stdout, stderr, summary string, detail ...string) {
	t.Helper()
	prefix := summary + "\ncleanup failed "
	_, report, found := strings.Cut(stdout, summary+"\n")
	if code != 1 || !found || !strings.Contains(stdout, prefix) ||
		strings.Contains(stdout+stderr, "push failed") || strings.Contains(stdout+stderr, "— stopped") ||
		strings.Contains(stdout+stderr, "— shipped") || strings.Contains(stderr, "cleanup failed") {
		t.Fatalf("cleanup outcome: %d\n%s\n%s", code, collapseSpaces(stdout), collapseSpaces(stderr))
	}
	for _, want := range detail {
		if !strings.Contains(report, want) {
			t.Errorf("cleanup report missing %q: %s", want, collapseSpaces(report))
		}
	}
	t.Log(summary + "\n" + collapseSpaces(strings.TrimSpace(report)))
}

// teardownPadding is what the stopped-worker hook's printf leaves after the
// cleanup supervisor cancels it at its 2 MiB output limit.
var teardownPadding = strings.Repeat(" ", 2<<20)

// assertTeardownPadding proves the terminal release hands teardown hook
// output to the command's own writers, on the stream the hook wrote it to,
// rather than to the process streams around them.
func assertTeardownPadding(t *testing.T, stdout, stderr string) {
	t.Helper()
	if !strings.Contains(stdout, teardownPadding) {
		t.Errorf("command stdout lacks the teardown hook's %d-byte padding: %s", len(teardownPadding), collapseSpaces(stdout))
	}
	if strings.Contains(stderr, teardownPadding) {
		t.Errorf("teardown hook stdout reached the command's stderr: %s", collapseSpaces(stderr))
	}
}

// longSpaceRun matches a run of spaces longer than any line this suite
// formats on purpose.
var longSpaceRun = regexp.MustCompile(` {81,}`)

// collapseSpaces replaces each long run of spaces with a [N spaces] marker,
// so a failure message quoting a command's output stays readable.
func collapseSpaces(s string) string {
	return longSpaceRun.ReplaceAllStringFunc(s, func(run string) string {
		return fmt.Sprintf("[%d spaces]", len(run))
	})
}
