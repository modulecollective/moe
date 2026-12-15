package cli

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/modulecollective/moe/internal/git"
	"github.com/modulecollective/moe/internal/git/gittest"
	"github.com/modulecollective/moe/internal/run"
	"github.com/modulecollective/moe/internal/session"
	"github.com/modulecollective/moe/internal/trailers/trailerstest"
)

// The heartbeat's reap and session GC, driven through Due as serve drives
// them each tick. The tombstone, revalidate and gc-claim tests cover the
// other shapes.

// A dead machine session whose turn commit landed but whose close died is
// closed onto main: the canvas reaches main, not just the branch going.
func TestHeartbeatLandsADeadMachineSessionThatCommitted(t *testing.T) {
	t.Parallel()
	root := parallelQuietFixture(t)
	minted := groomFixture(t, root, "fix-a")
	s, err := session.Open(root, "moe", minted["fix-a"], "design")
	if err != nil {
		t.Fatal(err)
	}
	const survey = "# the turn nobody should lose\n"
	commitCanvasOnSession(t, s, survey)
	writeDeadClaim(t, s, true /*machine*/)

	var log bytes.Buffer
	newHeartbeatGate(root).Due(&log)

	got, err := os.ReadFile(filepath.Join(root, run.ContentPath(s.Project, s.Run, s.Doc)))
	if err != nil || string(got) != survey {
		t.Fatalf("canvas on main = %q (%v), want the committed turn\n%s", got, err, &log)
	}
	if git.HasRef(root, "refs/heads/"+s.Branch) {
		t.Errorf("session branch survived a successful close\n%s", &log)
	}
	if !strings.Contains(log.String(), "landed dead machine session") {
		t.Errorf("log = %q, want the landing named", &log)
	}
}

// A dead machine session that will not rebase may hold real work: it stays
// as it is, and the log names the verbs that resolve it.
func TestHeartbeatLeavesADeadMachineSessionThatWontLand(t *testing.T) {
	t.Parallel()
	root := parallelQuietFixture(t)
	minted := groomFixture(t, root, "fix-a")
	s, err := session.Open(root, "moe", minted["fix-a"], "design")
	if err != nil {
		t.Fatal(err)
	}
	commitCanvasOnSession(t, s, "# from the session\n")
	canvasRel := run.ContentPath(s.Project, s.Run, s.Doc)
	gittest.WriteFile(t, filepath.Join(root, canvasRel), "# from main\n")
	gittest.Run(t, root, "add", "--", canvasRel)
	gittest.Run(t, root, "commit", "-m", "main: conflicting canvas")
	writeDeadClaim(t, s, true /*machine*/)

	var log bytes.Buffer
	newHeartbeatGate(root).Due(&log)

	if !git.HasRef(root, "refs/heads/"+s.Branch) {
		t.Errorf("a session that wouldn't land was destroyed\n%s", &log)
	}
	if _, err := os.Stat(s.WorktreePath); err != nil {
		t.Errorf("worktree gone: %v\n%s", err, &log)
	}
	if !strings.Contains(log.String(), "moe session resolve "+s.Branch) {
		t.Errorf("log = %q, want the recovery verbs named", &log)
	}
}

// A session with no claim (the operator's own, or an older binary's) is
// unknown, and unknown is never reaped.
func TestHeartbeatNeverReapsAnUnmarkedSession(t *testing.T) {
	t.Parallel()
	root := parallelQuietFixture(t)
	minted := groomFixture(t, root, "fix-a")
	s, err := session.Open(root, "moe", minted["fix-a"], "design")
	if err != nil {
		t.Fatal(err)
	}

	var log bytes.Buffer
	newHeartbeatGate(root).Due(&log)

	if !git.HasRef(root, "refs/heads/"+s.Branch) {
		t.Errorf("an unclaimed session was reaped\n%s", &log)
	}
}

// A finished run with a stage branch still on it and no claim to probe
// would read as occupancy forever: the tick's GC removes it.
func TestHeartbeatGCRemovesAClaimlessBranchOnAFinishedRun(t *testing.T) {
	t.Parallel()
	root := parallelQuietFixture(t)
	trailerstest.WriteRun(t, root, "moe", "already-merged", "sdlc", run.StatusMerged, time.Now().Local(), nil)
	s, err := session.Open(root, "moe", "already-merged", "build")
	if err != nil {
		t.Fatal(err)
	}

	var log bytes.Buffer
	newHeartbeatGate(root).Due(&log)

	if git.HasRef(root, "refs/heads/"+s.Branch) {
		t.Fatalf("a claimless branch on a merged run survived the tick\n%s", &log)
	}
}

// An ending that deleted the worktree and left the ref would refuse the
// stage's rerun; the tick clears the ref.
func TestHeartbeatGCClearsARefWithNoWorktree(t *testing.T) {
	t.Parallel()
	root := parallelQuietFixture(t)
	trailerstest.WriteRun(t, root, "moe", "closed-by-hand", "sdlc", run.StatusClosed, time.Now().Local(), nil)
	branch := session.BranchName("moe", "closed-by-hand", "design")
	gittest.Run(t, root, "branch", branch)

	var log bytes.Buffer
	newHeartbeatGate(root).Due(&log)

	if git.HasRef(root, "refs/heads/"+branch) {
		t.Fatalf("the orphan ref survived the tick\n%s", &log)
	}
	if _, err := session.Open(root, "moe", "closed-by-hand", "design"); err != nil {
		t.Errorf("the stage rerun is still refused after the tick: %v", err)
	}
}

// A live claimant on a terminal run keeps its session: reaping it would
// remove the worktree and its uncommitted work.
func TestHeartbeatGCHoldsALiveClaimOnATerminalRun(t *testing.T) {
	t.Parallel()
	root := parallelQuietFixture(t)
	trailerstest.WriteRun(t, root, "moe", "closed-underneath", "sdlc", run.StatusClosed, time.Now().Local(), nil)
	s, err := session.Open(root, "moe", "closed-underneath", "design")
	if err != nil {
		t.Fatal(err)
	}
	release, err := session.Hold(s, false /*operator*/)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(release)

	var log bytes.Buffer
	newHeartbeatGate(root).Due(&log)

	if !git.HasRef(root, "refs/heads/"+s.Branch) {
		t.Fatalf("a live session was reaped out from under its claimant\n%s", &log)
	}
	if _, err := os.Stat(s.WorktreePath); err != nil {
		t.Errorf("the live session's worktree went with it: %v", err)
	}
}

// A dead operator claim on a finished run permits GC, though the
// claim-based reap would leave an operator's session alone.
func TestHeartbeatGCReapsATerminalRunWithADeadClaim(t *testing.T) {
	t.Parallel()
	root := parallelQuietFixture(t)
	trailerstest.WriteRun(t, root, "moe", "merged-and-dead", "sdlc", run.StatusMerged, time.Now().Local(), nil)
	s, err := session.Open(root, "moe", "merged-and-dead", "build")
	if err != nil {
		t.Fatal(err)
	}
	writeDeadClaim(t, s, false /*operator*/)

	var log bytes.Buffer
	newHeartbeatGate(root).Due(&log)

	if git.HasRef(root, "refs/heads/"+s.Branch) {
		t.Errorf("a dead claim on a finished run kept the branch alive\n%s", &log)
	}
	if !strings.Contains(log.String(), "session gc removed "+s.Branch) {
		t.Errorf("missing run-based GC report: %s", &log)
	}
}
