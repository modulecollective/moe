package cli

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/modulecollective/moe/internal/git/gittest"
	"github.com/modulecollective/moe/internal/input"
	"github.com/modulecollective/moe/internal/overrides"
	"github.com/modulecollective/moe/internal/project"
	"github.com/modulecollective/moe/internal/run"
	"github.com/modulecollective/moe/internal/runcontrol"
	"github.com/modulecollective/moe/internal/runowner"
	"github.com/modulecollective/moe/internal/sandbox"
	"github.com/modulecollective/moe/internal/session"
	"github.com/modulecollective/moe/internal/trailers"
	"github.com/modulecollective/moe/internal/trailers/trailerstest"
)

// fakeGitHub is the PR, its rollup and the repository's merge settings,
// behind the runGH seam.
type fakeGitHub struct {
	state, head, mergeable string
	draft                  bool
	verdicts               []string
	rebase, squash, merge  bool
	mergeErr               error
	// mergeLands flips the PR to MERGED on a merge call, error or not.
	mergeLands bool
	// beforeView runs ahead of every pr view; n counts them from 1.
	beforeView func(n int)
	views      int
	merges     [][]string
}

func (f *fakeGitHub) install(t *testing.T) {
	t.Helper()
	prev := runGH
	runGH = func(args ...string) ([]byte, error) {
		return f.handle(repairURL, args...)
	}
	t.Cleanup(func() { runGH = prev })
}

func (f *fakeGitHub) handle(prURL string, args ...string) ([]byte, error) {
	switch {
	case len(args) == 5 && args[0] == "pr" && args[1] == "view" && args[2] == prURL && args[4] == prCheckFields:
		f.views++
		if f.beforeView != nil {
			f.beforeView(f.views)
		}
		rows := []map[string]string{}
		for i, v := range f.verdicts {
			rows = append(rows, map[string]string{"__typename": "CheckRun", "name": fmt.Sprint("check-", i), "status": "COMPLETED", "conclusion": v, "detailsUrl": "https://ci/job"})
		}
		return json.Marshal(map[string]any{"state": f.state, "url": prURL, "headRefOid": f.head,
			"mergeable": f.mergeable, "isDraft": f.draft, "statusCheckRollup": rows})
	case len(args) == 5 && args[0] == "repo" && args[1] == "view" && args[2] == "owner/repo" && args[4] == repoMergeFields:
		return json.Marshal(map[string]bool{"rebaseMergeAllowed": f.rebase, "squashMergeAllowed": f.squash, "mergeCommitAllowed": f.merge})
	case len(args) >= 2 && args[0] == "pr" && args[1] == "merge":
		f.merges = append(f.merges, args)
		if f.mergeLands {
			f.state = "MERGED"
		}
		return nil, f.mergeErr
	}
	return nil, fmt.Errorf("unexpected gh arguments: %v", args)
}

type mergeFixture struct {
	root  string
	clone string
	head  string
	gh    *fakeGitHub
	gate  *heartbeatGate
	log   bytes.Buffer
	now   time.Time
}

// newMergeFixture is an auto project on the pr route with one pushed run
// whose PR is green and mergeable at the head the journal recorded,
// which is also the clone's moe/<run> tip.
func newMergeFixture(t *testing.T) *mergeFixture {
	t.Helper()
	root := quietFixture(t)
	trailerstest.SeedRun(t, root, "moe", "fix-ci", sdlcWorkflow, run.StatusPushed)
	seedGitHubProject(t, root, "moe")
	clone := sandbox.Path(root, "moe", "fix-ci")
	gittest.Run(t, "", "init", "-b", "main", clone)
	gittest.Run(t, clone, "commit", "--allow-empty", "-m", "seed")
	gittest.Run(t, clone, "checkout", "-b", branchPrefix+"fix-ci")
	gittest.Run(t, clone, "commit", "--allow-empty", "-m", "the change")
	enrollTestClone(t, root, "moe", "fix-ci")
	f := &mergeFixture{root: root, clone: clone, now: time.Now()}
	f.head = gittest.HeadSHA(t, clone)
	gittest.Run(t, root, "commit", "--allow-empty", "-m", run.PushSubject("moe", "fix-ci", "")+"\n\n"+
		trailers.Block{Run: "fix-ci", Project: "moe", Workflow: "sdlc", Document: "push", PR: repairURL, PRHead: f.head}.String())
	f.gh = &fakeGitHub{state: "OPEN", head: f.head, mergeable: "MERGEABLE", verdicts: []string{"SUCCESS", "SKIPPED"}, rebase: true, squash: true, merge: true, mergeLands: true}
	f.gh.install(t)
	f.gate = newHeartbeatGate(root)
	f.gate.log = &f.log
	return f
}

// tick is one Due-shaped poll then projectDue at the fixture's clock, which each call advances
// by one heartbeat.
func (f *mergeFixture) tick(t *testing.T) (sweep bool, reason string) {
	t.Helper()
	pj, err := project.Load(f.root, "moe")
	if err != nil {
		t.Fatal(err)
	}
	sc := mustPulseScan(t, f.root)
	f.gate.pollPRs(sc, []*project.Metadata{pj}, &f.log)
	sweep, _, reason = f.gate.projectDue(sc, pj, f.now)
	f.now = f.now.Add(5 * time.Minute)
	return sweep, reason
}

func (f *mergeFixture) observed(t *testing.T) ownedPRChecks {
	t.Helper()
	prs := f.gate.tickPRs["moe"]
	if len(prs) != 1 {
		t.Fatalf("tick observed %d PRs, want 1", len(prs))
	}
	return prs[0]
}

// advance ships a new head: a clone commit, the PR at it, and its record.
func (f *mergeFixture) advance(t *testing.T) {
	t.Helper()
	gittest.Run(t, f.clone, "commit", "--allow-empty", "-m", "repair")
	f.head = gittest.HeadSHA(t, f.clone)
	f.gh.head = f.head
	gittest.Run(t, f.root, "commit", "--allow-empty", "-m", run.PushSubject("moe", "fix-ci", "PR head")+"\n\n"+
		trailers.Block{Run: "fix-ci", Project: "moe", Workflow: "sdlc", Document: "push", PRHead: f.head}.String())
}

func TestHeartbeatMergesGreenPROnSecondTick(t *testing.T) {
	f := newMergeFixture(t)
	if _, _ = f.tick(t); len(f.gh.merges) != 0 {
		t.Fatalf("first green tick merged: %v", f.gh.merges)
	}
	if hold := f.observed(t).MergeHold; hold != "" {
		t.Fatalf("first green tick reported a hold: %s", hold)
	}
	sweep, reason := f.tick(t)
	if len(f.gh.merges) != 1 {
		t.Fatalf("second green tick: %d merge calls, want 1; log:\n%s", len(f.gh.merges), f.log.String())
	}
	want := []string{"pr", "merge", repairURL, "--rebase", "--match-head-commit", f.head}
	if got := f.gh.merges[0]; strings.Join(got, " ") != strings.Join(want, " ") {
		t.Fatalf("merge args = %v, want %v", got, want)
	}
	if !sweep || reason != "an owned PR finished; reconciliation pending" {
		t.Fatalf("merged PR did not wake reconcile: sweep=%t reason=%q", sweep, reason)
	}
	if got := f.observed(t); got.State != "MERGED" || got.MergeHold != "" {
		t.Fatalf("tick observation after merge: %+v", got)
	}
	if !strings.Contains(f.log.String(), "heartbeat: merged moe/fix-ci's PR "+repairURL) {
		t.Fatalf("merge not logged:\n%s", f.log.String())
	}
}

func TestHeartbeatSurveyHoldDoesNotMergeGreenPR(t *testing.T) {
	f := newMergeFixture(t)
	holdHeartbeatSurvey(t, f.root)
	before := gittest.HeadSHA(t, f.root)

	for range 2 {
		assertSurveyHeld(t, f.gate.Due(&f.log), "moe")
		if p := f.observed(t); !p.green() {
			t.Fatalf("fixture must poll green on both ticks: %+v", p)
		}
	}
	if len(f.gh.merges) != 0 || f.gh.views != 2 || f.gh.state != "OPEN" || gittest.HeadSHA(t, f.root) != before {
		t.Fatalf("held ticks did more than poll the open PR: merges=%v views=%d state=%s\n%s",
			f.gh.merges, f.gh.views, f.gh.state, f.log.String())
	}
}

func TestHeartbeatMergeNegativeControls(t *testing.T) {
	for _, tc := range []struct {
		name string
		// setup runs after the fixture; hold is a substring the second
		// tick's observation must carry ("" when nothing reports one).
		setup func(t *testing.T, f *mergeFixture)
		hold  string
	}{
		{"paused project", func(t *testing.T, f *mergeFixture) { setProjectJSON(t, f.root, `"mode":"paused"`) }, ""},
		{"merge route", func(t *testing.T, f *mergeFixture) { setProjectJSON(t, f.root, `"ship":"merge"`) }, "project ships by merge"},
		{"no recorded head", func(t *testing.T, f *mergeFixture) {
			gittest.Run(t, f.root, "commit", "--amend", "--allow-empty", "-m", run.PushSubject("moe", "fix-ci", "")+"\n\n"+
				trailers.Block{Run: "fix-ci", Project: "moe", Workflow: "sdlc", Document: "push", PR: repairURL}.String())
		}, "MoE recorded no head"},
		{"PR head differs from record", func(t *testing.T, f *mergeFixture) { f.gh.head = strings.Repeat("b", 40) }, "is not the head MoE shipped"},
		{"clone tip differs from record", func(t *testing.T, f *mergeFixture) {
			gittest.Run(t, f.clone, "commit", "--allow-empty", "-m", "unshipped")
		}, "past the shipped head"},
		{"pending note", func(t *testing.T, f *mergeFixture) {
			if _, err := input.Add(f.root, "moe", "fix-ci", "wait for me"); err != nil {
				t.Fatal(err)
			}
		}, "pending operator note"},
		{"open session", func(t *testing.T, f *mergeFixture) {
			gittest.Run(t, f.root, "branch", session.BranchName("moe", "fix-ci", "build"))
		}, "open session at build"},
		{"busy owner", func(t *testing.T, f *mergeFixture) {
			h, err := runowner.Acquire(f.root, "moe", "fix-ci")
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { h.Release() })
		}, "owned by an active moe invocation"},
		{"run owned by this process", func(t *testing.T, f *mergeFixture) {
			release, err := ownRun(f.root, "moe", "fix-ci", false)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { release() })
		}, ""},
		{"control hold", func(t *testing.T, f *mergeFixture) {
			if _, err := runcontrol.Submit(f.root, "moe", "fix-ci", runcontrol.Request{ID: "h1", Kind: runcontrol.KindHandoff}); err != nil {
				t.Fatal(err)
			}
		}, "held by the operator"},
		{"draft", func(t *testing.T, f *mergeFixture) { f.gh.draft = true }, "PR is a draft"},
		{"conflicting", func(t *testing.T, f *mergeFixture) { f.gh.mergeable = "CONFLICTING" }, "conflicts with its base"},
		{"mergeability unknown", func(t *testing.T, f *mergeFixture) { f.gh.mergeable = "UNKNOWN" }, "has not computed"},
		{"zero checks", func(t *testing.T, f *mergeFixture) { f.gh.verdicts = nil }, ""},
		{"one pending check", func(t *testing.T, f *mergeFixture) { f.gh.verdicts = []string{"SUCCESS", "IN_PROGRESS"} }, ""},
		{"one failed check", func(t *testing.T, f *mergeFixture) { f.gh.verdicts = []string{"SUCCESS", "FAILURE"} }, ""},
		{"one cancelled check", func(t *testing.T, f *mergeFixture) { f.gh.verdicts = []string{"SUCCESS", "CANCELLED"} }, ""},
		{"all skipped", func(t *testing.T, f *mergeFixture) { f.gh.verdicts = []string{"SKIPPED", "NEUTRAL"} }, ""},
		{"global pause", func(t *testing.T, f *mergeFixture) {
			if _, err := overrides.SetSweepsPaused(f.root, true, nil); err != nil {
				t.Fatal(err)
			}
		}, ""},
		{"head changed between ticks", func(t *testing.T, f *mergeFixture) {
			f.gh.beforeView = func(n int) {
				if n == 2 {
					f.advance(t)
				}
			}
		}, ""},
		{"re-read under the guard is no longer green", func(t *testing.T, f *mergeFixture) {
			f.gh.beforeView = func(n int) {
				if n == 3 {
					f.gh.verdicts = []string{"SUCCESS", "PENDING"}
				}
			}
		}, ""},
		{"re-read under the guard finds a note", func(t *testing.T, f *mergeFixture) {
			f.gh.beforeView = func(n int) {
				if n == 3 {
					if _, err := input.Add(f.root, "moe", "fix-ci", "late note"); err != nil {
						t.Fatal(err)
					}
				}
			}
		}, "pending operator note"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newMergeFixture(t)
			tc.setup(t, f)
			f.tick(t)
			f.tick(t)
			if len(f.gh.merges) != 0 {
				t.Fatalf("merged despite %s: %v", tc.name, f.gh.merges)
			}
			if tc.hold != "" {
				if got := f.observed(t).MergeHold; !strings.Contains(got, tc.hold) {
					t.Fatalf("merge hold = %q, want it to contain %q", got, tc.hold)
				}
			}
		})
	}
}

// The head-changed control must still merge once the new head has been
// green twice: the pacing restarts, it does not stick.
func TestHeartbeatMergeRestartsPacingOnNewHead(t *testing.T) {
	f := newMergeFixture(t)
	f.tick(t)
	f.advance(t)
	f.tick(t)
	if len(f.gh.merges) != 0 {
		t.Fatal("merged a head on its first green tick")
	}
	f.tick(t)
	if len(f.gh.merges) != 1 || f.gh.merges[0][5] != f.head {
		t.Fatalf("new head not merged on its second green tick: %v", f.gh.merges)
	}
}

func setProjectJSON(t *testing.T, root, extra string) {
	t.Helper()
	body := `{"id":"moe",` + extra + `,"remote":"https://github.com/owner/repo.git","default_branch":"main"}` + "\n"
	if err := os.WriteFile(filepath.Join(root, "projects", "moe", "project.json"), []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	gittest.Run(t, root, "commit", "-am", "set project "+extra)
}

func TestPRMergeMethodPreference(t *testing.T) {
	for _, tc := range []struct {
		rebase, squash, merge bool
		want                  string
	}{
		{true, true, true, "rebase"},
		{false, true, true, "squash"},
		{false, false, true, "merge"},
		{false, false, false, ""},
	} {
		f := &fakeGitHub{rebase: tc.rebase, squash: tc.squash, merge: tc.merge}
		f.install(t)
		got, err := prMergeMethod("owner/repo")
		if got != tc.want || (tc.want == "") != (err != nil) {
			t.Fatalf("%+v: method=%q err=%v, want %q", tc, got, err, tc.want)
		}
	}
	f := newMergeFixture(t)
	f.gh.rebase = false
	f.tick(t)
	f.tick(t)
	if len(f.gh.merges) != 1 || f.gh.merges[0][3] != "--squash" {
		t.Fatalf("gate did not use the allowed method: %v", f.gh.merges)
	}
}

func TestHeartbeatMergeRefusalHoldsThenRetries(t *testing.T) {
	f := newMergeFixture(t)
	f.gh.mergeErr = errors.New("gh pr merge: exit status 1 (base branch policy prohibits the merge)")
	f.gh.mergeLands = false
	f.tick(t)
	f.tick(t)
	if len(f.gh.merges) != 1 {
		t.Fatalf("want one attempt, got %v", f.gh.merges)
	}
	got := f.observed(t)
	if got.State != "OPEN" || !strings.Contains(got.MergeHold, "base branch policy prohibits the merge") {
		t.Fatalf("refusal not carried on the observation: %+v", got)
	}
	render := renderOwnedPRChecks(mustPulseScan(t, f.root), []ownedPRChecks{got})
	if !strings.Contains(render, "  merge hold: GitHub refused the merge: ") {
		t.Fatalf("render lacks the refusal:\n%s", render)
	}
	f.tick(t)
	if len(f.gh.merges) != 1 {
		t.Fatal("retried inside the retry interval")
	}
	if !strings.Contains(f.observed(t).MergeHold, "base branch policy") {
		t.Fatal("a paced tick dropped the refusal from the observation")
	}
	f.now = f.now.Add(mergeRetryInterval)
	f.tick(t)
	if len(f.gh.merges) != 2 {
		t.Fatalf("no retry past the interval: %v", f.gh.merges)
	}
}

func TestHeartbeatMergeErrorButMergedIsMerged(t *testing.T) {
	f := newMergeFixture(t)
	f.gh.mergeErr = errors.New("gh pr merge: context deadline exceeded")
	f.gh.mergeLands = true
	f.tick(t)
	sweep, reason := f.tick(t)
	if got := f.observed(t); got.State != "MERGED" || got.MergeHold != "" || !sweep || !strings.Contains(reason, "an owned PR finished") {
		t.Fatalf("a merge GitHub reports as done was not treated as merged: %+v sweep=%t %q", got, sweep, reason)
	}
}

func TestHeartbeatMergeAcceptedButStillOpen(t *testing.T) {
	f := newMergeFixture(t)
	f.gh.mergeLands = false
	f.tick(t)
	f.tick(t)
	if got := f.observed(t).MergeHold; got != "GitHub accepted the merge but the PR is still open" {
		t.Fatalf("hold = %q", got)
	}
}

func TestRenderMergeHoldOnlyForGreen(t *testing.T) {
	f := newMergeFixture(t)
	f.gh.draft = true
	sc := mustPulseScan(t, f.root)
	green := gatherPRChecks("moe/fix-ci", repairURL)
	if out := renderOwnedPRChecks(sc, []ownedPRChecks{green}); !strings.Contains(out, "  merge hold: PR is a draft\n") {
		t.Fatalf("green held PR has no merge hold line:\n%s", out)
	}
	for _, verdicts := range [][]string{{"FAILURE"}, {"PENDING"}} {
		f.gh.verdicts = verdicts
		p := gatherPRChecks("moe/fix-ci", repairURL)
		if out := renderOwnedPRChecks(sc, []ownedPRChecks{p}); strings.Contains(out, "merge hold") {
			t.Fatalf("%v PR printed a merge hold:\n%s", verdicts, out)
		}
	}
}

// TestRenderMergeHoldFromSessionWorktree is the survey's shape: its scan
// is rooted at the pulse's session worktree, which has no .moe/ of its
// own, so mergeHold must resolve the clone and the run-owner lock under
// sc.local, the canonical root.
func TestRenderMergeHoldFromSessionWorktree(t *testing.T) {
	f := newMergeFixture(t)
	pulseSess, err := session.Open(f.root, "moe", "the-pulse", "pulse")
	if err != nil {
		t.Fatal(err)
	}
	green := gatherPRChecks("moe/fix-ci", repairURL)
	if !green.green() {
		t.Fatalf("precondition: fixture PR is not green: %+v", green)
	}

	// Negative control: left at its default, local is the worktree, and
	// the clone lookup fails exactly as the reported survey did.
	sc := mustPulseScan(t, pulseSess.WorktreePath)
	if out := renderOwnedPRChecks(sc, []ownedPRChecks{green}); !strings.Contains(out, "merge hold: could not find the run's clone") {
		t.Fatalf("worktree scan without a canonical local root did not reproduce the false hold:\n%s", out)
	}

	sc = mustPulseScan(t, pulseSess.WorktreePath)
	sc.local = f.root
	if out := renderOwnedPRChecks(sc, []ownedPRChecks{green}); strings.Contains(out, "merge hold") {
		t.Fatalf("mergeable PR printed a merge hold from the worktree scan:\n%s", out)
	}

	h, err := runowner.Acquire(f.root, "moe", "fix-ci")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { h.Release() })
	if out := renderOwnedPRChecks(sc, []ownedPRChecks{green}); !strings.Contains(out, "  merge hold: run is owned by an active moe invocation") {
		t.Fatalf("owner held under the canonical root shows no hold from the worktree scan:\n%s", out)
	}
}

// TestPulseSurveyKickoffResolvesCloneFromCanonicalRoot drives a real
// survey turn with a fake agent over the merge fixture, so the prompt
// builder's own wiring of sc.local is what the kickoff renders through.
func TestPulseSurveyKickoffResolvesCloneFromCanonicalRoot(t *testing.T) {
	f := newMergeFixture(t)
	t.Setenv("NO_COLOR", "1")
	argv := filepath.Join(t.TempDir(), "argv")
	fakeClaudeOnPath(t, `#!/bin/sh
printf '%s\n' "$@" > `+argv+`
prompt=
next=0
for a in "$@"; do
  if [ "$next" = "1" ]; then prompt=$a; next=0; fi
  case "$a" in --append-system-prompt) next=1 ;; esac
done
canvas=$(printf '%s' "$prompt" | awk '/Your canvas for this document is the single file:/ {getline; gsub(/^ +| +$/, ""); print; exit}')
ticks=$(printf '\140\140\140')
printf '%s\n' '# Pulse' '' '## Gate' '' "${ticks}json" '{"status":"ok"}' "$ticks" > "$canvas"
exit 0
`)
	var out, errb bytes.Buffer
	if code := runPulseSurvey(f.root, "moe", "", nil, &out, &errb); code != 0 {
		t.Fatalf("pulse exit=%d stderr=%s", code, errb.String())
	}
	b, err := os.ReadFile(argv)
	if err != nil {
		t.Fatal(err)
	}
	kickoff := string(b)
	if !strings.Contains(kickoff, "moe/fix-ci — "+repairURL) {
		t.Fatalf("kickoff lacks the owned PR's checks block:\n%s", kickoff)
	}
	// The stage guidance names "`merge hold:`" itself; the rendered
	// line is indented under its PR.
	if strings.Contains(kickoff, "\n  merge hold: ") {
		t.Fatalf("kickoff printed a merge hold for a mergeable PR:\n%s", kickoff)
	}
}
