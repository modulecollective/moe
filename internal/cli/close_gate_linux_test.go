package cli

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/modulecollective/moe/internal/git/gittest"
	"github.com/modulecollective/moe/internal/run"
)

func TestNominatedCloseReportsCommittedCloseWhenTeardownFails(t *testing.T) {
	for _, caller := range []string{"prompt", "cascade"} {
		t.Run(caller, func(t *testing.T) {
			f := newPushFixture(t)
			t.Setenv("MOE_HOME", f.root)
			gittest.WriteAndCommit(t, f.root, run.ContentFilePath(f.projectID, f.runID, "build", "code.md"),
				closeGatedCodeCanvas, "work: build canvas nominating close")
			allowTeardown := installRetryableCloseResourceHooks(t, f)
			resources := allocateCloseResources(t, f.root, f.projectID, f.runID)
			md := f.reloadRun()

			var out, errs bytes.Buffer
			var code int
			if caller == "prompt" {
				code = promptNextStageOverride(f.root, md, "build", "", false, &out, &errs)
				if !strings.Contains(errs.String(), "run tele/fix-it is closed; cleanup failed for the retained clone") {
					t.Fatalf("prompt missed committed close: %s\n%s", &out, &errs)
				}
			} else {
				dispatched := stubSdlcStageWritingCanvas(t, f.root, md, "build", closeGatedCodeCanvas)
				pushes := stubPushFromCascade(t, 0, nil)
				code = dispatchCascade("!!", "build", f.root, md, &out, &errs)
				assertCascadeCleanupReport(t, code, out.String(), errs.String(),
					"cascade tele/fix-it: build ok · close ok — run closed")
				if strings.Join(*dispatched, ",") != "build" || len(*pushes) != 0 {
					t.Fatalf("walk continued after close: stages %v, push calls %v", *dispatched, *pushes)
				}
			}

			got := out.String() + errs.String()
			advice := "moe clone gc --apply tele/fix-it"
			evidence := filepath.Join(f.root, ".moe", "clone-reclamation", "tele", "fix-it")
			if code != 1 || !strings.Contains(got, "teardown_failed: teardown exited 21") ||
				!strings.Contains(got, "; evidence: "+evidence) ||
				strings.Count(got, advice) != 1 || strings.Count(got, "cleanup failed") != 1 ||
				strings.Contains(got, "left open") || strings.Contains(got, "close failed") ||
				strings.Contains(got, "next:") || strings.Contains(got, "moe clone recover") {
				t.Fatalf("cleanup failure: %d\n%s\n%s", code, &out, &errs)
			}
			assertCloseRecorded(t, f.root, f.projectID, f.runID, "sdlc")
			resources.assertRetained(t)
			t.Log(strings.TrimSpace(got))

			head := gittest.HeadSHA(t, f.root)
			gittest.WriteFile(t, allowTeardown, "")
			stdout, stderr, code := f.runInRoot("clone", "gc", "--apply", "tele/fix-it")
			if code != 0 || !strings.Contains(stdout, "tele/fix-it: removed") {
				t.Fatalf("%s: %d\n%s\n%s", advice, code, stdout, stderr)
			}
			resources.assertReleased(t)
			if gittest.HeadSHA(t, f.root) != head {
				t.Fatal("GC changed the recorded close")
			}
			t.Log(strings.TrimSpace(stdout))
		})
	}
}

func TestCascadeCloseNominationFailureLeavesRunOpen(t *testing.T) {
	f := newPushFixture(t)
	t.Setenv("MOE_HOME", f.root)
	gittest.WriteAndCommit(t, f.root, run.ContentFilePath(f.projectID, f.runID, "build", "code.md"),
		closeGatedCodeCanvas, "work: build canvas nominating close")
	installCloseResourceHooks(t, f.root, f.projectID)
	resources := allocateCloseResources(t, f.root, f.projectID, f.runID)
	defer failCloseCommits(t, f.root)()
	head := gittest.HeadSHA(t, f.root)
	md := f.reloadRun()
	dispatched := stubSdlcStageWritingCanvas(t, f.root, md, "build", closeGatedCodeCanvas)

	var out, errs bytes.Buffer
	code := dispatchCascade("!!", "build", f.root, md, &out, &errs)
	if code != 1 || !strings.Contains(out.String(), "build ok · close failed (exit 1) — stopped") ||
		!strings.Contains(errs.String(), "git commit") ||
		!strings.Contains(errs.String(), "close failed (exit 1); tele/fix-it left open") ||
		strings.Contains(out.String()+errs.String(), "moe clone gc") ||
		strings.Join(*dispatched, ",") != "build" {
		t.Fatalf("refused close: %d\n%s\n%s", code, &out, &errs)
	}
	if gittest.HeadSHA(t, f.root) != head || f.reloadRun().Status != run.StatusInProgress {
		t.Fatal("refused close changed the journal head or run status")
	}
	resources.assertRetained(t)
	t.Logf("%s\n%s", strings.TrimSpace(out.String()), strings.TrimSpace(errs.String()))
}

func TestNominatedCloseReportsNamedWorkspaceReleaseFailure(t *testing.T) {
	f := newPushFixture(t)
	t.Setenv("MOE_HOME", f.root)
	gittest.WriteAndCommit(t, f.root, run.ContentFilePath(f.projectID, f.runID, "build", "code.md"),
		closeGatedCodeCanvas, "work: build canvas nominating close")
	claim := corruptNamedClaimOnClose(t, f)
	originalClaim, err := os.ReadFile(claim)
	if err != nil {
		t.Fatal(err)
	}

	var out, errs bytes.Buffer
	code := promptNextStageOverride(f.root, f.reloadRun(), "build", "", false, &out, &errs)
	got := out.String() + errs.String()
	for _, want := range []string{
		"run tele/fix-it is closed",
		"cleanup failed while releasing named workspace tele/dev",
		"workspace: parse claim:",
		"verify the claim still names tele/fix-it",
		"moe workspace release tele/dev",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("missing %q from cleanup report: %s", want, got)
		}
	}
	if code != 1 || strings.Contains(got, "left open") || strings.Contains(got, "moe clone gc") {
		t.Fatalf("named workspace release failure: %d\n%s", code, got)
	}
	assertCloseRecorded(t, f.root, f.projectID, f.runID, "sdlc")
	if body, err := os.ReadFile(claim); err != nil || string(body) != "broken" {
		t.Fatalf("named workspace claim: %q (%v)", body, err)
	}
	t.Log(strings.TrimSpace(got))

	head := gittest.HeadSHA(t, f.root)
	gittest.WriteFile(t, claim, string(originalClaim))
	stdout, stderr, code := f.runInRoot("workspace", "release", "tele/dev")
	if code != 0 || !strings.Contains(stdout, "workspace tele/dev: released claim previously held by tele/fix-it") {
		t.Fatalf("workspace release: %d\n%s\n%s", code, stdout, stderr)
	}
	if _, err := os.Stat(claim); !os.IsNotExist(err) {
		t.Fatalf("stale claim survived release: %v", err)
	}
	if gittest.HeadSHA(t, f.root) != head {
		t.Fatal("workspace release changed the recorded close")
	}
	t.Log(strings.TrimSpace(stdout))
}
