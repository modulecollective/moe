package cli

import (
	"strings"
	"testing"

	"github.com/modulecollective/moe/internal/git/gittest"
	"github.com/modulecollective/moe/internal/project"
	"github.com/modulecollective/moe/internal/run"
	"github.com/modulecollective/moe/internal/trailers"
)

const openPRURL = "https://github.com/owner/repo/pull/75"

// seedPushedRun lands an sdlc run at status pushed in projectID, with a
// MoE-PR record when prURL is set — what runPush leaves behind. It keeps
// the project's own project.json (SeedRun would overwrite its remote).
func seedPushedRun(t *testing.T, root, projectID, runID, prURL string) {
	t.Helper()
	md := &run.Metadata{ID: runID, Project: projectID, Status: run.StatusPushed, Workflow: sdlcWorkflow,
		Created: "2026-12-01", Documents: map[string]*run.Document{}}
	if err := run.Save(root, md); err != nil {
		t.Fatal(err)
	}
	gittest.Run(t, root, "add", "projects/"+projectID+"/runs/"+runID+"/run.json")
	block := trailers.Block{Run: runID, Project: projectID, Workflow: sdlcWorkflow, PR: prURL}
	gittest.Run(t, root, "commit", "-m", "push: "+projectID+"/"+runID+"\n\n"+block.String())
}

// flipRun records a reconcile's status change on the journal.
func flipRun(t *testing.T, root, projectID, runID, status string) {
	t.Helper()
	md, err := run.Load(root, projectID, runID)
	if err != nil {
		t.Fatal(err)
	}
	md.Status = status
	if err := run.Save(root, md); err != nil {
		t.Fatal(err)
	}
	gittest.Run(t, root, "commit", "-am", "reconcile: "+projectID+"/"+runID+"\n\n"+
		trailers.Block{Run: runID, Project: projectID}.String())
}

// TestOpenPRHoldsTheProjectsOtherClockStarts is telomere/dep-fix: while
// #75 awaits merge, the clock starts neither a parked run nor a tagged
// idea in that project, and the survey's parked list says why.
func TestOpenPRHoldsTheProjectsOtherClockStarts(t *testing.T) {
	defer withClockInvoked()()
	defer withRideMode(rideDynamic)()
	root, stages := nextFixture(t)
	parked := mintIn(t, root, "beta", "next-work")
	tagIdea(t, root, "beta", "tagged-idea")
	seedPushedRun(t, root, "beta", "dep-fix", openPRURL)
	want := "is held — beta/dep-fix's PR " + openPRURL + " awaits merge"

	sc := scanOf(t, root)
	for _, key := range []string{"beta/" + parked, "beta/tagged-idea"} {
		pick := planPick(sc, &pulseNext{Run: key, Why: "try it"}, nil, nil)
		if pick.Hold != want {
			t.Errorf("planPick(%s).Hold = %q, want %q", key, pick.Hold, want)
		}
	}
	block := parkedRunsBlock(sc, "beta")
	for _, key := range []string{"beta/" + parked, "beta/tagged-idea"} {
		if !strings.Contains(block, "`"+key+"`") || strings.Count(block, "held: "+want) != 2 {
			t.Fatalf("parked list does not render the hold for %s:\n%s", key, block)
		}
	}

	for _, target := range []string{parked, "tagged-idea"} {
		code, stderr := sweepWithGate(t, root, `{"status":"ok","next":{"run":"beta/`+target+`","why":"try it"}}`)
		if code != 0 || !strings.Contains(stderr, "beta/"+target+" "+want) {
			t.Fatalf("exit=%d stderr=%s", code, stderr)
		}
	}
	if len(*stages) != 0 {
		t.Fatalf("a held project rode: %+v", kickStages(*stages))
	}
	if idea, _ := run.Load(root, "beta", "tagged-idea"); idea.Status != run.StatusInProgress {
		t.Fatalf("a held project's idea was promoted: %s", idea.Status)
	}
}

// TestOpenPRHoldNegativeControls pins where the hold does not reach.
func TestOpenPRHoldNegativeControls(t *testing.T) {
	holdOf := func(t *testing.T, root, key string) string {
		t.Helper()
		sc := scanOf(t, root)
		md := sc.byKey[key]
		if md.Workflow == "idea" {
			return ideaPickHold(sc, md)
		}
		return kickFloorHold(root, key, sc)
	}

	t.Run("not clock-invoked", func(t *testing.T) {
		root, _ := nextFixture(t)
		parked := mintIn(t, root, "beta", "next-work")
		tagIdea(t, root, "beta", "tagged-idea")
		seedPushedRun(t, root, "beta", "dep-fix", openPRURL)
		for _, key := range []string{"beta/" + parked, "beta/tagged-idea"} {
			if hold := holdOf(t, root, key); hold != "" {
				t.Errorf("%s held off the clock: %q", key, hold)
			}
		}
	})
	t.Run("another project", func(t *testing.T) {
		defer withClockInvoked()()
		root, _ := nextFixture(t)
		parked := mintIn(t, root, "moe", "next-work")
		seedPushedRun(t, root, "beta", "dep-fix", openPRURL)
		if hold := holdOf(t, root, "moe/"+parked); hold != "" {
			t.Errorf("held by another project's PR: %q", hold)
		}
	})
	t.Run("pushed with no recorded PR", func(t *testing.T) {
		defer withClockInvoked()()
		root, _ := nextFixture(t)
		parked := mintIn(t, root, "beta", "next-work")
		seedPushedRun(t, root, "beta", "fast-forwarded", "")
		if hold := holdOf(t, root, "beta/"+parked); hold != "" {
			t.Errorf("held with no PR: %q", hold)
		}
	})
	for _, status := range []string{run.StatusMerged, run.StatusClosed} {
		t.Run("after the PR's run flips to "+status, func(t *testing.T) {
			defer withClockInvoked()()
			root, _ := nextFixture(t)
			parked := mintIn(t, root, "beta", "next-work")
			tagIdea(t, root, "beta", "tagged-idea")
			seedPushedRun(t, root, "beta", "dep-fix", openPRURL)
			if hold := holdOf(t, root, "beta/"+parked); !strings.Contains(hold, "awaits merge") {
				t.Fatalf("precondition: not held while open: %q", hold)
			}
			flipRun(t, root, "beta", "dep-fix", status)
			for _, key := range []string{"beta/" + parked, "beta/tagged-idea"} {
				if hold := holdOf(t, root, key); hold != "" {
					t.Errorf("%s still held after %s: %q", key, status, hold)
				}
			}
		})
	}
}

// TestOpenPRHoldLeavesThePRsOwnRepairEligible: the hold is on the
// project's other work; the red PR's repair is exactly what it waits on.
func TestOpenPRHoldLeavesThePRsOwnRepairEligible(t *testing.T) {
	root, p := pushedRepairFixture(t)
	defer withClockInvoked()()
	if mode, _ := project.ReadMode(root, "moe"); mode != project.ModeAuto {
		t.Fatalf("precondition: mode %q, want auto", mode)
	}
	parked := mintIn(t, root, "moe", "next-work")
	sc := scanOf(t, root)
	if _, hold := ciRepairEligibility(sc, p); hold != "" {
		t.Fatalf("own repair held: %q", hold)
	}
	if hold := kickFloorHold(root, "moe/"+parked, sc); !strings.Contains(hold, "moe/fix-ci's PR "+repairURL+" awaits merge") {
		t.Fatalf("sibling not held: %q", hold)
	}
}
