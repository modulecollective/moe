package conversation

import (
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/modulecollective/moe/internal/actionorigin"
	"github.com/modulecollective/moe/internal/git/gittest"
)

func launchFixture(t *testing.T) (*Store, Action, *actionorigin.Origin) {
	t.Helper()
	store := fixture(t)
	gittest.WriteAndCommit(t, store.Root, "projects/_cabinet/runs/target/run.json", `{"id":"target","project":"_cabinet","workflow":"sdlc","status":"in_progress"}`, "Open launch target")
	turn := accept(t, store, "launch-request")
	var message OperatorMessage
	if err := json.Unmarshal(turn.Events[0].Payload, &message); err != nil {
		t.Fatal(err)
	}
	a := Action{ID: "start", MessageID: message.MessageID, Kind: "start_run", Target: "_cabinet/target", Arguments: json.RawMessage(`{"project":"_cabinet","slug":"target","source":"run","scope":"build"}`)}
	turn.Events = append(turn.Events, event(t, turn, ActionIntent, a))
	if err := store.Checkpoint(turn.Reference.ID, turn.Events, nil); err != nil {
		t.Fatal(err)
	}
	state, err := store.Snapshot()
	if err != nil {
		t.Fatal(err)
	}
	return store, a, &actionorigin.Origin{Conversation: state.ID, Turn: turn.Reference.ID, Message: message.MessageID, Action: a.ID}
}

func TestLaunchIntentHostReceiptAndAdmissionRemainDistinct(t *testing.T) {
	store, a, origin := launchFixture(t)
	l, err := store.PrepareLaunch(a, origin, "_cabinet/target", "build", LaunchExecution{Kind: LaunchRun}, instant)
	if err != nil {
		t.Fatal(err)
	}
	if l.Report().State != "launching" || len(l.Events) != 1 {
		t.Fatalf("creation claimed started: %+v", l)
	}
	appendEvent := func(e LaunchEvent, want string) {
		t.Helper()
		e.At = instant
		l, err = store.AppendLaunch(l.ID, e)
		if err != nil || l.Report().State != want {
			t.Fatalf("%s: %+v %v", e.Kind, l, err)
		}
	}
	appendEvent(LaunchEvent{Kind: LaunchDispatching, Host: "rex"}, "launching")
	appendEvent(LaunchEvent{Kind: LaunchHostReceipt, Job: "rex-block"}, "launching")
	appendEvent(LaunchEvent{Kind: LaunchClaimed, Owner: "owner-one"}, "launching")
	appendEvent(LaunchEvent{Kind: LaunchWaiting, Owner: "owner-one", Stage: "design", Detail: "provider reset pending"}, "waiting for quota")
	appendEvent(LaunchEvent{Kind: LaunchAdmitted, Owner: "owner-one", Stage: "design"}, "started")
	// The launch can be historically admitted even if the next stage waits.
	appendEvent(LaunchEvent{Kind: LaunchWaiting, Owner: "owner-one", Stage: "build", Detail: "next provider window"}, "waiting for quota")
	appendEvent(LaunchEvent{Kind: LaunchAdmitted, Owner: "owner-one", Stage: "build"}, "started")
	zero := 0
	appendEvent(LaunchEvent{Kind: LaunchExited, Owner: "owner-one", ExitCode: &zero}, "completed")
	head := gittest.HeadSHA(t, store.Root)
	retry, err := store.PrepareLaunch(a, origin, "_cabinet/target", "build", LaunchExecution{Kind: LaunchRun}, instant)
	if err != nil || !sameJSON(retry, l) || gittest.HeadSHA(t, store.Root) != head {
		t.Fatalf("intent retry: %+v %v", retry, err)
	}
	if _, err := store.PrepareLaunch(a, origin, "_cabinet/target", "ship", LaunchExecution{Kind: LaunchRun}, instant); !errors.Is(err, ErrConflict) {
		t.Fatalf("scope rebound: %v", err)
	}
	if _, err := store.AppendLaunch(l.ID, LaunchEvent{At: instant, Kind: LaunchDispatching, Host: "local-pty"}); !errors.Is(err, ErrLaunchSpent) {
		t.Fatalf("re-dispatch: %v", err)
	}
	if _, err := store.AppendLaunch(l.ID, LaunchEvent{At: instant, Kind: LaunchClaimed, Owner: "owner-two"}); !errors.Is(err, ErrLaunchSpent) {
		t.Fatalf("re-claim: %v", err)
	}
	if gittest.HeadSHA(t, store.Root) != head {
		t.Fatal("invalid re-dispatch changed journal")
	}
	if _, err := store.AppendLaunch(l.ID, LaunchEvent{At: instant, Kind: LaunchHostReceipt, Job: "rex-block"}); err != nil {
		t.Fatal(err)
	}
	if gittest.HeadSHA(t, store.Root) != head {
		t.Fatal("host ACK retry duplicated journal")
	}
	if _, err := store.AppendLaunch(l.ID, LaunchEvent{At: instant, Kind: LaunchHostReceipt, Job: "another-job"}); err == nil {
		t.Fatal("a second host job rebound the launch")
	}
	clean(t, store)
}

func TestDelayedLaunchHostAcknowledgmentCannotEraseChildExit(t *testing.T) {
	store, a, origin := launchFixture(t)
	l, err := store.PrepareLaunch(a, origin, "_cabinet/target", "build", LaunchExecution{Kind: LaunchRun}, instant)
	if err != nil {
		t.Fatal(err)
	}
	zero := 0
	for _, event := range []LaunchEvent{
		{Kind: LaunchDispatching, Host: "local-pty"},
		{Kind: LaunchUnknown, Detail: "host response lost"},
		{Kind: LaunchClaimed, Owner: "fast-owner"},
		{Kind: LaunchAdmitted, Owner: "fast-owner", Stage: "design"},
		{Kind: LaunchExited, Owner: "fast-owner", ExitCode: &zero},
		{Kind: LaunchHostReceipt, Job: "late-local-receipt"},
	} {
		event.At = instant
		l, err = store.AppendLaunch(l.ID, event)
		if err != nil {
			t.Fatal(err)
		}
	}
	if got := l.Report(); got.State != "completed" || !strings.Contains(got.Detail, "exit 0") {
		t.Fatalf("late parent clobbered child: %+v", got)
	}
	state, err := store.Snapshot()
	if err != nil || len(state.Launches) != 1 || state.NextAcceptance != 2 {
		t.Fatalf("launch changed operator ordering: %+v %v", state, err)
	}
	clean(t, store)
}

func TestLaunchRequiresExactCommittedIntentBeforeEffect(t *testing.T) {
	store, a, origin := launchFixture(t)
	a.ID = "invented"
	badOrigin := *origin
	badOrigin.Action = a.ID
	head := gittest.HeadSHA(t, store.Root)
	if _, err := store.PrepareLaunch(a, &badOrigin, "_cabinet/target", "build", LaunchExecution{Kind: LaunchRun}, instant); !errors.Is(err, ErrExpired) {
		t.Fatalf("invented launch: %v", err)
	}
	if gittest.HeadSHA(t, store.Root) != head {
		t.Fatal("unrecorded intent caused an effect")
	}
	a.ID = origin.Action
	if _, err := store.AppendLaunch(LaunchID(origin), LaunchEvent{At: instant, Kind: LaunchClaimed, Owner: "owner"}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("claim without launch intent: %v", err)
	}
	l, err := store.PrepareLaunch(a, origin, "_cabinet/target", "build", LaunchExecution{Kind: LaunchRun}, instant)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.AppendLaunch(l.ID, LaunchEvent{At: instant, Kind: LaunchAdmitted, Owner: "owner"}); err == nil {
		t.Fatal("admission without host dispatch and child claim")
	}
	clean(t, store)
}

func TestLaunchLostCommitAcknowledgmentIsRecoveredBeforeRetry(t *testing.T) {
	store, a, origin := launchFixture(t)
	owner := own(t, store)
	original := commitCheckpoint
	commitCheckpoint = func(root, msg string, paths ...string) error {
		if err := original(root, msg, paths...); err != nil {
			return err
		}
		return errors.New("lost launch acknowledgment")
	}
	t.Cleanup(func() { commitCheckpoint = original })
	if _, err := store.PrepareLaunch(a, origin, "_cabinet/target", "build", LaunchExecution{Kind: LaunchRun}, instant); err == nil {
		t.Fatal("lost acknowledgment hidden")
	}
	commitCheckpoint = original
	head := gittest.HeadSHA(t, store.Root)
	if err := owner.Recover(store, instant); err != nil {
		t.Fatal(err)
	}
	// Recover may seal the original spent turn, but cannot dispatch the job.
	if gittest.HeadSHA(t, store.Root) == head {
		t.Fatal("abandoned operator turn not sealed")
	}
	head = gittest.HeadSHA(t, store.Root)
	l, err := store.PrepareLaunch(a, origin, "_cabinet/target", "build", LaunchExecution{Kind: LaunchRun}, instant)
	if err != nil || len(l.Events) != 1 || gittest.HeadSHA(t, store.Root) != head {
		t.Fatalf("lost intent retried as new effect: %+v %v", l, err)
	}
	clean(t, store)
}

func TestLaunchCrashHelper(t *testing.T) {
	root := os.Getenv("MOE_LAUNCH_CRASH_ROOT")
	if root == "" {
		return
	}
	if err := os.Setenv("MOE_LAUNCH_CRASH_PID", strconv.Itoa(os.Getpid())); err != nil {
		t.Fatal(err)
	}
	var request struct {
		Action Action
		Origin actionorigin.Origin
	}
	body, err := os.ReadFile(filepath.Join(root, ".moe", "launch-test.json"))
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(body, &request); err != nil {
		t.Fatal(err)
	}
	if _, err := (&Store{Root: root}).PrepareLaunch(request.Action, &request.Origin, "_cabinet/target", "build", LaunchExecution{Kind: LaunchRun}, instant); err != nil {
		t.Fatal(err)
	}
	t.Fatal("crash hook did not kill helper")
}

func TestProcessDeathDuringLaunchIntentRestoresCanonicalIndex(t *testing.T) {
	store, a, origin := launchFixture(t)
	owner := own(t, store)
	body, err := json.Marshal(struct {
		Action Action
		Origin *actionorigin.Origin
	}{a, origin})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(store.Root, ".moe", "launch-test.json"), body, 0600); err != nil {
		t.Fatal(err)
	}
	hooks := t.TempDir()
	if err := os.WriteFile(filepath.Join(hooks, "pre-commit"), []byte("#!/bin/sh\nkill -STOP \"$MOE_LAUNCH_CRASH_PID\"\nkill -KILL \"$MOE_LAUNCH_CRASH_PID\"\nexit 1\n"), 0700); err != nil {
		t.Fatal(err)
	}
	gittest.Run(t, store.Root, "config", "core.hooksPath", hooks)
	cmd := exec.Command(os.Args[0], "-test.run=^TestLaunchCrashHelper$", "-test.timeout=15s")
	cmd.Env = append(os.Environ(), "MOE_LAUNCH_CRASH_ROOT="+store.Root)
	if output, err := cmd.CombinedOutput(); err == nil || !strings.Contains(err.Error(), "killed") {
		t.Fatalf("child not killed at commit: %v %s", err, output)
	}
	if status := gittest.Output(t, store.Root, "status", "--porcelain"); status == "" {
		t.Fatal("test missed dirty intent window")
	}
	gittest.Run(t, store.Root, "config", "--unset", "core.hooksPath")
	if err := owner.Recover(store, instant); err != nil {
		t.Fatal(err)
	}
	state, err := store.Snapshot()
	if err != nil || len(state.Launches) != 0 {
		t.Fatalf("uncommitted launch accepted: %+v %v", state, err)
	}
	if _, err := store.ReadLaunch(LaunchID(origin)); !errors.Is(err, ErrNotFound) {
		t.Fatalf("uncommitted launch remains: %v", err)
	}
	clean(t, store)
}

func TestChildFinishCannotProveHostExitOrAuthorizeAnotherLaunch(t *testing.T) {
	store, a, origin := launchFixture(t)
	l, err := store.PrepareLaunch(a, origin, "_cabinet/target", "build", LaunchExecution{Kind: LaunchRun}, instant)
	if err != nil {
		t.Fatal(err)
	}
	zero := 0
	for _, event := range []LaunchEvent{
		{Kind: LaunchDispatching, Host: "local-pty"},
		{Kind: LaunchClaimed, Owner: "owner"},
		{Kind: LaunchAdmitted, Owner: "owner", Stage: "design"},
		{Kind: LaunchFinished, Owner: "owner", ExitCode: &zero, Outcome: "completed"},
	} {
		event.At = instant
		l, err = store.AppendLaunch(l.ID, event)
		if err != nil {
			t.Fatal(err)
		}
	}
	if l.Settled() || !strings.Contains(l.Report().Detail, "host exit not yet observed") {
		t.Fatalf("child proved its own exit: %+v", l)
	}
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
	secondOrigin := &actionorigin.Origin{Conversation: state.ID, Turn: next.Reference.ID, Message: user.MessageID, Action: second.ID}
	if _, err := store.PrepareLaunch(second, secondOrigin, "_cabinet/target", "build", LaunchExecution{Kind: LaunchRun}, instant); !errors.Is(err, ErrUnresolved) {
		t.Fatalf("new action ID bypassed unobserved exit: %v", err)
	}
	failure := 7
	l, err = store.AppendLaunch(l.ID, LaunchEvent{At: instant, Kind: LaunchExited, ExitCode: &failure, Detail: "host observed process failure after its work receipt"})
	if err != nil || !l.Settled() || l.Report().State != "failed" {
		t.Fatalf("actual exit failure hidden: %+v %v", l, err)
	}
	if _, err := store.PrepareLaunch(second, secondOrigin, "_cabinet/target", "build", LaunchExecution{Kind: LaunchRun}, instant); err != nil {
		t.Fatalf("new explicit request refused after proven exit: %v", err)
	}
	clean(t, store)
}

func TestRecoveryValidatesLaunchAgainstOriginalIntentBeforeImport(t *testing.T) {
	store, a, origin := launchFixture(t)
	owner := own(t, store)
	l, err := store.PrepareLaunch(a, origin, "_cabinet/target", "build", LaunchExecution{Kind: LaunchRun}, instant)
	if err != nil {
		t.Fatal(err)
	}
	l.Scope = "ship"
	l.Action.Arguments = json.RawMessage(`{"project":"_cabinet","slug":"target","source":"run","scope":"ship"}`)
	body, err := json.Marshal(l)
	if err != nil {
		t.Fatal(err)
	}
	gittest.WriteAndCommit(t, store.Root, launchPath(l.ID), string(body)+"\n", "Corrupt launch scope while preserving its internal shape")
	head := gittest.HeadSHA(t, store.Root)
	if err := owner.Recover(store, instant); !errors.Is(err, ErrConflict) {
		t.Fatalf("orphaned/rebound launch accepted: %v", err)
	}
	if gittest.HeadSHA(t, store.Root) != head {
		t.Fatal("corrupt startup partially imported original history")
	}
	clean(t, store)
}

func TestLegacyLaunchReceiptCanBeRetriedAndAppended(t *testing.T) {
	store, action, origin := launchFixture(t)
	target := "_cabinet/target"
	execution := LaunchExecution{Kind: LaunchRun}
	prepared, err := store.PrepareLaunch(action, origin, target, "build", execution, instant)
	if err != nil {
		t.Fatal(err)
	}
	prepared.Execution = nil
	body, err := json.Marshal(prepared)
	if err != nil {
		t.Fatal(err)
	}
	head := gittest.WriteAndCommit(t, store.Root, launchPath(prepared.ID), string(body)+"\n", "Restore legacy launch receipt format")
	retry, err := store.PrepareLaunch(action, origin, target, "build", execution, instant)
	if err != nil || !sameJSON(retry, prepared) || gittest.HeadSHA(t, store.Root) != head {
		t.Fatalf("legacy retry: %+v %v", retry, err)
	}
	got, err := store.AppendLaunch(prepared.ID, LaunchEvent{At: instant, Kind: LaunchDispatching, Host: "rex"})
	if err != nil || got.Execution != nil || got.ExecutionMode() != execution || len(got.Events) != 2 || got.Events[1].Kind != LaunchDispatching {
		t.Fatalf("legacy dispatch: %+v %v", got, err)
	}
}
