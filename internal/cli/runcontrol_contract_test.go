package cli

import (
	"bytes"
	"errors"
	"fmt"
	"github.com/modulecollective/moe/internal/agent"
	"github.com/modulecollective/moe/internal/git/gittest"
	"github.com/modulecollective/moe/internal/refusal"
	"github.com/modulecollective/moe/internal/run"
	"github.com/modulecollective/moe/internal/runcontrol"
	"github.com/modulecollective/moe/internal/runsock"
	"github.com/modulecollective/moe/internal/serve"
	"github.com/modulecollective/moe/internal/trailers/trailerstest"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestFinishArrivingDuringOneStageKickApplies(t *testing.T) {
	root, _ := controlFixture(t)
	captured := stubOpenSdlcStage(t, nil)
	push := stubPushFromCascade(t, 0, nil)
	inner := openSdlcStage
	openSdlcStage = func(s, p, r string, h bool, o, e io.Writer) int {
		submitControl(t, root, runcontrol.KindFinish, "mid-turn-finish")
		return inner(s, p, r, h, o, e)
	}
	var out, errs bytes.Buffer
	code := rideRun(root, "moe", "change-auth", rideDynamic, true, &out, &errs)
	if code != 0 {
		t.Fatalf("kick=%d: %s", code, errs.String())
	}
	f, _ := controlRecord(t, root).Find("mid-turn-finish")
	if len(*push) != 1 || f.State != runcontrol.StateCompleted {
		t.Fatalf("Finish ignored at next boundary: dispatches=%+v pushes=%d receipt=%+v", *captured, len(*push), f)
	}
}

func TestOrphanedFinishUnrecordableReconcileStops(t *testing.T) {
	root, md := controlFixture(t)
	ownForTest(t, root)
	submitControl(t, root, runcontrol.KindFinish, "f1")
	if err := runcontrol.Settle(root, md.Project, md.ID, "f1", runcontrol.Settlement{State: runcontrol.StateApplied, Boundary: "stage code"}, "static"); err != nil {
		t.Fatal(err)
	}
	hooks := t.TempDir()
	if err := os.WriteFile(filepath.Join(hooks, "pre-commit"), []byte("#!/bin/sh\nexit 1\n"), 0755); err != nil {
		t.Fatal(err)
	}
	gittest.Run(t, root, "config", "core.hooksPath", hooks)
	var errs bytes.Buffer
	code := controlCheckpoint(root, md, "stage test", &errs)
	if code != exitYielded {
		t.Fatalf("admitted despite unreconciled applied Finish: code=%d record=%+v stderr=%s", code, controlRecord(t, root), errs.String())
	}
}

func TestPushedStatusDoesNotProveRepairFinishShipped(t *testing.T) {
	root, md := controlFixture(t)
	md.Status = run.StatusPushed
	if err := run.Save(root, md); err != nil {
		t.Fatal(err)
	}
	gittest.Run(t, root, "add", "projects/moe/runs/change-auth/run.json")
	gittest.Run(t, root, "commit", "-m", "push: prior shipment\n\nMoE-Run: change-auth\nMoE-Project: moe\nMoE-Status: pushed")
	ownForTest(t, root)
	submitControl(t, root, runcontrol.KindFinish, "repair-finish")
	if err := runcontrol.Settle(root, md.Project, md.ID, "repair-finish", runcontrol.Settlement{State: runcontrol.StateApplied, Boundary: "push"}, "dynamic"); err != nil {
		t.Fatal(err)
	}
	code := controlCheckpoint(root, md, "stage code", io.Discard)
	if code != exitYielded || controlRecord(t, root).Recovery == nil {
		t.Fatalf("old pushed status treated as new repair shipment: code=%d record=%+v", code, controlRecord(t, root))
	}
}

// A retired kind (a page or chat action from before park was removed)
// is refused before delivery, whether or not an owner answers, and
// records nothing.
func TestDeliverControlRefusesRetiredKind(t *testing.T) {
	root, md := controlFixture(t)
	before := gittest.HeadSHA(t, root)
	for _, live := range []bool{false, true} {
		if live {
			ownForTest(t, root)
		}
		got, note, err := deliverControl(root, md, runcontrol.Request{ID: "stale-park", Kind: "park"})
		if !errors.Is(err, runcontrol.ErrBadKind) || !refusal.Is(err) {
			t.Fatalf("live=%v: park = %+v %q %v; want a refused ErrBadKind", live, got, note, err)
		}
	}
	if gittest.HeadSHA(t, root) != before {
		t.Fatal("a refused park made a commit")
	}
	if _, err := os.Stat(filepath.Join(root, runcontrol.Path(md.Project, md.ID))); !os.IsNotExist(err) {
		t.Fatalf("a refused park wrote control.json: %v", err)
	}
}

// A run page rendered before park was removed still posts action=park.
// The web refuses it with 409 and records nothing, with or without a
// live owner endpoint.
func TestWebRefusesRetiredParkAction(t *testing.T) {
	root, md := controlFixture(t)
	srv, err := serve.New(serveOptions(root, io.Discard, io.Discard))
	if err != nil {
		t.Fatal(err)
	}
	before := gittest.HeadSHA(t, root)
	for _, live := range []bool{false, true} {
		if live {
			ownForTest(t, root)
			if runEndpoint(root, md.Project, md.ID) == nil {
				t.Fatal("owned run serves no endpoint")
			}
		}
		post := httptest.NewRequest("POST", "/run/moe/change-auth/control",
			strings.NewReader(url.Values{"action": {"park"}, "id": {"web-stale"}, "revision": {"0"}}.Encode()))
		post.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		rr := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rr, post)
		if rr.Code != http.StatusConflict || !strings.Contains(rr.Body.String(), "unknown request kind") {
			t.Fatalf("live=%v: POST park = %d: %s", live, rr.Code, rr.Body.String())
		}
	}
	if gittest.HeadSHA(t, root) != before {
		t.Fatal("a refused park made a commit")
	}
	if _, err := os.Stat(filepath.Join(root, runcontrol.Path(md.Project, md.ID))); !os.IsNotExist(err) {
		t.Fatalf("a refused park wrote control.json: %v", err)
	}
}

func TestHandoffNamesTheLiveOwnersConversation(t *testing.T) {
	root, md := controlFixture(t)
	for _, s := range []string{"build", "review"} {
		doc, _, err := run.EnsureDocument(root, md, s)
		if err != nil {
			t.Fatal(err)
		}
		doc.SetSession("codex", s+"-session")
	}
	if err := run.Save(root, md); err != nil {
		t.Fatal(err)
	}
	ownForTest(t, root)
	publishPhase(root, md, "agent running", "build", "")
	code, out, errs := runControl(t, "handoff", "moe/change-auth", "--id", "handoff-during-kickback")
	if code != 0 {
		t.Fatal(errs)
	}
	if !strings.Contains(out, "moe sdlc build moe/change-auth --agent codex") {
		t.Fatalf("handoff points at old review while build is active: %s", out)
	}
}

func TestLostAckNeverConfirmsAnUncommittedControl(t *testing.T) {
	root, md := controlFixture(t)
	ownForTest(t, root)
	oldTimeout := controlDialTimeout
	controlDialTimeout = 500 * time.Millisecond
	defer func() { controlDialTimeout = oldTimeout }()
	hooks := t.TempDir()
	entered, release := filepath.Join(hooks, "entered"), filepath.Join(hooks, "release")
	script := fmt.Sprintf("#!/bin/sh\ntouch '%s'\nwhile [ ! -f '%s' ]; do sleep 0.01; done\nexit 1\n", entered, release)
	if err := os.WriteFile(filepath.Join(hooks, "pre-commit"), []byte(script), 0755); err != nil {
		t.Fatal(err)
	}
	gittest.Run(t, root, "config", "core.hooksPath", hooks)
	defer os.WriteFile(release, nil, 0644)
	type result struct {
		r    runcontrol.Request
		note string
		err  error
	}
	done := make(chan result, 1)
	go func() {
		r, n, e := deliverControl(root, md, runcontrol.Request{ID: "lost-ack", Kind: runcontrol.KindPause})
		done <- result{r, n, e}
	}()
	deadline := time.After(5 * time.Second)
	for {
		if _, err := os.Stat(entered); err == nil {
			break
		}
		select {
		case <-deadline:
			t.Fatal("hook not reached")
		case <-time.After(10 * time.Millisecond):
		}
	}
	var got result
	select {
	case got = <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("no delivery result")
	}
	if err := os.WriteFile(release, nil, 0644); err != nil {
		t.Fatal(err)
	}
	runEndpoint(root, md.Project, md.ID).Checkpoint(func() bool { return true }, nil)
	f := controlRecord(t, root)
	if _, ok := f.Find("lost-ack"); !ok && got.err == nil {
		t.Fatalf("reported success for rolled-back control: receipt=%+v note=%s durable=%+v", got.r, got.note, f)
	}
}

func TestDirectPushHonoursHold(t *testing.T) {
	f := newPushFixture(t)
	f.rewindBranchToDefault()
	f.writeTestGate(noShipGate)
	if _, err := runcontrol.Submit(f.root, f.projectID, f.runID, runcontrol.Request{ID: "pause-before-push", Kind: runcontrol.KindPause}); err != nil {
		t.Fatal(err)
	}
	out, errs, code := f.runInRoot("sdlc", "push", f.projectID+"/"+f.runID)
	if code != exitYielded || f.reloadRun().Status != run.StatusInProgress {
		t.Fatalf("held run passed direct push: code=%d status=%s stdout=%s stderr=%s", code, f.reloadRun().Status, out, errs)
	}
}

func TestForcedPushReviewGateHonoursHold(t *testing.T) {
	f := newPushFixture(t)
	f.writeReviewGate(blockedPushReview)
	if _, err := runcontrol.Submit(f.root, f.projectID, f.runID, runcontrol.Request{ID: "pause-before-push", Kind: runcontrol.KindPause}); err != nil {
		t.Fatal(err)
	}
	mainBefore := f.originHead()
	out, errs, code := f.runInRoot("sdlc", "push", "--force", f.projectID+"/"+f.runID)
	if code != exitYielded || f.reloadRun().Status != run.StatusInProgress || f.originHead() != mainBefore ||
		f.originHasRef("refs/heads/"+f.branch) {
		t.Fatalf("held run passed forced push: code=%d status=%s stdout=%s stderr=%s", code, f.reloadRun().Status, out, errs)
	}
}

// After a review kickback, the last settled build turn supplies the
// conversation address while the run has no live owner.
func TestHandoffNamesTheLastSettledTurn(t *testing.T) {
	root, md := controlFixture(t)
	for _, s := range []string{"build", "review"} {
		doc, _, err := run.EnsureDocument(root, md, s)
		if err != nil {
			t.Fatal(err)
		}
		doc.SetSession("codex", s+"-session")
	}
	md.LastTurn = &run.Turn{Stage: "build", Agent: "codex"}
	if err := run.Save(root, md); err != nil {
		t.Fatal(err)
	}
	code, out, errs := runControl(t, "handoff", "moe/change-auth", "--id", "handoff-after-kickback")
	if code != 0 {
		t.Fatal(errs)
	}
	if !strings.Contains(out, "moe sdlc build moe/change-auth --agent codex") {
		t.Fatalf("handoff ignored the last settled turn: %s", out)
	}
	h, _ := controlRecord(t, root).Find("handoff-after-kickback")
	if h.Stage != "build" || h.Agent != "codex" {
		t.Fatalf("saved address = %s/%s, want build/codex", h.Stage, h.Agent)
	}
}

// Review round 2. A one-stage kick's finish continues from the successor
// of the stage that just settled: Workflow.Next still reports that stage
// as parked until its successor has a turn.
func TestFinishAfterOneStageKickDoesNotRepeatSettledStage(t *testing.T) {
	root, _ := controlFixture(t)
	captured := stubOpenSdlcStage(t, nil)
	push := stubPushFromCascade(t, 0, nil)
	inner := openSdlcStage
	openSdlcStage = func(s, p, r string, h bool, o, e io.Writer) int {
		if len(*captured) == 0 {
			submitControl(t, root, runcontrol.KindFinish, "mid-turn")
			trailerstest.CommitWorkTurnAt(t, root, p, r, "sdlc", s, time.Now())
		}
		return inner(s, p, r, h, o, e)
	}
	var errs bytes.Buffer
	if code := rideRun(root, "moe", "change-auth", rideDynamic, true, io.Discard, &errs); code != 0 {
		t.Fatalf("exit %d: %s", code, &errs)
	}
	if n := countInvocations(*captured, "design"); n != 1 {
		t.Fatalf("settled design dispatched %d times: %+v", n, *captured)
	}
	f, _ := controlRecord(t, root).Find("mid-turn")
	if len(*push) != 1 || f.State != runcontrol.StateCompleted {
		t.Fatalf("finish did not ship: pushes=%d receipt=%+v", len(*push), f)
	}
}

// A one-stage kick whose review closes blocked stops the finish there:
// finish obeys the gates and is not queued for another ride.
func TestFinishAfterOneStageKickStopsAtBlockedGate(t *testing.T) {
	root, md := controlFixture(t)
	writeReadyDesign(t, root, md)
	base := time.Now().Add(-time.Hour)
	for i, s := range []string{"design", "build"} { // parked at review
		trailerstest.CommitWorkTurnAt(t, root, md.Project, md.ID, "sdlc", s, base.Add(time.Duration(i)*time.Minute))
	}
	trailerstest.CommitAdvanceAt(t, root, md.Project, md.ID, "sdlc", "build", base.Add(2*time.Minute))
	writeStampedBuild(t, root, md)
	captured := stubOpenSdlcStage(t, nil)
	push := stubPushFromCascade(t, 0, nil)
	inner := openSdlcStage
	openSdlcStage = func(s, p, r string, h bool, o, e io.Writer) int {
		submitControl(t, root, runcontrol.KindFinish, "finish-blocked")
		canvas := filepath.Join(root, run.ContentPath(p, r, s))
		if err := os.MkdirAll(filepath.Dir(canvas), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(canvas, []byte("# Review\n\n## Gate\n\n```json\n{\"status\":\"blocked\"}\n```\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		return inner(s, p, r, h, o, e)
	}
	var errs bytes.Buffer
	if code := rideRun(root, "moe", "change-auth", rideDynamic, true, io.Discard, &errs); code != 0 {
		t.Fatalf("exit %d: %s", code, &errs)
	}
	f, _ := controlRecord(t, root).Find("finish-blocked")
	if len(*captured) != 1 || (*captured)[0].stage != "review" || len(*push) != 0 {
		t.Fatalf("walked past a blocked gate: dispatches=%+v pushes=%d", *captured, len(*push))
	}
	if f.State != runcontrol.StateFailed || !strings.Contains(f.Outcome, "gate blocked") {
		t.Fatalf("blocked gate not the finish's outcome: %+v", f)
	}
}

// A finish accepted during a full kick that then fails is completed as
// failed, not left accepted to widen a later invocation.
func TestFinishDuringFailedFullKickSettles(t *testing.T) {
	root, _ := controlFixture(t)
	stubOpenSdlcStage(t, map[string]int{"build": 1})
	inner := openSdlcStage
	openSdlcStage = func(s, p, r string, h bool, o, e io.Writer) int {
		if s == "design" {
			submitControl(t, root, runcontrol.KindFinish, "finish-during-failure")
		}
		return inner(s, p, r, h, o, e)
	}
	if code := rideRun(root, "moe", "change-auth", rideDynamic, false, io.Discard, io.Discard); code != 1 {
		t.Fatalf("want stage failure, got %d", code)
	}
	f, _ := controlRecord(t, root).Find("finish-during-failure")
	if f.State != runcontrol.StateFailed {
		t.Fatalf("failed kick retained reusable finish authority: %+v", f)
	}
}

// A handoff during a stage's first turn names the conversation the live
// owner is running, though canonical metadata has no session for it yet.
func TestHandoffDuringFirstStageTurn(t *testing.T) {
	root, md := controlFixture(t)
	doc, _, err := run.EnsureDocument(root, md, "design")
	if err != nil {
		t.Fatal(err)
	}
	doc.SetSession("claude", "prior-design-session")
	md.LastTurn = &run.Turn{Stage: "design", Agent: "claude"}
	if err := run.Save(root, md); err != nil {
		t.Fatal(err)
	}
	ownForTest(t, root)
	publishRun(root, md.Project, md.ID, func(s *runsock.Status) {
		s.Phase, s.Stage, s.Agent = runsock.PhaseRunning, "build", "codex"
	})
	code, out, errs := runControl(t, "handoff", "moe/change-auth", "--id", "first-build-handoff")
	if code != 0 {
		t.Fatal(errs)
	}
	if !strings.Contains(out, "moe sdlc build moe/change-auth --agent codex") {
		t.Fatalf("live first build turn ignored: %s", out)
	}
	if h := controlRecord(t, root).Hold; h == nil || h.Stage != "build" || h.Agent != "codex" {
		t.Fatalf("hold saved the wrong address: %+v", h)
	}
}

// Review round 3. A finish accepted during the operator's typed cascade
// that then fails is completed as failed, so a later kick runs as the
// one stage it asked for rather than shipping under the stale finish.
func TestFinishDuringFailedTypedCascadeSettles(t *testing.T) {
	root, md := controlFixture(t)
	exits := map[string]int{"build": 1}
	stubOpenSdlcStage(t, exits)
	push := stubPushFromCascade(t, 0, nil)
	inner := openSdlcStage
	openSdlcStage = func(s, p, r string, h bool, o, e io.Writer) int {
		if s == "design" {
			submitControl(t, root, runcontrol.KindFinish, "finish-typed")
		}
		return inner(s, p, r, h, o, e)
	}
	if code := dispatchCascade("!!", "design", root, md, io.Discard, io.Discard); code != 1 {
		t.Fatalf("want stage failure, got %d", code)
	}
	f, _ := controlRecord(t, root).Find("finish-typed")
	if f.State != runcontrol.StateFailed || !strings.Contains(f.Outcome, "build stopped") {
		t.Fatalf("failed typed cascade retained reusable finish authority: %+v", f)
	}
	delete(exits, "build")
	if code := rideRun(root, "moe", "change-auth", rideDynamic, true, io.Discard, io.Discard); code != 0 {
		t.Fatalf("later kick exit %d", code)
	}
	if len(*push) != 0 {
		t.Fatalf("later one-stage kick shipped under a stale finish: pushes=%d", len(*push))
	}
}

// failingAgent runs a real turn (canvas written, session settled) and
// then reports failure, as a backend that crashed after its edits would.
type failingAgent struct{ *fakeAgent }

func (f *failingAgent) Execute(r agent.Request) (string, error) {
	id, err := f.fakeAgent.Execute(r)
	if err != nil {
		return id, err
	}
	return id, errors.New("agent failed after its turn")
}

// A finish asked during a stage entered on its own has that stage's
// failure as its outcome: no outer walk is left to record it, and a later
// one-stage kick must not ship under it.
func TestFinishDuringFailedStandaloneStageSettles(t *testing.T) {
	root, fake := setupResumeFixture(t, "failing")
	t.Chdir(root)
	t.Setenv("MOE_SERVE_AGENT", "")
	t.Setenv("MOE_SERVE_DYNAMIC", "")
	agent.Unregister("failing")
	agent.Register("failing", &failingAgent{fake})
	var errs bytes.Buffer
	code := runStageSession("tele", "fix-it", "design", stageSessionOpts{
		Agent: "failing", OnAgentStart: func() {
			if _, err := runcontrol.Submit(root, "tele", "fix-it", runcontrol.Request{ID: "during-stage", Kind: runcontrol.KindFinish}); err != nil {
				t.Fatal(err)
			}
		},
	}, io.Discard, &errs)
	if code != 1 || len(fake.execCalls) != 1 {
		t.Fatalf("want one real failed turn: code=%d calls=%d stderr=%s", code, len(fake.execCalls), errs.String())
	}
	rec, err := runcontrol.Load(root, "tele", "fix-it")
	if err != nil {
		t.Fatal(err)
	}
	if r, _ := rec.Find("during-stage"); r.State != runcontrol.StateFailed || !strings.Contains(r.Outcome, "design stopped") {
		t.Fatalf("failed standalone stage left the finish open: %+v", r)
	}
	stubOpenSdlcStage(t, nil)
	push := stubPushFromCascade(t, 0, nil)
	rideRun(root, "tele", "fix-it", rideDynamic, true, io.Discard, &errs)
	if len(*push) != 0 {
		t.Fatalf("later one-stage kick shipped under a failed finish: pushes=%d", len(*push))
	}
}

// A finish asked during a CI repair that stops before its push has that
// stop as its outcome, and a later pickup finds nothing to widen.
func TestFinishDuringFailedCIRepairSettles(t *testing.T) {
	for _, tc := range []struct {
		name  string
		code  int // the repair's build stage
		stage string
	}{
		{"build fails", 1, "build"},
		{"build no change", 0, "build"},
		{"review gate blocks", 0, "review"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newPushFixture(t)
			t.Chdir(f.root)
			t.Setenv("MOE_HOME", f.root)
			md, err := run.Load(f.root, f.projectID, f.runID)
			if err != nil {
				t.Fatal(err)
			}
			md.Status = run.StatusPushed
			if err := run.Save(f.root, md); err != nil {
				t.Fatal(err)
			}
			gittest.Run(t, f.root, "add", run.Dir(md.Project, md.ID))
			gittest.Run(t, f.root, "commit", "-m", "push: prior shipment\n\nMoE-Run: "+md.ID+"\nMoE-Project: "+md.Project+"\nMoE-Status: pushed")
			rel, err := ownRun(f.root, md.Project, md.ID, true)
			if err != nil {
				t.Fatal(err)
			}
			defer rel()
			observedHead := cloneTip(t, f.clonePath, md.ID)
			old := runStageSession
			t.Cleanup(func() { runStageSession = old })
			runStageSession = func(p, r, d string, _ stageSessionOpts, _, _ io.Writer) int {
				if d == "review" {
					commitReviewCanvas(t, f.root, md, escalatedReviewCanvas)
					return 0
				}
				if _, err := runcontrol.Submit(f.root, p, r, runcontrol.Request{ID: "during-repair", Kind: runcontrol.KindFinish}); err != nil {
					t.Fatal(err)
				}
				if tc.code == 0 {
					writeStampedBuild(t, f.root, md)
				}
				if tc.stage == "review" {
					gittest.Run(t, f.clonePath, "commit", "--allow-empty", "-m", "repair")
				}
				return tc.code
			}
			push := stubPushFromCascade(t, 0, nil)
			// A review that blocks, or a build that finds nothing to
			// ship, parks the repair, but the finish settles on the real
			// stop (exit 1), not on the park.
			want := 1
			if tc.code == 0 {
				want = exitParked
			}
			if code := driveCIRepair(f.root, md, redPR(md.Project+"/"+md.ID, observedHead), io.Discard, io.Discard); code != want {
				t.Fatalf("repair exit %d, want %d", code, want)
			}
			rec, err := runcontrol.Load(f.root, md.Project, md.ID)
			if err != nil {
				t.Fatal(err)
			}
			if r, _ := rec.Find("during-repair"); r.State != runcontrol.StateFailed || !strings.Contains(r.Outcome, tc.stage+" stopped (exit 1)") {
				t.Fatalf("failed repair left the finish open: %+v", r)
			}
			if _, ok := openFinish(f.root, md); ok || len(*push) != 0 {
				t.Fatalf("failed repair left a finish to widen later pickup (pushes=%d)", len(*push))
			}
		})
	}
}

// A failed finish whose receipt cannot be committed grants nothing: the
// receipt is kept locally, the next owner records it before admitting
// work — or refuses while it still cannot — and never ships under it.
func TestFinishFailedReceiptCannotReplay(t *testing.T) {
	for _, tc := range []struct {
		name      string
		hookStays bool
	}{
		{"commit recovers", false},
		{"commit still refused", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root, md := controlFixture(t)
			exits := map[string]int{"build": 1}
			stubOpenSdlcStage(t, exits)
			push := stubPushFromCascade(t, 0, nil)
			refuseFailedReceipts(t, root)
			inner := openSdlcStage
			openSdlcStage = func(s, p, r string, h bool, o, e io.Writer) int {
				if s == "design" {
					submitControl(t, root, runcontrol.KindFinish, "failure-receipt")
				}
				return inner(s, p, r, h, o, e)
			}
			var errs bytes.Buffer
			if code := dispatchCascade("!!", "design", root, md, io.Discard, &errs); code != 1 {
				t.Fatalf("want code's failure, got %d", code)
			}
			if r, _ := controlRecord(t, root).Find("failure-receipt"); r.State != runcontrol.StateAccepted {
				t.Fatalf("fixture: the hook should have refused the receipt: %+v", r)
			}
			if _, ok := openFinish(root, md); ok {
				t.Fatal("a finish whose failure is known but unrecorded reads as open")
			}
			if !tc.hookStays {
				gittest.Run(t, root, "config", "--unset", "core.hooksPath")
			}
			delete(exits, "build")
			later := rideRun(root, md.Project, md.ID, rideDynamic, true, io.Discard, &errs)
			if len(*push) != 0 {
				t.Fatalf("later kick shipped under the stale grant: pushes=%d stderr=%s", len(*push), errs.String())
			}
			r, _ := controlRecord(t, root).Find("failure-receipt")
			owed, err := runcontrol.Unrecorded(root, md.Project, md.ID)
			if err != nil {
				t.Fatal(err)
			}
			if tc.hookStays {
				if later != exitYielded || len(owed) != 1 {
					t.Fatalf("want the later kick to refuse while the receipt is owed: exit=%d owed=%v", later, owed)
				}
				return
			}
			if r.State != runcontrol.StateFailed || !strings.Contains(r.Outcome, "build stopped") || len(owed) != 0 {
				t.Fatalf("later owner did not record the owed receipt: %+v owed=%v", r, owed)
			}
		})
	}
}
