package cli

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/modulecollective/moe/internal/agentdefault"
	"github.com/modulecollective/moe/internal/git/gittest"
	"github.com/modulecollective/moe/internal/project"
	"github.com/modulecollective/moe/internal/run"
	"github.com/modulecollective/moe/internal/serve"
	"github.com/modulecollective/moe/internal/trailers/trailerstest"
)

func TestPRCIVerdict(t *testing.T) {
	pr := func(verdicts ...string) ownedPRChecks {
		p := ownedPRChecks{Run: "moe/r", PR: repairURL, State: "OPEN", Head: "sha"}
		for _, v := range verdicts {
			p.Checks = append(p.Checks, prCheck{Name: v, Verdict: v})
		}
		return p
	}
	type ciCase struct {
		name string
		p    ownedPRChecks
		want string
	}
	cases := []ciCase{
		{"failed beats pending", pr("IN_PROGRESS", "FAILURE"), serve.PRCIFailed},
		{"each failure", pr("SUCCESS", "TIMED_OUT"), serve.PRCIFailed},
		{"green", pr("SUCCESS", "SKIPPED"), ""},
		{"cancelled", pr("CANCELLED"), ""},
		{"stale", pr("STALE"), ""},
		{"unknown", pr("UNKNOWN", "SUCCESS"), ""},
		{"zero checks", pr(), ""},
		{"startup failure is not ours to decide", pr("STARTUP_FAILURE"), ""},
	}
	for _, v := range []string{"QUEUED", "IN_PROGRESS", "PENDING", "WAITING", "REQUESTED", "EXPECTED"} {
		cases = append(cases, ciCase{"pending " + v, pr("SUCCESS", v), serve.PRCIPending})
	}
	errored, merged, closed, headless := pr("FAILURE"), pr("FAILURE"), pr("IN_PROGRESS"), pr("FAILURE")
	errored.Error, merged.State, closed.State, headless.Head = "gh: boom", "MERGED", "CLOSED", ""
	cases = append(cases,
		ciCase{"fetch error", errored, ""},
		ciCase{"merged", merged, ""},
		ciCase{"closed", closed, ""},
		ciCase{"no head", headless, ""})
	for _, tc := range cases {
		if got := tc.p.ciVerdict(); got != tc.want {
			t.Errorf("%s: ciVerdict = %q, want %q", tc.name, got, tc.want)
		}
	}
}

// The verdict reads what gatherPRChecks makes of a real rollup: a check
// run that has not completed carries its status, a status context its
// state.
func TestPRCIVerdictFromPendingRollup(t *testing.T) {
	for _, row := range []map[string]string{
		{"__typename": "CheckRun", "name": "test", "status": "QUEUED", "conclusion": ""},
		{"__typename": "CheckRun", "name": "test", "status": "IN_PROGRESS", "conclusion": ""},
		{"__typename": "StatusContext", "context": "ci", "state": "EXPECTED"},
		{"__typename": "StatusContext", "context": "ci", "state": "PENDING"},
	} {
		prev := runGH
		runGH = func(args ...string) ([]byte, error) {
			return json.Marshal(map[string]any{"state": "OPEN", "url": repairURL, "headRefOid": "sha", "statusCheckRollup": []any{row}})
		}
		p := gatherPRChecks("moe/fix", repairURL)
		runGH = prev
		if got := p.ciVerdict(); got != serve.PRCIPending {
			t.Errorf("%v: ciVerdict = %q (%+v), want pending", row, got, p)
		}
	}
}

func decisionFor(t *testing.T, ds []serve.HeartbeatDecision, projectID string) serve.HeartbeatDecision {
	t.Helper()
	for _, d := range ds {
		if d.Project == projectID {
			return d
		}
	}
	t.Fatalf("no decision for %s in %+v", projectID, ds)
	return serve.HeartbeatDecision{}
}

// countGHMerges wraps the stubbed gh so a test can assert the clock never
// tried to merge.
func countGHMerges(t *testing.T) func() int {
	t.Helper()
	prev := runGH
	n := 0
	runGH = func(args ...string) ([]byte, error) {
		if len(args) > 1 && args[0] == "pr" && args[1] == "merge" {
			n++
		}
		return prev(args...)
	}
	t.Cleanup(func() { runGH = prev })
	return func() int { return n }
}

// A paused project — the case the feature was filed for — is polled for
// the board and nothing else: no sweep, no merge on a green PR.
func TestHeartbeatPublishesPRStatesForPausedProject(t *testing.T) {
	root, p := pushedRepairFixture(t)
	current := p
	stubPRChecks(t, &current)
	merges := countGHMerges(t)
	setMode(t, root, "moe", project.ModePaused)
	g := newHeartbeatGate(root)

	d := decisionFor(t, g.Due(io.Discard), "moe")
	if d.Sweep || d.Reason != "paused" {
		t.Fatalf("paused verdict = %+v", d)
	}
	want := []serve.PRState{{Run: "moe/fix-ci", PR: repairURL, CI: serve.PRCIFailed}}
	if !slices.Equal(d.PRStates, want) {
		t.Fatalf("PRStates = %+v, want %+v", d.PRStates, want)
	}

	current.Checks = []prCheck{{Name: "CI / test", Verdict: "SUCCESS"}}
	current.Mergeable = "MERGEABLE"
	for range 2 {
		d = decisionFor(t, g.Due(io.Discard), "moe")
		if d.Sweep || d.Reason != "paused" || len(d.PRStates) != 0 {
			t.Fatalf("green paused verdict = %+v", d)
		}
	}
	if n := merges(); n != 0 {
		t.Fatalf("paused project merged %d time(s)", n)
	}
}

// A quota hold returns before projectDue, but the board still sees the PR.
func TestHeartbeatPublishesPRStatesUnderQuotaHold(t *testing.T) {
	root, p := pushedRepairFixture(t)
	holdHeartbeatSurvey(t, root)
	current := p
	stubPRChecks(t, &current)
	fakeGh(t, nil)
	calls := ghCallLog(t)
	before := gittest.HeadSHA(t, root)
	g := newHeartbeatGate(root)
	want := []serve.PRState{{Run: "moe/fix-ci", PR: repairURL, CI: serve.PRCIFailed}}
	if d := assertSurveyHeld(t, g.Due(io.Discard), "moe"); !slices.Equal(d.PRStates, want) {
		t.Fatalf("held verdict = %+v, want failed CI state %+v", d, want)
	}
	current.Checks = []prCheck{{Name: "CI / test", Verdict: "IN_PROGRESS"}}
	want[0].CI = serve.PRCIPending
	if d := assertSurveyHeld(t, g.Due(io.Discard), "moe"); !slices.Equal(d.PRStates, want) {
		t.Fatalf("held verdict = %+v, want pending CI state %+v", d, want)
	}
	if gittest.HeadSHA(t, root) != before || len(g.prSeen) != 0 || len(calls()) != 0 {
		t.Fatal("held ticks wrote, acknowledged or reread an open PR")
	}
	// Lifting the hold changes nothing about the observation's shape.
	if _, err := agentdefault.Set(root, "codex", nil, time.Now); err != nil {
		t.Fatal(err)
	}
	if d := decisionFor(t, g.Due(io.Discard), "moe"); d.Held || !slices.Equal(d.PRStates, want) {
		t.Fatalf("unheld verdict = %+v, want %+v", d, want)
	}
}

// tickPRs is replaced each tick: a run that leaves the pushed set loses its
// state rather than wearing the last one forever.
func TestHeartbeatDropsPRStateWhenRunLeavesPushed(t *testing.T) {
	root, p := pushedRepairFixture(t)
	current := p
	stubPRChecks(t, &current)
	setMode(t, root, "moe", project.ModePaused)
	g := newHeartbeatGate(root)
	if d := decisionFor(t, g.Due(io.Discard), "moe"); len(d.PRStates) != 1 {
		t.Fatalf("first tick PRStates = %+v, want one", d.PRStates)
	}
	md, err := run.Load(root, "moe", "fix-ci")
	if err != nil {
		t.Fatal(err)
	}
	md.Status = run.StatusMerged
	if err := run.Save(root, md); err != nil {
		t.Fatal(err)
	}
	gittest.Run(t, root, "add", "-A")
	gittest.Run(t, root, "commit", "-m", "merged by hand")
	if d := decisionFor(t, g.Due(io.Discard), "moe"); len(d.PRStates) != 0 {
		t.Fatalf("PRStates after the run left pushed = %+v", d.PRStates)
	}
	if len(g.tickPRs) != 0 {
		t.Fatalf("tickPRs kept a stale entry: %+v", g.tickPRs)
	}
}

// seedServeSnapshot writes serve's status file as a live tick would.
func seedServeSnapshot(t *testing.T, root string, lastTick time.Time, prs ...serve.PRState) {
	t.Helper()
	snap := serve.ActivitySnapshot{Armed: true, LastTick: lastTick, NextTick: lastTick.Add(5 * time.Minute), PRs: prs, WrittenAt: lastTick}
	body, err := json.Marshal(snap)
	if err != nil {
		t.Fatal(err)
	}
	path := serve.ActivityPath(root)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, body, 0o600); err != nil {
		t.Fatal(err)
	}
}

func seedPushedPR(t *testing.T, root string) {
	t.Helper()
	trailerstest.SeedRun(t, root, "tele", "fix-it", "sdlc", run.StatusPushed)
	trailerstest.CommitTrailer(t, root, "push: fix-it",
		"MoE-Run: fix-it\nMoE-Project: tele\nMoE-PR: https://example.com/pr/42",
		time.Now().UTC().Add(-2*24*time.Hour))
}

func TestDashPushedRowShowsCIState(t *testing.T) {
	const url = "https://example.com/pr/42"
	for _, tc := range []struct {
		name  string
		age   time.Duration
		state serve.PRState
		want  string
	}{
		{"failed", time.Minute, serve.PRState{Run: "tele/fix-it", PR: url, CI: serve.PRCIFailed}, "sdlc:CI failed: #42"},
		{"pending", time.Minute, serve.PRState{Run: "tele/fix-it", PR: url, CI: serve.PRCIPending}, "sdlc:awaiting CI: #42"},
		{"other PR", time.Minute, serve.PRState{Run: "tele/fix-it", PR: "https://example.com/pr/41", CI: serve.PRCIFailed}, "sdlc:awaiting merge: #42"},
		{"stale", 11 * time.Minute, serve.PRState{Run: "tele/fix-it", PR: url, CI: serve.PRCIFailed}, "sdlc:awaiting merge: #42"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := newMoeHome(t)
			t.Setenv("NO_COLOR", "1")
			seedPushedPR(t, root)
			seedServeSnapshot(t, root, time.Now().Add(-tc.age), tc.state)

			list := runList(t)
			if len(listLines(list)) != 1 || !containsRunRow(list, "tele", "fix-it", tc.want) {
				t.Fatalf("run list: want %q, got:\n%s", tc.want, list)
			}
			board := boardText(t, root, DashFilter{})
			if !strings.Contains(board, tc.want) {
				t.Fatalf("board: want %q, got:\n%s", tc.want, board)
			}
			snap, err := GatherDashSnapshot(root, time.Now(), DashFilter{})
			if err != nil {
				t.Fatal(err)
			}
			wantStage := strings.TrimSuffix(strings.TrimPrefix(tc.want, "sdlc:"), ": #42")
			for _, r := range snap.Rows {
				if r.Run == "fix-it" && r.Stage != wantStage {
					t.Fatalf("Row.Stage = %q, want %q", r.Stage, wantStage)
				}
			}
		})
	}
}

// An unparsable status file costs the CI note, never the board.
func TestDashPushedRowSurvivesBadServeFile(t *testing.T) {
	root := newMoeHome(t)
	t.Setenv("NO_COLOR", "1")
	seedPushedPR(t, root)
	path := serve.ActivityPath(root)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("{truncated"), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := runList(t); !containsRunRow(got, "tele", "fix-it", "sdlc:awaiting merge: #42") {
		t.Fatalf("got:\n%s", got)
	}
}

func TestWebDashShowsCIFailed(t *testing.T) {
	root := newMoeHome(t)
	seedPushedPR(t, root)
	seedServeSnapshot(t, root, time.Now().Add(-time.Minute),
		serve.PRState{Run: "tele/fix-it", PR: "https://example.com/pr/42", CI: serve.PRCIFailed})
	s, err := serve.New(serveOptions(root, &bytes.Buffer{}))
	if err != nil {
		t.Fatal(err)
	}
	rr := httptest.NewRecorder()
	s.Handler().ServeHTTP(rr, httptest.NewRequest("GET", "/", nil))
	if rr.Code != 200 || !strings.Contains(rr.Body.String(), "CI failed: #42") {
		t.Fatalf("GET /: %d, want CI failed: #42 in:\n%s", rr.Code, rr.Body.String())
	}
}
