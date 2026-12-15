package cli

import (
	"bytes"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/modulecollective/moe/internal/dash"
	"github.com/modulecollective/moe/internal/git/gittest"
	"github.com/modulecollective/moe/internal/project"
	"github.com/modulecollective/moe/internal/push"
	"github.com/modulecollective/moe/internal/run"
	"github.com/modulecollective/moe/internal/trailers/trailerstest"
)

// TestRenderCascadeSummaryShapes pins the four summary shapes the
// design names: park-at-gate (no trailing clause), failure
// (— stopped), full ship (— shipped), and aborted ship (— stopped).
func TestRenderCascadeSummaryShapes(t *testing.T) {
	cases := []struct {
		name string
		res  cascadeResult
		want string
	}{
		{
			name: "park-at-gate",
			res: cascadeResult{ran: []cascadeStepResult{
				{stage: "build", code: 0},
				{stage: "review", code: 0},
			}},
			want: "cascade moe/run: build ok · review ok",
		},
		{
			name: "failed-stopped",
			res: cascadeResult{ran: []cascadeStepResult{
				{stage: "build", code: 1},
			}},
			want: "cascade moe/run: build failed (exit 1) — stopped",
		},
		{
			name: "yolo-shipped",
			res: cascadeResult{
				ran: []cascadeStepResult{
					{stage: "build", code: 0},
					{stage: "review", code: 0},
					{stage: "push", code: 0},
				},
				shipped: true,
			},
			want: "cascade moe/run: build ok · review ok · push ok — shipped",
		},
		{
			name: "yolo-aborted",
			res: cascadeResult{ran: []cascadeStepResult{
				{stage: "build", code: 0},
				{stage: "review", code: 2},
			}},
			want: "cascade moe/run: build ok · review failed (exit 2) — stopped",
		},
		{
			// An operator Ctrl-C reads as "interrupted", not
			// "failed (exit 130)" — distinct from a stage barf, and the
			// trailing "— stopped" still fires because the cascade halted.
			name: "interrupted-stopped",
			res: cascadeResult{ran: []cascadeStepResult{
				{stage: "build", code: 0},
				{stage: "review", code: exitInterrupted},
			}},
			want: "cascade moe/run: build ok · review interrupted — stopped",
		},
		{
			name: "cleanup-after-push-recovery",
			res: cascadeResult{
				ran: []cascadeStepResult{
					{stage: "push", deferred: "hook-failure"},
					{stage: "push", code: 1, outcome: "run merged", cleanup: &terminalCleanupError{
						Project: "moe", Run: "run", Status: run.StatusMerged, Err: io.ErrUnexpectedEOF,
					}},
				},
				shipped: true,
			},
			want: "cascade moe/run: push deferred to recovery (pre-push hook) · push ok — run merged\n" +
				"cleanup failed for the per-run clone of moe/run: unexpected EOF. After resolving the reported issue, retry cleanup with `moe clone gc --apply moe/run`.",
		},
		{
			name: "empty-no-summary",
			res:  cascadeResult{},
			want: "",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := renderCascadeSummary("moe/run", tc.res); got != tc.want {
				t.Fatalf("renderCascadeSummary = %q, want %q", got, tc.want)
			}
		})
	}
}

// pushFromCascadeInvocation records one cascade-side push dispatch.
// args holds whatever the cascade passed through (today: just
// {project, run} for the merge path), defer is the typed
// *pushDeferredError the stub was configured to surface, exit is the
// int the stub returned. Tests assert directly on these fields.
type pushFromCascadeInvocation struct {
	args    []string
	options pushRunOptions
	defer_  *pushDeferredError
	exit    int
}

// stubPushFromCascade swaps pushFromCascade — the cascade's typed
// entry to runPushTyped — for a recorder. exit and deferred pin what
// the stub hands back: (exit, deferred) is the same shape the real
// runPushTyped uses on a deferred recovery (non-zero exit + typed
// error), and (exit, nil) covers the happy-ship and bare-failure
// paths. Returns a pointer to the captured invocations so the test
// can assert on call count and args. Original is restored on cleanup.
func stubPushFromCascade(t *testing.T, exit int, deferred *pushDeferredError) *[]pushFromCascadeInvocation {
	t.Helper()
	var captured []pushFromCascadeInvocation
	prev := pushFromCascade
	pushFromCascade = func(_ string, args []string, opts pushRunOptions, _, _ io.Writer) (int, error) {
		inv := pushFromCascadeInvocation{
			args:    append([]string(nil), args...),
			options: opts,
			defer_:  deferred,
			exit:    exit,
		}
		captured = append(captured, inv)
		if deferred != nil {
			return exit, deferred
		}
		return exit, nil
	}
	t.Cleanup(func() { pushFromCascade = prev })
	return &captured
}

// pushOutcome is one (exit, deferred) pair the sequencing stub hands
// back on a given call. A nil deferred is a happy ship / bare failure;
// a non-nil deferred is the typed deferral runPushTyped surfaces when
// the pre-push gate hands off to a recovery session.
type pushOutcome struct {
	exit     int
	deferred *pushDeferredError
}

// stubPushFromCascadeSeq swaps pushFromCascade for a recorder that
// hands back a different outcome per call — the shape the retry loop
// needs (first call defers, second call ships or re-defers). A call
// past the end of the sequence fails the test: the retry bound means
// the cascade must never call push more than len(outcomes) times, and
// an over-call is exactly the runaway-retry regression worth catching.
// Returns a pointer to the captured invocations so the test can assert
// on call count and per-call options.
func stubPushFromCascadeSeq(t *testing.T, outcomes []pushOutcome) *[]pushFromCascadeInvocation {
	t.Helper()
	var captured []pushFromCascadeInvocation
	prev := pushFromCascade
	pushFromCascade = func(_ string, args []string, opts pushRunOptions, _, _ io.Writer) (int, error) {
		if len(captured) >= len(outcomes) {
			t.Fatalf("pushFromCascade called %d times, want at most %d (runaway retry?)", len(captured)+1, len(outcomes))
		}
		out := outcomes[len(captured)]
		captured = append(captured, pushFromCascadeInvocation{
			args:    append([]string(nil), args...),
			options: opts,
			defer_:  out.deferred,
			exit:    out.exit,
		})
		if out.deferred != nil {
			return out.exit, out.deferred
		}
		return out.exit, nil
	}
	t.Cleanup(func() { pushFromCascade = prev })
	return &captured
}

// openSdlcStageInvocation records one openSdlcStage dispatch — the
// stage name, the (project, run) tuple, the headless flag (always true
// on the cascade path now), and the next-stage suppression flag. Tests
// assert on these directly instead of an args slice; the rename run
// carved away the `--one-shot` prefix that used to be the assertion
// target.
type openSdlcStageInvocation struct {
	stage     string
	projectID string
	runID     string
	headless  bool
}

// stubOpenSdlcStage replaces openSdlcStage with a recorder for the
// duration of the test. perStageExit lets a test pin a non-zero exit
// for a named stage to drive cascade-failure behaviour. The returned
// slice records invocations in dispatch order across all stages.
func stubOpenSdlcStage(t *testing.T, perStageExit map[string]int) *[]openSdlcStageInvocation {
	t.Helper()
	var captured []openSdlcStageInvocation
	prev := openSdlcStage
	openSdlcStage = func(stage, projectID, runID string, headless bool, _, _ io.Writer) int {
		captured = append(captured, openSdlcStageInvocation{stage, projectID, runID, headless})
		return perStageExit[stage]
	}
	t.Cleanup(func() { openSdlcStage = prev })
	prevGate := checkCascadeStageGate
	checkCascadeStageGate = func(_ *workflowDef, _ *run.Metadata, _ string, _ io.Writer) (bool, int) {
		return true, 0
	}
	t.Cleanup(func() { checkCascadeStageGate = prevGate })
	return &captured
}

// countInvocations returns the number of times stage appeared in invs,
// the count assertion both stubSdlcStageCommands callers wanted on
// captured[stage]. Tiny helper rather than a map projection to keep
// the test bodies readable.
func countInvocations(invs []openSdlcStageInvocation, stage string) int {
	n := 0
	for _, i := range invs {
		if i.stage == stage {
			n++
		}
	}
	return n
}

// TestCascadeFromGateRunsBetweenStartAndDestination pins the basic
// !<stage> shape: cascade walks from startStage up to (but not
// including) destination, dispatching each headless via
// openSdlcStage. No shipped flag — `!push` parks at the push gate.
func TestCascadeFromGateRunsBetweenStartAndDestination(t *testing.T) {
	captured := stubOpenSdlcStage(t, nil)
	md := &run.Metadata{ID: "fix-it", Project: "tele", Workflow: "sdlc", Status: run.StatusInProgress}

	var stdout, stderr bytes.Buffer
	res, code := cascadeFromGate("build", "push", false, md, &stdout, &stderr)
	if code != 0 {
		t.Fatalf("cascade exit=%d stderr=%q", code, stderr.String())
	}
	if res.shipped {
		t.Fatalf("!<stage> cascade must not ship: %+v", res)
	}
	wantSteps := []string{"build", "review"}
	if len(res.ran) != len(wantSteps) {
		t.Fatalf("ran %d steps, want %d (%+v)", len(res.ran), len(wantSteps), res.ran)
	}
	for i, s := range wantSteps {
		if res.ran[i].stage != s {
			t.Fatalf("ran[%d].stage = %q, want %q", i, res.ran[i].stage, s)
		}
		if res.ran[i].code != 0 {
			t.Fatalf("ran[%d].code = %d, want 0", i, res.ran[i].code)
		}
	}
	// Each stage got one openSdlcStage dispatch with the project/run pair.
	for _, stage := range wantSteps {
		if got := countInvocations(*captured, stage); got != 1 {
			t.Fatalf("stage %s dispatched %d times, want 1", stage, got)
		}
	}
	for _, inv := range *captured {
		if inv.projectID != "tele" || inv.runID != "fix-it" || !inv.headless {
			t.Fatalf("openSdlcStage args = %+v, want (tele, fix-it, headless=true)", inv)
		}
	}
	// push was NOT dispatched.
	if got := countInvocations(*captured, "push"); got != 0 {
		t.Fatalf("push must not dispatch on !push (parks at push gate): got %d", got)
	}
}

// TestCascadeFromGateStopsWhenStageGateUnsatisfied: a non-yolo cascade
// that hits a gate failure which is *not* a literal `blocked` finding
// stops the walk hard — exit 1, "gate not satisfied". A malformed review
// canvas (unparseable gate) is the vehicle: it fails reviewStageGate but
// reads as not-blocked, so it takes the hard-park path rather than the
// blocked→chain-prompt affordance that `blocked` now earns.
func TestCascadeFromGateStopsWhenStageGateUnsatisfied(t *testing.T) {
	root := newMoeHome(t)
	t.Setenv("NO_COLOR", "1")

	md := &run.Metadata{ID: "fix-it", Project: "tele", Workflow: "sdlc", Status: run.StatusInProgress}
	commitReviewCanvas(t, root, md, "# Review\n\n## Gate\n\n```json\n{\"status\":\n```\n")

	prev := openSdlcStage
	openSdlcStage = func(stage, projectID, runID string, headless bool, _, _ io.Writer) int {
		if stage != "review" || projectID != "tele" || runID != "fix-it" || !headless {
			t.Fatalf("openSdlcStage args = (%q, %q, %q, %v), want review tele fix-it true", stage, projectID, runID, headless)
		}
		return 0
	}
	t.Cleanup(func() { openSdlcStage = prev })

	var stdout, stderr bytes.Buffer
	res, code := cascadeFromGate("review", "push", false, md, &stdout, &stderr)
	if code != 1 {
		t.Fatalf("cascade exit=%d, want 1; stderr=%q", code, stderr.String())
	}
	if len(res.ran) != 1 || res.ran[0].stage != "review" || res.ran[0].code != 0 {
		t.Fatalf("ran = %+v, want one successful review dispatch", res.ran)
	}
	if !strings.Contains(stderr.String(), "cascade: review gate not satisfied; parked at review") {
		t.Fatalf("expected review gate stop, got stderr=%q", stderr.String())
	}
}

// TestCascadeFromGateYoloShipsAtPush pins the cascade-ship shape (`!!`,
// rideChain=false): the cascade walks every remaining stage headless
// and ships at push. build/review go through openSdlcStage (headless=true),
// push goes through pushFromCascade (the typed entry that wraps
// runPushTyped — merge path, no flags). There is no separate cascade
// synthesis step: cascade push defaults to fast-forward merge and
// runPushTyped writes the merge-path push note. The `!!!` half (same
// walk, plus a chain ride) is covered by the chain_test.go ride pair.
func TestCascadeFromGateYoloShipsAtPush(t *testing.T) {
	openCaptured := stubOpenSdlcStage(t, nil)
	pushCaptured := stubPushFromCascade(t, 0, nil)
	_, md := seedCascadeEntryRun(t, run.StatusInProgress)

	var stdout, stderr bytes.Buffer
	res, code := cascadeFromGate("build", "", false, md, &stdout, &stderr)
	if code != 0 {
		t.Fatalf("cascade exit=%d stderr=%q", code, stderr.String())
	}
	if !res.shipped {
		t.Fatalf("cascade-ship must ship: %+v", res)
	}
	wantSteps := []string{"build", "review", "push"}
	if len(res.ran) != len(wantSteps) {
		t.Fatalf("ran %d steps, want %d (%+v)", len(res.ran), len(wantSteps), res.ran)
	}
	for i, s := range wantSteps {
		if res.ran[i].stage != s {
			t.Fatalf("ran[%d].stage = %q, want %q", i, res.ran[i].stage, s)
		}
	}
	// build and review go through openSdlcStage; push must NOT.
	for _, stage := range []string{"build", "review"} {
		if got := countInvocations(*openCaptured, stage); got != 1 {
			t.Fatalf("stage %s openSdlcStage dispatched %d times, want 1", stage, got)
		}
	}
	if got := countInvocations(*openCaptured, "push"); got != 0 {
		t.Fatalf("push must not dispatch via openSdlcStage: got %d", got)
	}
	for _, inv := range *openCaptured {
		if !inv.headless {
			t.Fatalf("!!! cascade openSdlcStage args = %+v, want headless=true", inv)
		}
	}
	// push ship is a pushFromCascade call with the bare (project, run)
	// args — merge path, no --pr flag.
	if len(*pushCaptured) != 1 {
		t.Fatalf("push ship dispatched %d times, want 1: %v", len(*pushCaptured), *pushCaptured)
	}
	if got, want := strings.Join((*pushCaptured)[0].args, " "), "tele/fix-it"; got != want {
		t.Fatalf("push ship args = %q, want %q (merge path, no flags)", got, want)
	}
	if !(*pushCaptured)[0].options.Headless {
		t.Fatalf("!!! push recovery option Headless = false, want true")
	}
	// Summary line tags the headless mode per stage.
	if got := stdout.String(); !strings.Contains(got, "cascade: build (headless)") {
		t.Fatalf("expected per-stage `(headless)` mode tag in stdout, got: %q", got)
	}
}

// cascadeFixtureRoot returns a bureaucracy root with md written out.
// dispatchCascade re-loads the run it is about to drive (the guard
// against a chain prompt answering on a stale load), so a prompt test
// that types a bang needs its fixture on disk and not just in hand.
func cascadeFixtureRoot(t *testing.T, md *run.Metadata) string {
	t.Helper()
	root := t.TempDir()
	writeRunJSON(t, root, md)
	return root
}

// writeRunJSON writes md's run.json the way run.Save does, without Save's
// guard: fixture roots here are often plain directories, and the guard asks
// Git whether an operation is paused.
func writeRunJSON(t *testing.T, root string, md *run.Metadata) {
	t.Helper()
	b, err := json.MarshalIndent(md, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(root, run.Dir(md.Project, md.ID), "run.json")
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, append(b, '\n'), 0o644); err != nil {
		t.Fatal(err)
	}
}

func isolateCascadeMoeHome(t *testing.T) string {
	t.Helper()
	root := newMoeHome(t)
	t.Setenv("NO_COLOR", "1")
	return root
}

// TestCascadeFromGateStopsOnFailure: the first non-zero exit stops
// the cascade and surfaces the failure in the summary. Stages
// downstream of the failure never dispatch.
func TestCascadeFromGateStopsOnFailure(t *testing.T) {
	captured := stubOpenSdlcStage(t, map[string]int{"build": 1})
	md := &run.Metadata{ID: "fix-it", Project: "tele", Workflow: "sdlc", Status: run.StatusInProgress}

	var stdout, stderr bytes.Buffer
	res, code := cascadeFromGate("build", "push", false, md, &stdout, &stderr)
	if code != 1 {
		t.Fatalf("cascade exit=%d, want 1; stderr=%q", code, stderr.String())
	}
	if len(res.ran) != 1 || res.ran[0].stage != "build" || res.ran[0].code != 1 {
		t.Fatalf("ran = %+v, want [{build 1}]", res.ran)
	}
	if got := countInvocations(*captured, "review"); got != 0 {
		t.Fatalf("review must not dispatch after build failed: got %d invocations", got)
	}
}

// TestCascadeFromGateStopsOnInterrupt: an operator Ctrl-C during a
// cascaded stage (the stage exits exitInterrupted) stops the cascade
// like any non-zero exit, but the summary reads "interrupted", and the
// code propagates as exitInterrupted so the caller (dispatchCascade)
// can tell stop-the-chain from a stage failure. Stages downstream of
// the interrupt never dispatch.
func TestCascadeFromGateStopsOnInterrupt(t *testing.T) {
	captured := stubOpenSdlcStage(t, map[string]int{"review": exitInterrupted})
	md := &run.Metadata{ID: "fix-it", Project: "tele", Workflow: "sdlc", Status: run.StatusInProgress}

	var stdout, stderr bytes.Buffer
	res, code := cascadeFromGate("build", "", false, md, &stdout, &stderr)
	if code != exitInterrupted {
		t.Fatalf("cascade exit=%d, want %d (exitInterrupted); stderr=%q", code, exitInterrupted, stderr.String())
	}
	if res.shipped {
		t.Fatalf("an interrupted cascade must not mark shipped: %+v", res)
	}
	wantRan := []cascadeStepResult{{stage: "build", code: 0}, {stage: "review", code: exitInterrupted}}
	if len(res.ran) != len(wantRan) || res.ran[1].code != exitInterrupted {
		t.Fatalf("ran = %+v, want build ok then review interrupted", res.ran)
	}
	// push never dispatched — the cascade stopped at the interrupted
	// review.
	for _, stage := range []string{"push"} {
		if got := countInvocations(*captured, stage); got != 0 {
			t.Fatalf("%s must not dispatch after an interrupt: got %d", stage, got)
		}
	}
	if got := renderCascadeSummary("tele/fix-it", res); got != "cascade tele/fix-it: build ok · review interrupted — stopped" {
		t.Fatalf("summary = %q, want interrupted shape", got)
	}
}

// TestCascadeFromGateNoOpBehindStart: destination at or behind the
// start gate yields an empty result with exit 0 — the prompt re-asks
// at the same gate.
func TestCascadeFromGateNoOpBehindStart(t *testing.T) {
	captured := stubOpenSdlcStage(t, nil)
	md := &run.Metadata{ID: "fix-it", Project: "tele", Workflow: "sdlc", Status: run.StatusInProgress}

	var stdout, stderr bytes.Buffer
	// startStage=build, destination=design — design is behind build.
	res, code := cascadeFromGate("build", "design", false, md, &stdout, &stderr)
	if code != 0 {
		t.Fatalf("no-op cascade exit=%d, want 0; stderr=%q", code, stderr.String())
	}
	if len(res.ran) != 0 {
		t.Fatalf("ran = %+v, want []", res.ran)
	}
	if len(*captured) != 0 {
		t.Fatalf("no stage must dispatch on no-op cascade: got %+v", *captured)
	}
}

// TestCascadeFromGateNoOpDestinationEqualsStart: destination equal
// to startStage (e.g., `!build` at the design→build gate) is a no-op
// — same as behind. Pins the "destination is the gate you're at"
// interpretation.
func TestCascadeFromGateNoOpDestinationEqualsStart(t *testing.T) {
	captured := stubOpenSdlcStage(t, nil)
	md := &run.Metadata{ID: "fix-it", Project: "tele", Workflow: "sdlc", Status: run.StatusInProgress}

	var stdout, stderr bytes.Buffer
	res, code := cascadeFromGate("build", "build", false, md, &stdout, &stderr)
	if code != 0 {
		t.Fatalf("destination=start cascade exit=%d, want 0", code)
	}
	if len(res.ran) != 0 {
		t.Fatalf("ran = %+v, want []", res.ran)
	}
	if len(*captured) != 0 {
		t.Fatalf("no stage must dispatch when destination=start: got %+v", *captured)
	}
}

// TestCascadeFromGateOneStepDispatchesStartStageOnly pins the bare-`!`
// shape: oneStep=true dispatches exactly one stage (startStage),
// regardless of where it lands in the ladder. Mid-ladder cascade
// must not advance past startStage and must not auto-ship/close.
func TestCascadeFromGateOneStepDispatchesStartStageOnly(t *testing.T) {
	captured := stubOpenSdlcStage(t, nil)
	md := &run.Metadata{ID: "fix-it", Project: "tele", Workflow: "sdlc", Status: run.StatusInProgress}

	var stdout, stderr bytes.Buffer
	res, code := cascadeFromGate("build", "", true, md, &stdout, &stderr)
	if code != 0 {
		t.Fatalf("cascade exit=%d stderr=%q", code, stderr.String())
	}
	if res.shipped {
		t.Fatalf("oneStep cascade must not ship: %+v", res)
	}
	if len(res.ran) != 1 || res.ran[0].stage != "build" {
		t.Fatalf("ran = %+v, want one step at build", res.ran)
	}
	if got := countInvocations(*captured, "build"); got != 1 {
		t.Fatalf("build dispatched %d times, want 1", got)
	}
	if got := countInvocations(*captured, "review"); got != 0 {
		t.Fatalf("review must not dispatch on oneStep: got %d", got)
	}
}

// TestPromptStageNextStageBangAdvancesOneStage: typing bare `!` at
// the design→build gate dispatches build once (headless, so the
// post-turn prompt is skipped) and re-prompts at the review gate. The
// cascade summary lands on
// stdout — proof we walked through `cascadeFromGate`, not the legacy
// dispatcher-direct path.
func TestPromptStageNextStageBangAdvancesOneStage(t *testing.T) {
	captured := stubOpenSdlcStage(t, nil)
	next := &command{Name: "build", Run: func(_ []string, _, _ io.Writer) int { return 0 }}
	md := &run.Metadata{ID: "fix-it", Project: "tele", Workflow: "sdlc", Status: run.StatusInProgress}

	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	if _, err := io.WriteString(w, "!\n"); err != nil {
		t.Fatal(err)
	}
	w.Close()
	oldStdin := os.Stdin
	os.Stdin = r
	t.Cleanup(func() { os.Stdin = oldStdin })

	var stdout, stderr bytes.Buffer
	if code := promptStageNextStage(next, nil, nil, cascadeFixtureRoot(t, md), md, "moe sdlc build tele/fix-it", &stdout, &stderr); code != 0 {
		t.Fatalf("prompt exit=%d stderr=%q", code, stderr.String())
	}
	if got := stdout.String(); !strings.Contains(got, "cascade tele/fix-it: build ok") {
		t.Fatalf("expected `cascade tele/fix-it: build ok` summary in stdout, got: %q", got)
	}
	if got := countInvocations(*captured, "build"); got != 1 {
		t.Fatalf("build dispatched %d times, want 1", got)
	}
	if got := countInvocations(*captured, "review"); got != 0 {
		t.Fatalf("review must not dispatch on bare `!`: got %d", got)
	}
	for _, inv := range *captured {
		if !inv.headless {
			t.Fatalf("bare `!` dispatch must be headless (skips the post-turn prompt), got: %+v", inv)
		}
	}
}

// TestPromptStageNextStageDispatchesCascade: typing `!review` at the
// design→build gate cascades through build (only) and re-prompts at
// the review gate. The summary line lands on stdout.
func TestPromptStageNextStageDispatchesCascade(t *testing.T) {
	captured := stubOpenSdlcStage(t, nil)
	// next is the post-design gate's "next" — build.
	next := &command{Name: "build", Run: func(_ []string, _, _ io.Writer) int { return 0 }}
	md := &run.Metadata{ID: "fix-it", Project: "tele", Workflow: "sdlc", Status: run.StatusInProgress}

	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	// `!review` cascades to the review gate. The re-entered prompt sees
	// EOF after the cascade dispatch and declines.
	if _, err := io.WriteString(w, "!review\n"); err != nil {
		t.Fatal(err)
	}
	w.Close()
	oldStdin := os.Stdin
	os.Stdin = r
	t.Cleanup(func() { os.Stdin = oldStdin })

	var stdout, stderr bytes.Buffer
	if code := promptStageNextStage(next, nil, nil, cascadeFixtureRoot(t, md), md, "moe sdlc build tele/fix-it", &stdout, &stderr); code != 0 {
		t.Fatalf("prompt exit=%d stderr=%q", code, stderr.String())
	}
	if got := stdout.String(); !strings.Contains(got, "cascade tele/fix-it: build ok") {
		t.Fatalf("expected summary line in stdout, got: %q", got)
	}
	// build dispatched once; review must NOT dispatch (it's the
	// destination, parked at its gate).
	if got := countInvocations(*captured, "build"); got != 1 {
		t.Fatalf("build dispatched %d times, want 1", got)
	}
	if got := countInvocations(*captured, "review"); got != 0 {
		t.Fatalf("review must not dispatch on !review: got %d", got)
	}
}

// TestPromptStageNextStageBangBangDispatchesHeadless: typing `!!` at
// the design→build gate runs a headless cascade — every openSdlcStage
// dispatch sees headless=true and the per-stage announcement reads
// `(headless)`. Pins the new axis: post-swap, `!!` is headless (ship
// this run), not the old driven variant. The chain-ride difference
// between `!!` and `!!!` is pinned in chain_test.go's ride pair.
func TestPromptStageNextStageBangBangDispatchesHeadless(t *testing.T) {
	captured := stubOpenSdlcStage(t, nil)
	stubPushFromCascade(t, 0, nil)
	next := &command{Name: "build", Run: func(_ []string, _, _ io.Writer) int { return 0 }}
	_, md := seedCascadeEntryRun(t, run.StatusInProgress)

	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	if _, err := io.WriteString(w, "!!\n"); err != nil {
		t.Fatal(err)
	}
	w.Close()
	oldStdin := os.Stdin
	os.Stdin = r
	t.Cleanup(func() { os.Stdin = oldStdin })

	var stdout, stderr bytes.Buffer
	if code := promptStageNextStage(next, nil, nil, cascadeFixtureRoot(t, md), md, "moe sdlc build tele/fix-it", &stdout, &stderr); code != 0 {
		t.Fatalf("prompt exit=%d stderr=%q", code, stderr.String())
	}
	if len(*captured) == 0 {
		t.Fatalf("!! must dispatch at least one stage; got no openSdlcStage calls")
	}
	for _, inv := range *captured {
		if !inv.headless {
			t.Fatalf("!! cascade openSdlcStage args = %+v, want headless=true", inv)
		}
	}
	if got := stdout.String(); !strings.Contains(got, "(headless)") {
		t.Fatalf("expected `(headless)` cascade mode tag in stdout, got: %q", got)
	}
	if got := stdout.String(); strings.Contains(got, "(driven)") {
		t.Fatalf("driven mode is gone; stdout must not contain `(driven)`: %q", got)
	}
}

// TestPromptStageNextStageBangBangBangDispatchesHeadless: typing
// `!!!` at the same gate also runs a headless cascade — openSdlcStage
// sees headless=true and the announcement reads `(headless)`, same as
// `!!`. The only difference is the chain ride after ship, pinned in
// chain_test.go.
func TestPromptStageNextStageBangBangBangDispatchesHeadless(t *testing.T) {
	captured := stubOpenSdlcStage(t, nil)
	stubPushFromCascade(t, 0, nil)
	next := &command{Name: "build", Run: func(_ []string, _, _ io.Writer) int { return 0 }}
	_, md := seedCascadeEntryRun(t, run.StatusInProgress)

	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	if _, err := io.WriteString(w, "!!!\n"); err != nil {
		t.Fatal(err)
	}
	w.Close()
	oldStdin := os.Stdin
	os.Stdin = r
	t.Cleanup(func() { os.Stdin = oldStdin })

	var stdout, stderr bytes.Buffer
	if code := promptStageNextStage(next, nil, nil, cascadeFixtureRoot(t, md), md, "moe sdlc build tele/fix-it", &stdout, &stderr); code != 0 {
		t.Fatalf("prompt exit=%d stderr=%q", code, stderr.String())
	}
	if len(*captured) == 0 {
		t.Fatalf("!!! must dispatch at least one stage; got no openSdlcStage calls")
	}
	for _, inv := range *captured {
		if !inv.headless {
			t.Fatalf("!!! cascade openSdlcStage args = %+v, want headless=true", inv)
		}
	}
	if got := stdout.String(); !strings.Contains(got, "(headless)") {
		t.Fatalf("expected `(headless)` cascade mode tag in stdout, got: %q", got)
	}
}

// TestPromptStageNextStageRejectsUnknownStage: typing `!nonsense`
// prints a list of valid stages and declines.
func TestPromptStageNextStageRejectsUnknownStage(t *testing.T) {
	captured := stubOpenSdlcStage(t, nil)
	next := &command{Name: "build", Run: func(_ []string, _, _ io.Writer) int { return 0 }}
	md := &run.Metadata{ID: "fix-it", Project: "tele", Workflow: "sdlc", Status: run.StatusInProgress}

	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	if _, err := io.WriteString(w, "!nonsense\n"); err != nil {
		t.Fatal(err)
	}
	w.Close()
	oldStdin := os.Stdin
	os.Stdin = r
	t.Cleanup(func() { os.Stdin = oldStdin })

	var stdout, stderr bytes.Buffer
	if code := promptStageNextStage(next, nil, nil, cascadeFixtureRoot(t, md), md, "moe sdlc build tele/fix-it", &stdout, &stderr); code != 0 {
		t.Fatalf("prompt exit=%d", code)
	}
	if !strings.Contains(stderr.String(), "unknown stage") {
		t.Fatalf("expected unknown-stage error, got stderr=%q", stderr.String())
	}
	if !strings.Contains(stderr.String(), "design, build, review, push") {
		t.Fatalf("expected stage list in error, got stderr=%q", stderr.String())
	}
	if len(*captured) != 0 {
		t.Fatalf("no stage must dispatch on unknown cascade target: got %+v", *captured)
	}
}

// TestPromptStageNextStageShowsCascadeLegend: the prompt legend
// names the cascade syntax for sdlc workflows.
func TestPromptStageNextStageShowsCascadeLegend(t *testing.T) {
	next := &command{Name: "build", Run: func(_ []string, _, _ io.Writer) int { return 0 }}
	md := &run.Metadata{ID: "fix-it", Project: "tele", Workflow: "sdlc", Status: run.StatusInProgress}

	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	if _, err := io.WriteString(w, "n\n"); err != nil {
		t.Fatal(err)
	}
	w.Close()
	oldStdin := os.Stdin
	os.Stdin = r
	t.Cleanup(func() { os.Stdin = oldStdin })

	var stdout, stderr bytes.Buffer
	if code := promptStageNextStage(next, nil, nil, cascadeFixtureRoot(t, md), md, "moe sdlc build tele/fix-it", &stdout, &stderr); code != 0 {
		t.Fatalf("prompt exit=%d", code)
	}
	if !strings.Contains(stdout.String(), "! = cascade one stage") {
		t.Fatalf("expected bare-! legend in stdout, got: %q", stdout.String())
	}
	if !strings.Contains(stdout.String(), "!<stage> = cascade to gate") {
		t.Fatalf("expected cascade legend in stdout, got: %q", stdout.String())
	}
	if !strings.Contains(stdout.String(), "!! = ship this run") {
		t.Fatalf("expected !! ship-this-run legend in stdout, got: %q", stdout.String())
	}
	// The cascade-extras line is reserved for the genuinely multi-char
	// forms now; bare `!` lives in the main legend instead. Guards
	// against re-merging the old "!=advance one stage" prefix into the
	// extras line.
	if strings.Contains(stdout.String(), "cascade one stage · !<stage>") {
		t.Fatalf("bare-! must not appear on the cascade-extras line: %q", stdout.String())
	}
}

// TestPromptStageNextStageNoCascadeLegendWithoutDispatcher: a workflow
// without a registered headless dispatcher must not advertise the
// cascade syntax. After the lingering-workflows design landed,
// idea is the only such workflow today (canvas-only, no command for
// its stage) — every other workflow registers a dispatcher, so the
// cascade legend is workflow-by-presence, not workflow-by-name.
func TestPromptStageNextStageNoCascadeLegendWithoutDispatcher(t *testing.T) {
	next := &command{Name: dash.IdeaDocID, Run: func(_ []string, _, _ io.Writer) int { return 0 }}
	md := &run.Metadata{ID: "lingering-workflows", Project: "moe", Workflow: dash.IdeaWorkflow, Status: run.StatusInProgress}

	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	if _, err := io.WriteString(w, "n\n"); err != nil {
		t.Fatal(err)
	}
	w.Close()
	oldStdin := os.Stdin
	os.Stdin = r
	t.Cleanup(func() { os.Stdin = oldStdin })

	var stdout, stderr bytes.Buffer
	if code := promptStageNextStage(next, nil, nil, cascadeFixtureRoot(t, md), md, "moe idea idea moe lingering-workflows", &stdout, &stderr); code != 0 {
		t.Fatalf("prompt exit=%d", code)
	}
	if strings.Contains(stdout.String(), "! = cascade") || strings.Contains(stdout.String(), "!<stage>") || strings.Contains(stdout.String(), "!! =") {
		t.Fatalf("workflow without dispatcher must not advertise cascade legend, got: %q", stdout.String())
	}
}

// TestPromptPushNextStageBangBangShips: typing `!!` at the push
// gate ships through the typed cascade path while manual `m` stays
// interactive.
func TestPromptPushNextStageBangBangShips(t *testing.T) {
	for _, answer := range []string{"!!", "!!!"} {
		t.Run(answer, func(t *testing.T) {
			var ran bool
			next := &command{
				Name: "push",
				Run: func(args []string, _, _ io.Writer) int {
					ran = true
					return 0
				},
			}
			pushCaptured := stubPushFromCascade(t, 0, nil)
			_, md := seedCascadeEntryRun(t, run.StatusInProgress)

			r, w, err := os.Pipe()
			if err != nil {
				t.Fatal(err)
			}
			defer r.Close()
			if _, err := io.WriteString(w, answer+"\n"); err != nil {
				t.Fatal(err)
			}
			w.Close()
			oldStdin := os.Stdin
			os.Stdin = r
			t.Cleanup(func() { os.Stdin = oldStdin })

			var stdout, stderr bytes.Buffer
			if code := promptPushNextStage(next, nil, nil, t.TempDir(), md, "moe sdlc push tele fix-it", &stdout, &stderr); code != 0 {
				t.Fatalf("push prompt exit=%d", code)
			}
			if ran {
				t.Fatalf("!! at push gate must not dispatch through command.Run")
			}
			if len(*pushCaptured) != 1 {
				t.Fatalf("pushFromCascade dispatched %d times, want 1: %+v", len(*pushCaptured), *pushCaptured)
			}
			if got, want := strings.Join((*pushCaptured)[0].args, " "), "tele/fix-it"; got != want {
				t.Fatalf("push args = %q, want %q (merge path, no flags)", got, want)
			}
			if !(*pushCaptured)[0].options.Headless {
				t.Fatalf("push Headless = false, want true")
			}
			if strings.Contains(stdout.String()+stderr.String(), "!!!") {
				t.Fatalf("push prompt must not advertise the legacy alias: stdout=%q stderr=%q", stdout.String(), stderr.String())
			}
		})
	}
}

// TestPromptPushNextStageBangStageIsNoOp: `!<stage>` and bare `!`
// at the push gate are no-ops — every stage is at or behind. The
// push command must not dispatch; stderr surfaces a hint.
func TestPromptPushNextStageBangStageIsNoOp(t *testing.T) {
	for _, input := range []string{"!review", "!"} {
		t.Run(input, func(t *testing.T) {
			var ran bool
			next := &command{
				Name: "push",
				Run: func(_ []string, _, _ io.Writer) int {
					ran = true
					return 0
				},
			}
			md := &run.Metadata{ID: "fix-it", Project: "tele", Workflow: "sdlc", Status: run.StatusInProgress}

			r, w, err := os.Pipe()
			if err != nil {
				t.Fatal(err)
			}
			defer r.Close()
			if _, err := io.WriteString(w, input+"\n"); err != nil {
				t.Fatal(err)
			}
			w.Close()
			oldStdin := os.Stdin
			os.Stdin = r
			t.Cleanup(func() { os.Stdin = oldStdin })

			var stdout, stderr bytes.Buffer
			if code := promptPushNextStage(next, nil, nil, t.TempDir(), md, "moe sdlc push tele fix-it", &stdout, &stderr); code != 0 {
				t.Fatalf("push prompt exit=%d", code)
			}
			if ran {
				t.Fatalf("%q at push gate must not dispatch ship", input)
			}
			if !strings.Contains(stderr.String(), "at or behind the push gate") {
				t.Fatalf("expected no-op hint on stderr, got: %q", stderr.String())
			}
		})
	}
}

// TestPromptPushNextStageShowsBangBangLegend: the push prompt
// legend mentions `!!` / `!!!` for sdlc workflows.
func TestPromptPushNextStageShowsBangBangLegend(t *testing.T) {
	md := &run.Metadata{ID: "fix-it", Project: "tele", Workflow: "sdlc", Status: run.StatusInProgress}
	out := declinePushPrompt(t, t.TempDir(), md)
	// The route in parentheses is what `!!` will actually do — the
	// project default, since the bangs carry no flag. A tempdir root has
	// no project.json, which reads as the pr default.
	if !strings.Contains(out, "!! = ship this run (pr)") {
		t.Fatalf("expected !! legend at push gate, got: %q", out)
	}
}

// declinePushPrompt drives the production push prompt with "n" on stdin
// and returns what it printed.
func declinePushPrompt(t *testing.T, root string, md *run.Metadata) string {
	t.Helper()
	next := &command{Name: "push", Run: func(_ []string, _, _ io.Writer) int {
		t.Fatal("declined push prompt dispatched push")
		return 1
	}}
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	if _, err := io.WriteString(w, "n\n"); err != nil {
		t.Fatal(err)
	}
	w.Close()
	oldStdin := os.Stdin
	os.Stdin = r
	t.Cleanup(func() { os.Stdin = oldStdin })

	var stdout, stderr bytes.Buffer
	if code := promptPushNextStage(next, nil, nil, root, md, "moe sdlc push tele fix-it", &stdout, &stderr); code != 0 {
		t.Fatalf("push prompt exit=%d stderr=%q", code, stderr.String())
	}
	return stdout.String()
}

// bangLegendLine is the printed `!!` legend line, trimmed.
func bangLegendLine(t *testing.T, out string) string {
	t.Helper()
	for _, line := range strings.Split(out, "\n") {
		if strings.Contains(line, "!! = ship this run") {
			return strings.TrimSpace(line)
		}
	}
	t.Fatalf("no !! legend in push prompt output: %q", out)
	return ""
}

// recordingGH puts a gh on PATH that appends its argv to a file and
// fails, and returns that file's path.
func recordingGH(t *testing.T) string {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("shell shim gh fake only works on unix-y OSes")
	}
	dir := t.TempDir()
	log := filepath.Join(dir, "gh.log")
	script := "#!/bin/sh\necho \"$*\" >> '" + log + "'\nexit 1\n"
	if err := os.WriteFile(filepath.Join(dir, "gh"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	return log
}

// TestPromptPushNextStageBangRoute: the `!!` legend names where a ship
// is aimed from the same local state push admission pins on. A pushed
// run with a recorded PR goes to that PR whatever the project's ship
// setting, and the label is read without reaching GitHub.
func TestPromptPushNextStageBangRoute(t *testing.T) {
	const url = "https://example.com/pr/42"
	mergeProject := func(t *testing.T, root string) {
		t.Helper()
		writeProjectMetadata(t, root, &project.Metadata{ID: "tele", Ship: string(project.ShipMerge), Remote: "https://example.com/tele.git"})
		if got := project.ReadShip(root, "tele"); got != project.ShipMerge {
			t.Fatalf("fixture project ship = %q, want merge", got)
		}
	}
	for _, tc := range []struct {
		name string
		seed func(t *testing.T) (string, *run.Metadata)
		want string
	}{
		{
			name: "pushed with recorded PR on a merge project",
			seed: func(t *testing.T) (string, *run.Metadata) {
				root := newMoeHome(t)
				seedPushedPR(t, root)
				mergeProject(t, root)
				return root, &run.Metadata{ID: "fix-it", Project: "tele", Workflow: "sdlc", Status: run.StatusPushed}
			},
			want: "!! = ship this run (update recorded PR " + url + ")",
		},
		{
			name: "in progress on a merge project",
			seed: func(t *testing.T) (string, *run.Metadata) {
				root := newMoeHome(t)
				trailerstest.SeedRun(t, root, "tele", "fix-it", "sdlc", run.StatusInProgress)
				mergeProject(t, root)
				return root, &run.Metadata{ID: "fix-it", Project: "tele", Workflow: "sdlc", Status: run.StatusInProgress}
			},
			want: "!! = ship this run (merge)",
		},
		{
			name: "pushed without a recorded PR on a merge project",
			seed: func(t *testing.T) (string, *run.Metadata) {
				root := newMoeHome(t)
				trailerstest.SeedRun(t, root, "tele", "fix-it", "sdlc", run.StatusPushed)
				mergeProject(t, root)
				return root, &run.Metadata{ID: "fix-it", Project: "tele", Workflow: "sdlc", Status: run.StatusPushed}
			},
			want: "!! = ship this run (merge)",
		},
		{
			name: "pushed with an unreadable journal",
			seed: func(t *testing.T) (string, *run.Metadata) {
				// A plain directory, not a Git repository: the journal
				// index read fails, as it does for admission. The project
				// still reads as merge, so a fallback to the setting shows.
				root := t.TempDir()
				mergeProject(t, root)
				if _, err := run.BuildJournalIndex(root); err == nil {
					t.Fatal("BuildJournalIndex on a non-repository succeeded; pick another unreadable root")
				}
				return root, &run.Metadata{ID: "fix-it", Project: "tele", Workflow: "sdlc", Status: run.StatusPushed}
			},
			want: "!! = ship this run",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ghLog := recordingGH(t)
			root, md := tc.seed(t)
			out := declinePushPrompt(t, root, md)
			if got := bangLegendLine(t, out); got != tc.want {
				t.Fatalf("!! legend = %q, want %q\nfull output: %q", got, tc.want, out)
			}
			if b, err := os.ReadFile(ghLog); err == nil || !os.IsNotExist(err) {
				t.Fatalf("push prompt reached gh before the operator answered: %q (err=%v)", b, err)
			}
		})
	}
}

// TestPromptPushBangRouteMatchesAdmission: on a merge project whose run
// already has a recorded PR, the push prompt names that PR, and `!!`
// through the real cascade push updates it and leaves main where it was.
func TestPromptPushBangRouteMatchesAdmission(t *testing.T) {
	f := routeFixture(t, "merge")
	f.writeReviewGate(readyPushReview)
	ref := f.projectID + "/" + f.runID
	const url = "https://github.com/owner/repo/pull/99"
	if out, errs, code := f.runInRoot("sdlc", "push", "--pr", ref); code != 0 {
		t.Fatalf("record initial PR: exit=%d stdout=%q stderr=%q", code, out, errs)
	}
	md := f.reloadRun()
	if md.Status != run.StatusPushed || push.TrailerValue(f.root, f.projectID, f.runID, "MoE-PR") != url {
		t.Fatalf("fixture is not a pushed run with a recorded PR: status=%s", md.Status)
	}
	mainBefore := f.originHead()
	newTip := gittest.WriteAndCommit(t, f.clonePath, "feature.txt", "followup\n", "Update feature")
	fakeGhExistingPR(t, url)
	md = f.reloadRun()

	next := &command{Name: "push", Run: func(_ []string, _, _ io.Writer) int {
		t.Fatal("!! dispatched through command.Run")
		return 1
	}}
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	if _, err := io.WriteString(w, "!!\n"); err != nil {
		t.Fatal(err)
	}
	w.Close()
	oldStdin := os.Stdin
	os.Stdin = r
	t.Cleanup(func() { os.Stdin = oldStdin })

	var stdout, stderr bytes.Buffer
	code := promptPushNextStage(next, nil, nil, f.root, md, "moe sdlc push "+ref, &stdout, &stderr)
	t.Logf("exit %d\nstdout:\n%s\nstderr:\n%s", code, stdout.String(), stderr.String())
	if got, want := bangLegendLine(t, stdout.String()), "!! = ship this run (update recorded PR "+url+")"; got != want {
		t.Fatalf("!! legend = %q, want %q", got, want)
	}
	if code != 0 {
		t.Fatalf("!! ship exit=%d", code)
	}
	if !strings.Contains(stdout.String(), "existing PR: "+url) {
		t.Fatalf("!! did not update the recorded PR: %q", stdout.String())
	}
	if f.originHead() != mainBefore || gittest.Output(t, f.origin, "rev-parse", f.branch) != newTip {
		t.Fatal("!! should publish the run branch to the PR and leave main unmoved")
	}
	if f.reloadRun().Status != run.StatusPushed {
		t.Fatalf("run status = %s, want pushed", f.reloadRun().Status)
	}
}

// TestCascadeFromGateHeadlessRecoveryFailedStops: under a cascade ship, a
// recovery session that exits non-zero means the agent gave up. The
// cascade stops with the deferred marker — no retry — and propagates
// the recovery's exit code so the failure is visible.
func TestCascadeFromGateHeadlessRecoveryFailedStops(t *testing.T) {
	stubOpenSdlcStage(t, nil)
	deferred := &pushDeferredError{Recovery: "hook-failure", Project: "tele", Run: "fix-it"}
	// Recovery exited 1 — the agent could not fix it.
	pushCaptured := stubPushFromCascadeSeq(t, []pushOutcome{{exit: 1, deferred: deferred}})
	_, md := seedCascadeEntryRun(t, run.StatusInProgress)

	var stdout, stderr bytes.Buffer
	res, code := cascadeFromGate("build", "", false, md, &stdout, &stderr)
	if code != 1 {
		t.Fatalf("cascade exit=%d, want 1 (recovery gave up); stderr=%q", code, stderr.String())
	}
	if res.shipped {
		t.Fatalf("res.shipped = true after a failed recovery: %+v", res)
	}
	if len(*pushCaptured) != 1 {
		t.Fatalf("push dispatched %d times, want 1 (no retry after a non-zero recovery): %+v", len(*pushCaptured), *pushCaptured)
	}
	wantSummary := "cascade tele/fix-it: build ok · review ok · push deferred to recovery (pre-push hook) — stopped"
	if got := renderCascadeSummary("tele/fix-it", res); got != wantSummary {
		t.Fatalf("summary = %q, want %q", got, wantSummary)
	}
}

// TestCascadeFromGateHeadlessCleanRecoveryRetriesAndShips: a cascade
// recovery session that exits cleanly (exit 0, fix committed) earns one
// push retry. The retry re-runs the pre-push gate against the new
// commit; when it passes,
// push ships and the cascade rides to completion. The deferred step
// stays recorded, so the summary reads as two honest steps — the
// recover, then the ship.
func TestCascadeFromGateHeadlessCleanRecoveryRetriesAndShips(t *testing.T) {
	for _, recovery := range []string{"rebase-conflict", "hook-failure"} {
		t.Run(recovery, func(t *testing.T) {
			openCaptured := stubOpenSdlcStage(t, nil)
			deferred := &pushDeferredError{Recovery: recovery, Project: "tele", Run: "fix-it"}
			// First push defers to a clean (exit 0) recovery; the
			// retry passes the gate and ships.
			pushCaptured := stubPushFromCascadeSeq(t, []pushOutcome{
				{exit: 0, deferred: deferred},
				{exit: 0, deferred: nil},
			})
			_, md := seedCascadeEntryRun(t, run.StatusInProgress)

			var stdout, stderr bytes.Buffer
			res, code := cascadeFromGate("build", "", false, md, &stdout, &stderr)
			if code != 0 {
				t.Fatalf("cascade exit=%d, want 0 (clean recovery then ship); stderr=%q", code, stderr.String())
			}
			if !res.shipped {
				t.Fatalf("res.shipped = false after a clean recovery + retry that passed the gate: %+v", res)
			}
			// build, review, push (deferred), push (ok) — four steps.
			wantStages := []string{"build", "review", "push", "push"}
			if len(res.ran) != len(wantStages) {
				t.Fatalf("ran %d steps, want %d (%+v)", len(res.ran), len(wantStages), res.ran)
			}
			for i, s := range wantStages {
				if res.ran[i].stage != s {
					t.Fatalf("ran[%d].stage = %q, want %q", i, res.ran[i].stage, s)
				}
			}
			if got := res.ran[2].deferred; got != recovery {
				t.Fatalf("first push step deferred tag = %q, want %q", got, recovery)
			}
			if got := res.ran[3]; got.deferred != "" || got.code != 0 {
				t.Fatalf("second push step = %+v, want a clean ship (no deferred, code 0)", got)
			}
			// Push dispatched exactly twice: the deferral and the retry.
			if len(*pushCaptured) != 2 {
				t.Fatalf("push dispatched %d times, want 2 (deferral + one retry): %+v", len(*pushCaptured), *pushCaptured)
			}
			for i, inv := range *pushCaptured {
				if !inv.options.Headless {
					t.Fatalf("push call %d Headless = false, want true (cascade push)", i)
				}
			}
			// Summary shows the recover-then-ship as two steps and
			// ends with the ship marker, not "— stopped".
			wantSummary := "cascade tele/fix-it: build ok · review ok · push deferred to recovery (" +
				deferredLabel(recovery) + ") · push ok — shipped"
			if got := renderCascadeSummary("tele/fix-it", res); got != wantSummary {
				t.Fatalf("summary = %q, want %q", got, wantSummary)
			}
			for _, inv := range *openCaptured {
				if inv.stage == "push" {
					t.Fatalf("openSdlcStage must not dispatch push: %+v", inv)
				}
			}
		})
	}
}

// TestCascadeFromGateHeadlessRetryRedefersStopsAtBound pins the retry
// bound: when the retry's pre-push gate defers a second time (the fix
// didn't stick), the cascade stops rather than opening a third
// headless turn. push dispatches exactly twice — the original and the
// one retry — and the summary records both deferred steps and reads
// "— stopped".
func TestCascadeFromGateHeadlessRetryRedefersStopsAtBound(t *testing.T) {
	stubOpenSdlcStage(t, nil)
	deferred := &pushDeferredError{Recovery: "rebase-conflict", Project: "tele", Run: "fix-it"}
	// Both the original push and the retry defer to a clean recovery —
	// the stub fails the test if the cascade calls push a third time.
	pushCaptured := stubPushFromCascadeSeq(t, []pushOutcome{
		{exit: 0, deferred: deferred},
		{exit: 0, deferred: deferred},
	})
	_, md := seedCascadeEntryRun(t, run.StatusInProgress)

	var stdout, stderr bytes.Buffer
	res, code := cascadeFromGate("build", "", false, md, &stdout, &stderr)
	if code != 0 {
		t.Fatalf("cascade exit=%d, want 0 (both recoveries exited cleanly); stderr=%q", code, stderr.String())
	}
	if res.shipped {
		t.Fatalf("res.shipped = true after the retry re-deferred: %+v", res)
	}
	// push dispatched exactly twice — the bound holds.
	if len(*pushCaptured) != 2 {
		t.Fatalf("push dispatched %d times, want 2 (one retry, then stop): %+v", len(*pushCaptured), *pushCaptured)
	}
	wantStages := []string{"build", "review", "push", "push"}
	if len(res.ran) != len(wantStages) {
		t.Fatalf("ran %d steps, want %d (%+v)", len(res.ran), len(wantStages), res.ran)
	}
	for i, s := range wantStages {
		if res.ran[i].stage != s {
			t.Fatalf("ran[%d].stage = %q, want %q", i, res.ran[i].stage, s)
		}
	}
	wantSummary := "cascade tele/fix-it: build ok · review ok · push deferred to recovery (rebase conflict) · push deferred to recovery (rebase conflict) — stopped"
	if got := renderCascadeSummary("tele/fix-it", res); got != wantSummary {
		t.Fatalf("summary = %q, want %q", got, wantSummary)
	}
}

// TestIndexOfStringFound and TestIndexOfStringMissing pin the tiny
// helper the cascade uses for stage lookups; one absent name would
// silently start the loop at index 0 (designs's gate), which would
// be a confusing failure mode.
func TestIndexOfStringFound(t *testing.T) {
	if got := indexOfString([]string{"a", "b", "c"}, "b"); got != 1 {
		t.Fatalf("indexOfString = %d, want 1", got)
	}
}

func TestIndexOfStringMissing(t *testing.T) {
	if got := indexOfString([]string{"a", "b", "c"}, "z"); got != -1 {
		t.Fatalf("indexOfString = %d, want -1", got)
	}
}
