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
// beta and lands one blocked design turn with the given gate prose, plus a
// followups.md recording checked as its filings.
func operatorSourceBlocked(t *testing.T, root, id, gateText, checked string, when time.Time) {
	t.Helper()
	if _, err := runopen.Open(root, "beta", run.Options{
		ID: id, Workflow: "sdlc", SeedDocs: map[string]string{"design": "# Seed\n"},
	}); err != nil {
		t.Fatal(err)
	}
	commitDesignTurn(t, root, "beta", id, blockedDesignGate(gateText), checked, when)
}

// commitDesignTurn commits a design work turn on beta/id: the canvas and, when
// non-empty, followups.md.
func commitDesignTurn(t *testing.T, root, projectID, id, canvas, followups string, when time.Time) {
	t.Helper()
	paths := []string{filepath.Join(root, run.ContentPath(projectID, id, "design"))}
	if err := os.WriteFile(paths[0], []byte(canvas), 0o644); err != nil {
		t.Fatal(err)
	}
	if followups != "" {
		p := filepath.Join(root, run.FollowupsPath(projectID, id))
		if err := os.WriteFile(p, []byte(followups), 0o644); err != nil {
			t.Fatal(err)
		}
		paths = append(paths, p)
	}
	msg := "x\n\n" + trailers.Block{
		Run: id, Project: projectID, Workflow: "sdlc", Document: "design", Kind: trailers.KindTurn,
	}.String()
	atTime(t, when, func() {
		if err := run.StageAndCommit(root, msg, paths...); err != nil {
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

// promoteIdea promotes projectID/idea into an sdlc run and returns its id.
func promoteIdea(t *testing.T, root, projectID, idea string, when time.Time) string {
	t.Helper()
	t.Setenv("MOE_HOME", root)
	var out bytes.Buffer
	atTime(t, when, func() {
		if code := runNew("sdlc", []string{"--from-idea", projectID + "/" + idea, "--park"}, &out, &out); code != 0 {
			t.Fatalf("promote %s: %d %s", idea, code, &out)
		}
	})
	sc, ok := newBoardScan(root)
	if !ok {
		t.Fatal("scan failed")
	}
	to := sc.idx.PromotedTo[projectID+"/"+idea]
	if to == "" {
		t.Fatalf("no promotion recorded for %s: %s", idea, &out)
	}
	_, id, _ := strings.Cut(to, "/")
	return id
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

// TestPrerequisiteResumeNeedsTheGateToNameIt: only a backticked token in the
// gate section admits. The slug elsewhere on the canvas, or bare, does not,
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
	} {
		t.Run(tc.name, func(t *testing.T) {
			root, _ := nextFixture(t)
			t0 := time.Now().Add(-3 * time.Hour)
			seedOwner(t, root, "beta", "fix-metric", "sdlc")
			operatorSourceBlocked(t, root, "study", tc.gate, "- [x] `fix-metric` — Fix the metric\n", t0)
			md := mustLoad(t, root, "beta", "study")
			exit := filingExitLines(root, md, "design")
			resumes := strings.Contains(exit, "this run resumes when it settles")
			nothing := strings.Contains(exit, "nothing will resume this run on its own")
			if resumes != tc.admit || nothing == tc.admit {
				t.Fatalf("exit lines (admit=%v):\n%s", tc.admit, exit)
			}
			settleRun(t, root, "beta", "fix-metric", run.StatusMerged, t0.Add(time.Hour))
			docketRuns(t, root, "beta/study")
			hold := kickFloorHold(root, "beta/study", scanOf(t, root))
			if (hold == "") != tc.admit {
				t.Fatalf("hold = %q, want admit=%v", hold, tc.admit)
			}
		})
	}
}

// TestPrerequisiteSettledMeansLanded: pushed is not settled; merged,
// closed, an idea closed unpromoted and a cross-project owner are.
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
			line := "- [x] `fix` — Fix\n"
			if proj != "beta" {
				line = "- [x] `" + tc.owner + "` — Fix\n"
			}
			operatorSourceBlocked(t, root, "study", "Waiting on `"+tc.owner+"`.", line, t0)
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
		if _, err := runopen.Open(root, "beta", run.Options{
			ID: id, Workflow: "idea", SeedDocs: map[string]string{"idea": "# " + id + "\n"},
		}); err != nil {
			t.Fatal(err)
		}
	}
	gittest.WriteAndCommit(t, root, docket.FileName, "beta/docketed-fix\n", "docket the fix")
	operatorSourceBlocked(t, root, "study", "Waiting on `docketed-fix`.",
		"- [x] `docketed-fix` (sdlc) — Docketed\n- [x] `judgment` — Judgment\n", time.Now().Add(-time.Hour))
	md := mustLoad(t, root, "beta", "study")
	// The run is not on the docket: --before would be refused, and nothing
	// resumes it until it is an entry.
	got := stageNotReadyMessage(root, "sdlc", md, "design", []string{"gate not satisfied"})
	for _, want := range []string{
		"filed: beta/docketed-fix (idea)\n  this run resumes when it settles, once this run is on the docket\n",
		"filed: beta/judgment (idea)\n  docket it, then this run: moe docket add beta/judgment && moe docket add beta/study\n",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("missing %q in:\n%s", want, got)
		}
	}
	gittest.WriteAndCommit(t, root, docket.FileName, "beta/docketed-fix\nbeta/study\n", "docket the run")
	got = stageNotReadyMessage(root, "sdlc", md, "design", []string{"gate not satisfied"})
	for _, want := range []string{
		"next: moe sdlc design beta/study",
		"filed: beta/docketed-fix (idea)\n  this run resumes when it settles\n",
		"filed: beta/judgment (idea)\n  docket it ahead of this run: moe docket add beta/judgment --before beta/study\n",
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
	commitDesignTurn(t, root, "tele", md.ID, blockedDesignGate("Waiting on `fix`."), "- [x] `fix` — Fix\n", t0)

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
