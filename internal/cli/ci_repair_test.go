package cli

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/modulecollective/moe/internal/docket"
	"github.com/modulecollective/moe/internal/git/gittest"
	"github.com/modulecollective/moe/internal/input"
	"github.com/modulecollective/moe/internal/project"
	"github.com/modulecollective/moe/internal/run"
	"github.com/modulecollective/moe/internal/session"
	"github.com/modulecollective/moe/internal/trailers"
	"github.com/modulecollective/moe/internal/trailers/trailerstest"
)

const repairURL = "https://github.com/example/repo/pull/1"

func redPR(key, head string) ownedPRChecks {
	return ownedPRChecks{Run: key, PR: repairURL, State: "OPEN", Head: head, Checks: []prCheck{{Name: "CI / test", Verdict: "FAILURE", URL: "https://example.com/job/1"}}}
}

func stubPRChecks(t *testing.T, p *ownedPRChecks) {
	t.Helper()
	prev := runGH
	runGH = func(args ...string) ([]byte, error) {
		if len(args) != 5 || args[0] != "pr" || args[1] != "view" || args[2] != repairURL || args[3] != "--json" || args[4] != prCheckFields {
			return nil, fmt.Errorf("unexpected gh arguments: %v", args)
		}
		if p.Error != "" {
			return nil, errors.New(p.Error)
		}
		rows := []map[string]string{}
		for _, c := range p.Checks {
			rows = append(rows, map[string]string{"__typename": "CheckRun", "name": c.Name, "status": "COMPLETED", "conclusion": c.Verdict, "detailsUrl": c.URL})
		}
		return json.Marshal(map[string]any{"state": p.State, "url": p.PR, "headRefOid": p.Head, "statusCheckRollup": rows})
	}
	t.Cleanup(func() { runGH = prev })
}

func pushedRepairFixture(t *testing.T) (string, ownedPRChecks) {
	t.Helper()
	root := quietFixture(t)
	trailer := trailers.Block{Run: "fix-ci", Project: "moe", Workflow: "sdlc", PR: repairURL, Consent: "dynamic"}
	trailerstest.SeedRun(t, root, "moe", "fix-ci", sdlcWorkflow, run.StatusPushed)
	seedGitHubProject(t, root, "moe")
	gittest.Run(t, root, "commit", "--allow-empty", "-m", "push: moe/fix-ci\n\n"+trailer.String())
	gittest.WriteAndCommit(t, root, docket.FileName, "moe/fix-ci\n", "docket fix-ci")
	p := redPR("moe/fix-ci", "head-one")
	stubPRChecks(t, &p)
	return root, p
}

func TestPRCheckVerdicts(t *testing.T) {
	for _, typ := range []string{"CheckRun", "StatusContext"} {
		for _, verdict := range []string{"FAILURE", "ERROR", "TIMED_OUT", "ACTION_REQUIRED", "SUCCESS", "PENDING", "CANCELLED", "NEUTRAL", "SKIPPED", "", "UNKNOWN"} {
			t.Run(typ+"/"+verdict, func(t *testing.T) {
				prev := runGH
				runGH = func(args ...string) ([]byte, error) {
					row := map[string]string{"__typename": typ, "name": "test", "context": "test", "status": "COMPLETED", "conclusion": verdict, "state": verdict, "targetUrl": "https://job", "detailsUrl": "https://job"}
					return json.Marshal(map[string]any{"state": "OPEN", "url": repairURL, "headRefOid": "sha", "statusCheckRollup": []any{row}})
				}
				t.Cleanup(func() { runGH = prev })
				p := gatherPRChecks("moe/fix", repairURL)
				want := slices.Contains([]string{"FAILURE", "ERROR", "TIMED_OUT", "ACTION_REQUIRED", "CANCELLED"}, verdict)
				if p.actionable() != want || p.Checks[0].URL != "https://job" {
					t.Fatalf("got %+v, actionable want %t", p, want)
				}
			})
		}
	}
	t.Run("unfinished failure is not current", func(t *testing.T) {
		prev := runGH
		runGH = func(...string) ([]byte, error) {
			return []byte(`{"state":"OPEN","url":"` + repairURL + `","headRefOid":"sha","statusCheckRollup":[{"__typename":"CheckRun","name":"test","status":"IN_PROGRESS","conclusion":"FAILURE"}]}`), nil
		}
		t.Cleanup(func() { runGH = prev })
		if p := gatherPRChecks("moe/fix", repairURL); p.actionable() {
			t.Fatalf("unfinished check actionable: %+v", p)
		}
	})
}

func TestOwnedPRGatherUsesOnlyRecordedPushedSDLC(t *testing.T) {
	root := quietFixture(t)
	calls := 0
	prev := runGH
	runGH = func(...string) ([]byte, error) { calls++; return nil, errors.New("offline") }
	t.Cleanup(func() { runGH = prev })
	sc := mustBoardScan(t, root)
	if got := gatherOwnedPRChecks(sc, "moe", io.Discard); len(got) != 0 || calls != 0 {
		t.Fatalf("no owned PRs should read nothing: %+v, %d calls", got, calls)
	}
	trailerstest.SeedRun(t, root, "moe", "owned", sdlcWorkflow, run.StatusPushed)
	gittest.Run(t, root, "commit", "--allow-empty", "-m", "record\n\n"+trailers.Block{Project: "moe", Run: "owned", PR: repairURL}.String())
	sc = mustBoardScan(t, root)
	got := gatherOwnedPRChecks(sc, "moe", io.Discard)
	if len(got) != 1 || calls != 1 || got[0].Error == "" || got[0].actionable() {
		t.Fatalf("offline read: %+v, calls=%d", got, calls)
	}
	if !strings.Contains(got[0].Error, "offline") {
		t.Fatalf("offline read error: %+v", got[0])
	}
}

func TestRepairClaimBoundAndFreshNote(t *testing.T) {
	root, p := pushedRepairFixture(t)
	defer withClockInvoked()()
	defer withRideMode(rideDynamic)()
	setRepairLimit(t, root, "moe", 1)
	now := time.Now().UTC().Truncate(time.Second)
	setRepairClock(t, &now)
	stampRepairCommit(t, now)
	note, err := input.Add(root, "moe", "fix-ci", "Fix the failed PR checks")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := claimCIRepair(root, p); err != nil {
		t.Fatal(err)
	}
	if subj := gittest.Output(t, root, "log", "-1", "--format=%s"); subj != "Claim CI repair for "+p.Run {
		t.Fatalf("claim headline = %q", subj)
	}
	idx, err := run.BuildJournalIndex(root)
	if err != nil {
		t.Fatal(err)
	}
	attempts := idx.CIRepairAttempts[p.Run]
	if len(attempts) != 1 || !slices.Equal(attempts[0].InputIDs, []int{note.ID}) || attempts[0].Head != p.Head {
		t.Fatalf("claim did not persist note identity: %+v", attempts)
	}
	// Simulate a worker dying before delivery. Its still-pending note is spent.
	if _, err := claimCIRepair(root, p); err == nil || !strings.Contains(err.Error(), "waiting for operator input") {
		t.Fatalf("duplicate claim: %v", err)
	}
	// Reopening the journal through a new scan gives the same refusal.
	sc := mustBoardScan(t, root)
	if hold := ciRepairEligibility(sc, p, "").hold; !strings.Contains(hold, "waiting for operator input") {
		t.Fatal(hold)
	}
	if _, err := input.Add(root, "moe", "fix-ci", "Retry after I fixed the runner"); err != nil {
		t.Fatal(err)
	}
	if _, err := claimCIRepair(root, p); err == nil || !strings.Contains(err.Error(), "retry due at") {
		t.Fatalf("note bypassed backoff: %v", err)
	}
	now = now.Add(5 * time.Minute)
	stampRepairCommit(t, now)
	if _, err := claimCIRepair(root, p); err != nil {
		t.Fatal(err)
	}
	idx, _ = run.BuildJournalIndex(root)
	if len(idx.CIRepairAttempts[p.Run]) != 2 {
		t.Fatalf("retry not claimed: %+v", idx.CIRepairAttempts)
	}
	md, _ := run.Load(root, "moe", "fix-ci")
	if md.Status != run.StatusPushed {
		t.Fatalf("repair changed lifecycle to %s", md.Status)
	}
}

func TestRepairClaimRechecksExternalState(t *testing.T) {
	for _, change := range []string{"head", "closed", "merged", "green", "unavailable"} {
		t.Run(change, func(t *testing.T) {
			root, observed := pushedRepairFixture(t)
			current := observed
			switch change {
			case "head":
				current.Head = "different"
			case "closed":
				current.State = "CLOSED"
			case "merged":
				current.State = "MERGED"
			case "green":
				current.Checks = nil
			case "unavailable":
				current.Error = "offline"
			}
			stubPRChecks(t, &current)
			if _, err := claimCIRepair(root, observed); err == nil {
				t.Fatal("stale nomination claimed")
			}
			idx, _ := run.BuildJournalIndex(root)
			if len(idx.CIRepairAttempts[observed.Run]) != 0 {
				t.Fatal("failed validation spent attempt")
			}
		})
	}
}

func TestRepairDriveRunsFreshStagesAndPinsPR(t *testing.T) {
	// A clean turn that stops at its gate parks (exitParked, folded to a
	// clean ride by combineRideExit), and so does a walk whose turns ran
	// cleanly and found nothing to ship; a failed turn keeps its own code
	// even when its gate would also report problems.
	for _, tc := range []struct {
		stop string
		code int
		park string // the gate named in the log, "" for no park
	}{
		{"", 0, ""},
		{"build", 7, ""},
		{"unstamped", exitParked, "build"},
		{"review", 8, ""},
		{"blocked review", exitParked, "review"},
		{"no change", exitParked, ""},
		{"build close", exitParked, ""},
		{"review close", exitParked, ""},
		{"lost branch", 1, ""},
		{"deferred push", 1, ""},
	} {
		stop := tc.stop
		t.Run(stop, func(t *testing.T) {
			f := newPushFixture(t)
			t.Chdir(f.root)
			t.Setenv("MOE_HOME", f.root)
			md, _ := run.Load(f.root, f.projectID, f.runID)
			md.Status = run.StatusPushed
			if err := run.Save(f.root, md); err != nil {
				t.Fatal(err)
			}
			p := redPR(md.Project+"/"+md.ID, cloneTip(t, f.clonePath, md.ID))
			var stages []string
			priorSession := runStageSession
			runStageSession = func(projectID, runID, doc string, opts stageSessionOpts, _, _ io.Writer) int {
				stages = append(stages, doc)
				kickoff, err := opts.InitialPromptBuilder(f.root)
				if err != nil || !opts.Headless || !opts.HarvestOnExit || opts.NextStageOverride != "review" || !strings.Contains(kickoff, p.PR) {
					t.Fatalf("recovery options: %+v", opts)
				}
				if doc == stop {
					return 7
				}
				if stop != "no change" {
					gittest.Run(t, f.clonePath, "commit", "--allow-empty", "-m", "repair CI")
				}
				// A repair that leaves build unstamped must stop before
				// review: the derived gate is checked on this exit too.
				switch stop {
				case "unstamped":
				case "build close":
					for _, name := range []string{"code.md", "test.md"} {
						writeBuildCanvas(t, f.root, md, name, strings.Replace(stampedBuildCanvas, "ready", "close", 1))
					}
				default:
					writeStampedBuild(t, f.root, md)
				}
				// An unreadable run branch after the turn is a real
				// error, not a nothing-to-ship stop.
				if stop == "lost branch" {
					gittest.Run(t, f.clonePath, "update-ref", "-d", "refs/heads/"+branchPrefix+md.ID)
				}
				return 0
			}
			t.Cleanup(func() { runStageSession = priorSession })
			priorStage := openSdlcStage
			openSdlcStage = func(stage, projectID, runID string, headless bool, _, _ io.Writer) int {
				stages = append(stages, stage)
				if !headless {
					t.Fatal("interactive repair stage")
				}
				if stop == "review" || stop == "blocked review" {
					commitReviewCanvas(t, f.root, md, escalatedReviewCanvas)
				}
				if stop == "review close" {
					commitReviewCanvas(t, f.root, md, closedReviewCanvas)
				}
				if stage == stop {
					return 8
				}
				return 0
			}
			t.Cleanup(func() { openSdlcStage = priorStage })
			priorGate := checkCascadeStageGate
			if stop != "blocked review" {
				checkCascadeStageGate = func(*Workflow, *run.Metadata, string, io.Writer) (bool, int) { return true, 0 }
			}
			t.Cleanup(func() { checkCascadeStageGate = priorGate })
			var deferred *PushDeferredError
			if stop == "deferred push" {
				deferred = &PushDeferredError{Recovery: "hook-failure"}
			}
			pushes := stubPushFromCascade(t, 0, deferred)
			var log bytes.Buffer
			code := driveCIRepair(f.root, md, p, io.Discard, &log)
			if code != tc.code {
				t.Fatalf("%s: code=%d, want %d; stages=%v log=%s", stop, code, tc.code, stages, log.String())
			}
			parked := strings.Contains(log.String(), "parked at its "+tc.park+" gate")
			if tc.park != "" && !parked || tc.park == "" && strings.Contains(log.String(), "docket: ride ") {
				t.Fatalf("%s: park log wrong (want %q): %s", stop, tc.park, log.String())
			}
			switch stop {
			case "unstamped":
				if !slices.Equal(stages, []string{"build"}) {
					t.Fatalf("unstamped build ran past its gate: %v", stages)
				}
			case "blocked review", "review close":
				if !slices.Equal(stages, []string{"build", "review"}) {
					t.Fatalf("%s stages: %v", stop, stages)
				}
			case "no change", "build close", "lost branch":
				if !slices.Equal(stages, []string{"build"}) {
					t.Fatalf("%s ran past build: %v", stop, stages)
				}
			}
			nothingLine := map[string]string{
				"no change":    "ready build left the branch at the PR head",
				"build close":  "build nominated close",
				"review close": "review nominated close",
			}[stop]
			if nothingLine != "" && !strings.Contains(log.String(), nothingLine) {
				t.Fatalf("%s: stop line %q missing: %s", stop, nothingLine, log.String())
			}
			if stop == "lost branch" && strings.Contains(log.String(), "at the PR head") {
				t.Fatalf("lost branch read as nothing to ship: %s", log.String())
			}
			if stop == "" {
				if code != 0 || !slices.Equal(stages, []string{"build", "review"}) || len(*pushes) != 1 {
					t.Fatalf("drive code=%d stages=%v pushes=%v: %s", code, stages, *pushes, log.String())
				}
				push := (*pushes)[0]
				if !slices.Contains(push.args, "--pr") || push.options.RepairPR != p.PR || push.options.RepairHead != p.Head {
					t.Fatalf("push not pinned: %+v", push)
				}
			} else if code == 0 {
				t.Fatalf("%s falsely succeeded: stages=%v log=%s", stop, stages, log.String())
			}
			if stop != "" && stop != "deferred push" && len(*pushes) != 0 {
				t.Fatalf("%s shipped: %v", stop, *pushes)
			}
		})
	}
}

const closedReviewCanvas = "# Review\n\n## Gate\n\n```json\n{\"status\":\"close\"}\n```\n\n## Findings\n\nThe repair already landed on default.\n"

// A repair that parks at a gate reaches the ride as a clean exit: the
// kick says nothing past rideParked's line, and combineRideExit's fold
// makes it 0 so the heartbeat's shared backoff stays cool.
func TestKickCIRepairParkedIsClean(t *testing.T) {
	f := newPushFixture(t)
	t.Chdir(f.root)
	t.Setenv("MOE_HOME", f.root)
	md, _ := run.Load(f.root, f.projectID, f.runID)
	md.Status = run.StatusPushed
	if err := run.Save(f.root, md); err != nil {
		t.Fatal(err)
	}
	prior := runStageSession
	runStageSession = func(_, _, _ string, _ stageSessionOpts, _, _ io.Writer) int {
		gittest.Run(t, f.clonePath, "commit", "--allow-empty", "-m", "repair CI")
		return 0 // build left unstamped
	}
	t.Cleanup(func() { runStageSession = prior })
	pushes := stubPushFromCascade(t, 0, nil)
	key := md.Project + "/" + md.ID
	var log bytes.Buffer
	code := kickCIRepair(f.root, key, []ownedPRChecks{redPR(key, cloneTip(t, f.clonePath, md.ID))}, io.Discard, &log)
	if code != exitParked || combineRideExit(0, code) != 0 {
		t.Fatalf("kick exit %d (folded %d), want exitParked folding to 0: %s", code, combineRideExit(0, code), log.String())
	}
	if strings.Contains(log.String(), "exited 78") || !strings.Contains(log.String(), "parked at its build gate") {
		t.Fatalf("parked kick log: %s", log.String())
	}
	if len(*pushes) != 0 {
		t.Fatalf("parked repair shipped: %v", *pushes)
	}
}

// A repair whose build finds nothing to ship reaches the sweep as a clean
// exit too, with no "exited" line past the stop's own.
func TestKickCIRepairNothingToShipIsClean(t *testing.T) {
	f := newPushFixture(t)
	t.Chdir(f.root)
	t.Setenv("MOE_HOME", f.root)
	md, _ := run.Load(f.root, f.projectID, f.runID)
	md.Status = run.StatusPushed
	if err := run.Save(f.root, md); err != nil {
		t.Fatal(err)
	}
	prior := runStageSession
	runStageSession = func(_, _, _ string, _ stageSessionOpts, _, _ io.Writer) int {
		writeStampedBuild(t, f.root, md)
		return 0 // no repair commit
	}
	t.Cleanup(func() { runStageSession = prior })
	pushes := stubPushFromCascade(t, 0, nil)
	key := md.Project + "/" + md.ID
	var log bytes.Buffer
	code := kickCIRepair(f.root, key, []ownedPRChecks{redPR(key, cloneTip(t, f.clonePath, md.ID))}, io.Discard, &log)
	if code != exitParked || combineRideExit(0, code) != 0 {
		t.Fatalf("kick exit %d (folded %d), want exitParked folding to 0: %s", code, combineRideExit(0, code), log.String())
	}
	if strings.Contains(log.String(), "exited ") || !strings.Contains(log.String(), "ready build left the branch at the PR head") {
		t.Fatalf("nothing-to-ship kick log: %s", log.String())
	}
	if len(*pushes) != 0 {
		t.Fatalf("nothing-to-ship repair shipped: %v", *pushes)
	}
}

func TestRepairClaimsAcrossProcesses(t *testing.T) {
	for _, withNote := range []bool{false, true} {
		t.Run(fmt.Sprintf("note=%t", withNote), func(t *testing.T) {
			root, p := pushedRepairFixture(t)
			previousClaims := 2
			if withNote {
				previousClaims++
				noteForRepair(t, root, "Authorize one more attempt")
			}
			now := time.Now().Add(-time.Hour).Truncate(time.Second)
			for range previousClaims {
				seedRepairClaim(t, root, p.Run, run.CIRepairAttempt{PR: p.PR, Head: p.Head, Bounded: true}, now)
				now = now.Add(5 * time.Minute)
			}
			var children []*exec.Cmd
			var outputs []*bytes.Buffer
			for range 2 {
				out := new(bytes.Buffer)
				cmd := exec.Command(os.Args[0], "-test.run=^TestRepairClaimChild$")
				cmd.Env = append(os.Environ(), "MOE_CI_CLAIM_TEST_ROOT="+root)
				cmd.Stdout, cmd.Stderr = out, out
				if err := cmd.Start(); err != nil {
					t.Fatal(err)
				}
				children = append(children, cmd)
				outputs = append(outputs, out)
			}
			claimed := 0
			for i, cmd := range children {
				if err := cmd.Wait(); err != nil {
					t.Fatalf("child: %v: %s", err, outputs[i])
				}
				if strings.Contains(outputs[i].String(), "CLAIMED") {
					claimed++
				}
			}
			if claimed != 1 {
				t.Fatalf("claimed=%d, outputs=%v", claimed, outputs)
			}
			idx, _ := run.BuildJournalIndex(root)
			if claims := idx.CIRepairAttempts[p.Run]; len(claims) != previousClaims+1 || withNote && len(claims[0].InputIDs) != 1 {
				t.Fatalf("concurrent claims: %+v", claims)
			}
			t.Logf("workers: %v", outputs)
		})
	}
}

func TestRepairClaimChild(t *testing.T) {
	root := os.Getenv("MOE_CI_CLAIM_TEST_ROOT")
	if root == "" {
		return
	}
	p := redPR("moe/fix-ci", "head-one")
	stubPRChecks(t, &p)
	if _, err := claimCIRepair(root, p); err != nil {
		if !strings.Contains(err.Error(), "waiting for operator input") {
			t.Fatal(err)
		}
		fmt.Println("HELD")
	} else {
		fmt.Println("CLAIMED")
	}
}

func TestRepairShipUpdatesSamePRWithoutMerging(t *testing.T) {
	for _, state := range []string{"OPEN", "CLOSED", "MOVED", "LOST_REPLY", "MALFORMED_TEST_GATE"} {
		t.Run(state, func(t *testing.T) {
			f := newPushFixture(t)
			t.Chdir(f.root)
			t.Setenv("MOE_HOME", f.root)
			const remote = "https://github.com/example/repo.git"
			addInsteadOfRewrite(t, remote, f.origin)
			writeFile(t, filepath.Join(f.root, "projects", f.projectID, "project.json"), `{"id":"tele","ship":"merge","submodule":"projects/tele/src","remote":"`+remote+`","default_branch":"main"}`)
			md, _ := run.Load(f.root, f.projectID, f.runID)
			md.Status = run.StatusPushed
			if err := run.Save(f.root, md); err != nil {
				t.Fatal(err)
			}
			gittest.Run(t, f.root, "add", "-A")
			gittest.Run(t, f.root, "commit", "-m", "push\n\n"+trailers.Block{Project: md.Project, Run: md.ID, PR: repairURL, PRHead: f.tipSHA}.String())
			docketRuns(t, f.root, md.Project+"/"+md.ID)
			gittest.Run(t, f.clonePath, "remote", "set-url", "origin", f.origin)
			gittest.Run(t, f.clonePath, "push", "-u", "origin", f.branch)
			mainBefore := gittest.Output(t, f.origin, "rev-parse", "refs/heads/main")
			refsBefore := gittest.Output(t, f.origin, "show-ref")
			p := redPR(md.Project+"/"+md.ID, f.tipSHA)
			current := p
			stubPRChecks(t, &current)
			var transferLog string
			if state == "LOST_REPLY" {
				if _, err := claimCIRepair(f.root, p); err != nil {
					t.Fatal(err)
				}
				setPushGitBudget(t)
				transferLog = installPushGitShim(t, f, "leased")
			}
			var stages []string
			var reviewHead string
			prev := runStageSession
			runStageSession = func(projectID, runID, doc string, opts stageSessionOpts, _, _ io.Writer) int {
				stages = append(stages, doc)
				if !opts.Headless {
					t.Fatal("repair became interactive")
				}
				if doc == "build" {
					writeFile(t, filepath.Join(f.clonePath, "ci-fix.txt"), "fixed\n")
					gittest.Run(t, f.clonePath, "add", "ci-fix.txt")
					gittest.Run(t, f.clonePath, "commit", "-m", "fix CI")
					writeStampedBuild(t, f.root, md)
					gittest.Run(t, f.root, "add", run.ContentDir(projectID, runID, doc))
					gittest.Run(t, f.root, "commit", "-m", "x\n\n"+trailers.Block{Project: projectID, Run: runID, Document: doc, Kind: trailers.KindTurn, Workflow: sdlcWorkflow, Consent: "dynamic"}.String())
					return 0
				}
				body := "# " + doc + "\n\nRepair work for this iteration.\n"
				switch doc {
				case "review":
					body += "\n## Gate\n\n```json\n{\"status\":\"ready\"}\n```\n"
					if state == "CLOSED" {
						current.State = "CLOSED"
					}
					if state == "MOVED" {
						current.Head = "another-head"
					}
				case "push":
					body += "\n## PR body\n\nFix CI on the existing PR.\n"
				}
				writeContent(t, f.root, projectID, runID, doc, body)
				gittest.Run(t, f.root, "add", run.ContentPath(projectID, runID, doc))
				gittest.Run(t, f.root, "commit", "-m", "x\n\n"+trailers.Block{Project: projectID, Run: runID, Document: doc, Kind: trailers.KindTurn, Workflow: sdlcWorkflow, Consent: "dynamic"}.String())
				if state == "MALFORMED_TEST_GATE" && doc == "review" {
					// Invalidate the test gate after repair has passed its
					// build gate so the review-to-push handoff must catch it.
					f.writeTestGate(malformedNoShipGate)
					reviewHead = gittest.HeadSHA(t, f.root)
				}
				return 0
			}
			t.Cleanup(func() { runStageSession = prev })
			var log bytes.Buffer
			code := driveCIRepair(f.root, md, p, io.Discard, &log)
			if state == "OPEN" {
				if code != 0 || !slices.Equal(stages, []string{"build", "review", "push"}) {
					t.Fatalf("code=%d stages=%v log=%s", code, stages, log.String())
				}
				remoteHead := strings.TrimSpace(gittest.Output(t, f.origin, "rev-parse", "refs/heads/"+f.branch))
				if remoteHead == f.tipSHA {
					t.Fatal("existing branch was not updated")
				}
			} else if state == "MALFORMED_TEST_GATE" {
				if code != 1 || !slices.Equal(stages, []string{"build", "review"}) ||
					!strings.Contains(log.String(), `duplicate gate field "ship"`) ||
					!strings.Contains(log.String(), "push: invalid test gate") {
					t.Fatalf("code=%d stages=%v log=%s", code, stages, &log)
				}
				if gittest.HeadSHA(t, f.root) != reviewHead || gittest.Output(t, f.origin, "show-ref") != refsBefore {
					t.Fatal("malformed test gate changed the journal or remote refs after review")
				}
				t.Logf("driveCIRepair(%s) exit %d\n%s", p.Run, code, &log)
			} else if state == "LOST_REPLY" {
				if code != 1 || !slices.Equal(stages, []string{"build", "review"}) ||
					!strings.Contains(log.String(), "PR branch updated, reply withheld") ||
					!strings.Contains(log.String(), "git push -u --force-with-lease origin "+f.branch+": timed out after") ||
					!strings.Contains(log.String(), "origin ref refs/heads/"+f.branch+" may have updated") {
					t.Fatalf("code=%d stages=%v log=%s", code, stages, &log)
				}
				calls := pushTransferArgs(f)[:3]
				calls[2] = "push -u --force-with-lease origin " + f.branch
				requirePushGitCalls(t, f, transferLog, calls)
				if got, want := gittest.Output(t, f.origin, "rev-parse", "refs/heads/"+f.branch), cloneTip(t, f.clonePath, f.runID); got != want || got == f.tipSHA {
					t.Fatalf("remote PR branch = %s, want new tip %s", got, want)
				}
				if prPendingExists(f) {
					t.Fatal("lost Git reply wrote a pending PR record")
				}
				t.Logf("exit %d after real ref update; stderr:\n%s", code, strings.TrimSpace(log.String()))
			} else {
				if code == 0 {
					t.Fatalf("%s PR shipped: %s", state, log.String())
				}
				if want := "push: PR " + repairURL + " moved or is unavailable/closed; refusing ship"; !strings.Contains(log.String(), want) {
					t.Fatalf("%s refusal %q missing: %s", state, want, log.String())
				}
				remoteHead := strings.TrimSpace(gittest.Output(t, f.origin, "rev-parse", "refs/heads/"+f.branch))
				if remoteHead != f.tipSHA {
					t.Fatalf("%s PR changed remote: %s", state, remoteHead)
				}
			}
			if got := gittest.Output(t, f.origin, "rev-parse", "refs/heads/main"); got != mainBefore {
				t.Fatal("repair followed merge default")
			}
			fresh, _ := run.Load(f.root, md.Project, md.ID)
			if fresh.Status != run.StatusPushed {
				t.Fatalf("repair changed lifecycle: %s", fresh.Status)
			}
			idx, _ := run.BuildJournalIndex(f.root)
			if idx.PRURL[p.Run] != repairURL {
				t.Fatal("repair replaced the recorded PR")
			}
			if state == "LOST_REPLY" && (idx.PRHead[p.Run] != f.tipSHA || len(idx.CIRepairAttempts[p.Run]) != 1) {
				t.Fatalf("lost reply changed the recorded head or spent claim: %s / %+v", idx.PRHead[p.Run], idx.CIRepairAttempts[p.Run])
			}
		})
	}
}

// cloneTip is the run branch's tip in the clone: the head a PR shipped
// from it reports until something moves either side.
func cloneTip(t *testing.T, clone, runID string) string {
	t.Helper()
	return gittest.Output(t, clone, "rev-parse", "refs/heads/"+branchPrefix+runID)
}

func greenPR(key, head string) ownedPRChecks {
	return ownedPRChecks{Run: key, PR: repairURL, State: "OPEN", Head: head, Checks: []prCheck{{Name: "CI / test", Verdict: "SUCCESS", URL: "https://example.com/job/1"}}}
}

// A pending note on a pushed run admits a follow-up on its green PR, with
// or without "repair":"ci" on the pick. The claim spends the note, not
// the head: one ride per note, and a later red on the same head still
// earns its CI repair.
func TestNoteAdmitsFollowUpOnGreenPR(t *testing.T) {
	root, _ := pushedRepairFixture(t)
	defer withClockInvoked()()
	defer withRideMode(rideDynamic)()
	p := greenPR("moe/fix-ci", "head-one")
	stubPRChecks(t, &p)

	sc := mustBoardScan(t, root)
	if hold := ciRepairEligibility(sc, p, "").hold; hold != "PR has no current actionable failure and no unused operator note" {
		t.Fatalf("green PR without a note: hold %q", hold)
	}
	entries := []docket.Entry{{Project: "moe", Slug: "fix-ci"}}
	if w := walkDocket(sc, entries, []ownedPRChecks{p}); w.Picked() != nil || !strings.Contains(w.Items[0].Reason, "awaits merge of "+repairURL) {
		t.Fatalf("green PR without a note picked: %+v", w.Items)
	}

	note, err := input.Add(root, "moe", "fix-ci", "Ship the hand fix")
	if err != nil {
		t.Fatal(err)
	}
	sc = mustBoardScan(t, root)
	if w := walkDocket(sc, entries, []ownedPRChecks{p}); w.Picked() == nil || !w.Picked().Repair || w.Summary() != "next: moe/fix-ci (CI repair)" {
		t.Fatalf("note on a green PR: %+v, want an admitted follow-up", w.Items)
	}

	if _, err := claimCIRepair(root, p); err != nil {
		t.Fatal(err)
	}
	idx, err := run.BuildJournalIndex(root)
	if err != nil {
		t.Fatal(err)
	}
	attempts := idx.CIRepairAttempts[p.Run]
	if len(attempts) != 1 || !attempts[0].Note || attempts[0].Head != p.Head || !slices.Equal(attempts[0].InputIDs, []int{note.ID}) {
		t.Fatalf("note claim = %+v", attempts)
	}

	// The same note, still pending after a failed ride, is spent.
	sc = mustBoardScan(t, root)
	if hold := ciRepairEligibility(sc, p, "").hold; hold != "PR has no current actionable failure and no unused operator note" {
		t.Fatalf("spent note re-admitted: %q", hold)
	}

	// The head turning red earns its one CI repair: the note claim did not
	// spend it.
	red := redPR(p.Run, p.Head)
	if d := ciRepairEligibility(sc, red, ""); d.hold != "" || len(d.ids) != 0 {
		t.Fatalf("red head after a note claim: %+v", d)
	}

	// A second note admits again.
	if _, err := input.Add(root, "moe", "fix-ci", "One more thing"); err != nil {
		t.Fatal(err)
	}
	sc = mustBoardScan(t, root)
	if hold := ciRepairEligibility(sc, p, "").hold; hold != "" {
		t.Fatalf("second note held: %q", hold)
	}
}

// The note widens admission and nothing else: a closed or unreadable PR,
// paused mode on the clock, and a spent red head with no new note still
// hold.
func TestNoteFollowUpHolds(t *testing.T) {
	for _, tc := range []struct {
		name, want string
		pr         func(ownedPRChecks) ownedPRChecks
		undocket   bool
	}{
		{"closed", "PR is not open or could not be read", func(p ownedPRChecks) ownedPRChecks { p.State = "CLOSED"; return p }, false},
		{"unreadable", "PR is not open or could not be read", func(p ownedPRChecks) ownedPRChecks { p.Error = "offline"; return p }, false},
		{"off the docket", "run is not on the docket", func(p ownedPRChecks) ownedPRChecks { return p }, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root, _ := pushedRepairFixture(t)
			defer withClockInvoked()()
			if tc.undocket {
				gittest.WriteAndCommit(t, root, docket.FileName, "", "undocket fix-ci")
			}
			if _, err := input.Add(root, "moe", "fix-ci", "Ship it"); err != nil {
				t.Fatal(err)
			}
			p := tc.pr(greenPR("moe/fix-ci", "head-one"))
			sc := mustBoardScan(t, root)
			if hold := ciRepairEligibility(sc, p, "").hold; hold != tc.want {
				t.Fatalf("hold %q, want %q", hold, tc.want)
			}
		})
	}
}

// A note ride on a clone already ahead of its PR ships with no new
// commit: nothing-to-ship compares against the PR head. With the clone at
// the PR head and no commit, it stops as before.
func TestNoteFollowUpShipsCloneAheadOfPR(t *testing.T) {
	for _, ahead := range []bool{true, false} {
		t.Run(map[bool]string{true: "ahead", false: "at head"}[ahead], func(t *testing.T) {
			f := newPushFixture(t)
			t.Chdir(f.root)
			t.Setenv("MOE_HOME", f.root)
			md, _ := run.Load(f.root, f.projectID, f.runID)
			md.Status = run.StatusPushed
			if err := run.Save(f.root, md); err != nil {
				t.Fatal(err)
			}
			p := greenPR(md.Project+"/"+md.ID, cloneTip(t, f.clonePath, md.ID))
			if ahead {
				// The operator's hand fix, committed before the note.
				gittest.Run(t, f.clonePath, "commit", "--allow-empty", "-m", "hand fix")
			}
			var kickoff string
			var stages []string
			prior := runStageSession
			runStageSession = func(_, _, doc string, opts stageSessionOpts, _, _ io.Writer) int {
				stages = append(stages, doc)
				kickoff, _ = opts.InitialPromptBuilder(f.root)
				writeStampedBuild(t, f.root, md)
				return 0 // no new commit
			}
			t.Cleanup(func() { runStageSession = prior })
			priorStage := openSdlcStage
			openSdlcStage = func(stage, _, _ string, _ bool, _, _ io.Writer) int {
				stages = append(stages, stage)
				return 0
			}
			t.Cleanup(func() { openSdlcStage = priorStage })
			priorGate := checkCascadeStageGate
			checkCascadeStageGate = func(*Workflow, *run.Metadata, string, io.Writer) (bool, int) { return true, 0 }
			t.Cleanup(func() { checkCascadeStageGate = priorGate })
			pushes := stubPushFromCascade(t, 0, nil)

			var log bytes.Buffer
			code := driveCIRepair(f.root, md, p, io.Discard, &log)
			if !strings.Contains(kickoff, "The operator left a note on this pushed run; its PR "+p.PR) || strings.Contains(kickoff, "Repair failing CI") {
				t.Fatalf("note kickoff = %q", kickoff)
			}
			if ahead {
				if code != 0 || !slices.Equal(stages, []string{"build", "review"}) || len(*pushes) != 1 || (*pushes)[0].options.RepairHead != p.Head {
					t.Fatalf("ahead: code=%d stages=%v pushes=%+v log=%s", code, stages, *pushes, log.String())
				}
				return
			}
			if code != exitParked || len(*pushes) != 0 || !strings.Contains(log.String(), "note follow-up: ready build left the branch at the PR head") {
				t.Fatalf("at head: code=%d pushes=%+v log=%s", code, *pushes, log.String())
			}
		})
	}
}

// TestRepairOwnerHoldFromSessionWorktree is the survey's `repair hold:`
// shape: the scan is rooted at the pulse's session worktree, so the
// owner probe must read the guard under sc.local, the canonical root.
func TestRepairOwnerHoldFromSessionWorktree(t *testing.T) {
	root, p := pushedRepairFixture(t)
	pulseSess, err := session.Open(root, "moe", "the-pulse", "pulse")
	if err != nil {
		t.Fatal(err)
	}
	sc := mustBoardScan(t, pulseSess.WorktreePath)
	sc.local = root
	if hold := ciRepairEligibility(sc, p, "").hold; hold != "" {
		t.Fatalf("precondition: unowned red PR held: %q", hold)
	}

	holdElsewhere(t, root, "moe", "fix-ci")
	// Negative control: left at its default, local is the worktree, and
	// the guard reads as free.
	if hold := ciRepairEligibility(mustBoardScan(t, pulseSess.WorktreePath), p, "").hold; hold != "" {
		t.Fatalf("worktree scan without a canonical local root saw a hold: %q", hold)
	}
	if hold := ciRepairEligibility(sc, p, "").hold; !strings.HasPrefix(hold, "run is owned by an active moe invocation") {
		t.Fatalf("owner held under the canonical root shows no repair hold from the worktree scan: %q", hold)
	}
}

func TestRepairClaimAllowsOtherRunAndExcludesOnlyOwnReservation(t *testing.T) {
	for _, kind := range []string{"other-run", "same-run", "own-reservation", "own-plus-other-document"} {
		t.Run(kind, func(t *testing.T) {
			root, pr := pushedRepairFixture(t)
			own, err := session.Open(root, "moe", "fix-ci", "build")
			if err != nil {
				t.Fatal(err)
			}
			reserved := own
			switch kind {
			case "other-run":
				seedRun(t, root, "moe", "human", "sdlc", run.StatusInProgress, time.Now(), nil)
				human, err := session.Open(root, "moe", "human", "design")
				if err != nil {
					t.Fatal(err)
				}
				stop, err := session.Hold(human, false)
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(stop)
			case "same-run":
				reserved = nil
			case "own-plus-other-document":
				if _, err := session.Open(root, "moe", "fix-ci", "design"); err != nil {
					t.Fatal(err)
				}
			}
			var claimErr error
			if reserved == nil {
				_, claimErr = claimCIRepair(root, pr)
			} else {
				_, claimErr = claimCIRepair(root, pr, reserved)
			}
			wantHold := kind == "same-run" || kind == "own-plus-other-document"
			if wantHold {
				if claimErr == nil || !strings.Contains(claimErr.Error(), "open session") {
					t.Fatalf("same-run hold lost: %v", claimErr)
				}
			} else if claimErr != nil {
				t.Fatalf("eligible repair held: %v", claimErr)
			}
		})
	}
}

func setRepairLimit(t *testing.T, root, projectID string, limit int) {
	t.Helper()
	if err := project.SetCIRepairLimit(root, projectID, &limit, ""); err != nil {
		t.Fatal(err)
	}
}

func setRepairClock(t *testing.T, now *time.Time) {
	t.Helper()
	prev := ciRepairNow
	ciRepairNow = func() time.Time { return *now }
	t.Cleanup(func() { ciRepairNow = prev })
}

func stampRepairCommit(t *testing.T, now time.Time) {
	t.Helper()
	t.Setenv("GIT_COMMITTER_DATE", now.Format(time.RFC3339))
}

func seedRepairClaim(t *testing.T, root, key string, a run.CIRepairAttempt, when time.Time) string {
	t.Helper()
	projectID, slug, _ := strings.Cut(key, "/")
	payload, err := json.Marshal(a)
	if err != nil {
		t.Fatal(err)
	}
	trailerstest.CommitTrailer(t, root, "claim", trailers.Block{Project: projectID, Run: slug, Workflow: sdlcWorkflow, CIRepair: string(payload), Consent: "dynamic"}.String(), when)
	return gittest.HeadSHA(t, root)
}
