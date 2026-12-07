package cli

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/modulecollective/moe/internal/docket"
	"github.com/modulecollective/moe/internal/git/gittest"
	"github.com/modulecollective/moe/internal/run"
	"github.com/modulecollective/moe/internal/runopen"
	"github.com/modulecollective/moe/internal/trailers"
)

// atTime runs fn with git's author and committer clocks pinned, so a fixture
// can order a design turn against a prerequisite's settlement at second
// resolution without sleeping.
func atTime(t *testing.T, when time.Time, fn func()) {
	t.Helper()
	stamp := when.Format(time.RFC3339)
	for _, k := range []string{"GIT_AUTHOR_DATE", "GIT_COMMITTER_DATE"} {
		if err := os.Setenv(k, stamp); err != nil {
			t.Fatal(err)
		}
	}
	defer func() {
		os.Unsetenv("GIT_AUTHOR_DATE")
		os.Unsetenv("GIT_COMMITTER_DATE")
	}()
	fn()
}

// blockedDesignGate is a design canvas whose gate is authored blocked;
// gateText is the gate section's prose.
func blockedDesignGate(gateText string) string {
	return "# Design\n\n## Gate\n\n```json\n{\"status\":\"blocked\"}\n```\n\n" + gateText + "\n\n## Problem\n\nSomething.\n"
}

// operatorSourceBlocked opens an operator-typed sdlc run (no SpawnedBy) in
// beta and lands one blocked design turn with the given gate prose.
func operatorSourceBlocked(t *testing.T, root, id, gateText string, when time.Time) {
	t.Helper()
	if _, err := runopen.Open(root, "beta", run.Options{
		ID: id, Workflow: "sdlc", SeedDocs: map[string]string{"design": "# Seed\n"},
	}); err != nil {
		t.Fatal(err)
	}
	commitDesignTurn(t, root, "beta", id, blockedDesignGate(gateText), when)
}

// commitDesignTurn commits a design work turn on projectID/id.
func commitDesignTurn(t *testing.T, root, projectID, id, canvas string, when time.Time) {
	t.Helper()
	path := filepath.Join(root, run.ContentPath(projectID, id, "design"))
	if err := os.WriteFile(path, []byte(canvas), 0o644); err != nil {
		t.Fatal(err)
	}
	msg := "x\n\n" + trailers.Block{
		Run: id, Project: projectID, Workflow: "sdlc", Document: "design", Kind: trailers.KindTurn,
	}.String()
	atTime(t, when, func() {
		if err := run.StageAndCommit(root, msg, path); err != nil {
			t.Fatal(err)
		}
	})
}

// fileIdea opens projectID/id as an idea filed by the run from (its open
// commit carries MoE-From-Run), as a turn's commitFilings does.
// fileRun opens projectID/id the way a turn files out-of-scope work: a
// parked sdlc run whose open commit names the filing run.
func fileRun(t *testing.T, root, projectID, id, from string) {
	t.Helper()
	opts := parkedRunOptions(id, "# "+id+"\n")
	opts.Trailers = trailers.Block{FromRun: from}
	if _, err := runopen.Open(root, projectID, opts); err != nil {
		t.Fatal(err)
	}
}

// fileIdea is the filing as it was before ideas became runs: an idea
// whose open commit names the filing run.
func fileIdea(t *testing.T, root, projectID, id, from string) {
	t.Helper()
	if _, err := runopen.Open(root, projectID, run.Options{
		ID: id, Workflow: "idea", SeedDocs: map[string]string{"idea": "# " + id + "\n"},
		Trailers: trailers.Block{FromRun: from},
	}); err != nil {
		t.Fatal(err)
	}
}

// promoteIdea records projectID/idea's promotion to projectID/dest, an
// in-progress sdlc run, the way the journal index reads it.
func promoteIdea(t *testing.T, root, projectID, idea, dest string, when time.Time) {
	t.Helper()
	seedOwner(t, root, projectID, dest, "sdlc")
	md, err := run.Load(root, projectID, idea)
	if err != nil {
		t.Fatal(err)
	}
	md.Status = run.StatusPromoted
	if err := run.Save(root, md); err != nil {
		t.Fatal(err)
	}
	msg := "promote " + idea + "\n\n" + trailers.Block{Run: idea, Project: projectID, Workflow: "idea", PromotedTo: projectID + "/" + dest}.String()
	atTime(t, when, func() {
		if err := run.StageAndCommit(root, msg, filepath.Join(run.Dir(projectID, idea), "run.json")); err != nil {
			t.Fatal(err)
		}
	})
}

// settleRun flips projectID/id to status in a commit naming the run.
func settleRun(t *testing.T, root, projectID, id, status string, when time.Time) {
	t.Helper()
	md, err := run.Load(root, projectID, id)
	if err != nil {
		t.Fatal(err)
	}
	md.Status = status
	if err := run.Save(root, md); err != nil {
		t.Fatal(err)
	}
	msg := "settle " + id + "\n\n" + trailers.Block{Run: id, Project: projectID, Workflow: md.Workflow}.String()
	atTime(t, when, func() {
		if err := run.StageAndCommit(root, msg, filepath.Join(run.Dir(projectID, id), "run.json")); err != nil {
			t.Fatal(err)
		}
	})
}

// seedOwner opens an in-progress run without touching its project.json.
func seedOwner(t *testing.T, root, projectID, id, workflow string) {
	t.Helper()
	doc := "design"
	if workflow == "idea" {
		doc = "idea"
	}
	if _, err := runopen.Open(root, projectID, run.Options{
		ID: id, Workflow: workflow, SeedDocs: map[string]string{doc: "# " + id + "\n"},
	}); err != nil {
		t.Fatal(err)
	}
}

func scanOf(t *testing.T, root string) *boardScan {
	t.Helper()
	sc, ok := newBoardScan(root)
	if !ok {
		t.Fatal("scan failed")
	}
	return sc
}

// TestPrerequisiteResumeNeedsTheGateToNameIt: the run opened the idea
// fix-metric, so it is a filing either way, but only a backticked token in
// the gate section admits. The slug elsewhere on the canvas, or bare, does not,
// and the exit says nothing will resume the run. A token hard-wrapped onto
// the next line of the gate section still matches.
func TestPrerequisiteResumeNeedsTheGateToNameIt(t *testing.T) {
	for _, tc := range []struct {
		name, gate string
		admit      bool
	}{
		{"named", "Waiting on `fix-metric`.", true},
		{"wrapped", "Waiting on the measurement work filed as\n`beta/fix-metric`, which must land first.", true},
		{"bare", "Waiting on fix-metric.", false},
		{"absent", "Waiting on the metric.", false},
		{"elsewhere", "Waiting on the metric.\n\n## Scope\n\nFiled `fix-metric`.", false},
		{"malformed blocked", "Waiting on `fix-metric`.", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root, _ := nextFixture(t)
			t0 := time.Now().Add(-3 * time.Hour)
			fileRun(t, root, "beta", "fix-metric", "beta/study")
			operatorSourceBlocked(t, root, "study", tc.gate, t0)
			md := mustLoad(t, root, "beta", "study")
			if tc.name == "malformed blocked" {
				path := run.ContentPath(md.Project, md.ID, "design")
				body := readPrintableCanvas(root, md, "design")
				body = strings.Replace(body, `{"status":"blocked"}`, `{"status":"blocked","status":null}`, 1)
				gittest.WriteAndCommit(t, root, path, body, "Write malformed prerequisite gate")
			}
			exit := filingExitLines(root, md, "design")
			resumes := strings.Contains(exit, "this run resumes when it settles")
			nothing := strings.Contains(exit, "nothing will resume this run on its own")
			wantNothing := !tc.admit && tc.name != "malformed blocked"
			if resumes != tc.admit || nothing != wantNothing {
				t.Fatalf("exit lines (admit=%v):\n%s", tc.admit, exit)
			}
			settleRun(t, root, "beta", "fix-metric", run.StatusClosed, t0.Add(time.Hour))
			docketRuns(t, root, "beta/study")
			hold := kickFloorHold(root, "beta/study", scanOf(t, root))
			if (hold == "") != tc.admit {
				t.Fatalf("hold = %q, want admit=%v", hold, tc.admit)
			}
		})
	}
}

// TestPrerequisiteSettledMeansLanded: pushed is not settled; merged,
// closed, an old idea closed unpromoted and a cross-project owner are. An
// old open idea is named as a record no run owns.
func TestPrerequisiteSettledMeansLanded(t *testing.T) {
	for _, tc := range []struct {
		name, owner, workflow, status string
		admit                         bool
	}{
		{"pushed", "beta/fix", "sdlc", run.StatusPushed, false},
		{"merged", "beta/fix", "sdlc", run.StatusMerged, true},
		{"closed", "beta/fix", "sdlc", run.StatusClosed, true},
		{"idea closed unpromoted", "beta/fix", "idea", run.StatusClosed, true},
		{"idea still open", "beta/fix", "idea", run.StatusInProgress, false},
		{"cross-project", "moe/fix", "sdlc", run.StatusMerged, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root, _ := nextFixture(t)
			t0 := time.Now().Add(-3 * time.Hour)
			proj, id, _ := strings.Cut(tc.owner, "/")
			seedOwner(t, root, proj, id, tc.workflow)
			operatorSourceBlocked(t, root, "study", "Waiting on `"+tc.owner+"`.", t0)
			// A live run the gate names, though this run never opened it,
			// is a filing: the exit says where it is and how to docket it.
			exit := filingExitLines(root, mustLoad(t, root, "beta", "study"), "design")
			filed := "filed: " + tc.owner + " (sdlc run, in_progress"
			if tc.workflow == "idea" {
				filed = "filed: " + tc.owner + " (idea record; no run owns it)"
			}
			for _, want := range []string{filed, "moe docket add " + tc.owner + " && moe docket add beta/study", "this run resumes when it settles, once this run is on the docket"} {
				if !strings.Contains(exit, want) {
					t.Fatalf("exit lines missing %q:\n%s", want, exit)
				}
			}
			if tc.status != run.StatusInProgress {
				settleRun(t, root, proj, id, tc.status, t0.Add(time.Hour))
			}
			docketRuns(t, root, "beta/study")
			hold := kickFloorHold(root, "beta/study", scanOf(t, root))
			if (hold == "") != tc.admit {
				t.Fatalf("hold = %q, want admit=%v", hold, tc.admit)
			}
		})
	}
}

// TestFilingExitLines: a not-ready park names where each unsettled filing
// went and the command that starts it now.
// A filing the docket already carries prints as filed; one it does not
// prints the one command that puts it ahead of the blocked run.
func TestFilingExitLines(t *testing.T) {
	root, _ := nextFixture(t)
	for _, id := range []string{"docketed-fix", "judgment"} {
		fileRun(t, root, "beta", id, "beta/study")
	}
	gittest.WriteAndCommit(t, root, docket.FileName, "beta/docketed-fix\n", "docket the fix")
	operatorSourceBlocked(t, root, "study", "Waiting on `docketed-fix`.", time.Now().Add(-time.Hour))
	md := mustLoad(t, root, "beta", "study")
	// The run is not on the docket: --before would be refused, and nothing
	// resumes it until it is an entry.
	got := stageNotReadyMessage(root, "sdlc", md, "design", []string{"gate not satisfied"})
	for _, want := range []string{
		"filed: beta/docketed-fix (sdlc run, in_progress, at design)\n  this run resumes when it settles, once this run is on the docket\n",
		"filed: beta/judgment (sdlc run, in_progress, at design)\n  docket it, then this run: moe docket add beta/judgment && moe docket add beta/study\n",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("missing %q in:\n%s", want, got)
		}
	}
	gittest.WriteAndCommit(t, root, docket.FileName, "beta/docketed-fix\nbeta/study\n", "docket the run")
	got = stageNotReadyMessage(root, "sdlc", md, "design", []string{"gate not satisfied"})
	for _, want := range []string{
		"next: moe sdlc design beta/study",
		"filed: beta/docketed-fix (sdlc run, in_progress, at design)\n  this run resumes when it settles\n",
		"filed: beta/judgment (sdlc run, in_progress, at design)\n  docket it ahead of this run: moe docket add beta/judgment --before beta/study\n",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("missing %q in:\n%s", want, got)
		}
	}
	if strings.Contains(got, "nothing will resume") || strings.Contains(got, "add beta/docketed-fix") {
		t.Errorf("a named, docketed filing printed a nothing-resumes or docket line:\n%s", got)
	}
}

// TestResumedDesignKickoffCarriesTheSettledFiling drives a real headless
// design turn through a fake claude: a due run's kickoff argv carries the
// line naming what settled; an ordinary headless turn's does not.
func TestResumedDesignKickoffCarriesTheSettledFiling(t *testing.T) {
	root, md, _ := designFixture(t, "# Seed\n")
	argv := filepath.Join(t.TempDir(), "argv")
	t.Setenv("MOE_TEST_ARGV", argv)
	fakeClaudeOnPath(t, `#!/bin/sh
set -eu
printf '%s\n' "$@" > "$MOE_TEST_ARGV"
prompt=
next=0
for a in "$@"; do
 if [ "$next" = 1 ]; then prompt=$a; next=0; fi
 case "$a" in --append-system-prompt) next=1 ;; esac
done
canvas=$(printf '%s' "$prompt" | awk '/Your canvas for this document is the single file:/ {getline; gsub(/^ +| +$/, ""); print; exit}')
printf '\nRe-checked; still waiting.\n' >> "$canvas"
`)
	t0 := time.Now().Add(-3 * time.Hour)
	seedOwner(t, root, "tele", "fix", "sdlc")
	commitDesignTurn(t, root, "tele", md.ID, blockedDesignGate("Waiting on `fix`."), t0)

	var out bytes.Buffer
	if code := openSdlcStage("design", "tele", md.ID, true, &out, &out); code != 0 {
		t.Fatalf("unsettled turn exit %d: %s", code, &out)
	}
	if b, _ := os.ReadFile(argv); strings.Contains(string(b), "since your last turn") {
		t.Fatalf("an unsettled run's kickoff claimed a resume:\n%s", b)
	}

	// The turn above is the new work turn; settle after it.
	settleRun(t, root, "tele", "fix", run.StatusMerged, time.Now().Add(time.Hour))
	if code := openSdlcStage("design", "tele", md.ID, true, &out, &out); code != 0 {
		t.Fatalf("resumed turn exit %d: %s", code, &out)
	}
	b, err := os.ReadFile(argv)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"Your gate names `tele/fix`, which merged since your last turn.",
		"Ready requires the evidence named on the gate.",
		"Keep it blocked with a reason if evidence is missing.",
	} {
		if !strings.Contains(string(b), want) {
			t.Fatalf("resumed kickoff argv missing %q:\n%s", want, b)
		}
	}
}

// TestPrerequisiteResumesOnAnOpenedIdeasPromotedRun: a gate blocked on
// the slug of an idea the run opened becomes due when the idea's
// promoted run merges, and not before; the exit names the idea and the
// run it became. A gate naming a live run the source did not open is
// covered by TestPrerequisiteSettledMeansLanded.
func TestPrerequisiteResumesOnAnOpenedIdeasPromotedRun(t *testing.T) {
	root, _ := nextFixture(t)
	t0 := time.Now().Add(-3 * time.Hour)
	fileIdea(t, root, "beta", "fix-metric", "beta/study")
	operatorSourceBlocked(t, root, "study", "Waiting on `fix-metric`.", t0)
	promoteIdea(t, root, "beta", "fix-metric", "fix-metric-2026-12-07", t0.Add(30*time.Minute))
	docketRuns(t, root, "beta/study")

	md := mustLoad(t, root, "beta", "study")
	exit := filingExitLines(root, md, "design")
	for _, want := range []string{
		"filed: beta/fix-metric (sdlc run, in_progress",
		"  now: beta/fix-metric-2026-12-07\n",
		"  this run resumes when it settles\n",
	} {
		if !strings.Contains(exit, want) {
			t.Errorf("exit lines missing %q:\n%s", want, exit)
		}
	}
	if hold := kickFloorHold(root, "beta/study", scanOf(t, root)); hold == "" {
		t.Fatal("an unsettled promoted run admitted the source")
	}
	settleRun(t, root, "beta", "fix-metric-2026-12-07", run.StatusMerged, t0.Add(time.Hour))
	if hold := kickFloorHold(root, "beta/study", scanOf(t, root)); hold != "" {
		t.Fatalf("hold = %q after the promoted run merged, want admit", hold)
	}
}
