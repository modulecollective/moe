package cli

import (
	"strings"
	"testing"
	"time"

	"github.com/modulecollective/moe/internal/run"
	"github.com/modulecollective/moe/internal/trailers/trailerstest"
)

// TestWorkflowNextWalksStages exercises the satisfaction logic in the
// exact sequence a happy-path sdlc run takes: no turns → design → build
// → push. Then we flip status to pushed and confirm we're done.
//
// Under the forward-walking rule, a stage with a committed turn but
// no successor turn after it stays parked at that stage. So after
// each stage's first commit Next reports the just-finished stage as
// the parked one — dash and resume see "next: design" right after
// design committed, "next: build" right after build committed — and the
// run only progresses past it when either the next stage commits a
// fresher turn or the run reaches a terminal status.
func TestWorkflowNextWalksStages(t *testing.T) {
	root := newTestBureaucracy(t)
	wf, err := lookupWorkflow("sdlc")
	if err != nil {
		t.Fatal(err)
	}
	md := &run.Metadata{ID: "r", Project: "p", Workflow: "sdlc", Status: run.StatusInProgress}
	writeReadyDesign(t, root, md)

	next, kind, err := wf.Next(root, md)
	if err != nil {
		t.Fatal(err)
	}
	if kind != nextKindStage || next != "design" {
		t.Fatalf("no turns: expected stage design, got kind=%v name=%q", kind, next)
	}

	t0 := time.Date(2026, 4, 14, 12, 0, 0, 0, time.UTC)
	trailerstest.CommitWorkTurnAt(t, root, "p", "r", "sdlc", "design", t0)
	next, kind, err = wf.Next(root, md)
	if err != nil {
		t.Fatal(err)
	}
	if kind != nextKindStage || next != "design" {
		t.Fatalf("after design (no build yet): expected stage design (parked), got kind=%v name=%q", kind, next)
	}

	trailerstest.CommitWorkTurnAt(t, root, "p", "r", "sdlc", "build", t0.Add(time.Hour))
	next, kind, err = wf.Next(root, md)
	if err != nil {
		t.Fatal(err)
	}
	if kind != nextKindStage || next != "build" {
		t.Fatalf("after build (no push yet): expected stage build (parked), got kind=%v name=%q", kind, next)
	}

	for _, terminal := range []string{run.StatusPushed, run.StatusMerged, run.StatusClosed} {
		md.Status = terminal
		next, kind, err = wf.Next(root, md)
		if err != nil {
			t.Fatal(err)
		}
		if kind != nextKindDone || next != "" {
			t.Fatalf("after %s: expected done, got kind=%v name=%q", terminal, kind, next)
		}
	}
}

// TestWorkflowNextReopensStaleStage covers the re-open case: a fresh
// design turn after build has already committed.
//
// Under the forward-walking rule, design's latest turn is now newer
// than build's, so design's "successor has a newer turn" check fails
// and design is unsatisfied — Next returns design. The previous
// backward-walking rule would have flipped Next to build (because build's
// prereq became newer); the new rule expresses the same staleness
// in the forward direction. Either way, the operator can't reach push
// without reconciling: re-running design parks the run at design until
// a fresh build turn lands.
func TestWorkflowNextReopensStaleStage(t *testing.T) {
	root := newTestBureaucracy(t)
	wf, err := lookupWorkflow("sdlc")
	if err != nil {
		t.Fatal(err)
	}
	md := &run.Metadata{ID: "r", Project: "p", Workflow: "sdlc", Status: run.StatusInProgress}
	writeReadyDesign(t, root, md)

	t0 := time.Date(2026, 4, 14, 12, 0, 0, 0, time.UTC)
	trailerstest.CommitWorkTurnAt(t, root, "p", "r", "sdlc", "design", t0)
	trailerstest.CommitWorkTurnAt(t, root, "p", "r", "sdlc", "build", t0.Add(time.Hour))
	// Design reworked after the build turn — design becomes parked
	// again, awaiting a fresh build turn.
	trailerstest.CommitWorkTurnAt(t, root, "p", "r", "sdlc", "design", t0.Add(2*time.Hour))

	next, kind, err := wf.Next(root, md)
	if err != nil {
		t.Fatal(err)
	}
	if kind != nextKindStage || next != "design" {
		t.Fatalf("re-opened design: expected stage design, got kind=%v name=%q", kind, next)
	}

	// Land a fresh build turn — design's successor is now newer than
	// design, so design satisfies and build becomes the parked stage.
	trailerstest.CommitWorkTurnAt(t, root, "p", "r", "sdlc", "build", t0.Add(3*time.Hour))
	next, kind, err = wf.Next(root, md)
	if err != nil {
		t.Fatal(err)
	}
	if kind != nextKindStage || next != "build" {
		t.Fatalf("rebuilt after re-design: expected stage build, got kind=%v name=%q", kind, next)
	}
}

// TestWorkflowNextAdvanceMarkerSatisfiesStage covers the click-forward
// path: design has a work-turn but build has none, so under the plain
// forward-walking rule design is parked (Next returns design — the
// re-run the operator hits). An `advance: design` marker no older than
// design's work-turn satisfies design, so Next steps to build instead.
// Then re-opening design (a fresh work-turn newer than the marker)
// out-dates the marker and flips the run back to design — re-open
// fidelity falls out of the same timestamp rule.
func TestWorkflowNextAdvanceMarkerSatisfiesStage(t *testing.T) {
	root := newTestBureaucracy(t)
	wf, err := lookupWorkflow("sdlc")
	if err != nil {
		t.Fatal(err)
	}
	md := &run.Metadata{ID: "r", Project: "p", Workflow: "sdlc", Status: run.StatusInProgress}
	writeReadyDesign(t, root, md)

	t0 := time.Date(2026, 4, 14, 12, 0, 0, 0, time.UTC)
	trailerstest.CommitWorkTurnAt(t, root, "p", "r", "sdlc", "design", t0)
	// Parked at design with no build turn — the pain the feature fixes.
	next, kind, err := wf.Next(root, md)
	if err != nil {
		t.Fatal(err)
	}
	if kind != nextKindStage || next != "design" {
		t.Fatalf("before advance: expected stage design (parked), got kind=%v name=%q", kind, next)
	}

	// Operator declines build but clicks design forward: an advance marker
	// for design, no older than design's work-turn.
	trailerstest.CommitAdvanceAt(t, root, "p", "r", "sdlc", "design", t0.Add(time.Minute))
	next, kind, err = wf.Next(root, md)
	if err != nil {
		t.Fatal(err)
	}
	if kind != nextKindStage || next != "build" {
		t.Fatalf("after advance: expected stage build, got kind=%v name=%q", kind, next)
	}

	// Re-open design after the marker — the fresh work-turn out-dates the
	// marker, so design parks again awaiting a build turn.
	trailerstest.CommitWorkTurnAt(t, root, "p", "r", "sdlc", "design", t0.Add(2*time.Hour))
	next, kind, err = wf.Next(root, md)
	if err != nil {
		t.Fatal(err)
	}
	if kind != nextKindStage || next != "design" {
		t.Fatalf("re-opened design after advance: expected stage design, got kind=%v name=%q", kind, next)
	}
}

// TestWorkflowNextAdvanceMarkerWithoutWorkTurnIsInert pins that a stray
// advance marker can't satisfy a stage that never produced a work-turn:
// stageProgress's leading work-turn check returns early when the stage's
// own time is zero, so the marker is never consulted. Belt-and-suspenders
// against a marker leaking a stage forward before its agent ever ran.
func TestWorkflowNextAdvanceMarkerWithoutWorkTurnIsInert(t *testing.T) {
	root := newTestBureaucracy(t)
	wf, err := lookupWorkflow("sdlc")
	if err != nil {
		t.Fatal(err)
	}
	md := &run.Metadata{ID: "r", Project: "p", Workflow: "sdlc", Status: run.StatusInProgress}

	t0 := time.Date(2026, 4, 14, 12, 0, 0, 0, time.UTC)
	trailerstest.CommitAdvanceAt(t, root, "p", "r", "sdlc", "design", t0)
	next, kind, err := wf.Next(root, md)
	if err != nil {
		t.Fatal(err)
	}
	if kind != nextKindStage || next != "design" {
		t.Fatalf("advance marker without a work-turn must not satisfy design, got kind=%v name=%q", kind, next)
	}
}

// TestWorkflowNextUnknownWorkflow verifies lookupWorkflow surfaces a
// useful error for typos — it's the first line of defense against
// "workflow silently forgot what it was" bugs. Empty now errors the
// same way: run.Load requires the field, so empty should never
// reach lookupWorkflow in normal use.
func TestWorkflowNextUnknownWorkflow(t *testing.T) {
	for _, name := range []string{"bogus", ""} {
		if _, err := lookupWorkflow(name); err == nil {
			t.Fatalf("expected error for unknown workflow %q", name)
		} else if !strings.Contains(err.Error(), "known:") {
			t.Fatalf("error should list known workflows, got: %v", err)
		}
	}
}

// TestWorkflowNewFacadeNotInStageLadder guards the contract that
// RegisterFacade (used by `moe sdlc new`) adds to the dispatch table
// without participating in the stage ladder. A regression here would
// put "new" into Next()'s walk and make the workflow forever think
// the run hasn't started.
func TestWorkflowNewFacadeNotInStageLadder(t *testing.T) {
	wf, err := lookupWorkflow("sdlc")
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range wf.Stages() {
		if s == "new" {
			t.Fatalf("`new` leaked into Stages(): %v", wf.Stages())
		}
	}
}

// TestWorkflowNextIgnoresOtherProjectSameSlug: two projects opening a
// run with the same slug must not cross-satisfy each other's stages.
// Same-project cross-workflow collisions are handled at write time —
// runs/<slug> is a flat namespace, so slug uniqueness is enforced
// when a run is opened, not here.
func TestWorkflowNextIgnoresOtherProjectSameSlug(t *testing.T) {
	root := newTestBureaucracy(t)
	wf, err := lookupWorkflow("sdlc")
	if err != nil {
		t.Fatal(err)
	}
	t0 := time.Date(2026, 4, 14, 12, 0, 0, 0, time.UTC)
	// Project "a" has a full sdlc run for slug "fix-bug".
	trailerstest.CommitWorkTurnAt(t, root, "a", "fix-bug", "sdlc", "design", t0)
	trailerstest.CommitWorkTurnAt(t, root, "a", "fix-bug", "sdlc", "build", t0.Add(time.Hour))

	// Project "b" opens the same slug fresh. Should start at design.
	md := &run.Metadata{ID: "fix-bug", Project: "b", Workflow: "sdlc", Status: run.StatusInProgress}
	next, kind, err := wf.Next(root, md)
	if err != nil {
		t.Fatal(err)
	}
	if kind != nextKindStage || next != "design" {
		t.Fatalf("expected project b to start at design, got kind=%v name=%q", kind, next)
	}
}

// TestWorkflowNextIgnoresSessionStartCommit guards a session start
// standing in for a work turn: a `Start review for …` commit carries the
// same Run, Project, Workflow, Document and Session trailers a turn
// does, so without the MoE-Kind: turn pin it would flip the stage to
// satisfied before the agent had done anything.
func TestWorkflowNextIgnoresSessionStartCommit(t *testing.T) {
	root := newTestBureaucracy(t)
	wf := newWorkflow("session-start-test")
	wf.RegisterStage("review")
	md := &run.Metadata{ID: "r", Project: "p", Workflow: "session-start-test", Status: run.StatusInProgress,
		Documents: map[string]*run.Document{}}
	if _, _, err := ensureClaudeDocument(root, md, "review"); err != nil {
		t.Fatal(err)
	}
	if err := run.Save(root, md); err != nil {
		t.Fatal(err)
	}
	if err := commitSessionStart(root, md, "review", md.Documents["review"].Sessions["claude"]); err != nil {
		t.Fatalf("commitSessionStart: %v", err)
	}

	next, kind, err := wf.Next(root, md)
	if err != nil {
		t.Fatal(err)
	}
	if kind != nextKindStage || next != "review" {
		t.Fatalf("session-start alone must not satisfy review, got kind=%v name=%q", kind, next)
	}
}

// TestWorkflowNextWithIndexMatchesForkingPath pins the load-bearing
// equivalence behind dash's hot-path optimisation: for every state
// the forking path produces, NextWithIndex(idx) must agree. If they
// drift, dash silently picks a different next stage than `moe sdlc
// resume` or the chain prompt — exactly the seam a "trailers are
// canonical, Status is a projection" rule is meant to keep tight.
func TestWorkflowNextWithIndexMatchesForkingPath(t *testing.T) {
	root := newTestBureaucracy(t)
	wf, err := lookupWorkflow("sdlc")
	if err != nil {
		t.Fatal(err)
	}
	mdA := &run.Metadata{ID: "fix-bug", Project: "a", Workflow: "sdlc", Status: run.StatusInProgress}
	mdB := &run.Metadata{ID: "fix-bug", Project: "b", Workflow: "sdlc", Status: run.StatusInProgress}
	writeReadyDesign(t, root, mdA)

	// Walk a representative timeline: nothing → design committed →
	// build committed → design re-opened (re-flips to design) → build
	// re-committed (flips back to build) → project B's identically-
	// slugged run stays at design throughout. Each row exercises a
	// branch of stageProgress; the index path must agree with the
	// forking path at every point.
	t0 := time.Date(2026, 4, 14, 12, 0, 0, 0, time.UTC)
	checkpoints := []func(){
		func() {},
		func() { trailerstest.CommitWorkTurnAt(t, root, "a", "fix-bug", "sdlc", "design", t0) },
		// Click design forward with an advance marker — both paths must
		// agree build is next (exercises AdvanceTime map vs LatestAdvanceSHA
		// fork). The later re-design checkpoint then out-dates the marker.
		func() {
			trailerstest.CommitAdvanceAt(t, root, "a", "fix-bug", "sdlc", "design", t0.Add(30*time.Minute))
		},
		func() { trailerstest.CommitWorkTurnAt(t, root, "a", "fix-bug", "sdlc", "build", t0.Add(time.Hour)) },
		func() { trailerstest.CommitWorkTurnAt(t, root, "a", "fix-bug", "sdlc", "design", t0.Add(2*time.Hour)) },
		func() { trailerstest.CommitWorkTurnAt(t, root, "a", "fix-bug", "sdlc", "build", t0.Add(3*time.Hour)) },
	}
	for i, step := range checkpoints {
		step()
		idx, err := run.BuildJournalIndex(root)
		if err != nil {
			t.Fatalf("step %d: BuildJournalIndex: %v", i, err)
		}
		for _, md := range []*run.Metadata{mdA, mdB} {
			wantStage, wantKind, err := wf.Next(root, md)
			if err != nil {
				t.Fatalf("step %d %s/%s fork: %v", i, md.Project, md.ID, err)
			}
			gotStage, gotKind, err := wf.NextWithIndex(root, md, idx)
			if err != nil {
				t.Fatalf("step %d %s/%s indexed: %v", i, md.Project, md.ID, err)
			}
			if gotStage != wantStage || gotKind != wantKind {
				t.Errorf("step %d %s/%s: indexed=(%q,%v) fork=(%q,%v)",
					i, md.Project, md.ID, gotStage, gotKind, wantStage, wantKind)
			}
		}
	}
}

// TestWorkflowSuccessor covers the pure DAG lookup the chain prompt
// uses to ask "what's next after the stage I just finished?". The
// answer is decoupled from Next() — under the forward-walking rule
// Next() reports the just-finished stage as parked, which is the
// wrong answer for the chain prompt.
func TestWorkflowSuccessor(t *testing.T) {
	wf, err := lookupWorkflow("sdlc")
	if err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		stage string
		want  string // "" means no successor or unknown stage
	}{
		{"design", "build"},
		{"build", "review"},
		{"review", "push"},
		{"push", ""}, // terminal stage
		{"bogus", ""},
		{"", ""},
	}
	for _, tc := range cases {
		if got := wf.Successor(tc.stage); got != tc.want {
			t.Errorf("Successor(%q) = %q, want %q", tc.stage, got, tc.want)
		}
	}
}

// TestWorkflowNextLegacyRunNeedsABuildTurn: a run started under the old
// design → code → test → review ladder recorded its progress as code and
// test turns. Those still prove design was followed — the run must not
// fall back to design — but they never satisfy build, and neither do the
// run's old review turn or advance markers: the run waits at build for a
// verification turn of its own. No run.json migration is involved.
func TestWorkflowNextLegacyRunNeedsABuildTurn(t *testing.T) {
	root := newTestBureaucracy(t)
	wf, err := lookupWorkflow("sdlc")
	if err != nil {
		t.Fatal(err)
	}
	md := &run.Metadata{ID: "r", Project: "p", Workflow: "sdlc", Status: run.StatusInProgress}
	writeReadyDesign(t, root, md)

	t0 := time.Date(2026, 4, 14, 12, 0, 0, 0, time.UTC)
	trailerstest.CommitWorkTurnAt(t, root, "p", "r", "sdlc", "design", t0)
	trailerstest.CommitWorkTurnAt(t, root, "p", "r", "sdlc", "code", t0.Add(time.Hour))
	trailerstest.CommitWorkTurnAt(t, root, "p", "r", "sdlc", "test", t0.Add(2*time.Hour))
	trailerstest.CommitAdvanceAt(t, root, "p", "r", "sdlc", "test", t0.Add(3*time.Hour))
	trailerstest.CommitWorkTurnAt(t, root, "p", "r", "sdlc", "review", t0.Add(4*time.Hour))
	trailerstest.CommitAdvanceAt(t, root, "p", "r", "sdlc", "review", t0.Add(5*time.Hour))

	next, kind, err := wf.Next(root, md)
	if err != nil {
		t.Fatal(err)
	}
	if kind != nextKindStage || next != "build" {
		t.Fatalf("legacy run: expected stage build, got kind=%v name=%q", kind, next)
	}

	// A build turn whose canvases aren't stamped still parks at build:
	// the derived gate, not the turn alone, decides.
	trailerstest.CommitWorkTurnAt(t, root, "p", "r", "sdlc", "build", t0.Add(6*time.Hour))
	if next, _, _ := wf.Next(root, md); next != "build" {
		t.Fatalf("unstamped build: expected build, got %q", next)
	}
	writeStampedBuild(t, root, md)
	// Stamped, build still waits: the old review turn predates it, so
	// only a fresh review satisfies it.
	if next, _, _ := wf.Next(root, md); next != "build" {
		t.Fatalf("stamped build with stale review: expected build (parked), got %q", next)
	}
	trailerstest.CommitWorkTurnAt(t, root, "p", "r", "sdlc", "review", t0.Add(7*time.Hour))
	if next, _, _ := wf.Next(root, md); next != "review" {
		t.Fatalf("fresh review after build: expected review (parked), got %q", next)
	}
}
