package cli

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/modulecollective/moe/internal/agent"
	"github.com/modulecollective/moe/internal/git/gittest"
	"github.com/modulecollective/moe/internal/run"
	"github.com/modulecollective/moe/internal/trailers/trailerstest"
)

// fakeExecCall records one dispatch into the fake agent's executor
// methods. cwd is the value stage.go threaded into the request as the
// stable per-document working directory; sessionID / newSession are the
// resume-vs-mint decision the two-turn wiring produces.
type fakeExecCall struct {
	method     string // "Execute" or "ExecuteOneShot"
	sessionID  string
	newSession bool
	cwd        string
	model      string
	title      string // agent.Request.Title; one-shot requests carry none
	// scratch is the TMPDIR the turn handed the agent; the fake leaves
	// a nested file there so the turn's cleanup has something to remove.
	scratch string
}

// fakeProbe records one TranscriptExists / RestoreTranscript pre-flight.
type fakeProbe struct {
	sessionID string
	cwd       string
}

// fakeAgent is a test double for agent.Agent. It records the executor
// dispatches and the resume pre-flight probes so a two-turn drive can
// assert the wiring around sessionDocCwd: that turn 2 pre-flights
// TranscriptExists against the same cwd turn 1 ran under, and that the
// dispatch takes the resume branch rather than re-minting. It writes the
// canvas on every turn so session.Close's canvas-unchanged guard passes
// (a no-op turn would refuse to close and never land run.json on main,
// so turn 2 would never see the committed session). The fixed agent
// stubs the five-method Agent interface — no claude/codex subprocess.
type fakeAgent struct {
	// canvasRel is the canvas path relative to the (worktree) root the
	// executor methods receive. Written each turn with unique content so
	// the canvas genuinely moves and Close's guard is satisfied.
	canvasRel    string
	canvasSuffix string // optional stage gate appended after the turn header
	// transcriptFound is what TranscriptExists reports. The two-turn
	// resume tests want the hit branch (resume), so they set it true.
	transcriptFound bool
	// oneShotErr is what ExecuteOneShot returns after writing the
	// canvas — nil for the resume tests, a *agent.TimeoutError for the
	// timeout-stamp test. The canvas is written either way, mirroring a
	// real kill: the agent had already edited before the deadline hit.
	oneShotErr error
	// files, when set, runs in the worktree root after the canvas write
	// on a one-shot turn — what the agent filed before oneShotErr.
	files func(root string) error

	writes int // bumps the canvas body each turn so it differs from main

	execCalls []fakeExecCall
	probes    []fakeProbe
	restores  []fakeProbe
}

func (f *fakeAgent) writeCanvas(root string) error {
	f.writes++
	p := filepath.Join(root, f.canvasRel)
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		return err
	}
	return os.WriteFile(p, fmt.Appendf(nil, "# fake turn %d\n%s", f.writes, f.canvasSuffix), 0o644)
}

func (f *fakeAgent) Execute(r agent.Request) (string, error) {
	f.execCalls = append(f.execCalls, fakeExecCall{
		method:     "Execute",
		sessionID:  r.SessionID,
		newSession: r.NewSession,
		cwd:        r.SessionCwd,
		model:      r.Model,
		title:      r.Title,
		scratch:    leaveScratch(r.ExtraEnv),
	})
	if err := f.writeCanvas(r.Root); err != nil {
		return "", err
	}
	// Interactive claude echoes the session id it was handed.
	return r.SessionID, nil
}

func (f *fakeAgent) ExecuteOneShot(r agent.OneShotRequest) (string, error) {
	f.execCalls = append(f.execCalls, fakeExecCall{
		method:  "ExecuteOneShot",
		cwd:     r.SessionCwd,
		model:   r.Model,
		scratch: leaveScratch(r.ExtraEnv),
	})
	if err := f.writeCanvas(r.Root); err != nil {
		return "", err
	}
	if f.files != nil {
		if err := f.files(r.Root); err != nil {
			return "", err
		}
	}
	// OneShotRequest carries no session id (claude headless mints its
	// own and stage.go reads it back). Returning "" exercises the
	// "no re-mint reported" branch, so the session keeps the UUID
	// commitSessionStart already committed — which is what turn 2
	// resumes against. The id-rediscovery path has its own coverage in
	// the claude executor package; this harness pins the cwd-and-resume
	// wiring, not id minting.
	return "", f.oneShotErr
}

// leaveScratch returns the TMPDIR env hands the agent (the last entry
// wins, as for a real subprocess) and leaves a nested file under it.
func leaveScratch(env []string) string {
	dir := ""
	for _, kv := range env {
		if v, ok := strings.CutPrefix(kv, "TMPDIR="); ok {
			dir = v
		}
	}
	if dir != "" {
		nested := filepath.Join(dir, "left", "behind")
		if os.MkdirAll(nested, 0o700) == nil {
			os.WriteFile(filepath.Join(nested, "file"), []byte("scratch"), 0o600)
		}
	}
	return dir
}

func (f *fakeAgent) TranscriptSessionID(path string) (string, error) { return "", nil }

func (f *fakeAgent) CopyTranscript(sessionID, cwd, dest string) (bool, error) {
	return false, nil
}

func (f *fakeAgent) TranscriptExists(sessionID, cwd string) (bool, error) {
	f.probes = append(f.probes, fakeProbe{sessionID: sessionID, cwd: cwd})
	return f.transcriptFound, nil
}

func (f *fakeAgent) RestoreTranscript(sessionID, cwd, mirrorPath string) (agent.RestoreOutcome, error) {
	f.restores = append(f.restores, fakeProbe{sessionID: sessionID, cwd: cwd})
	return agent.RestoreOutcome{Result: agent.RestoreMissing}, nil
}

// setupResumeFixture builds a bureaucracy with a seeded sdlc run and
// registers a fakeAgent under name. Returns the root and the fake so the
// caller can drive turns and inspect the recorded calls.
func setupResumeFixture(t *testing.T, name string) (string, *fakeAgent) {
	t.Helper()
	root := newMoeHome(t)
	t.Setenv("MOE_FORCE_AGENT", "") // don't let a stray env override opts.Agent
	t.Setenv("NO_COLOR", "1")
	trailerstest.SeedRun(t, root, "tele", "fix-it", "sdlc", run.StatusInProgress)

	fake := &fakeAgent{
		canvasRel:       run.ContentPath("tele", "fix-it", "design"),
		transcriptFound: true,
	}
	agent.Register(name, fake)
	t.Cleanup(func() { agent.Unregister(name) })
	return root, fake
}

// driveDesignTurn runs one design-stage turn end-to-end against the
// fake agent. SkipNextStage suppresses the interactive post-turn prompt
// (orthogonal to the resume wiring under test) so the turn never blocks
// on stdin; headless turns skip it structurally regardless.
func driveDesignTurn(t *testing.T, fakeName string, headless bool) {
	t.Helper()
	if code := driveDesignTurnCode(t, fakeName, headless); code != 0 {
		t.Fatalf("design turn exited %d", code)
	}
}

// driveDesignTurnCode is driveDesignTurn for callers that expect a
// failing turn — a fake whose executor returns an error exits non-zero
// by design, and the turn's commit is what they're inspecting.
func driveDesignTurnCode(t *testing.T, fakeName string, headless bool) int {
	t.Helper()
	var stdout, stderr bytes.Buffer
	code := runStageSession("tele", "fix-it", "design", stageSessionOpts{
		Agent:         fakeName,
		Headless:      headless,
		SkipNextStage: true,
	}, &stdout, &stderr)
	t.Logf("design turn exited %d\nstdout:\n%s\nstderr:\n%s", code, stdout.String(), stderr.String())
	return code
}

// TestTwoTurnInteractiveResumePreflightsSameCwd is the headline
// regression for this run: drive two interactive design turns against a
// fake agent and assert the resume wiring around sessionDocCwd holds
// end-to-end. Turn 1 is a fresh session (mint, no pre-flight). Turn 2
// must pre-flight TranscriptExists against the *same* cwd turn 1
// dispatched under, find the transcript, and resume the same session id
// rather than re-mint. The cwd-stability invariant is unit-pinned by
// TestSessionDocCwdIsStableAcrossTurns; this test pins that BuildSpec /
// dispatch actually thread that stable cwd through a real two-turn
// sequence — the wiring that churned in the reverted "re-entry turn"
// commit and the recent stable-cwd fix.
func TestTwoTurnInteractiveResumePreflightsSameCwd(t *testing.T) {
	root, fake := setupResumeFixture(t, "fake-two-turn-resume")

	driveDesignTurn(t, "fake-two-turn-resume", false)
	driveDesignTurn(t, "fake-two-turn-resume", false)

	if len(fake.execCalls) != 2 {
		t.Fatalf("want 2 executor dispatches, got %d: %+v", len(fake.execCalls), fake.execCalls)
	}
	t1, t2 := fake.execCalls[0], fake.execCalls[1]

	if t1.method != "Execute" || t2.method != "Execute" {
		t.Fatalf("want both turns interactive Execute, got %q then %q", t1.method, t2.method)
	}
	if !t1.newSession {
		t.Errorf("turn 1 should be a fresh session (NewSession=true)")
	}
	if t2.newSession {
		t.Errorf("turn 2 should resume (NewSession=false), not re-mint")
	}

	wantCwd := sessionDocCwd(root, "tele", "fix-it", "design")
	if t1.cwd != wantCwd {
		t.Errorf("turn 1 dispatch cwd = %q, want %q", t1.cwd, wantCwd)
	}
	if t2.cwd != t1.cwd {
		t.Errorf("dispatch cwd churned across turns: turn1=%q turn2=%q", t1.cwd, t2.cwd)
	}
	if t2.sessionID == "" || t2.sessionID != t1.sessionID {
		t.Errorf("turn 2 resumed session %q, want same as turn 1 %q", t2.sessionID, t1.sessionID)
	}
	// Both launches, new and resumed, carry the stage title the banner
	// and the Rex status record use, so the backend can name the pane.
	for i, c := range []fakeExecCall{t1, t2} {
		if want := "tele/fix-it sdlc:design"; c.title != want {
			t.Errorf("turn %d launched under title %q, want %q", i+1, c.title, want)
		}
	}

	// The pre-flight fires only on the resume turn, against the same
	// (session, cwd) the dispatch uses.
	if len(fake.probes) != 1 {
		t.Fatalf("want exactly 1 TranscriptExists pre-flight (turn 2 only), got %d: %+v", len(fake.probes), fake.probes)
	}
	if fake.probes[0].cwd != wantCwd {
		t.Errorf("pre-flight cwd = %q, want %q (the cwd turn 1 wrote under)", fake.probes[0].cwd, wantCwd)
	}
	if fake.probes[0].sessionID != t1.sessionID {
		t.Errorf("pre-flight probed session %q, want turn-1 session %q", fake.probes[0].sessionID, t1.sessionID)
	}
	if len(fake.restores) != 0 {
		t.Errorf("transcript was found; RestoreTranscript should not have been called: %+v", fake.restores)
	}
}

// TestStageTurnPreservesPulledRunState is the regression for the
// reload-after-auto-pull fix. runStageSession loads run.json from the
// canonical root at entry — before openStageSession takes the repolock
// and runs sync.AutoPull. A pull that brings newer run state from
// another machine used to be silently clobbered: BuildSpec rode the
// pre-pull struct and the turn commit wrote it back over the pulled
// fields.
//
// The setup models two machines sharing an origin. Machine A commits
// run state the turn under test never touches — a resumable design
// session id (S_A) and a marker build session (S_C) — and pushes it.
// Machine B then drives one design turn: its entry load misses both
// (they aren't on B's main yet), AutoPull brings them in, and the fix
// reloads the pulled struct at the top of BuildSpec. The turn must
// resume S_A rather than re-mint, and the committed run.json must still
// carry both S_A and S_C afterwards.
//
// Without the fix both assertions fail: EnsureDocument on the stale
// (empty-Documents) entry struct mints a third session id and the turn
// commit drops A's entries. Document entries, not md.Agent, carry the
// preservation signal deliberately — a pulled agent switch would
// redirect dispatch to an unregistered backend; the whole-struct reload
// preserves Agent by the same mechanism the build marker proves.
func TestStageTurnPreservesPulledRunState(t *testing.T) {
	const (
		sessionA = "aaaaaaaa-1111-4aaa-8aaa-aaaaaaaaaaaa" // resumable design session minted on machine A
		sessionC = "cccccccc-3333-4ccc-8ccc-cccccccccccc" // marker on a doc the turn never touches
	)

	root, fake := setupResumeFixture(t, "fake-pulled-run-state")

	// Give B's root main an origin and push the seeded state, so
	// AutoPull has an upstream to rebase onto (it no-ops without one).
	origin := gittest.InitBare(t)
	gittest.Run(t, root, "remote", "add", "origin", origin)
	gittest.Run(t, root, "push", "-u", "origin", "main")

	// Machine A: a second clone that advances run.json with state B
	// hasn't seen, then pushes it to origin.
	machineA := filepath.Join(t.TempDir(), "machineA")
	gittest.Run(t, t.TempDir(), "clone", origin, machineA)
	mdA, err := run.Load(machineA, "tele", "fix-it")
	if err != nil {
		t.Fatalf("machine A load run: %v", err)
	}
	mdA.Documents["design"] = &run.Document{Sessions: map[string]string{"fake-pulled-run-state": sessionA}}
	mdA.Documents["build"] = &run.Document{Sessions: map[string]string{"fake-pulled-run-state": sessionC}}
	if err := run.Save(machineA, mdA); err != nil {
		t.Fatalf("machine A save run: %v", err)
	}
	gittest.Commit(t, machineA, "work: machine A advances run state")
	gittest.Run(t, machineA, "push", "origin", "main")

	// Machine B: one design turn. Interactive (Execute) so the dispatch
	// records the session id it resumed; the resume-vs-mint decision is
	// mode-independent.
	driveDesignTurn(t, "fake-pulled-run-state", false)

	if len(fake.execCalls) != 1 {
		t.Fatalf("want 1 executor dispatch, got %d: %+v", len(fake.execCalls), fake.execCalls)
	}
	call := fake.execCalls[0]
	if call.newSession {
		t.Errorf("turn re-minted (NewSession=true); it should have resumed the pulled session %s", sessionA)
	}
	if call.sessionID != sessionA {
		t.Errorf("dispatch resumed session %q, want the pulled id %q", call.sessionID, sessionA)
	}

	// The committed run.json on B's main must retain both pulled
	// entries — the reloaded struct is what the turn commit wrote back.
	md, err := run.Load(root, "tele", "fix-it")
	if err != nil {
		t.Fatalf("reload run after turn: %v", err)
	}
	if got := md.Documents["design"]; got == nil || got.Sessions["fake-pulled-run-state"] != sessionA {
		t.Errorf("design session after turn = %+v, want %q (pulled id preserved)", got, sessionA)
	}
	if got := md.Documents["build"]; got == nil || got.Sessions["fake-pulled-run-state"] != sessionC {
		t.Errorf("build marker after turn = %+v, want %q (untouched pulled entry preserved)", got, sessionC)
	}
}

// TestHeadlessThenInteractiveResumesSameCwd pins the headless →
// interactive transition: a cascade-driven headless turn 1 (dispatched
// via ExecuteOneShot) followed by an operator-driven interactive turn 2
// (Execute) must land in the same encoded-cwd bucket and resume the
// session committed at turn 1 rather than re-mint. Both executor entry
// points thread SessionCwd identically; this is the test that proves it
// across the mode switch.
func TestHeadlessThenInteractiveResumesSameCwd(t *testing.T) {
	root, fake := setupResumeFixture(t, "fake-headless-to-interactive")

	driveDesignTurn(t, "fake-headless-to-interactive", true)  // headless
	driveDesignTurn(t, "fake-headless-to-interactive", false) // interactive

	if len(fake.execCalls) != 2 {
		t.Fatalf("want 2 executor dispatches, got %d: %+v", len(fake.execCalls), fake.execCalls)
	}
	t1, t2 := fake.execCalls[0], fake.execCalls[1]

	if t1.method != "ExecuteOneShot" {
		t.Errorf("turn 1 should dispatch headless via ExecuteOneShot, got %q", t1.method)
	}
	if t2.method != "Execute" {
		t.Errorf("turn 2 should dispatch interactive via Execute, got %q", t2.method)
	}

	wantCwd := sessionDocCwd(root, "tele", "fix-it", "design")
	if t1.cwd != wantCwd {
		t.Errorf("headless turn cwd = %q, want %q", t1.cwd, wantCwd)
	}
	if t2.cwd != t1.cwd {
		t.Errorf("cwd churned across the headless→interactive switch: headless=%q interactive=%q", t1.cwd, t2.cwd)
	}
	if t2.newSession {
		t.Errorf("interactive turn 2 should resume (NewSession=false), not re-mint")
	}

	// Turn 2 must resume the session that landed on main after turn 1.
	md, err := run.Load(root, "tele", "fix-it")
	if err != nil {
		t.Fatalf("reload run after headless turn: %v", err)
	}
	committed := md.Documents["design"].Sessions["fake-headless-to-interactive"]
	if t2.sessionID != committed {
		t.Errorf("turn 2 resumed %q, want the session committed after turn 1 %q", t2.sessionID, committed)
	}

	if len(fake.probes) != 1 {
		t.Fatalf("want exactly 1 TranscriptExists pre-flight (turn 2 only), got %d: %+v", len(fake.probes), fake.probes)
	}
	if fake.probes[0].cwd != wantCwd {
		t.Errorf("pre-flight cwd = %q, want %q", fake.probes[0].cwd, wantCwd)
	}
}
