package cli

import (
	"bytes"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/modulecollective/moe/internal/git/gittest"
	"github.com/modulecollective/moe/internal/run"
	"github.com/modulecollective/moe/internal/runcontrol"
)

// A `ship: none` push whose close and cleanup both succeed returns what a
// real ship returns. The cascade summary must still name the close, read
// from the committed record, and never claim a ship.
func TestCascadeNoShipSuccessfulCloseReportsClose(t *testing.T) {
	f := newPushFixture(t)
	t.Setenv("MOE_HOME", f.root)
	f.rewindBranchToDefault()
	f.writeTestGate(noShipGate)
	installCloseResourceHooks(t, f.root, f.projectID)
	resources := allocateCloseResources(t, f.root, f.projectID, f.runID)
	origin := f.originHead()

	var out, errOut bytes.Buffer
	code := dispatchCascade("!!", "push", f.root, f.reloadRun(), &out, &errOut)
	want := "cascade tele/fix-it: push ok — run closed (no project change to ship)"
	all := out.String() + errOut.String()
	if code != 0 || !strings.Contains(out.String(), want+"\n") ||
		strings.Contains(all, "— shipped") || strings.Contains(all, "cleanup failed") {
		t.Fatalf("no-ship cascade: %d\n%s\n%s", code, &out, &errOut)
	}
	t.Log(strings.TrimSpace(out.String()))
	assertCloseRecorded(t, f.root, f.projectID, f.runID, "sdlc")
	if f.originHead() != origin || f.originHasRef("refs/heads/"+f.branch) {
		t.Fatal("no-ship close changed the project remote")
	}
	resources.assertReleased(t)
}

// The same close driven through the ship seam with an operator finish
// open: the receipt names the close, not a ship.
func TestCascadeNoShipSuccessfulCloseCompletesFinish(t *testing.T) {
	f := newPushFixture(t)
	t.Setenv("MOE_HOME", f.root)
	f.rewindBranchToDefault()
	f.writeTestGate(noShipGate)
	installCloseResourceHooks(t, f.root, f.projectID)
	resources := allocateCloseResources(t, f.root, f.projectID, f.runID)
	if _, err := runcontrol.Submit(f.root, f.projectID, f.runID, runcontrol.Request{ID: "finish-noship", Kind: runcontrol.KindFinish}); err != nil {
		t.Fatal(err)
	}

	var out, errOut bytes.Buffer
	code := promptPushCascadeShip(f.reloadRun(), &out, &errOut)
	outcome := "run closed (no project change to ship)"
	if code != 0 || !strings.Contains(out.String(), "cascade tele/fix-it: push ok — "+outcome+"\n") ||
		strings.Contains(out.String()+errOut.String(), "— shipped") {
		t.Fatalf("no-ship ship seam: %d\n%s\n%s", code, &out, &errOut)
	}
	assertFinishReceipt(t, f.root, f.projectID, f.runID, "finish-noship", outcome)
	// The receipt commits after the close, so HEAD is the receipt here.
	if got := f.reloadRun().Status; got != run.StatusClosed {
		t.Fatalf("status = %s, want closed", got)
	}
	resources.assertReleased(t)
	stdout, stderr, code := f.runInRoot("control", "show", "tele/fix-it")
	if code != 0 || !strings.Contains(stdout, "finish finish-noship — completed at push — "+outcome+"\n") {
		t.Fatalf("control show: %d\n%s\n%s", code, stdout, stderr)
	}
	t.Log(strings.TrimSpace(stdout))
}

// A real merge through the same seam still reads as a ship, in the
// summary and in the finish receipt.
func TestCascadeMergeShipStillReportsShipped(t *testing.T) {
	f := newPushFixture(t)
	t.Setenv("MOE_HOME", f.root)
	if _, err := runcontrol.Submit(f.root, f.projectID, f.runID, runcontrol.Request{ID: "finish-merge", Kind: runcontrol.KindFinish}); err != nil {
		t.Fatal(err)
	}

	var out, errOut bytes.Buffer
	code := promptPushCascadeShip(f.reloadRun(), &out, &errOut)
	if code != 0 || !strings.Contains(out.String(), "cascade tele/fix-it: push ok — shipped\n") ||
		strings.Contains(out.String(), "run closed") {
		t.Fatalf("merge ship: %d\n%s\n%s", code, &out, &errOut)
	}
	t.Log(strings.TrimSpace(out.String()))
	if f.originHead() != f.tipSHA || f.reloadRun().Status != run.StatusMerged {
		t.Fatalf("merge did not land: origin %s, tip %s, status %s", f.originHead(), f.tipSHA, f.reloadRun().Status)
	}
	assertFinishReceipt(t, f.root, f.projectID, f.runID, "finish-merge", "shipped")
}

// When the record cannot be read back after a clean push, the cascade
// makes no outcome claim: the summary stops at `push ok` and the finish
// records only that push completed.
func TestCascadeShipUnreadableStatusMakesNoClaim(t *testing.T) {
	f := newPushFixture(t)
	t.Setenv("MOE_HOME", f.root)
	if _, err := runcontrol.Submit(f.root, f.projectID, f.runID, runcontrol.Request{ID: "finish-unread", Kind: runcontrol.KindFinish}); err != nil {
		t.Fatal(err)
	}
	record := filepath.Join(f.root, "projects", f.projectID, "runs", f.runID, "run.json")
	prev := pushFromCascade
	t.Cleanup(func() { pushFromCascade = prev })
	pushFromCascade = func(string, []string, pushRunOptions, io.Writer, io.Writer) (int, error) {
		if err := os.Remove(record); err != nil {
			t.Fatal(err)
		}
		return 0, nil
	}

	var out, errOut bytes.Buffer
	code := promptPushCascadeShip(f.reloadRun(), &out, &errOut)
	if code != 0 || strings.TrimSpace(out.String()) != "cascade tele/fix-it: push ok" ||
		!strings.Contains(errOut.String(), "push: read tele/fix-it status after push:") {
		t.Fatalf("unreadable status: %d\n%s\n%s", code, &out, &errOut)
	}
	t.Log(strings.TrimSpace(out.String() + "\n" + errOut.String()))
	assertFinishReceipt(t, f.root, f.projectID, f.runID, "finish-unread", "push completed")
}

// A stage-nominated close, through the dispatcher that prints the
// summary, ends with the close rather than a ship.
func TestCascadeNominatedCloseSummaryNamesClose(t *testing.T) {
	root := seedCloseFixture(t, "tele", "already-done", "sdlc", run.StatusInProgress)
	t.Setenv("MOE_HOME", root)
	t.Setenv("NO_COLOR", "1")
	md, err := run.Load(root, "tele", "already-done")
	if err != nil {
		t.Fatal(err)
	}
	cleanTestClone(t, root, "tele", "already-done")
	writeBuildCanvas(t, root, md, "code.md", closeGatedCodeCanvas)
	gittest.Run(t, root, "add", "-A")
	gittest.Run(t, root, "commit", "-m", "work: build canvas nominating close")
	prev := openSdlcStage
	openSdlcStage = func(string, string, string, bool, io.Writer, io.Writer) int { return 0 }
	t.Cleanup(func() { openSdlcStage = prev })

	var stdout, stderr bytes.Buffer
	code := dispatchCascade("!!", "build", root, md, &stdout, &stderr)
	want := "cascade tele/already-done: build ok · close ok — run closed\n"
	if code != 0 || !strings.Contains(stdout.String(), want) || strings.Contains(stdout.String(), "— shipped") {
		t.Fatalf("nominated close: %d\n%s\n%s", code, &stdout, &stderr)
	}
	t.Log(strings.TrimSpace(want))
	if got := loadRun(t, root, "tele", "already-done").Status; got != run.StatusClosed {
		t.Fatalf("status = %s, want closed", got)
	}
}

func assertFinishReceipt(t *testing.T, root, projectID, runID, id, outcome string) {
	t.Helper()
	control, err := runcontrol.Load(root, projectID, runID)
	if err != nil {
		t.Fatal(err)
	}
	finish, _ := control.Find(id)
	if finish.State != runcontrol.StateCompleted || finish.Boundary != "push" || finish.Outcome != outcome {
		t.Fatalf("finish = %+v, want completed at push with outcome %q", finish, outcome)
	}
}
