package cli

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/modulecollective/moe/internal/git/gittest"
	"github.com/modulecollective/moe/internal/project"
)

// setMode flips a project's mode the way the CLI verb does, minus the
// journal push (fixtures have no remote).
func setMode(t *testing.T, root, projectID string, mode project.Mode) {
	t.Helper()
	if err := project.SetMode(root, projectID, mode); err != nil {
		t.Fatal(err)
	}
	// The flip is an operator commit landing milliseconds before the gate
	// looks, which is exactly the shape the quiet window holds. True of a
	// real board too; it just isn't what these tests are about.
	backdateHead(t, root, time.Hour)
}

// asClock runs fn as the heartbeat's own child. The mode binds the
// clock, so nothing below fires without it.
func asClock(fn func()) {
	defer withClockInvoked()()
	fn()
}

// --- the verb ---------------------------------------------------------

// TestProjectModeVerbReadsAndSets: no argument is the question, an
// argument is the command — the shape the operator reaches for far more
// often to ask than to change.
func TestProjectModeVerbReadsAndSets(t *testing.T) {
	root := spawnFixture(t)

	var out, errb bytes.Buffer
	if code := Run([]string{"project", "mode", "moe"}, &out, &errb); code != 0 {
		t.Fatalf("exit=%d stderr=%q", code, errb.String())
	}
	if got := out.String(); got != "moe: auto\n" {
		t.Errorf("read on a fresh project = %q, want auto", got)
	}

	out.Reset()
	if code := Run([]string{"project", "mode", "moe", "paused"}, &out, &errb); code != 0 {
		t.Fatalf("exit=%d stderr=%q", code, errb.String())
	}
	if mode, err := project.ReadMode(root, "moe"); err != nil || mode != project.ModePaused {
		t.Fatalf("ReadMode = %q, %v; want paused", mode, err)
	}

	out.Reset()
	if code := Run([]string{"project", "mode", "moe"}, &out, &errb); code != 0 {
		t.Fatalf("exit=%d stderr=%q", code, errb.String())
	}
	if got := out.String(); got != "moe: paused\n" {
		t.Errorf("read after the set = %q, want paused", got)
	}
}

// TestProjectModeVerbRefusesJunk: a mode nobody recognises is exactly
// the case where guessing would arm the machine.
func TestProjectModeVerbRefusesJunk(t *testing.T) {
	root := spawnFixture(t)
	for _, args := range [][]string{
		{"project", "mode", "moe", "snooze"},
		{"project", "mode", "moe", "safe"},
		{"project", "mode", "moe", "SAFE"},
		{"project", "mode"},
		{"project", "mode", "moe", "auto", "extra"},
	} {
		var out, errb bytes.Buffer
		if code := Run(args, &out, &errb); code == 0 {
			t.Errorf("%v exited 0; stdout=%q", args, out.String())
		}
	}
	if mode, _ := project.ReadMode(root, "moe"); mode != project.ModeAuto {
		t.Errorf("a rejected mode must not have been written: %q", mode)
	}
}

// --- the gate ---------------------------------------------------------

// TestPausedProjectIsNeverSwept is the whole of what paused promises:
// not even the read that would decide to sweep.
func TestPausedProjectIsNeverSwept(t *testing.T) {
	root := quietFixture(t)
	groomFixture(t, root, "fix-a")
	setMode(t, root, "moe", project.ModePaused)
	g := newHeartbeatGate(root)

	decisions := dueDecisions(t, g, testTick)
	if got := sweepIDs(decisions); len(got) != 0 {
		t.Errorf("due = %v on a paused project, want none", got)
	}
	if got := reasonFor(decisions, "moe"); got != "paused" {
		t.Errorf("reason = %q, want %q", got, "paused")
	}
	// Not held: the operator chose this state, so a held row every tick
	// would be the panel nagging about a decision. The mode badge
	// carries the visibility instead.
	if heldFor(decisions, "moe") {
		t.Error("a paused project must collapse into the quiet count, not earn a held row")
	}
}

// TestUnpausingSummonsASweepOffItsOwnCommit is why SetMode commits
// trailer-free on main rather than writing project.json quietly: the
// flip moves the project's journal tip, so the un-pause *is* the delta
// the moved leg fires on and newly licensed work starts without anyone
// remembering to pulse.
//
// Driven from a warm cursor — a serve that swept this project before the
// pause — because that is the shape the claim is about. A gate that
// first sees the project while it is paused has no cursor to compare
// against, so its first tick after the flip lazily seeds one instead;
// nothing is stranded by that, since anything the operator then does is
// itself another commit.
func TestUnpausingSummonsASweepOffItsOwnCommit(t *testing.T) {
	root := quietFixture(t)
	groomFixture(t, root, "fix-a")
	g := newHeartbeatGate(root)

	if got := sweepIDs(dueDecisions(t, g, testTick)); len(got) != 1 {
		t.Fatalf("fixture: the board should be sweepable before the pause, got %v", got)
	}
	g.Swept("moe", true)
	if got := sweepIDs(dueDecisions(t, g, testTick)); len(got) != 0 {
		t.Fatalf("fixture: a swept tip should stand down, got %v", got)
	}

	setMode(t, root, "moe", project.ModePaused)
	if got := reasonFor(dueDecisions(t, g, testTick), "moe"); got != "paused" {
		t.Fatalf("reason = %q, want paused", got)
	}

	setMode(t, root, "moe", project.ModeAuto)
	decisions := dueDecisions(t, g, testTick)
	if got := sweepIDs(decisions); len(got) != 1 || got[0] != "moe" {
		t.Fatalf("due = %v after the un-pause, want [moe] — the flip is its own delta", got)
	}
	if got := reasonFor(decisions, "moe"); !strings.Contains(got, "journal moved") {
		t.Errorf("reason = %q, want the moved leg — the mode commit is the move", got)
	}
}

// TestRetiredSafeModeReadsAsPaused: safe mode is gone, and a project.json
// still carrying `"mode": "safe"` — or any word the write path would
// refuse — brakes rather than arms. Written by hand, since SetMode now
// refuses the word.
func TestRetiredSafeModeReadsAsPaused(t *testing.T) {
	root := quietFixture(t)
	key := "moe/" + groomFixture(t, root, "fix-a")["fix-a"]
	path := filepath.Join(root, "projects", "moe", "project.json")
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	edited := strings.Replace(string(raw), "{", `{"mode":"safe",`, 1)
	if err := os.WriteFile(path, []byte(edited), 0o644); err != nil {
		t.Fatal(err)
	}
	gittest.Run(t, root, "add", "--", path)
	gittest.Commit(t, root, "operator: hand-edit project.json")
	backdateHead(t, root, time.Hour)

	decisions := dueDecisions(t, newHeartbeatGate(root), testTick)
	if got := sweepIDs(decisions); len(got) != 0 {
		t.Errorf("due = %v on a project left at safe, want none", got)
	}
	if got := reasonFor(decisions, "moe"); got != "paused" {
		t.Errorf("reason = %q, want %q", got, "paused")
	}
	sc := mustPulseScan(t, root)
	asClock(func() {
		if got := modeHold(root, sc.byKey[key]); got != "is held by paused mode — the project starts nothing on its own" {
			t.Errorf("modeHold = %q, want the paused phrase", got)
		}
	})
}
