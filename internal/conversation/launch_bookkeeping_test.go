package conversation

import (
	"strings"
	"testing"

	"github.com/modulecollective/moe/internal/git/gittest"
	"github.com/modulecollective/moe/internal/input"
	"github.com/modulecollective/moe/internal/run"
	"github.com/modulecollective/moe/internal/trailers"
)

// Every launch receipt is moe's bookkeeping, so the receipts a launched
// turn's owner writes after a consented blocked turn do not read as the
// operator touching the run: the gate park and the reap hold both read
// that from the journal index. A note still does.
func TestLaunchReceiptsAreNotAnOperatorTouch(t *testing.T) {
	store, a, origin := launchFixture(t)
	l, err := store.PrepareLaunch(a, origin, "alpha/target", "build", LaunchExecution{Kind: LaunchRun}, instant)
	if err != nil {
		t.Fatal(err)
	}
	gittest.Run(t, store.Root, "commit", "--allow-empty", "-m", "Update design for alpha/target\n\n"+trailers.Block{
		Run: "target", Project: "alpha", Workflow: "sdlc", Document: "design", Kind: trailers.KindTurn, Consent: "dynamic",
	}.String())
	turn := gittest.HeadSHA(t, store.Root)
	zero := 0
	for _, e := range []LaunchEvent{
		{Kind: LaunchDispatching, Host: "local-pty"},
		{Kind: LaunchClaimed, Owner: "owner-one"},
		{Kind: LaunchAdmitted, Owner: "owner-one", Stage: "design"},
		{Kind: LaunchExited, Owner: "owner-one", ExitCode: &zero},
	} {
		e.At = instant
		if _, err := store.AppendLaunch(l.ID, e); err != nil {
			t.Fatal(err)
		}
	}
	above := gittest.Output(t, store.Root, "log", "--format=%B%x00", turn+"..HEAD")
	if n := strings.Count(above, "Record conversation launch "); n != 4 {
		t.Fatalf("launch receipts above the turn = %d, want 4:\n%s", n, above)
	}
	if n := strings.Count(above, "MoE-Kind: bookkeeping"); n != 4 {
		t.Fatalf("bookkeeping receipts above the turn = %d, want 4:\n%s", n, above)
	}

	key := run.WorkTurnKey{Project: "alpha", Run: "target", Doc: "design"}
	idx, err := run.BuildJournalIndex(store.Root)
	if err != nil {
		t.Fatal(err)
	}
	if idx.OperatorSinceTurn[key] {
		t.Fatal("a launch receipt above a consented turn reads as an operator touch")
	}
	if got, ok := idx.LastOperatorActivity["alpha/target"]; ok {
		t.Fatalf("LastOperatorActivity = %v, want unset: every run-scoped commit is a receipt or the machine's turn", got)
	}

	if _, err := input.Add(store.Root, "alpha", "target", "Narrow the scope."); err != nil {
		t.Fatal(err)
	}
	if idx, err = run.BuildJournalIndex(store.Root); err != nil {
		t.Fatal(err)
	}
	if !idx.OperatorSinceTurn[key] {
		t.Fatal("a note above the turn did not read as an operator touch")
	}
}
