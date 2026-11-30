package conversation

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/modulecollective/moe/internal/actionorigin"
	"github.com/modulecollective/moe/internal/git/gittest"
	"github.com/modulecollective/moe/internal/input"
)

func TestCoordinatorRepairsMissingOutcomeWithoutRestartOrRepeatingEffect(t *testing.T) {
	store := fixture(t)
	gittest.WriteAndCommit(t, store.Root, "projects/_cabinet/runs/target/run.json", `{"id":"target","project":"_cabinet","workflow":"sdlc","status":"in_progress"}`, "Open input target")
	entered := make(chan Execution, 4)
	c := startCoordinator(t, store, CoordinatorOptions{
		Actions: map[string]ActionHandler{"note_run": func(_ context.Context, _ Action, origin *actionorigin.Origin) (ActionResult, error) {
			if _, err := input.AddWithOrigin(store.Root, "_cabinet", "target", "Keep compatibility.", origin); err != nil {
				return ActionResult{}, err
			}
			return ActionResult{}, errors.New("lost outcome after ordinary note receipt")
		}},
		ReconcileActions: map[string]ActionResolver{"note_run": func(_ context.Context, _ Action, origin *actionorigin.Origin) (ActionResult, error) {
			entry, found, err := input.FindNoteOrigin(store.Root, "_cabinet", "target", "Keep compatibility.", origin)
			if err != nil {
				return ActionResult{}, err
			}
			if !found {
				return ActionResult{}, errors.New("committed note vanished")
			}
			if entry.ID != 1 {
				return ActionResult{}, errors.New("note repeated")
			}
			return ActionResult{State: "pending delivery", Reference: "_cabinet/target#1"}, nil
		}},
		Worker: func(ctx context.Context, x Execution, emit func(string, any) error) (WorkerResult, error) {
			if err := emit(Status, TurnStatus{State: "replying"}); err != nil {
				return WorkerResult{}, err
			}
			entered <- x
			if x.Turn.Reference.RequestID == "first" {
				<-ctx.Done()
				return WorkerResult{}, ctx.Err()
			}
			return WorkerResult{}, emit(Assistant, Message{ID: "new-reply", Text: "The original note remains pending delivery."})
		},
	})
	first, err := c.Submit("first", "Tell the run to keep compatibility.")
	if err != nil {
		t.Fatal(err)
	}
	x := receive(t, entered)
	queued, err := c.Submit("queued", "What happened to my note?")
	if err != nil {
		t.Fatal(err)
	}
	var user OperatorMessage
	if err := json.Unmarshal(first.Events[0].Payload, &user); err != nil {
		t.Fatal(err)
	}
	if _, err := c.Do(context.Background(), x.Generation, Action{ID: "note", MessageID: user.MessageID, Kind: "note_run", Target: "_cabinet/target", Arguments: json.RawMessage(`{"text":"Keep compatibility."}`)}); err == nil {
		t.Fatal("lost outcome not reported")
	}
	next := receive(t, entered)
	if next.Turn.Reference.ID != queued.Reference.ID || len(next.Pending) != 0 {
		t.Fatalf("spent request replayed or effect unresolved: %+v", next)
	}
	awaitTerminal(t, c, queued.Reference.ID, "completed")
	original, err := store.Read(first.Reference.ID)
	if err != nil || !original.Sealed() {
		t.Fatalf("original not repaired: %+v %v", original, err)
	}
	state, err := store.Snapshot()
	if err != nil || len(state.Turns) != 3 || state.Turns[2].Kind != Recovery {
		t.Fatalf("linked outcome missing: %+v %v", state, err)
	}
	file, err := input.Load(store.Root, "_cabinet", "target")
	if err != nil || len(file.Notes) != 1 {
		t.Fatalf("effect missing/repeated: %+v %v", file, err)
	}
	if _, err := c.Do(context.Background(), x.Generation, Action{}); !errors.Is(err, ErrExpired) {
		t.Fatalf("spent generation revived: %v", err)
	}
	if err := c.Close(); err != nil {
		t.Fatal(err)
	}
	select {
	case extra := <-entered:
		t.Fatalf("unrequested model execution: %+v", extra)
	default:
	}
	clean(t, store)
}

func TestCoordinatorKeepsFailedSuffixReadableAndRecoversOnRetry(t *testing.T) {
	store := fixture(t)
	entered := make(chan Execution, 4)
	release := make(chan struct{})
	c := startCoordinator(t, store, CoordinatorOptions{Worker: func(ctx context.Context, x Execution, emit func(string, any) error) (WorkerResult, error) {
		if err := emit(Status, TurnStatus{State: "replying"}); err != nil {
			return WorkerResult{}, err
		}
		entered <- x
		if x.Turn.Reference.RequestID == "original" {
			select {
			case <-ctx.Done():
				return WorkerResult{}, ctx.Err()
			case <-release:
			}
			if err := emit(Assistant, Message{ID: "delta", StreamID: "reply", Partial: true, Text: "original "}); err != nil {
				return WorkerResult{}, err
			}
			return WorkerResult{}, emit(Assistant, Message{ID: "final", StreamID: "reply", Text: "original final text"})
		}
		return WorkerResult{}, emit(Assistant, Message{ID: "fresh", Text: "A new explicit request."})
	}})
	first, err := c.Submit("original", "Original request.")
	if err != nil {
		t.Fatal(err)
	}
	x := receive(t, entered)
	hooks := t.TempDir()
	const marker = "runtime-repair-injected-failure"
	if err := os.WriteFile(filepath.Join(hooks, "commit-msg"), []byte("#!/bin/sh\necho "+marker+" >&2\nexit 1\n"), 0700); err != nil {
		t.Fatal(err)
	}
	gittest.Run(t, store.Root, "config", "core.hooksPath", hooks)
	close(release)
	awaitTerminal(t, c, first.Reference.ID, "interrupted")
	page, err := c.Events(EventsRequest{TurnID: first.Reference.ID, Limit: 100})
	if err != nil || len(page.Events) != 5 {
		t.Fatalf("failed suffix became unreachable: %+v %v", page, err)
	}
	var reply Message
	if err := json.Unmarshal(page.Events[3].Payload, &reply); err != nil || reply.Text != "original final text" {
		t.Fatalf("original text inaccessible: %+v %v", reply, err)
	}
	var terminal TurnStatus
	if err := json.Unmarshal(page.Events[4].Payload, &terminal); err != nil || !strings.Contains(terminal.Detail, marker) {
		t.Fatalf("original checkpoint error not retained: %+v %v", terminal, err)
	}
	canonical, err := store.Read(first.Reference.ID)
	if err != nil || canonical.Sealed() || len(canonical.Events) != 2 {
		t.Fatalf("test missed failed checkpoint window: %+v %v", canonical, err)
	}
	gittest.Run(t, store.Root, "config", "--unset", "core.hooksPath")
	// Sending while unhealthy refuses and retains this draft's request ID; it
	// also wakes repair immediately after the external failure is removed.
	_, _ = c.Submit("follow-up", "New explicit request.")
	deadline := time.Now().Add(10 * time.Second)
	for c.Status().State == "reconciliation required" && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	followup, err := c.Submit("follow-up", "New explicit request.")
	if err != nil {
		t.Fatalf("service did not recover: %v", err)
	}
	next := receive(t, entered)
	if next.Turn.Reference.ID != followup.Reference.ID || next.Turn.Reference.ID == x.Turn.Reference.ID {
		t.Fatalf("original replayed: %+v", next)
	}
	awaitTerminal(t, c, followup.Reference.ID, "completed")
	canonical, err = store.Read(first.Reference.ID)
	if err != nil || !canonical.Sealed() || !sameJSON(canonical.Events, page.Events) {
		t.Fatalf("recovery lost/rewrote original suffix: %+v %v", canonical, err)
	}
	if err := c.Close(); err != nil {
		t.Fatal(err)
	}
	select {
	case extra := <-entered:
		t.Fatalf("retry duplicated inference: %+v", extra)
	default:
	}
	clean(t, store)
}

func TestCoordinatorPacesPersistentEnrollmentFailureWithoutSpendingMessage(t *testing.T) {
	store := fixture(t)
	original := syncSpoolDirs
	t.Cleanup(func() { syncSpoolDirs = original })
	attempts := make(chan struct{}, 4)
	syncSpoolDirs = func(string) error {
		select {
		case attempts <- struct{}{}:
		default:
		}
		return errors.New("persistent enrollment sync failure")
	}
	originalWait := waitForRepair
	t.Cleanup(func() { waitForRepair = originalWait })
	waiting := make(chan time.Duration, 1)
	waitForRepair = func(ctx context.Context, _ <-chan struct{}, wait time.Duration) bool {
		waiting <- wait
		<-ctx.Done()
		return false
	}

	c := startCoordinator(t, store, CoordinatorOptions{Worker: func(context.Context, Execution, func(string, any) error) (WorkerResult, error) {
		t.Error("model ran without enrolled spool")
		return WorkerResult{}, nil
	}})
	turn, err := c.Submit("unspent", "Preserve this accepted message.")
	if err != nil {
		t.Fatal(err)
	}
	select {
	case delay := <-waiting:
		if delay <= 0 || delay > time.Minute {
			t.Fatalf("invalid recovery pacing: %s", delay)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("persistent failure never reached its paced wait")
	}
	// The initial failure and one unpaced repair may enroll. Once the first
	// delayed boundary is reached, no Git-speed or scheduler assumption remains.
	if n := len(attempts); n < 1 || n > 2 {
		t.Fatalf("persistent failure made %d attempts before pacing", n)
	}
	// The explicit submit may have left a coalesced retry. Background host
	// errors must not inject more operator retries and bypass the minute wait.
	select {
	case <-c.wake:
	default:
	}
	for range 4 {
		c.Inhibit(errors.New("background receipt still unavailable"))
	}
	select {
	case <-c.wake:
		t.Fatal("background receipt fault bypassed operator retry pacing")
	default:
	}

	if err := c.Close(); err != nil {
		t.Fatal(err)
	}
	queued, err := store.Read(turn.Reference.ID)
	if err != nil || queued.Sealed() || len(queued.Events) != 1 {
		t.Fatalf("failed enrollment spent accepted work: %+v %v", queued, err)
	}
	syncSpoolDirs = original
	waitForRepair = originalWait
	executions := make(chan Execution, 1)
	next := startCoordinator(t, store, CoordinatorOptions{Worker: func(_ context.Context, x Execution, emit func(string, any) error) (WorkerResult, error) {
		executions <- x
		return WorkerResult{}, emit(Assistant, Message{ID: "reply", Text: "Original accepted request executed once."})
	}})
	if x := receive(t, executions); x.Turn.Reference.ID != turn.Reference.ID {
		t.Fatalf("lost accepted identity: %+v", x)
	}
	awaitTerminal(t, next, turn.Reference.ID, "completed")
	if err := next.Close(); err != nil {
		t.Fatal(err)
	}
	clean(t, store)
}
