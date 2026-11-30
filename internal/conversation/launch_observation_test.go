package conversation

import (
	"context"
	"testing"

	"github.com/modulecollective/moe/internal/actionorigin"
	"github.com/modulecollective/moe/internal/git/gittest"
)

func TestLaunchCurrentObservationCanBecomeUnknownAndRecover(t *testing.T) {
	store, action, origin := launchFixture(t)
	l, err := store.PrepareLaunch(action, origin, "_cabinet/target", "build", LaunchExecution{Kind: LaunchRun}, instant)
	if err != nil {
		t.Fatal(err)
	}
	appendEvent := func(event LaunchEvent, want string) {
		t.Helper()
		event.At = instant
		l, err = store.AppendLaunch(l.ID, event)
		if err != nil || l.Report().State != want {
			t.Fatalf("%s: %+v %v", event.Kind, l.Report(), err)
		}
	}
	unknown := LaunchEvent{Kind: LaunchUnknown, Detail: "recorded owner cannot be reached"}
	observed := LaunchEvent{Kind: LaunchObserved, Owner: "one-owner", Detail: "matching live run owner"}
	appendEvent(LaunchEvent{Kind: LaunchDispatching, Host: "local-pty"}, "launching")
	appendEvent(unknown, "launch status unknown")
	appendEvent(LaunchEvent{Kind: LaunchClaimed, Owner: "one-owner"}, "launching")
	appendEvent(LaunchEvent{Kind: LaunchAdmitted, Owner: "one-owner", Stage: "design"}, "started")
	appendEvent(unknown, "launch status unknown")
	head := gittest.HeadSHA(t, store.Root)
	appendEvent(unknown, "launch status unknown")
	if gittest.HeadSHA(t, store.Root) != head {
		t.Fatal("unchanged observation duplicated commit")
	}
	appendEvent(observed, "started")
	first := l.Report()
	appendEvent(unknown, "launch status unknown")
	appendEvent(observed, "started")
	if l.Report().Detail == first.Detail {
		t.Fatal("recurring observation cannot be distinguished in linked evidence")
	}
	if _, err := store.AppendLaunch(l.ID, LaunchEvent{At: instant, Kind: LaunchObserved, Owner: "other-owner", Detail: "wrong replacement"}); err == nil {
		t.Fatal("replacement owner rebound launch")
	}
	zero := 0
	appendEvent(LaunchEvent{Kind: LaunchFinished, Owner: "one-owner", ExitCode: &zero, Outcome: "completed"}, "completed")
	appendEvent(unknown, "launch status unknown")
	appendEvent(LaunchEvent{Kind: LaunchExited, ExitCode: &zero}, "completed")
	if _, err := store.AppendLaunch(l.ID, LaunchEvent{At: instant, Kind: LaunchUnknown, Detail: "new unknown after known exit"}); err == nil {
		t.Fatal("settled job became unknown")
	}
	clean(t, store)
}

func TestCoordinatorTracksAdmittedLaunchUntilHostExitAndReconcilesAfterRestart(t *testing.T) {
	store, action, origin := launchFixture(t)
	l, err := store.PrepareLaunch(action, origin, "_cabinet/target", "build", LaunchExecution{Kind: LaunchRun}, instant)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range []LaunchEvent{{Kind: LaunchDispatching, Host: "rex"}, {Kind: LaunchClaimed, Owner: "one-owner"}, {Kind: LaunchAdmitted, Owner: "one-owner", Stage: "design"}} {
		e.At = instant
		l, err = store.AppendLaunch(l.ID, e)
		if err != nil {
			t.Fatal(err)
		}
	}
	original, err := store.Read(origin.Turn)
	if err != nil {
		t.Fatal(err)
	}
	original.Events = append(original.Events, event(t, original, Terminal, TurnStatus{State: "interrupted"}))
	if err := store.Checkpoint(origin.Turn, original.Events, nil); err != nil {
		t.Fatal(err)
	}
	report := l.Report()
	outcome := action
	outcome.Outcome, outcome.Reference, outcome.Detail = report.State, report.Reference, report.Detail
	if _, err := store.RecordRecovery(origin.Turn, outcome, instant); err != nil {
		t.Fatal(err)
	}
	opts := CoordinatorOptions{Worker: func(context.Context, Execution, func(string, any) error) (WorkerResult, error) {
		t.Error("sealed original replayed")
		return WorkerResult{}, nil
	}, Catalog: Catalog{testActionTool("start_run", l.Target, nil, func(_ context.Context, _ Action, _ *actionorigin.Origin) (ActionResult, error) {
		l, err := store.ReadLaunch(l.ID)
		return l.Report(), err
	})}}
	c, err := NewCoordinator(store.Root, opts)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.Close() })
	if err := c.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	checkPending := func(want string) {
		t.Helper()
		c.mu.Lock()
		defer c.mu.Unlock()
		if len(c.pending) != 1 || c.pending[0].Action.Outcome != want {
			t.Fatalf("launch tracking: %+v", c.pending)
		}
	}
	checkPending("started")
	states := []LaunchEvent{{Kind: LaunchUnknown, Detail: "Rex unreachable"}, {Kind: LaunchObserved, Owner: "one-owner", Detail: "matching owner"}, {Kind: LaunchUnknown, Detail: "Rex unreachable"}, {Kind: LaunchObserved, Owner: "one-owner", Detail: "matching owner"}}
	before, err := store.Snapshot()
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range states {
		e.At = instant
		if _, err := store.AppendLaunch(l.ID, e); err != nil {
			t.Fatal(err)
		}
		if err := c.RefreshActions(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
	after, err := store.Snapshot()
	if err != nil || len(after.Turns) != len(before.Turns)+len(states) {
		t.Fatalf("recurring linked evidence lost: %+v %v", after, err)
	}
	checkPending("started")
	if err := c.Close(); err != nil {
		t.Fatal(err)
	}
	// Host receipt commits, but serve dies before chat reconciliation. Startup
	// must reconcile even though the previous chat outcome was known as started.
	zero := 0
	if _, err := store.AppendLaunch(l.ID, LaunchEvent{At: instant, Kind: LaunchExited, ExitCode: &zero}); err != nil {
		t.Fatal(err)
	}
	restarted, err := NewCoordinator(store.Root, opts)
	if err != nil {
		t.Fatal(err)
	}
	defer restarted.Close()
	if len(restarted.pending) != 0 {
		t.Fatalf("known exit remains pending: %+v", restarted.pending)
	}
	final, err := store.Snapshot()
	if err != nil || len(final.Turns) != len(after.Turns)+1 {
		t.Fatalf("missed exit reconstruction: %+v %v", final, err)
	}
	unchanged, err := store.Read(origin.Turn)
	if err != nil || !sameJSON(unchanged, original) {
		t.Fatal("sealed original changed", err)
	}
	clean(t, store)
}
