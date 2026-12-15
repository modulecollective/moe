package cli

import (
	"bytes"
	"fmt"
	"io"
	"strings"
	"testing"

	"github.com/modulecollective/moe/internal/git"
	"github.com/modulecollective/moe/internal/git/gittest"
	"github.com/modulecollective/moe/internal/run"
)

// closeGatedCodeCanvas is what build writes to code.md when it concludes the
// run itself is moot: real reasoning, then a close nomination in the
// gate the canvas grammar already carries.
const closeGatedCodeCanvas = `# Code

## What I checked

The retry reset the design asks for already landed in foo.go:42 — the
counter is cleared on every exit path. The smallest correct diff is no
diff.

## Gate

` + "```json" + `
{"status":"close"}
` + "```" + `
`

const closeGatedReviewCanvas = `# Review

## Findings

Nothing to review — the run's premise doesn't survive the code.

## Gate

` + "```json" + `
{"status":"close"}
` + "```" + `
`

// stubSdlcStageWritingCanvas swaps openSdlcStage for a recorder that
// writes body to stage's canvas when that stage dispatches — the stand-in
// for a headless turn concluding and committing. Unlike stubOpenSdlcStage
// it leaves checkCascadeStageGate alone, so a cascade that walks past the
// close nomination would hit the real gates and be visible.
func stubSdlcStageWritingCanvas(t *testing.T, root string, md *run.Metadata, stage, body string) *[]string {
	t.Helper()
	var dispatched []string
	prev := openSdlcStage
	openSdlcStage = func(s, _, _ string, _ bool, _, _ io.Writer) int {
		dispatched = append(dispatched, s)
		if s == stage {
			if stage == "build" {
				writeBuildCanvas(t, root, md, "code.md", body)
			} else {
				writeStageCanvas(t, root, md, stage, body)
			}
		}
		return 0
	}
	t.Cleanup(func() { openSdlcStage = prev })
	return &dispatched
}

func seedNominatedCloseFixture(t *testing.T, stage, body string) (string, *run.Metadata) {
	t.Helper()
	root := seedCloseFixture(t, "tele", "already-done", "sdlc", run.StatusInProgress)
	t.Setenv("MOE_HOME", root)
	t.Setenv("NO_COLOR", "1")
	md := loadRun(t, root, "tele", "already-done")
	rel := run.ContentPath(md.Project, md.ID, stage)
	if stage == "build" {
		rel = run.ContentFilePath(md.Project, md.ID, stage, "code.md")
	}
	gittest.WriteAndCommit(t, root, rel, body, "work: "+stage+" canvas nominating close")
	return root, md
}

// closeNominatingStages are the stages whose canvas may nominate a close
// once dispatched, with the canvas each writes.
var closeNominatingStages = []struct{ stage, canvas string }{
	{"build", closeGatedCodeCanvas},
	{"review", closeGatedReviewCanvas},
}

func TestCascadeHonorsCloseNomination(t *testing.T) {
	for _, tc := range closeNominatingStages {
		t.Run(tc.stage, func(t *testing.T) {
			root, md := seedNominatedCloseFixture(t, tc.stage, tc.canvas)
			dispatched := stubSdlcStageWritingCanvas(t, root, md, tc.stage, tc.canvas)
			pushCaptured := stubPushFromCascade(t, 0, nil)

			var stdout, stderr bytes.Buffer
			res, code := cascadeFromGate(tc.stage, "", false, md, &stdout, &stderr)
			if code != 0 {
				t.Fatalf("cascade exit=%d, want 0; stderr=%q", code, stderr.String())
			}
			if got := strings.Join(*dispatched, ","); got != tc.stage || len(*pushCaptured) != 0 {
				t.Fatalf("dispatched %q, push calls %v; want just %s", got, *pushCaptured, tc.stage)
			}
			if !res.shipped || len(res.ran) != 2 || res.ran[0].stage != tc.stage ||
				res.ran[1].stage != "close" || res.ran[1].code != 0 {
				t.Fatalf("cascade result = %+v, want %s followed by a terminal close", res, tc.stage)
			}
			assertCloseRecorded(t, root, md.Project, md.ID, md.Workflow)
		})
	}
}

func TestNominatedCloseUnknownCommitOutcome(t *testing.T) {
	md := stageMetadata("tele", "fix-it", "sdlc")
	var stderr bytes.Buffer
	step := nominatedCloseFailure(md, fmt.Errorf("Git reply lost: %w", git.ErrCommitOutcomeUnknown), &stderr)
	res := cascadeResult{ran: []cascadeStepResult{step}}
	summary := renderCascadeSummary("tele/fix-it", res)
	if step.code != 1 || step.outcome != "" || step.cleanup != nil ||
		!strings.Contains(stderr.String(), "tele/fix-it: Git reply lost: commit outcome requires reconciliation") ||
		summary != "cascade tele/fix-it: close needs reconciliation — stopped" ||
		strings.Contains(stderr.String(), "left open") || strings.Contains(stderr.String(), "is closed") {
		t.Fatalf("unknown outcome: %+v\n%s\n%s", step, summary, &stderr)
	}
	t.Logf("%s\n%s", strings.TrimSpace(stderr.String()), summary)
}

// TestPromptNextStageHonorsCloseNomination covers the interactive tail
// and checks that it names reopen as the takeback. A closing review is
// neither kicked back to build nor offered push.
func TestPromptNextStageHonorsCloseNomination(t *testing.T) {
	for _, tc := range closeNominatingStages {
		t.Run(tc.stage, func(t *testing.T) {
			root, md := seedNominatedCloseFixture(t, tc.stage, tc.canvas)
			calls := stubOpenSdlcStage(t, nil)
			pushes := stubPushFromCascade(t, 0, nil)

			var stdout, stderr bytes.Buffer
			if code := promptNextStageOverride(root, md, tc.stage, "", false, &stdout, &stderr); code != 0 {
				t.Fatalf("exit=%d, want 0; stderr=%q", code, stderr.String())
			}
			out := stdout.String()
			if !strings.Contains(out, "closed sdlc tele/already-done") ||
				!strings.Contains(out, "moe sdlc reopen tele/already-done") ||
				strings.Contains(out, "next: ") || len(*calls) != 0 || len(*pushes) != 0 {
				t.Fatalf("unexpected nominated close: out=%q stages=%v pushes=%d", out, *calls, len(*pushes))
			}
			assertCloseRecorded(t, root, md.Project, md.ID, md.Workflow)
			t.Log(strings.TrimSpace(out))
		})
	}
}

// A push-gate recovery override re-offers its requested stage.
func TestPromptNextStageCloseNominationSkippedOnOverride(t *testing.T) {
	root, md := seedNominatedCloseFixture(t, "build", closeGatedCodeCanvas)

	var stdout, stderr bytes.Buffer
	if code := promptNextStageOverride(root, md, "build", "push", true, &stdout, &stderr); code != 0 {
		t.Fatalf("exit=%d, want 0; stderr=%q", code, stderr.String())
	}
	if strings.Contains(stdout.String(), "nominated close") || loadRun(t, root, md.Project, md.ID).Status != run.StatusInProgress {
		t.Fatalf("override acted on the nomination: %s\n%s", &stdout, &stderr)
	}
}

// TestCloseGateDoesNotMisfireThroughExistingReaders: the close value
// composes with every existing gate reader by construction — they all
// compare against a literal "ready" or "blocked". A close gate can
// therefore neither advance a run nor trigger a kickback turn.
func TestCloseGateDoesNotMisfireThroughExistingReaders(t *testing.T) {
	root := isolateCascadeMoeHome(t)
	md := &run.Metadata{ID: "already-done", Project: "tele", Workflow: "sdlc", Status: run.StatusInProgress}
	commitReviewCanvas(t, root, md, closeGatedReviewCanvas)
	writeBuildCanvas(t, root, md, "test.md", strings.Replace(closeGatedReviewCanvas, "# Review", "# Test", 1))

	var stderr bytes.Buffer
	if _, blocked := cascadeStageBlocked(md, "review", &stderr); blocked {
		t.Fatal("a close gate must not read as blocked — that would burn a kickback turn")
	}
	if ok, err := reviewStageGate(root, md); err != nil || ok {
		t.Fatalf("reviewStageGate = (%v, %v), want (false, nil) — a close gate must not advance", ok, err)
	}
	if ok, err := testFileStamped(root, md); err != nil || ok {
		t.Fatalf("testFileStamped = (%v, %v), want (false, nil) — a close gate must not advance", ok, err)
	}
	if ok, err := testGateShipNone(root, md); ok || err != nil {
		t.Fatalf("testGateShipNone = (%v, %v), want (false, nil) for a close gate", ok, err)
	}
}

// TestStageNominatedCloseScope pins the reader's edges: sdlc only, and
// every absent or unreadable signal reads as no nomination — this is
// permission to do something terminal.
func TestStageNominatedCloseScope(t *testing.T) {
	root := isolateCascadeMoeHome(t)
	sdlcMD := &run.Metadata{ID: "already-done", Project: "tele", Workflow: "sdlc", Status: run.StatusInProgress}
	chatMD := &run.Metadata{ID: "groom-2026-05-17", Project: "moe", Workflow: "chat", Status: run.StatusInProgress}
	writeBuildCanvas(t, root, sdlcMD, "code.md", closeGatedCodeCanvas)
	writeStageCanvas(t, root, chatMD, "chat", closeGatedCodeCanvas)
	writeStageCanvas(t, root, sdlcMD, "design", readyReviewCanvas)
	writeStageCanvas(t, root, sdlcMD, "review", "# Review\n\n## Gate\n\n```json\n{\"status\":\n```\n")

	cases := []struct {
		name  string
		md    *run.Metadata
		stage string
		want  bool
	}{
		{"sdlc close gate", sdlcMD, "build", true},
		{"non-sdlc is out of scope", chatMD, "chat", false},
		{"ready gate", sdlcMD, "design", false},
		{"unparseable gate", sdlcMD, "review", false},
		{"missing canvas", &run.Metadata{ID: "unstarted", Project: sdlcMD.Project, Workflow: sdlcMD.Workflow}, "review", false},
		{"no just-finished stage", sdlcMD, "", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := stageNominatedClose(root, tc.md, tc.stage); got != tc.want {
				t.Fatalf("stageNominatedClose(%q) = %v, want %v", tc.stage, got, tc.want)
			}
		})
	}
}

// TestReopenSeedDropsCloseNomination: reopen seeds the successor's
// design canvas from the prior run's, so a *design* stage that nominated
// the close would otherwise hand its successor a canvas that closes
// itself — and the operator's takeback would be a no-op. The reasoning
// survives into the seed; the gate does not.
func TestReopenSeedDropsCloseNomination(t *testing.T) {
	nominated := `# Design

## Problem

The retry reset this run asks for already landed in foo.go:42.

## Gate

` + "```json" + `
{"status":"close"}
` + "```" + `
`
	got := stripCloseGateSection(nominated)
	if strings.Contains(got, "## Gate") || strings.Contains(got, `"close"`) {
		t.Fatalf("close gate survived the seed:\n%s", got)
	}
	if !strings.Contains(got, "already landed in foo.go:42") {
		t.Fatalf("the reasoning must survive into the seed:\n%s", got)
	}
	if _, err := parseStageGate(got, "design", ""); err == nil {
		t.Fatal("the stripped seed must carry no gate at all")
	}

	// A gate section followed by more prose keeps the tail.
	got = stripCloseGateSection(nominated + "\n## Out of scope\n\nNothing.\n")
	if !strings.Contains(got, "## Out of scope") {
		t.Fatalf("prose after the gate section must survive:\n%s", got)
	}
	if strings.Contains(got, "## Gate") {
		t.Fatalf("gate section not removed:\n%s", got)
	}

	// Every other canvas is returned byte-for-byte.
	for name, body := range map[string]string{
		"ready gate":  readyReviewCanvas,
		"blocked":     blockedReviewCanvas,
		"no gate":     "# Design\n\n## Problem\n\nStill open.\n",
		"unparseable": "# Design\n\n## Gate\n\n```json\n{\"status\":\n```\n",
	} {
		if out := stripCloseGateSection(body); out != body {
			t.Fatalf("%s: canvas must pass through unchanged, got:\n%s", name, out)
		}
	}
}

// TestBuildCloseNominationReadsEachFileOnItsOwn: a close gate in either
// build file nominates the close, and the display concatenation never
// decides it — a test.md whose first fence is ready must not hide a
// close in code.md, and a quoted close inside one file's evidence body
// (second Gate heading) must not count.
func TestBuildCloseNominationReadsEachFileOnItsOwn(t *testing.T) {
	root := isolateCascadeMoeHome(t)
	md := &run.Metadata{ID: "already-done", Project: "tele", Workflow: "sdlc", Status: run.StatusInProgress}
	writeBuildCanvas(t, root, md, "code.md", closeGatedCodeCanvas)
	writeBuildCanvas(t, root, md, "test.md", stampedBuildCanvas)
	if !stageNominatedClose(root, md, "build") {
		t.Fatal("a close in code.md must nominate")
	}
	quoted := stampedBuildCanvas + "\n## Gate\n\n```json\n{\"status\":\"close\"}\n```\n"
	writeBuildCanvas(t, root, md, "code.md", quoted)
	if stageNominatedClose(root, md, "build") {
		t.Fatal("a quoted second Gate section must not nominate")
	}
	writeBuildCanvas(t, root, md, "test.md", strings.Replace(closeGatedCodeCanvas, "# Code", "# Test", 1))
	if !stageNominatedClose(root, md, "build") {
		t.Fatal("a close in test.md must nominate too")
	}
}
