package conversation

import (
	"errors"
	"strings"
	"testing"

	"github.com/modulecollective/moe/internal/git/gittest"
)

// A Rex dispatch carries the server instance and session it was bound
// to, both or neither, and nothing else carries them.
func TestLaunchRexBindingTravelsWithDispatchOnly(t *testing.T) {
	store, a, origin := launchFixture(t)
	l, err := store.PrepareLaunch(a, origin, "alpha/target", "build", LaunchExecution{Kind: LaunchRun}, instant)
	if err != nil {
		t.Fatal(err)
	}
	head := gittest.HeadSHA(t, store.Root)
	for _, e := range []LaunchEvent{
		{Kind: LaunchDispatching, Host: "rex", Instance: "I1"},
		{Kind: LaunchDispatching, Host: "rex", Session: "session:S"},
		{Kind: LaunchDispatching, Host: "local-pty", Instance: "I1", Session: "session:S"},
		{Kind: LaunchUnknown, Detail: "x", Instance: "I1", Session: "session:S"},
	} {
		e.At = instant
		if _, err := store.AppendLaunch(l.ID, e); !errors.Is(err, errMalformed) {
			t.Fatalf("%+v accepted: %v", e, err)
		}
	}
	if gittest.HeadSHA(t, store.Root) != head {
		t.Fatal("refused binding changed the journal")
	}
	l, err = store.AppendLaunch(l.ID, LaunchEvent{At: instant, Kind: LaunchDispatching, Host: "rex", Instance: "I1", Session: "session:S"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.AppendLaunch(l.ID, LaunchEvent{At: instant, Kind: LaunchHostReceipt, Host: "rex", Job: "block:J", Instance: "I1", Session: "session:S"}); !errors.Is(err, errMalformed) {
		t.Fatalf("receipt carried a binding: %v", err)
	}
	got, err := store.ReadLaunch(l.ID)
	if err != nil {
		t.Fatal(err)
	}
	if d := got.Events[1]; d.Instance != "I1" || d.Session != "session:S" {
		t.Fatalf("binding lost on read: %+v", d)
	}
	clean(t, store)
}

// stopFixture is a launch dispatched through Rex and receipted, whose
// outcome is unknown.
func stopFixture(t *testing.T, dispatch LaunchEvent) (*Store, Action, Launch) {
	t.Helper()
	store, a, origin := launchFixture(t)
	l, err := store.PrepareLaunch(a, origin, "alpha/target", "build", LaunchExecution{Kind: LaunchRun}, instant)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range []LaunchEvent{dispatch, {Kind: LaunchHostReceipt, Host: dispatch.Host, Job: "block:J"}, {Kind: LaunchUnknown, Detail: "the Rex server that ran this job has been replaced"}} {
		e.At = instant
		if l, err = store.AppendLaunch(l.ID, e); err != nil {
			t.Fatal(err)
		}
	}
	return store, a, l
}

func TestStopUnconfirmedLaunchIsGuardedAndFinal(t *testing.T) {
	for _, legacy := range []bool{false, true} {
		dispatch := LaunchEvent{Kind: LaunchDispatching, Host: "rex", Instance: "I1", Session: "session:S"}
		if legacy {
			dispatch.Instance, dispatch.Session = "", ""
		}
		store, a, l := stopFixture(t, dispatch)
		through := uint64(len(l.Events))
		head := gittest.HeadSHA(t, store.Root)
		refused := func(what string, err error, want error) {
			t.Helper()
			if !errors.Is(err, want) {
				t.Fatalf("%s: %v, want %v", what, err, want)
			}
			if gittest.HeadSHA(t, store.Root) != head {
				t.Fatalf("%s changed the journal", what)
			}
		}
		const reason = "operator closed the restored pane after checking the run"
		_, err := store.StopUnconfirmedLaunch(l.ID, "alpha/target", through, "  ", instant, nil)
		refused("blank basis", err, errMalformed)
		_, err = store.StopUnconfirmedLaunch(l.ID, "alpha/target", through-1, reason, instant, nil)
		refused("stale sequence", err, ErrStaleLaunch)
		_, err = store.StopUnconfirmedLaunch(l.ID, "alpha/other", through, reason, instant, nil)
		refused("wrong target", err, ErrConflict)
		_, err = store.StopUnconfirmedLaunch("launch-missing", "alpha/target", through, reason, instant, nil)
		refused("unknown launch", err, ErrNotFound)
		reserved := errors.New("session reserved")
		_, err = store.StopUnconfirmedLaunch(l.ID, "alpha/target", through, reason, instant, func() error { return reserved })
		refused("failed check", err, reserved)

		// The unresolved launch holds its target until it is resolved.
		again := a
		again.ID = "again"
		turn, err := store.Read(l.Origin.Turn)
		if err != nil {
			t.Fatal(err)
		}
		turn.Events = append(turn.Events, event(t, turn, ActionIntent, again))
		if err := store.Checkpoint(turn.Reference.ID, turn.Events, nil); err != nil {
			t.Fatal(err)
		}
		origin := l.Origin
		origin.Action = again.ID
		if _, err := store.PrepareLaunch(again, &origin, "alpha/target", "build", LaunchExecution{Kind: LaunchRun}, instant); !errors.Is(err, ErrUnresolved) {
			t.Fatalf("unresolved launch did not hold its target: %v", err)
		}
		head = gittest.HeadSHA(t, store.Root)

		stopped, err := store.StopUnconfirmedLaunch(l.ID, "alpha/target", through, reason, instant, func() error { return nil })
		if err != nil {
			t.Fatal(err)
		}
		r := stopped.Report()
		if !stopped.Settled() || r.State != LaunchStoppedState || !strings.Contains(r.Detail, reason) {
			t.Fatalf("stop not reported as final: %+v", r)
		}
		if _, exited := latestLaunchEvent(stopped, LaunchExited); exited {
			t.Fatal("stop invented an exit")
		}
		head = gittest.HeadSHA(t, store.Root)
		retry, err := store.StopUnconfirmedLaunch(l.ID, "alpha/target", through, reason, instant, nil)
		if err != nil || len(retry.Events) != len(stopped.Events) || gittest.HeadSHA(t, store.Root) != head {
			t.Fatalf("exact retry was not a no-op: %v", err)
		}
		_, err = store.StopUnconfirmedLaunch(l.ID, "alpha/target", through, "another basis", instant, nil)
		refused("different retry", err, ErrStaleLaunch)
		zero := 0
		for _, e := range []LaunchEvent{
			{Kind: LaunchExited, ExitCode: &zero, Detail: "late"},
			{Kind: LaunchUnknown, Detail: "late"},
			{Kind: LaunchHostReceipt, Host: "rex", Job: "block:J2"},
		} {
			e.At = instant
			if _, err := store.AppendLaunch(l.ID, e); err == nil {
				t.Fatalf("%s followed a stop", e.Kind)
			}
		}
		if _, err := store.AppendLaunch(l.ID, LaunchEvent{At: instant, Kind: LaunchStoppedUnconfirmed, Detail: reason}); err == nil {
			t.Fatal("a stop was appended outside its command")
		}
		next, err := store.PrepareLaunch(again, &origin, "alpha/target", "build", LaunchExecution{Kind: LaunchRun}, instant)
		if err != nil || next.ID == l.ID {
			t.Fatalf("resolved target refused a separate launch: %v", err)
		}
		clean(t, store)
	}
}

func TestStopUnconfirmedLaunchNeedsAnUnsettledRexDispatch(t *testing.T) {
	store, _, local := stopFixture(t, LaunchEvent{Kind: LaunchDispatching, Host: "local-pty"})
	if _, err := store.StopUnconfirmedLaunch(local.ID, "alpha/target", uint64(len(local.Events)), "basis", instant, nil); !errors.Is(err, ErrConflict) {
		t.Fatalf("local launch stopped: %v", err)
	}

	store, _, l := stopFixture(t, LaunchEvent{Kind: LaunchDispatching, Host: "rex", Instance: "I1", Session: "session:S"})
	seven := 7
	l, err := store.AppendLaunch(l.ID, LaunchEvent{At: instant, Kind: LaunchExited, ExitCode: &seven})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.StopUnconfirmedLaunch(l.ID, "alpha/target", uint64(len(l.Events)), "basis", instant, nil); !errors.Is(err, ErrConflict) {
		t.Fatalf("settled launch stopped: %v", err)
	}

	store, a, origin := launchFixture(t)
	prepared, err := store.PrepareLaunch(a, origin, "alpha/target", "build", LaunchExecution{Kind: LaunchRun}, instant)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.StopUnconfirmedLaunch(prepared.ID, "alpha/target", 1, "basis", instant, nil); !errors.Is(err, ErrConflict) {
		t.Fatalf("undispatched launch stopped: %v", err)
	}
}
