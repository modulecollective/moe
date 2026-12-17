package cli

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/modulecollective/moe/internal/agent/agenttest"
	"github.com/modulecollective/moe/internal/git/gittest"
	"github.com/modulecollective/moe/internal/run"
	"github.com/modulecollective/moe/internal/trailers/trailerstest"
)

// TestSDLCDesignWrongProjectFailsFast: a typo on the project (or run)
// should fail with "run not found" before any per-turn worktree gets
// materialised. Without the pre-flight in runDesign, the failure
// surfaced as a raw filesystem read error from inside the worktree —
// uninformative and harder to recover from.
func TestSDLCDesignWrongProjectFailsFast(t *testing.T) {
	root := newTestBureaucracy(t)
	markBureaucracy(t, root)
	trailerstest.SeedProject(t, root, "tele")
	t.Setenv("MOE_HOME", root)
	t.Setenv("NO_COLOR", "1")

	var out, errb bytes.Buffer
	code := Run([]string{"sdlc", "design", "wrongproj/ghost"}, &out, &errb)
	if code == 0 {
		t.Fatalf("expected non-zero on wrong-project typo, stdout=%q", out.String())
	}
	msg := errb.String()
	if !strings.Contains(msg, "run not found") {
		t.Fatalf("expected run-not-found error, got: %q", msg)
	}
	if !strings.Contains(msg, "wrongproj/ghost") {
		t.Fatalf("expected error to name wrongproj/ghost, got: %q", msg)
	}
}

// TestRequireDesignCanvasRefusesUnchangedKickoffStub: when the design
// canvas at HEAD is byte-identical to the blob at its kickoff commit
// (the `Open run` commit that seeded the stub — or any other "the
// canvas was created and never edited" shape), `sdlc build` must
// refuse with "unchanged from kickoff" so a `!!` cascade can't carry
// downstream stages forward against an unwritten canvas. This is the
// read-side defense in depth behind session.Close's primary gate —
// operators can also commit canvases directly via `git commit`, and
// the read gate has to stand on its own.
func TestRequireDesignCanvasRefusesUnchangedKickoffStub(t *testing.T) {
	root := newTestBureaucracy(t)
	markBureaucracy(t, root)
	trailerstest.SeedProject(t, root, "tele")
	t.Setenv("MOE_HOME", root)
	t.Setenv("NO_COLOR", "1")

	// run.New with SeedDocs commits a kickoff stub at the design
	// canvas as part of the `Open run` commit — the same shape the
	// incident this run targets reproduced.
	if _, err := run.New(root, "tele",
		run.Options{
			ID:       "rename-headless-flags",
			Workflow: "sdlc",
			SeedDocs: map[string]string{
				"design": "# Design\n\n(operator: write the design here)\n",
			},
		}); err != nil {
		t.Fatalf("run.New: %v", err)
	}
	runID := findFirstRunID(t, root, "tele")

	// Switch into root so `bureaucracy.Find` resolves correctly
	// (requireDesignCanvas walks up from cwd).
	t.Chdir(root)
	var out, errb bytes.Buffer
	code := Run([]string{"sdlc", "build", "tele/" + runID}, &out, &errb)
	if code == 0 {
		t.Fatalf("expected non-zero on unchanged-kickoff canvas, stdout=%q errb=%q", out.String(), errb.String())
	}
	msg := errb.String()
	if !strings.Contains(msg, "unchanged from kickoff") {
		t.Fatalf("expected unchanged-from-kickoff error, got: %q", msg)
	}
	if !strings.Contains(msg, "moe sdlc design tele/"+runID) {
		t.Fatalf("expected error to point at `moe sdlc design tele/%s`, got: %q", runID, msg)
	}
}

// TestRequireDesignCanvasAcceptsEditedCanvas: when the design canvas
// blob at HEAD differs from the kickoff blob (the agent — or the
// operator via `git commit` — wrote to the canvas), `sdlc build` must
// proceed past the gate. The negative side of the unchanged-from-
// kickoff check; without it, the new gate would have to be opt-in to
// avoid breaking every existing caller.
func TestRequireDesignCanvasAcceptsEditedCanvas(t *testing.T) {
	root := newTestBureaucracy(t)
	markBureaucracy(t, root)
	trailerstest.SeedProject(t, root, "tele")
	t.Setenv("MOE_HOME", root)
	t.Setenv("NO_COLOR", "1")

	if _, err := run.New(root, "tele",
		run.Options{
			ID:       "rename-headless-flags",
			Workflow: "sdlc",
			SeedDocs: map[string]string{
				"design": "# Design\n\n(operator: write the design here)\n",
			},
		}); err != nil {
		t.Fatalf("run.New: %v", err)
	}
	runID := findFirstRunID(t, root, "tele")

	// Edit the canvas and commit so its blob at HEAD diverges from
	// the kickoff add.
	canvasRel := run.ContentPath("tele", runID, "design")
	gittest.WriteAndCommit(t, root, canvasRel,
		"# Design\n\nThe real design goes here.\n", "work: update design")

	t.Chdir(root)
	if err := requireDesignCanvas("tele", runID); err != nil {
		t.Fatalf("requireDesignCanvas should accept an edited canvas, got: %v", err)
	}
}

// TestRequireDesignCanvasReadsTheKickoffKindNotItsHeadline: the
// unchanged-stub check fires on a kickoff carrying MoE-Kind: open and
// on nothing else. A canvas first added by a commit headed `Open run …`
// with no kind — history written before the trailer — is not a seeded
// stub to this reader, so the check stays quiet.
func TestRequireDesignCanvasReadsTheKickoffKindNotItsHeadline(t *testing.T) {
	root := newTestBureaucracy(t)
	markBureaucracy(t, root)
	trailerstest.SeedRun(t, root, "tele", "old-open", "sdlc", run.StatusInProgress)
	t.Setenv("MOE_HOME", root)

	canvasRel := run.ContentPath("tele", "old-open", "design")
	gittest.WriteAndCommit(t, root, canvasRel, "# Design\n",
		"Open run tele/old-open\n\nMoE-Run: old-open\nMoE-Project: tele\n")
	t.Chdir(root)
	if err := requireDesignCanvas("tele", "old-open"); err != nil {
		t.Fatalf("kind-less kickoff read as a seeded stub: %v", err)
	}
	if sha, kind, err := canvasKickoffCommit(root, canvasRel); err != nil || sha == "" || kind != "" {
		t.Fatalf("canvasKickoffCommit = %q, %q, %v; want the add with no kind", sha, kind, err)
	}
}

// TestSDLCDesignNoOpSessionRefusesAndBlocksCascade is the end-to-end
// regression for the incident this run targets: when the design agent
// exits without writing to the canvas, openSdlcDesign must surface a
// non-zero exit and the design canvas at HEAD must remain the
// untouched kickoff stub. The non-zero exit is what stops the chain
// prompt from firing — so a downstream `!!` cascade can't dispatch
// the build stage against a stale canvas.
func TestSDLCDesignNoOpSessionRefusesAndBlocksCascade(t *testing.T) {
	root := newTestBureaucracy(t)
	markBureaucracy(t, root)
	seedSdlcOneShotProject(t, root, "tele")
	t.Setenv("MOE_HOME", root)
	t.Setenv("NO_COLOR", "1")
	stubEditor(t)
	suppressNextStagePrompt(t)

	// Fake claude exits 0 without touching anything — the "agent had
	// a conversation but never wrote the canvas" shape from the
	// reconstructed git history in the design canvas.
	agenttest.FakeOnPath(t, "claude", "#!/bin/sh\nexit 0\n")

	var out, errb bytes.Buffer
	if code := runNew("sdlc", []string{"--seed", "tele/noop-cascade"},
		&out, &errb); code != 0 {
		t.Fatalf("runNew exit=%d stderr=%q", code, errb.String())
	}
	// Capture the design canvas blob before the no-op session runs.
	canvasPath := filepath.Join(root, run.ContentPath("tele", "noop-cascade", "design"))
	beforeBlob, _ := os.ReadFile(canvasPath)

	out.Reset()
	errb.Reset()
	code := openSdlcDesign("tele", "noop-cascade", true, "", &out, &errb)
	// Non-zero exit is the cascade-blocking signal: runStageSession
	// short-circuits before promptNextStage when the inner
	// runStageTurn returns non-zero, so the chain prompt never fires
	// and `!!` has no follow-on.
	if code == 0 {
		t.Fatalf("expected non-zero exit when agent never touches the canvas; stderr=%q stdout=%q", errb.String(), out.String())
	}
	// Both refusals must reach the operator: the post-preparation output
	// check and session.Close rejecting the unchanged canvas.
	// They are not interchangeable — the close error is the only one
	// that names the session branch that survives this failure, and its
	// `moe session abandon` hint is the operator's recovery path. When
	// the reporter returned early on the commit error, the close error
	// was swallowed and the surviving branch surfaced later as a
	// mystery occupancy-gate failure on an unrelated verb.
	stderrStr := errb.String()
	if !strings.Contains(stderrStr, "unchanged since dispatch") {
		t.Errorf("expected the commit refusal naming the untouched canvas, got: %q", stderrStr)
	}
	if !strings.Contains(stderrStr, "unchanged from main") {
		t.Errorf("expected the close refusal naming the unchanged canvas, got: %q", stderrStr)
	}
	if !strings.Contains(stderrStr, "moe session abandon") {
		t.Errorf("expected the recovery hint for the session branch this failure strands, got: %q", stderrStr)
	}
	// Canvas on disk hasn't moved.
	afterBlob, _ := os.ReadFile(canvasPath)
	if string(beforeBlob) != string(afterBlob) {
		t.Errorf("canvas mutated by no-op session:\nbefore: %q\nafter:  %q", beforeBlob, afterBlob)
	}
}

// findFirstRunID returns the only run id under projects/<project>/runs/.
// Helper for tests that call run.New without --id and need to discover
// the dated slug it derived.
func findFirstRunID(t *testing.T, root, projectID string) string {
	t.Helper()
	dir := filepath.Join(root, "projects", projectID, "runs")
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("read runs dir: %v", err)
	}
	for _, e := range entries {
		if e.IsDir() {
			return e.Name()
		}
	}
	t.Fatalf("no run directory found under %s", dir)
	return ""
}

// TestCheckSandboxBoundaryClean: the happy path — no commits, no
// tracked-file changes — returns nil so design's cascade can proceed.
// Untracked scribbles are explicitly tolerated (the design stage lets
// agents poke around freely as long as they don't touch tracked
// state).
func TestCheckSandboxBoundaryClean(t *testing.T) {
	repo := gittest.Init(t)
	entry := gittest.WriteAndCommit(t, repo, "README.md", "seed\n", "seed")

	// Untracked file present — must NOT trip the check.
	if err := os.WriteFile(filepath.Join(repo, "scratch.txt"), []byte("notes\n"), 0o644); err != nil {
		t.Fatalf("write scratch: %v", err)
	}

	if err := checkSandboxBoundary(repo, entry, "design"); err != nil {
		t.Fatalf("expected clean sandbox to pass, got: %v", err)
	}
}

// TestCheckSandboxBoundaryHeadAdvancedFails: an agent that commits to
// the sandbox during design tripping the gate is the primary thing
// this check exists to catch. The error names the entry and current
// SHAs so the operator can reset deliberately.
func TestCheckSandboxBoundaryHeadAdvancedFails(t *testing.T) {
	repo := gittest.Init(t)
	entry := gittest.WriteAndCommit(t, repo, "README.md", "seed\n", "seed")
	gittest.WriteAndCommit(t, repo, "extra.txt", "spike\n", "spike commit during design")

	err := checkSandboxBoundary(repo, entry, "frame")
	if err == nil {
		t.Fatalf("expected HEAD-advanced check to fail")
	}
	if !strings.Contains(err.Error(), "HEAD advanced") {
		t.Fatalf("error should name the advance, got: %v", err)
	}
	if !strings.Contains(err.Error(), "frame") {
		t.Fatalf("error should name the refusing stage, got: %v", err)
	}
}

// TestCheckSandboxBoundaryDirtyTrackedFails: modifications to a
// tracked file (without a commit) also trip the gate — the agent
// can't "design" by leaving uncommitted edits behind as a hint.
func TestCheckSandboxBoundaryDirtyTrackedFails(t *testing.T) {
	repo := gittest.Init(t)
	entry := gittest.WriteAndCommit(t, repo, "README.md", "seed\n", "seed")

	if err := os.WriteFile(filepath.Join(repo, "README.md"), []byte("design-spike modification\n"), 0o644); err != nil {
		t.Fatalf("rewrite README: %v", err)
	}

	err := checkSandboxBoundary(repo, entry, "frame")
	if err == nil {
		t.Fatalf("expected dirty-tracked check to fail")
	}
	if !strings.Contains(err.Error(), "uncommitted tracked-file changes") {
		t.Fatalf("error should name the dirty-tracked path, got: %v", err)
	}
	if !strings.Contains(err.Error(), "frame") {
		t.Fatalf("error should name the refusing stage, got: %v", err)
	}
	if !strings.Contains(err.Error(), "README.md") {
		t.Fatalf("error should name the offending path, got: %v", err)
	}
}

// TestCheckSandboxBoundaryDeletedTrackedFails: a deletion of a
// tracked file is also a tracked-file change — same outcome as
// modification.
func TestCheckSandboxBoundaryDeletedTrackedFails(t *testing.T) {
	repo := gittest.Init(t)
	entry := gittest.WriteAndCommit(t, repo, "README.md", "seed\n", "seed")

	if err := os.Remove(filepath.Join(repo, "README.md")); err != nil {
		t.Fatalf("delete README: %v", err)
	}

	err := checkSandboxBoundary(repo, entry, "design")
	if err == nil {
		t.Fatalf("expected deletion check to fail")
	}
	if !strings.Contains(err.Error(), "uncommitted tracked-file changes") {
		t.Fatalf("error should name the dirty-tracked path, got: %v", err)
	}
}

// TestCheckSandboxBoundaryCommitsAllowedHeadAdvances: the
// commits-allowed mode (review, via BoundaryAllowsCommits) passes an
// empty entryHEAD, which skips the HEAD comparison. An agent that
// committed an in-place fix during review must NOT trip the gate.
func TestCheckSandboxBoundaryCommitsAllowedHeadAdvances(t *testing.T) {
	repo := gittest.Init(t)
	gittest.WriteAndCommit(t, repo, "README.md", "seed\n", "seed")
	gittest.WriteAndCommit(t, repo, "server.go", "fix\n", "review: add ReadHeaderTimeout")

	// Empty entryHEAD is how a BoundaryAllowsCommits stage records its
	// snapshot — no HEAD to compare against.
	if err := checkSandboxBoundary(repo, "", "review"); err != nil {
		t.Fatalf("expected committed in-place fix to pass in commits-allowed mode, got: %v", err)
	}
}

// TestCheckSandboxBoundaryCommitsAllowedDirtyFails: relaxing the HEAD
// leg does not relax the dirty-tracked leg. A half-fix left
// uncommitted still refuses, and the error carries the
// commit-or-discard wording rather than the strict don't-touch advice.
func TestCheckSandboxBoundaryCommitsAllowedDirtyFails(t *testing.T) {
	repo := gittest.Init(t)
	gittest.WriteAndCommit(t, repo, "README.md", "seed\n", "seed")

	if err := os.WriteFile(filepath.Join(repo, "README.md"), []byte("half-applied fix\n"), 0o644); err != nil {
		t.Fatalf("rewrite README: %v", err)
	}

	err := checkSandboxBoundary(repo, "", "review")
	if err == nil {
		t.Fatalf("expected dirty-tracked check to fail even in commits-allowed mode")
	}
	if !strings.Contains(err.Error(), "commit each in-place fix or discard") {
		t.Fatalf("error should carry commit-or-discard wording, got: %v", err)
	}
	if !strings.Contains(err.Error(), "review") {
		t.Fatalf("error should name the refusing stage, got: %v", err)
	}
	if !strings.Contains(err.Error(), "README.md") {
		t.Fatalf("error should name the offending path, got: %v", err)
	}
}

// TestSDLCDesignSandboxBoundaryRefusesCommit: end-to-end coverage for
// the design exit check. A fake claude that commits inside the
// sandbox during design must (a) keep the bureaucracy-side canvas
// commit (so the operator's design work isn't lost) but (b) exit
// non-zero so the cascade halts — same shape as the no-op session
// gate's cascade-blocking behaviour.
func TestSDLCDesignSandboxBoundaryRefusesCommit(t *testing.T) {
	root := newTestBureaucracy(t)
	markBureaucracy(t, root)
	seedSdlcOneShotProject(t, root, "tele")
	t.Setenv("MOE_HOME", root)
	t.Setenv("NO_COLOR", "1")
	stubEditor(t)
	suppressNextStagePrompt(t)

	// Fake claude writes to the design canvas (so the canvas-untouched
	// gate doesn't fire first) AND drops a tracked-file commit in the
	// sandbox clone (parsed from the prompt). Either failure mode (HEAD
	// advance OR dirty tree) is enough to trip the boundary check; this
	// picks HEAD advance because it's the spike-as-handoff path the
	// design closed off. Cwd is the bureaucracy session worktree under
	// the cwd-inversion shape, so the sandbox path has to come from the
	// prompt — same pattern the existing fake-claude scripts use for
	// the canvas path.
	agenttest.FakeOnPath(t, "claude", `#!/bin/sh
prompt=
next=0
for a in "$@"; do
  if [ "$next" = "1" ]; then prompt=$a; next=0; fi
  case "$a" in --append-system-prompt) next=1 ;; esac
done
canvas=$(printf '%s' "$prompt" | awk '/Your canvas for this document is the single file:/ {getline; gsub(/^ +| +$/, ""); print; exit}')
sandbox=$(printf '%s' "$prompt" | awk '/exposed .*as an additional/ {getline; getline; gsub(/^ +| +$/, ""); print; exit}')
if [ -n "$canvas" ]; then printf 'design canvas content\n' >> "$canvas"; fi
if [ -n "$sandbox" ]; then
  (cd "$sandbox" && printf 'spike code\n' > spike.txt && git add spike.txt && git commit -m 'spike during design') >/dev/null 2>&1
fi
exit 0
`)

	var out, errb bytes.Buffer
	if code := runNew("sdlc", []string{"--seed", "tele/boundary"},
		&out, &errb); code != 0 {
		t.Fatalf("runNew exit=%d stderr=%q", code, errb.String())
	}

	out.Reset()
	errb.Reset()
	code := openSdlcDesign("tele", "boundary", true, "", &out, &errb)
	if code == 0 {
		t.Fatalf("expected non-zero exit when agent commits to sandbox; stderr=%q stdout=%q", errb.String(), out.String())
	}
	if !strings.Contains(errb.String(), "HEAD advanced") {
		t.Errorf("expected stderr to name the boundary violation, got: %q", errb.String())
	}
	if strings.Contains(out.String(), "design complete") {
		t.Errorf("boundary refusal must not print a completion footer: %q", out.String())
	}

	// The bureaucracy-side canvas commit must still have landed —
	// losing the agent's design work on top of the spike would be a
	// double-punishment recovery path.
	canvasPath := filepath.Join(root, run.ContentPath("tele", "boundary", "design"))
	body, err := os.ReadFile(canvasPath)
	if err != nil {
		t.Fatalf("design canvas missing after boundary refusal: %v", err)
	}
	if !strings.Contains(string(body), "design canvas content") {
		t.Errorf("canvas should preserve agent's design work even after boundary refusal: %q", body)
	}
}

func TestSDLCStageSandboxBoundaryWithSubmodule(t *testing.T) {
	for _, stage := range []string{"design", "review"} {
		for _, change := range []string{"scratch", "tracked"} {
			t.Run(stage+"/"+change, func(t *testing.T) {
				f := newPushFixtureWithRealSynthesis(t)
				addBoundaryTestSubmodule(t, f.clonePath)
				t.Setenv("MOE_FORCE_AGENT", "claude")
				t.Setenv("MOE_TEST_BOUNDARY_CHANGE", change)
				agenttest.FakeOnPath(t, "claude", `#!/bin/sh
set -eu
prompt=
next=0
for arg in "$@"; do
  if [ "$next" = 1 ]; then prompt=$arg; next=0; fi
  case "$arg" in --append-system-prompt) next=1 ;; esac
done
canvas=$(printf '%s' "$prompt" | awk '/Your canvas for this document is the single file:/ {getline; gsub(/^ +| +$/, ""); print; exit}')
tree=$(printf '%s' "$prompt" | awk '/exposed .*as an additional/ {getline; getline; gsub(/^ +| +$/, ""); print; exit}')
test -f "$tree/lib/tracked.txt"
cat > "$canvas" <<'EOF'
# Boundary probe

## Gate

`+"```json"+`
{"status":"ready"}
`+"```"+`

## Findings

Observed dependency source.

## Followups filed

None.
EOF
printf 'scratch\n' > "$tree/lib/scratch.txt"
if [ "$MOE_TEST_BOUNDARY_CHANGE" = tracked ]; then
  printf 'modified\n' > "$tree/lib/tracked.txt"
fi
`)
				out, errs, code := f.runInRoot("--no-cooldown", "sdlc", stage, "--once", "tele/fix-it")
				if change == "scratch" && code != 0 ||
					change == "tracked" && (code != 1 || !strings.Contains(errs, stage+": sandbox has uncommitted tracked-file changes") ||
						!strings.Contains(errs, " M lib")) {
					t.Fatalf("%s %s = %d\n%s%s", stage, change, code, out, errs)
				}
				path := run.ContentPath(f.projectID, f.runID, stage)
				if got := gittest.Output(t, f.root, "show", "HEAD:"+path); !strings.Contains(got, "Observed dependency source.") {
					t.Fatalf("committed %s canvas = %q", stage, got)
				}
			})
		}
	}
}

// TestSDLCBuildWrongProjectSaysRunNotFound: on `sdlc build` with a typo,
// the operator must see "run not found" and not "design canvas
// missing" — the latter sends them off to run a design stage that's
// also going to fail. The pre-flight beats requireDesignCanvas to the
// punch.
func TestSDLCBuildWrongProjectSaysRunNotFound(t *testing.T) {
	root := newTestBureaucracy(t)
	markBureaucracy(t, root)
	trailerstest.SeedProject(t, root, "tele")
	t.Setenv("MOE_HOME", root)
	t.Setenv("NO_COLOR", "1")

	var out, errb bytes.Buffer
	code := Run([]string{"sdlc", "build", "wrongproj/ghost"}, &out, &errb)
	if code == 0 {
		t.Fatalf("expected non-zero on wrong-project typo, stdout=%q", out.String())
	}
	msg := errb.String()
	if !strings.Contains(msg, "run not found") {
		t.Fatalf("expected run-not-found error, got: %q", msg)
	}
	if strings.Contains(msg, "design canvas missing") {
		t.Fatalf("typo should not surface as design-canvas-missing, got: %q", msg)
	}
}

// TestRequireBuildCanvasesGatesReview pins review's prerequisite: both
// declared build canvases must exist and be non-empty. One without the
// other is the split ownership build exists to end, so a code.md alone
// still refuses, and the refusal points at `moe sdlc build`.
func TestRequireBuildCanvasesGatesReview(t *testing.T) {
	root := newTestBureaucracy(t)
	markBureaucracy(t, root)
	trailerstest.SeedProject(t, root, "tele")
	t.Setenv("MOE_HOME", root)
	t.Setenv("NO_COLOR", "1")

	if _, err := run.New(root, "tele",
		run.Options{
			ID:       "swap-order",
			Workflow: "sdlc",
			SeedDocs: map[string]string{"design": "# Design\n\nstub\n"},
		}); err != nil {
		t.Fatalf("run.New: %v", err)
	}
	runID := findFirstRunID(t, root, "tele")
	t.Chdir(root)

	if err := requireBuildCanvases("tele", runID); err == nil {
		t.Fatal("review must refuse without build canvases")
	} else if !strings.Contains(err.Error(), "moe sdlc build tele/"+runID) {
		t.Fatalf("error should point at `moe sdlc build`, got: %v", err)
	}

	gittest.WriteAndCommit(t, root, run.ContentFilePath("tele", runID, "build", "code.md"),
		"# Code\n\nThe diff.\n\n## Test plan\n\n- run the suite\n", "work: update build")
	if err := requireBuildCanvases("tele", runID); err == nil || !strings.Contains(err.Error(), "test.md") {
		t.Fatalf("review must refuse with test.md missing, got: %v", err)
	}

	gittest.WriteAndCommit(t, root, run.ContentFilePath("tele", runID, "build", "test.md"),
		"# Test\n\n## What was verified\n\nran it\n", "work: update build")
	if err := requireBuildCanvases("tele", runID); err != nil {
		t.Fatalf("review should pass with both build canvases written, got: %v", err)
	}
}

// TestSdlcRegistersReviewStage: review sits between build and push in
// the sdlc workflow ladder — it is the last judgment before the ship
// gate — with a registered runnable command. The prereq edges are
// asserted directly so a reordering of RegisterStage lands here first.
func TestSdlcRegistersReviewStage(t *testing.T) {
	wf, err := lookupWorkflow("sdlc")
	if err != nil {
		t.Fatal(err)
	}
	stages := wf.Stages()
	want := []string{"design", "build", "review", "push"}
	if len(stages) != len(want) {
		t.Fatalf("stages = %v, want %v", stages, want)
	}
	for i, s := range stages {
		if s != want[i] {
			t.Fatalf("stages[%d] = %q, want %q", i, s, want[i])
		}
	}
	g, err := lookupGroup("sdlc")
	if err != nil {
		t.Fatal(err)
	}
	if g.Lookup("build") == nil {
		t.Fatal("sdlc group has no build command")
	}
	if g.Lookup("review") == nil {
		t.Fatal("sdlc group has no review command")
	}
	// Stages() order alone would survive a mis-registered prereq edge
	// (the topo sort has freedom when the DAG is under-constrained);
	// pin the edges themselves.
	for _, tc := range []struct{ stage, prereq string }{
		{"build", "design"},
		{"review", "build"},
		{"push", "review"},
	} {
		prereqs := wf.Prereqs(tc.stage)
		if len(prereqs) != 1 || prereqs[0] != tc.prereq {
			t.Fatalf("Prereqs(%q) = %v, want [%s]", tc.stage, prereqs, tc.prereq)
		}
	}
}

// TestSdlcHelpListsStagesInLadderOrder: the `moe sdlc` usage listing and
// the top-level `moe help` summary both print subcommands in
// registration order, so a ladder reorder that misses the Register
// calls leaves the operator-facing help contradicting docs/reference.md
// and the cascade's own "design, build, review, push" error text.
// Pin the stage verbs' relative order in the rendered summary.
func TestSdlcHelpListsStagesInLadderOrder(t *testing.T) {
	g, err := lookupGroup("sdlc")
	if err != nil {
		t.Fatal(err)
	}
	summary := g.Command().Summary
	last := -1
	for _, stage := range []string{"design", "build", "review", "push"} {
		at := strings.Index(summary, stage)
		if at < 0 {
			t.Fatalf("sdlc summary %q does not list %q", summary, stage)
		}
		if at < last {
			t.Fatalf("sdlc summary %q lists %q out of ladder order", summary, stage)
		}
		last = at
	}
}
