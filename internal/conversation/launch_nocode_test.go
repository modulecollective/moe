package conversation

import (
	"encoding/json"
	"errors"
	"regexp"
	"strconv"
	"strings"
	"testing"

	"github.com/modulecollective/moe/internal/actionorigin"
	"github.com/modulecollective/moe/internal/git/gittest"
)

const noCodeDetail = "Rex job exited without a code: signal: killed"

// noCodeLaunch prepares a launch and appends events, failing on refusal.
func noCodeLaunch(t *testing.T, events ...LaunchEvent) (*Store, Action, Launch) {
	t.Helper()
	store, a, origin := launchFixture(t)
	l, err := store.PrepareLaunch(a, origin, "alpha/target", "build", LaunchExecution{Kind: LaunchRun}, instant)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range events {
		e.At = instant
		if l, err = store.AppendLaunch(l.ID, e); err != nil {
			t.Fatalf("%s: %v", e.Kind, err)
		}
	}
	return store, a, l
}

var (
	boundDispatch = LaunchEvent{Kind: LaunchDispatching, Host: "rex", Instance: "I1", Session: "session:S"}
	blockReceipt  = LaunchEvent{Kind: LaunchHostReceipt, Host: "rex", Job: "block:J"}
	noCodeExit    = LaunchEvent{Kind: LaunchExitedWithoutCode, Detail: noCodeDetail}
)

// An exit without a code settles a bound, receipted Rex launch as a
// failure whether the child died before its claim, after admission or
// after it reported its own result, and its report never invents a code.
func TestLaunchExitWithoutCodeSettlesAsFailure(t *testing.T) {
	zero, seven := 0, 7
	for _, tc := range []struct {
		name   string
		before []LaunchEvent
		also   string
	}{
		{"before claim", nil, ""},
		{"receipt after an unknown", []LaunchEvent{{Kind: LaunchUnknown, Detail: "matching run owner unavailable"}}, ""},
		{"after admission", []LaunchEvent{{Kind: LaunchClaimed, Owner: "owner"}, {Kind: LaunchAdmitted, Owner: "owner", Stage: "design"}}, ""},
		{"after a quota wait", []LaunchEvent{{Kind: LaunchClaimed, Owner: "owner"}, {Kind: LaunchWaiting, Owner: "owner", Stage: "design", Detail: "provider reset pending"}}, ""},
		{"after a completed ride", []LaunchEvent{{Kind: LaunchClaimed, Owner: "owner"}, {Kind: LaunchAdmitted, Owner: "owner", Stage: "design"}, {Kind: LaunchFinished, Owner: "owner", ExitCode: &zero, Outcome: "completed"}}, "the ride had finished as completed"},
		{"after a failed ride", []LaunchEvent{{Kind: LaunchClaimed, Owner: "owner"}, {Kind: LaunchFinished, Owner: "owner", ExitCode: &seven, Outcome: "failed"}}, "the ride had finished as failed"},
		{"beside a busy owner", []LaunchEvent{{Kind: LaunchOwnerBusy, Detail: "run alpha/target is owned by another process"}}, "run alpha/target is owned by another process"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			events := []LaunchEvent{boundDispatch}
			if tc.name == "receipt after an unknown" {
				events = append(events, tc.before...)
				events = append(events, blockReceipt)
			} else {
				events = append(append(events, blockReceipt), tc.before...)
			}
			store, a, l := noCodeLaunch(t, events...)
			if l.Settled() {
				t.Fatal("settled before the host exit")
			}
			l, err := store.AppendLaunch(l.ID, LaunchEvent{At: instant, Kind: LaunchExitedWithoutCode, Detail: noCodeDetail})
			if err != nil {
				t.Fatal(err)
			}
			got := l.Report()
			if !l.Settled() || got.State != "failed" || !strings.HasPrefix(got.Detail, l.ID+": "+noCodeDetail) || !strings.HasSuffix(got.Detail, " (launch event "+strconv.Itoa(len(l.Events))+")") {
				t.Fatalf("report = %+v, want a final failure naming the reason and sequence", got)
			}
			if tc.also != "" && !strings.Contains(got.Detail, tc.also) {
				t.Fatalf("report = %+v, want the earlier evidence %q kept as context", got, tc.also)
			}
			// The launch ID is a random digest that can itself contain "255".
			if regexp.MustCompile(`exit \d|code \d|status \d|255`).MatchString(strings.ReplaceAll(got.Detail, l.ID, "")) {
				t.Fatalf("report invented a numeric status: %q", got.Detail)
			}
			last := l.Events[len(l.Events)-1]
			if last.ExitCode != nil || last.Owner != "" || last.Outcome != "" || last.Host != "" || last.Job != "" || last.Stage != "" || last.Instance != "" || last.Session != "" {
				t.Fatalf("event carries more than its envelope and detail: %+v", last)
			}
			body, err := json.Marshal(last)
			if err != nil || strings.Contains(string(body), "exit_code") {
				t.Fatalf("event json = %s, want no exit_code", body)
			}

			// An exact retry, from either observer, is a no-op.
			head := gittest.HeadSHA(t, store.Root)
			retry, err := store.AppendLaunch(l.ID, LaunchEvent{At: instant.Add(5), Kind: LaunchExitedWithoutCode, Detail: noCodeDetail})
			if err != nil || len(retry.Events) != len(l.Events) || gittest.HeadSHA(t, store.Root) != head {
				t.Fatalf("exact retry: %d events, %v", len(retry.Events), err)
			}
			if retry, err = store.AppendLaunch(l.ID, LaunchEvent{At: instant, Kind: LaunchHostReceipt, Host: "rex", Job: "block:J"}); err != nil || len(retry.Events) != len(l.Events) {
				t.Fatalf("receipt retry: %v", err)
			}

			// Nothing may follow: no competing outcome, no later state.
			for _, e := range []LaunchEvent{
				{Kind: LaunchExitedWithoutCode, Detail: "Rex job exited without a code"},
				{Kind: LaunchExited, ExitCode: &seven, Detail: "job host observed process exit"},
				{Kind: LaunchFinished, Owner: "owner", ExitCode: &seven, Outcome: "interrupted"},
				{Kind: LaunchClaimed, Owner: "late-owner"},
				{Kind: LaunchOwnerBusy, Detail: "busy"},
				{Kind: LaunchAdmitted, Owner: "owner", Stage: "build"},
				{Kind: LaunchWaiting, Owner: "owner", Stage: "build", Detail: "later"},
				{Kind: LaunchUnknown, Detail: rexLater},
				{Kind: LaunchObserved, Owner: "owner", Detail: "matching live run owner"},
				{Kind: LaunchSpawnFailed, Detail: "late"},
				{Kind: LaunchDispatching, Host: "rex", Instance: "I2", Session: "session:S"},
				{Kind: LaunchHostReceipt, Host: "rex", Job: "block:other"},
			} {
				e.At = instant
				if _, err := store.AppendLaunch(l.ID, e); err == nil {
					t.Errorf("%s accepted after an exit without a code", e.Kind)
				}
			}
			if _, err := store.StopUnconfirmedLaunch(l.ID, "alpha/target", uint64(len(l.Events)), "operator saw it stop", instant, nil); !errors.Is(err, ErrConflict) {
				t.Errorf("offline resolution of a settled launch: %v", err)
			}
			if gittest.HeadSHA(t, store.Root) != head {
				t.Fatal("refused evidence changed the journal")
			}

			// A separately requested launch can target the run again.
			second, origin := secondRequest(t, store, a)
			if _, err := store.PrepareLaunch(second, origin, "alpha/target", "build", LaunchExecution{Kind: LaunchRun}, instant); err != nil {
				t.Fatalf("a fresh request stayed reserved: %v", err)
			}
			clean(t, store)
		})
	}
}

const rexLater = "matching run owner unavailable; host exit not observed"

// The exit without a code needs a bound Rex dispatch, a receipted block
// and a reason, and carries nothing a numeric exit or an owner would.
func TestLaunchExitWithoutCodeIsStrict(t *testing.T) {
	zero, minus := 0, -1
	unbound := LaunchEvent{Kind: LaunchDispatching, Host: "rex"}
	local := LaunchEvent{Kind: LaunchDispatching, Host: "local-pty"}
	for _, tc := range []struct {
		name   string
		before []LaunchEvent
		event  LaunchEvent
	}{
		{"undispatched", nil, noCodeExit},
		{"local host", []LaunchEvent{local, {Kind: LaunchHostReceipt, Job: "pty"}}, noCodeExit},
		{"unbound Rex dispatch", []LaunchEvent{unbound, blockReceipt}, noCodeExit},
		{"no receipt", []LaunchEvent{boundDispatch}, noCodeExit},
		{"blank detail", []LaunchEvent{boundDispatch, blockReceipt}, LaunchEvent{Kind: LaunchExitedWithoutCode, Detail: "  "}},
		{"a code", []LaunchEvent{boundDispatch, blockReceipt}, LaunchEvent{Kind: LaunchExitedWithoutCode, Detail: noCodeDetail, ExitCode: &minus}},
		{"an owner", []LaunchEvent{boundDispatch, blockReceipt}, LaunchEvent{Kind: LaunchExitedWithoutCode, Detail: noCodeDetail, Owner: "owner"}},
		{"an outcome", []LaunchEvent{boundDispatch, blockReceipt}, LaunchEvent{Kind: LaunchExitedWithoutCode, Detail: noCodeDetail, Outcome: "failed"}},
		{"a stage", []LaunchEvent{boundDispatch, blockReceipt}, LaunchEvent{Kind: LaunchExitedWithoutCode, Detail: noCodeDetail, Stage: "design"}},
		{"a job", []LaunchEvent{boundDispatch, blockReceipt}, LaunchEvent{Kind: LaunchExitedWithoutCode, Detail: noCodeDetail, Job: "block:J"}},
		{"a host", []LaunchEvent{boundDispatch, blockReceipt}, LaunchEvent{Kind: LaunchExitedWithoutCode, Detail: noCodeDetail, Host: "rex"}},
		{"after a numeric exit", []LaunchEvent{boundDispatch, blockReceipt, {Kind: LaunchExited, ExitCode: &zero}}, noCodeExit},
		{"after a spawn failure", []LaunchEvent{boundDispatch, {Kind: LaunchSpawnFailed, Detail: "refused"}, blockReceipt}, noCodeExit},
		{"after an unconfirmed stop", nil, noCodeExit},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var store *Store
			var l Launch
			if tc.name == "after an unconfirmed stop" {
				store, _, l = stopFixture(t, boundDispatch)
				var err error
				if l, err = store.StopUnconfirmedLaunch(l.ID, "alpha/target", uint64(len(l.Events)), "operator saw it stop", instant, nil); err != nil {
					t.Fatal(err)
				}
			} else {
				store, _, l = noCodeLaunch(t, tc.before...)
			}
			head := gittest.HeadSHA(t, store.Root)
			e := tc.event
			e.At = instant
			if _, err := store.AppendLaunch(l.ID, e); err == nil {
				t.Fatalf("%+v accepted", e)
			}
			if gittest.HeadSHA(t, store.Root) != head {
				t.Fatal("refused event changed the journal")
			}
		})
	}
}

// A numeric exit stays strictly 0–255 now that -1 has its own event.
func TestLaunchNumericExitStaysInRange(t *testing.T) {
	for _, code := range []int{-1, 256} {
		store, _, l := noCodeLaunch(t, boundDispatch, blockReceipt)
		if _, err := store.AppendLaunch(l.ID, LaunchEvent{At: instant, Kind: LaunchExited, ExitCode: &code}); !errors.Is(err, errMalformed) {
			t.Fatalf("exit %d accepted: %v", code, err)
		}
	}
}

// secondRequest commits a separate operator request for the same action.
func secondRequest(t *testing.T, store *Store, a Action) (Action, *actionorigin.Origin) {
	t.Helper()
	next := accept(t, store, "second-request")
	var user OperatorMessage
	if err := json.Unmarshal(next.Events[0].Payload, &user); err != nil {
		t.Fatal(err)
	}
	second := a
	second.MessageID = user.MessageID
	next.Events = append(next.Events, event(t, next, ActionIntent, second))
	if err := store.Checkpoint(next.Reference.ID, next.Events, nil); err != nil {
		t.Fatal(err)
	}
	state, err := store.Snapshot()
	if err != nil {
		t.Fatal(err)
	}
	return second, &actionorigin.Origin{Conversation: state.ID, Turn: next.Reference.ID, Message: user.MessageID, Action: second.ID}
}
