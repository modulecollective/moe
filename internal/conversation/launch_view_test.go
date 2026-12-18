package conversation

import (
	"bytes"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/modulecollective/moe/internal/git"
	"github.com/modulecollective/moe/internal/git/gittest"
)

// countGit counts every Git invocation until the test ends.
func countGit(t *testing.T) func() int {
	t.Helper()
	n := 0
	prior := git.Hook
	git.Hook = func(string, []string, time.Duration, error) { n++ }
	t.Cleanup(func() { git.Hook = prior })
	return func() int { return n }
}

func pollCost(t *testing.T, v *LaunchView, calls func() int) (LaunchPoll, int) {
	t.Helper()
	before := calls()
	poll, err := v.Poll()
	if err != nil {
		t.Fatal(err)
	}
	return poll, calls() - before
}

func TestLaunchViewRereadsOnlyChangedEvidence(t *testing.T) {
	store, a, origin := launchFixture(t)
	view := &LaunchView{Root: store.Root}
	calls := countGit(t)
	if poll, _ := pollCost(t, view, calls); len(poll.Records) != 0 {
		t.Fatalf("unlaunched conversation lists launches: %+v", poll)
	}
	l, err := store.PrepareLaunch(a, origin, "alpha/target", "build", LaunchExecution{Kind: LaunchRun}, instant)
	if err != nil {
		t.Fatal(err)
	}
	poll, _ := pollCost(t, view, calls)
	if len(poll.Records) != 1 || poll.Records[0].Launch.ID != l.ID || poll.Records[0].Blob == "" {
		t.Fatalf("new launch not discovered: %+v", poll)
	}
	first := poll.Records[0].Blob

	if _, cost := pollCost(t, view, calls); cost != 1 {
		t.Fatalf("unchanged HEAD cost %d Git calls, want 1", cost)
	}
	gittest.WriteAndCommit(t, store.Root, "unrelated.txt", "x", "Unrelated journal work")
	if poll, cost := pollCost(t, view, calls); cost != 2 || poll.Records[0].Blob != first {
		t.Fatalf("unrelated commit cost %d Git calls or changed evidence: %+v", cost, poll)
	}
	// A state-only rewrite (as a chat checkpoint makes) decodes the index once.
	body, err := git.Output(store.Root, "show", "HEAD:"+statePath)
	if err != nil {
		t.Fatal(err)
	}
	var compact bytes.Buffer
	if err := json.Compact(&compact, []byte(body)); err != nil {
		t.Fatal(err)
	}
	gittest.WriteAndCommit(t, store.Root, statePath, compact.String(), "Rewrite conversation state")
	if poll, cost := pollCost(t, view, calls); cost != 3 || poll.Records[0].Blob != first {
		t.Fatalf("state-only change cost %d Git calls or changed evidence: %+v", cost, poll)
	}
	// An appended event changes the launch without touching the index.
	if _, err := store.AppendLaunch(l.ID, LaunchEvent{At: instant, Kind: LaunchDispatching, Host: "rex"}); err != nil {
		t.Fatal(err)
	}
	poll, cost := pollCost(t, view, calls)
	if cost != 4 || poll.Records[0].Blob == first || len(poll.Records[0].Launch.Events) != 2 {
		t.Fatalf("launch-only change cost %d Git calls or was missed: %+v", cost, poll)
	}
	second := poll.Records[0].Blob

	// A failed read is not remembered as processed: the next poll retries from
	// whatever the journal holds then.
	gittest.WriteAndCommit(t, store.Root, launchPath(l.ID), "{}\n", "Corrupt launch")
	if _, err := view.Poll(); err == nil {
		t.Fatal("malformed launch accepted")
	}
	if _, err := view.Poll(); err == nil {
		t.Fatal("failed read reused as processed")
	}
	if _, err := store.AppendLaunch(l.ID, LaunchEvent{At: instant, Kind: LaunchHostReceipt, Job: "rex-block"}); err == nil {
		t.Fatal("append over a corrupt record succeeded")
	}
	restored, err := git.Output(store.Root, "show", second)
	if err != nil {
		t.Fatal(err)
	}
	gittest.WriteAndCommit(t, store.Root, launchPath(l.ID), restored, "Restore launch")
	if _, err := store.AppendLaunch(l.ID, LaunchEvent{At: instant, Kind: LaunchHostReceipt, Job: "rex-block"}); err != nil {
		t.Fatal(err)
	}
	poll, _ = pollCost(t, view, calls)
	if got := poll.Records[0].Launch.Events; len(got) != 3 || got[2].Kind != LaunchHostReceipt {
		t.Fatalf("view did not recover with fresh evidence: %+v", got)
	}
	clean(t, store)
}

func TestLaunchViewRefusesIndexShrinkAndIdentityChange(t *testing.T) {
	for _, mutate := range []string{"shrink", "identity", "missing record"} {
		t.Run(mutate, func(t *testing.T) {
			store, a, origin := launchFixture(t)
			l, err := store.PrepareLaunch(a, origin, "alpha/target", "build", LaunchExecution{Kind: LaunchRun}, instant)
			if err != nil {
				t.Fatal(err)
			}
			view := &LaunchView{Root: store.Root}
			if _, err := view.Poll(); err != nil {
				t.Fatal(err)
			}
			state, err := store.Snapshot()
			if err != nil {
				t.Fatal(err)
			}
			switch mutate {
			case "shrink":
				state.Launches = nil
			case "identity":
				state.ID = strings.Repeat("f", 32)
			case "missing record":
				gittest.Run(t, store.Root, "rm", "-q", launchPath(l.ID))
				gittest.Run(t, store.Root, "commit", "-q", "-m", "Drop launch record")
			}
			if mutate != "missing record" {
				body, err := json.MarshalIndent(state, "", "  ")
				if err != nil {
					t.Fatal(err)
				}
				gittest.WriteAndCommit(t, store.Root, statePath, string(body)+"\n", "Rewrite index")
			}
			_, err = view.Poll()
			if err == nil {
				t.Fatalf("%s accepted", mutate)
			}
			if mutate == "identity" && !errors.Is(err, ErrConflict) {
				t.Fatalf("identity change: %v", err)
			}
		})
	}
}

func TestLaunchRecordsMatchesTheWriterDuplicateCheck(t *testing.T) {
	store, a, origin := launchFixture(t)
	l, err := store.PrepareLaunch(a, origin, "alpha/target", "build", LaunchExecution{Kind: LaunchRun}, instant)
	if err != nil {
		t.Fatal(err)
	}
	later := instant.Add(time.Hour)
	unknown := LaunchEvent{Kind: LaunchUnknown, Detail: "owner gone"}
	for _, e := range []LaunchEvent{
		{Kind: LaunchDispatching, Host: "rex"},
		{Kind: LaunchHostReceipt, Host: "rex", Job: "block:a"},
		{Kind: LaunchClaimed, Owner: "owner"},
		unknown,
	} {
		e.At = instant
		if l, err = store.AppendLaunch(l.ID, e); err != nil {
			t.Fatal(err)
		}
	}
	observed := LaunchEvent{Kind: LaunchObserved, Owner: "owner", Detail: "matching live run owner"}
	for _, c := range []struct {
		event LaunchEvent
		want  bool
	}{
		{LaunchEvent{At: later, Kind: LaunchHostReceipt, Host: "rex", Job: "block:a"}, true},
		{LaunchEvent{At: later, Kind: LaunchHostReceipt, Host: "rex", Job: "block:b"}, false},
		{LaunchEvent{At: later, Kind: LaunchUnknown, Detail: "owner gone"}, true},
		{LaunchEvent{At: later, Kind: LaunchUnknown, Detail: "host gone"}, false},
		{observed, false},
	} {
		if got := l.Records(c.event); got != c.want {
			t.Fatalf("Records(%+v) = %t, want %t", c.event, got, c.want)
		}
	}
	// A return to an earlier observation after a transition is new evidence.
	observed.At = later
	if l, err = store.AppendLaunch(l.ID, observed); err != nil {
		t.Fatal(err)
	}
	if l.Records(unknown) {
		t.Fatal("return to an earlier observation treated as a duplicate")
	}
	before := len(l.Events)
	if l, err = store.AppendLaunch(l.ID, LaunchEvent{At: later, Kind: LaunchHostReceipt, Host: "rex", Job: "block:a"}); err != nil || len(l.Events) != before {
		t.Fatalf("writer disagreed with Records on a duplicate receipt: %d events, %v", len(l.Events), err)
	}
	clean(t, store)
}
