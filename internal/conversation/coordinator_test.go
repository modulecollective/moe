package conversation

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/modulecollective/moe/internal/actionorigin"
	"github.com/modulecollective/moe/internal/git"
	"github.com/modulecollective/moe/internal/git/gittest"
	"github.com/modulecollective/moe/internal/input"
)

func startCoordinator(t *testing.T, store *Store, opts CoordinatorOptions) *Coordinator {
	t.Helper()
	c, err := NewCoordinator(store.Root, opts)
	if err != nil {
		t.Fatal(err)
	}
	if err := c.Start(context.Background()); err != nil {
		c.Close()
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := c.Close(); err != nil {
			t.Error(err)
		}
	})
	return c
}

func receive[T any](t *testing.T, ch <-chan T) T {
	t.Helper()
	select {
	case value := <-ch:
		return value
	case <-time.After(10 * time.Second):
		t.Fatal("worker boundary not reached")
	}
	var zero T
	return zero
}

func awaitTerminal(t *testing.T, c *Coordinator, id, state string) Turn {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		turn, err := c.Read(id)
		if err != nil {
			t.Fatal(err)
		}
		if turn.Sealed() {
			var status TurnStatus
			if err := json.Unmarshal(turn.Events[len(turn.Events)-1].Payload, &status); err != nil {
				t.Fatal(err)
			}
			if status.State != state {
				t.Fatalf("terminal %s: %+v", id, status)
			}
			return turn
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatal("turn was not sealed")
	return Turn{}
}

func TestUnansweredToolCallCannotCompleteANativeTurn(t *testing.T) {
	store := fixture(t)
	c := startCoordinator(t, store, CoordinatorOptions{Worker: func(_ context.Context, x Execution, emit func(string, any) error) (WorkerResult, error) {
		if x.Turn.Reference.RequestID == "next" {
			return WorkerResult{}, emit(Assistant, Message{ID: "answer", Text: "next reply"})
		}
		native := &NativeCheckpoint{Backend: "claude", Model: "model", SessionID: "native", Fingerprint: "bootstrap", TurnID: x.Turn.Reference.ID}
		if err := emit(Selection, AgentSelection{Backend: native.Backend, Model: native.Model, SessionID: native.SessionID}); err != nil {
			return WorkerResult{}, err
		}
		return WorkerResult{Native: native}, emit(ToolCall, Call{ID: "read", Name: "read_state", Arguments: json.RawMessage(`{}`)})
	}})
	first, err := c.Submit("original", "read the state")
	if err != nil {
		t.Fatal(err)
	}
	turn := awaitTerminal(t, c, first.Reference.ID, "failed")
	if turn.Events[len(turn.Events)-2].Kind != ToolCall || !strings.Contains(string(turn.Events[len(turn.Events)-1].Payload), "tool result") {
		t.Fatalf("missing original call or reason: %+v", turn.Events)
	}
	state, err := store.Snapshot()
	if err != nil || state.Native != nil {
		t.Fatalf("incomplete exchange became resumable: %+v %v", state.Native, err)
	}
	next, err := c.Submit("next", "try a new message")
	if err != nil {
		t.Fatal(err)
	}
	awaitTerminal(t, c, next.Reference.ID, "completed")
}

func TestCoordinatorAcceptsWhileReplyingAndRunsInAcceptanceOrder(t *testing.T) {
	store := fixture(t)
	entered := make(chan Execution, 4)
	release := make(chan struct{}, 4)
	var active atomic.Int32
	var maxActive atomic.Int32
	c := startCoordinator(t, store, CoordinatorOptions{Worker: func(ctx context.Context, x Execution, emit func(string, any) error) (WorkerResult, error) {
		n := active.Add(1)
		defer active.Add(-1)
		if n > maxActive.Load() {
			maxActive.Store(n)
		}
		if err := emit(Selection, AgentSelection{Backend: "claude", Model: "model", SessionID: x.Turn.Reference.ID}); err != nil {
			return WorkerResult{}, err
		}
		entered <- x
		select {
		case <-ctx.Done():
			return WorkerResult{}, ctx.Err()
		case <-release:
		}
		if err := emit(Assistant, Message{ID: "reply", Text: "answer"}); err != nil {
			return WorkerResult{}, err
		}
		return WorkerResult{Native: &NativeCheckpoint{Backend: "claude", Model: "model", SessionID: x.Turn.Reference.ID, Fingerprint: "bootstrap", TurnID: x.Turn.Reference.ID}}, nil
	}})
	first, err := c.Submit("web", "first message")
	if err != nil {
		t.Fatal(err)
	}
	x := receive(t, entered)
	if x.Turn.Reference.ID != first.Reference.ID {
		t.Fatal("wrong first execution")
	}
	second, err := c.Submit("terminal", "second message")
	if err != nil {
		t.Fatal(err)
	}
	retry, err := c.Submit("terminal", "second message")
	if err != nil || retry.Reference.ID != second.Reference.ID {
		t.Fatalf("retry: %+v %v", retry, err)
	}
	select {
	case <-entered:
		t.Fatal("second worker ran concurrently")
	default:
	}
	release <- struct{}{}
	y := receive(t, entered)
	if y.Turn.Reference.ID != second.Reference.ID || y.Native == nil || y.Native.TurnID != first.Reference.ID {
		t.Fatalf("ordered continuation: %+v", y)
	}
	if _, err := c.Do(context.Background(), x.Generation, Action{}); !errors.Is(err, ErrExpired) {
		t.Fatalf("old generation: %v", err)
	}
	release <- struct{}{}
	awaitTerminal(t, c, second.Reference.ID, "completed")
	if maxActive.Load() != 1 {
		t.Fatal("workers overlapped")
	}
	clean(t, store)
}

func TestCoordinatorStopRejectsActionButRetainsDrainedPartial(t *testing.T) {
	store := fixture(t)
	entered := make(chan Execution, 1)
	var c *Coordinator
	var err error
	c, err = NewCoordinator(store.Root, CoordinatorOptions{Worker: func(ctx context.Context, x Execution, emit func(string, any) error) (WorkerResult, error) {
		if err := emit(Status, TurnStatus{State: "replying"}); err != nil {
			return WorkerResult{}, err
		}
		entered <- x
		<-ctx.Done()
		// Structured bytes already buffered at cancellation are still evidence.
		if err := emit(Assistant, Message{ID: "partial", Text: "drained partial", Partial: true}); err != nil {
			return WorkerResult{}, err
		}
		return WorkerResult{}, ctx.Err()
	}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.Close() })
	if err := c.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	turn, err := c.Submit("request", "stop this reply")
	if err != nil {
		t.Fatal(err)
	}
	x := receive(t, entered)
	if err := c.Cancel(turn.Reference.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := c.Do(context.Background(), x.Generation, Action{}); !errors.Is(err, ErrExpired) {
		t.Fatalf("stopped action: %v", err)
	}
	sealed := awaitTerminal(t, c, turn.Reference.ID, "cancelled")
	if !strings.Contains(string(sealed.Events[len(sealed.Events)-2].Payload), "drained partial") {
		t.Fatal("lost final bytes")
	}
	if err := c.Close(); err != nil {
		t.Fatal(err)
	}

	clean(t, store)
}

func TestCoordinatorQueuedCancellationSurvivesRestartWithoutExecution(t *testing.T) {
	store := fixture(t)
	entered := make(chan Execution, 1)
	c := startCoordinator(t, store, CoordinatorOptions{Worker: func(ctx context.Context, x Execution, emit func(string, any) error) (WorkerResult, error) {
		if err := emit(Status, TurnStatus{State: "replying"}); err != nil {
			return WorkerResult{}, err
		}
		entered <- x
		<-ctx.Done()
		return WorkerResult{}, ctx.Err()
	}})
	first, err := c.Submit("first", "first")
	if err != nil {
		t.Fatal(err)
	}
	receive(t, entered)
	queued, err := c.Submit("queued", "never start")
	if err != nil {
		t.Fatal(err)
	}
	if err := c.Cancel(queued.Reference.ID); err != nil {
		t.Fatal(err)
	}
	awaitTerminal(t, c, queued.Reference.ID, "cancelled")
	if err := c.Close(); err != nil {
		t.Fatal(err)
	}
	awaitTerminal(t, c, first.Reference.ID, "interrupted")
	var calls atomic.Int32
	next := startCoordinator(t, store, CoordinatorOptions{Worker: func(context.Context, Execution, func(string, any) error) (WorkerResult, error) {
		calls.Add(1)
		return WorkerResult{}, nil
	}})
	if _, err := next.Submit("queued", "different"); !errors.Is(err, ErrConflict) {
		t.Fatalf("cancelled identity lost: %v", err)
	}
	if calls.Load() != 0 {
		t.Fatal("replayed cancelled or interrupted work")
	}
	clean(t, store)
}

func TestCoordinatorQuotaWaitSurvivesRecoveryAndRemainsCancellable(t *testing.T) {
	store := fixture(t)
	// Seed a proven compatible native checkpoint, then admit no new model work.
	prior := accept(t, store, "prior")
	prior.Events = append(prior.Events, event(t, prior, Assistant, Message{ID: "reply", Text: "old"}))
	prior.Events = append(prior.Events, event(t, prior, Terminal, TurnStatus{State: "completed"}))
	native := &NativeCheckpoint{Backend: "claude", Model: "old-model", SessionID: "native", Fingerprint: "bootstrap", TurnID: prior.Reference.ID}
	if err := store.Checkpoint(prior.Reference.ID, prior.Events, native); err != nil {
		t.Fatal(err)
	}
	called := make(chan struct{}, 8)
	c := startCoordinator(t, store, CoordinatorOptions{Worker: func(context.Context, Execution, func(string, any) error) (WorkerResult, error) {
		called <- struct{}{}
		return WorkerResult{Wait: &TurnStatus{State: "waiting", Detail: "known quota exhaustion", RetryAt: time.Now().Add(time.Hour), Backend: "claude", Model: "old-model"}}, nil
	}})
	turn, err := c.Submit("waiting", "wait for quota")
	if err != nil {
		t.Fatal(err)
	}
	receive(t, called)
	deadline := time.Now().Add(10 * time.Second)
	for {
		read, err := store.Read(turn.Reference.ID)
		if err != nil {
			t.Fatal(err)
		}
		if len(read.Events) > 1 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("wait not committed")
		}
		time.Sleep(5 * time.Millisecond)
	}
	if err := c.Close(); err != nil {
		t.Fatal(err)
	}
	waiting, err := store.Read(turn.Reference.ID)
	if err != nil || waiting.Sealed() {
		t.Fatalf("quota spent model turn: %+v %v", waiting, err)
	}
	state, err := store.Snapshot()
	if err != nil || !sameJSON(state.Native, native) {
		t.Fatalf("waiting invalidated native checkpoint: %+v %v", state.Native, err)
	}
	resumed := make(chan Execution, 1)
	next := startCoordinator(t, store, CoordinatorOptions{Worker: func(ctx context.Context, x Execution, emit func(string, any) error) (WorkerResult, error) {
		resumed <- x
		<-ctx.Done()
		return WorkerResult{}, ctx.Err()
	}})
	x := receive(t, resumed)
	if x.Turn.Reference.ID != turn.Reference.ID || x.Native == nil {
		t.Fatal("lost queued quota admission")
	}
	if err := next.Cancel(turn.Reference.ID); err != nil {
		t.Fatal(err)
	}
	awaitTerminal(t, next, turn.Reference.ID, "cancelled")
}

func TestCoordinatorActionExactlyOnceAndCheckpointFailureInhibitsMutations(t *testing.T) {
	store := fixture(t)
	entered := make(chan Execution, 1)
	release := make(chan struct{})
	hooks := t.TempDir()
	handler := func(ctx context.Context, a Action, origin *actionorigin.Origin) (ActionResult, error) {
		entry, err := input.AddWithOrigin(store.Root, "_cabinet", "target", "operator instructions", origin)
		if err != nil {
			return ActionResult{}, err
		}
		if a.ID == "failed-checkpoint" {
			if err := os.WriteFile(filepath.Join(hooks, "pre-commit"), []byte("#!/bin/sh\nexit 1\n"), 0o700); err != nil {
				return ActionResult{}, err
			}
		}
		return ActionResult{State: "pending delivery", Reference: fmt.Sprintf("_cabinet/target#%d", entry.ID)}, nil
	}
	// Use the ordinary run writer, without opening any native stage.
	gittest.WriteAndCommit(t, store.Root, "projects/_cabinet/runs/target/run.json", `{"id":"target","project":"_cabinet","workflow":"sdlc","status":"in_progress","created":"2026-11-29"}`, "seed run")
	c := startCoordinator(t, store, CoordinatorOptions{Actions: map[string]ActionHandler{"note": handler}, Worker: func(ctx context.Context, x Execution, emit func(string, any) error) (WorkerResult, error) {
		if err := emit(Status, TurnStatus{State: "replying"}); err != nil {
			return WorkerResult{}, err
		}
		entered <- x
		select {
		case <-ctx.Done():
			return WorkerResult{}, ctx.Err()
		case <-release:
			return WorkerResult{}, nil
		}
	}})
	turn, err := c.Submit("request", "Tell this run operator instructions")
	if err != nil {
		t.Fatal(err)
	}
	x := receive(t, entered)
	var user OperatorMessage
	if err := json.Unmarshal(turn.Events[0].Payload, &user); err != nil {
		t.Fatal(err)
	}
	action := Action{ID: "one", MessageID: user.MessageID, Kind: "note", Target: "_cabinet/target", Arguments: json.RawMessage(`{"text":"operator instructions"}`)}
	first, err := c.Do(context.Background(), x.Generation, action)
	if err != nil {
		t.Fatal(err)
	}
	head := gittest.HeadSHA(t, store.Root)
	retry, err := c.Do(context.Background(), x.Generation, action)
	if err != nil || retry != first || gittest.HeadSHA(t, store.Root) != head {
		t.Fatalf("duplicate effect: %+v %v", retry, err)
	}
	action.Target = "_cabinet/other"
	if _, err := c.Do(context.Background(), x.Generation, action); !errors.Is(err, ErrConflict) {
		t.Fatalf("rebound action: %v", err)
	}
	action.Target = "_cabinet/target"
	action.ID = "failed-checkpoint"
	gittest.Run(t, store.Root, "config", "core.hooksPath", hooks)
	if _, err := c.Do(context.Background(), x.Generation, action); err == nil {
		t.Fatal("checkpoint failure not surfaced")
	}
	if _, err := c.Submit("blocked", "new mutation"); err == nil {
		t.Fatal("accepted mutation before reconciliation")
	}
	committed, err := store.Read(turn.Reference.ID)
	if err != nil {
		t.Fatal(err)
	}
	live, err := c.Read(turn.Reference.ID)
	if err != nil || len(live.Events) <= len(committed.Events) {
		t.Fatalf("failed checkpoint lost the published suffix: %+v %v", live, err)
	}
	uncommitted := live.Events[len(committed.Events)]
	if uncommitted.Kind != ActionOutcome || !strings.Contains(string(uncommitted.Payload), "failed-checkpoint") {
		t.Fatalf("missing spooled outcome: %+v", uncommitted)
	}
	if err := c.Close(); err != nil {
		t.Fatal(err)
	}
	gittest.Run(t, store.Root, "config", "--unset", "core.hooksPath")
	record, err := input.Load(store.Root, "_cabinet", "target")
	if err != nil || len(record.Notes) != 2 {
		t.Fatalf("lost/duplicated effects: %+v %v", record, err)
	}
	// The complete spooled outcome imports on restart; no handler is replayed.
	next := startCoordinator(t, store, CoordinatorOptions{Worker: func(context.Context, Execution, func(string, any) error) (WorkerResult, error) {
		t.Error("interrupted model replayed")
		return WorkerResult{}, nil
	}})
	recovered := awaitTerminal(t, next, turn.Reference.ID, "interrupted")
	if len(recovered.Events) <= len(committed.Events) || !sameJSON(recovered.Events[len(committed.Events)], uncommitted) {
		t.Fatalf("recovery changed the published outcome: %+v", recovered.Events)
	}
	clean(t, store)
}

func TestCoordinatorPartialTextIsDurableAndLiveWithoutTokenCommits(t *testing.T) {
	store := fixture(t)
	entered := make(chan struct{}, 1)
	stream := make(chan struct{})
	partialReady := make(chan error, 1)
	continueStream := make(chan struct{})
	finish := make(chan struct{})
	c := startCoordinator(t, store, CoordinatorOptions{Worker: func(ctx context.Context, _ Execution, emit func(string, any) error) (WorkerResult, error) {
		if err := emit(Status, TurnStatus{State: "replying"}); err != nil {
			return WorkerResult{}, err
		}
		entered <- struct{}{}
		select {
		case <-ctx.Done():
			return WorkerResult{}, ctx.Err()
		case <-stream:
		}
		text := ""
		for i := range 3 {
			part := fmt.Sprintf("part%d λ ", i)
			text += part
			if err := emit(Assistant, Message{ID: fmt.Sprintf("part-%d", i), StreamID: "native-text", Text: part, Partial: true}); err != nil {
				partialReady <- err
				return WorkerResult{}, err
			}
			if i == 0 {
				partialReady <- nil
				select {
				case <-ctx.Done():
					return WorkerResult{}, ctx.Err()
				case <-continueStream:
				}
			}
		}
		partialReady <- nil
		select {
		case <-ctx.Done():
			return WorkerResult{}, ctx.Err()
		case <-finish:
		}
		return WorkerResult{}, emit(Assistant, Message{ID: "final", StreamID: "native-text", Text: text})
	}})
	turn, err := c.Submit("streaming", "Keep the original stream.")
	if err != nil {
		t.Fatal(err)
	}
	receive(t, entered)
	head := gittest.HeadSHA(t, store.Root)
	count := gittest.Output(t, store.Root, "rev-list", "--count", "HEAD")
	close(stream)
	if err := receive(t, partialReady); err != nil {
		t.Fatal(err)
	}
	first, err := c.Read(turn.Reference.ID)
	if err != nil || len(first.Events) != 3 {
		t.Fatalf("first partial missing from read: %+v %v", first, err)
	}
	page, err := c.Page(0, 1)
	if err != nil || len(page) != 1 || !sameJSON(page[0], first) {
		t.Fatalf("first partial missing from page: %+v %v", page, err)
	}
	c.mu.Lock()
	published := c.active.events
	c.mu.Unlock()
	if len(published) != 3 || cap(published) != len(published) {
		t.Fatalf("published prefix has len %d and cap %d", len(published), cap(published))
	}
	original := cloneEvents(first.Events)
	close(continueStream)
	first.Events[2].Payload[0] = 'x'
	first.Events[0] = Event{}
	page[0].Events[0].Payload[0] = 'x'
	page[0].Events[2] = Event{}
	if err := receive(t, partialReady); err != nil {
		t.Fatal(err)
	}
	if gittest.HeadSHA(t, store.Root) != head {
		t.Fatal("text deltas created token-by-token journal commits")
	}
	committed, err := store.Read(turn.Reference.ID)
	if err != nil || len(committed.Events) != 2 {
		t.Fatalf("partial suffix prematurely committed: %+v %v", committed, err)
	}
	live, err := c.Read(turn.Reference.ID)
	if err != nil || len(live.Events) != 5 {
		t.Fatalf("live partial suffix missing: %+v %v", live, err)
	}
	if !sameJSON(published, original) || !sameJSON(live.Events[:3], original) {
		t.Fatal("old published prefix changed after later emits and reader edits")
	}
	latestPage, err := c.Page(0, 1)
	if err != nil || len(latestPage) != 1 || !sameJSON(latestPage[0], live) {
		t.Fatalf("page lost the later partials: %+v %v", latestPage, err)
	}
	body, err := os.ReadFile(spoolPath(store.Root, turn.Reference.ID))
	if err != nil {
		t.Fatal(err)
	}
	durable, err := parseEvents(body, false)
	if err != nil || !sameJSON(durable, live.Events) {
		t.Fatalf("publication outran durable spool: %v", err)
	}
	clean(t, store)
	close(finish)
	awaitTerminal(t, c, turn.Reference.ID, "completed")
	if err := c.write(func() error { return nil }); err != nil {
		t.Fatal(err)
	}
	completed, err := store.Read(turn.Reference.ID)
	if err != nil || len(completed.Events) != 7 || !sameJSON(completed.Events[:5], live.Events) {
		t.Fatalf("completion lost original partials: %+v %v", completed, err)
	}
	before, _ := strconv.Atoi(count)
	after, _ := strconv.Atoi(gittest.Output(t, store.Root, "rev-list", "--count", "HEAD"))
	if after-before != 2 {
		t.Fatalf("completed message/terminal made %d commits, want 2", after-before)
	}
	clean(t, store)
}

func TestConversationCanStartAndAcceptInAnUnbornJournal(t *testing.T) {
	root := gittest.Init(t)
	store := &Store{Root: root}
	c := startCoordinator(t, store, CoordinatorOptions{Worker: func(_ context.Context, _ Execution, emit func(string, any) error) (WorkerResult, error) {
		return WorkerResult{}, emit(Assistant, Message{ID: "first-reply", Text: "original first reply"})
	}})
	if unborn, err := git.UnbornHEAD(root); err != nil || !unborn {
		t.Fatalf("startup created a journal entry before an explicit message: %v %v", unborn, err)
	}
	if _, err := os.Stat(filepath.Join(root, Directory)); !os.IsNotExist(err) {
		t.Fatalf("startup materialized canonical conversation files: %v", err)
	}
	if refs, err := store.Index(0, 20); err != nil || len(refs) != 0 {
		t.Fatalf("empty committed history: %+v %v", refs, err)
	}
	turn, err := c.Submit("first-message", "the first explicit message")
	if err != nil {
		t.Fatal(err)
	}
	awaitTerminal(t, c, turn.Reference.ID, "completed")
	if err := c.write(func() error { return nil }); err != nil {
		t.Fatal(err)
	}
	state, err := store.Snapshot()
	if err != nil || state.ID == "" || len(state.Turns) != 1 {
		t.Fatalf("first durable history: %+v %v", state, err)
	}
	clean(t, store)
}

func TestReadStateIncludesAdmittedModelAndClearsQuotaWaitMetadata(t *testing.T) {
	store := fixture(t)
	waiting, replying := make(chan Execution, 1), make(chan struct{}, 1)
	admit := make(chan struct{})
	reset := time.Now().Add(time.Hour).UTC()
	c := startCoordinator(t, store, CoordinatorOptions{Worker: func(ctx context.Context, x Execution, emit func(string, any) error) (WorkerResult, error) {
		if err := emit(Status, TurnStatus{State: "waiting", Backend: "codex", Model: "policy-model", Detail: "known quota wait", RetryAt: reset}); err != nil {
			return WorkerResult{}, err
		}
		waiting <- x
		select {
		case <-ctx.Done():
			return WorkerResult{}, ctx.Err()
		case <-admit:
		}
		if err := emit(Selection, AgentSelection{Backend: "codex", Model: "effective-model", SessionID: "native-session"}); err != nil {
			return WorkerResult{}, err
		}
		if err := emit(Status, TurnStatus{State: "replying"}); err != nil {
			return WorkerResult{}, err
		}
		replying <- struct{}{}
		<-ctx.Done()
		return WorkerResult{}, ctx.Err()
	}, ReadTools: map[string]ReadToolHandler{"read_state": func(context.Context, json.RawMessage) (any, error) {
		return map[string]string{"current": "canonical"}, nil
	}}})
	if _, err := c.Submit("current", "Which model is replying?"); err != nil {
		t.Fatal(err)
	}
	x := receive(t, waiting)
	status := c.Status()
	if status.State != "waiting" || status.Backend != "codex" || status.Model != "policy-model" || !status.RetryAt.Equal(reset) || status.Detail != "known quota wait" {
		t.Fatalf("waiting metadata missing: %+v", status)
	}
	close(admit)
	receive(t, replying)
	result, err := c.ReadTool(context.Background(), ReadToolRequest{Generation: x.Generation, Name: "read_state", Arguments: json.RawMessage(`{"offset":0,"limit":20}`)})
	if err != nil {
		t.Fatal(err)
	}
	body, err := json.Marshal(result)
	if err != nil {
		t.Fatal(err)
	}
	var view struct {
		State        map[string]string `json:"state"`
		Conversation CoordinatorStatus `json:"conversation"`
	}
	if err := json.Unmarshal(body, &view); err != nil {
		t.Fatal(err)
	}
	if view.State["current"] != "canonical" || view.Conversation.TurnID != x.Turn.Reference.ID || view.Conversation.Backend != "codex" || view.Conversation.Model != "effective-model" || view.Conversation.State != "replying" || !view.Conversation.RetryAt.IsZero() || view.Conversation.Detail != "" {
		t.Fatalf("admission retained stale quota or lost actual selection: %s", body)
	}
}

func TestCoordinatorMissingAnswerRetainsCommittedEffect(t *testing.T) {
	store := fixture(t)
	var calls atomic.Int32
	var c *Coordinator
	c = startCoordinator(t, store, CoordinatorOptions{Actions: map[string]ActionHandler{
		"open_idea": func(context.Context, Action, *actionorigin.Origin) (ActionResult, error) {
			calls.Add(1)
			return ActionResult{State: "created", Reference: "alpha/idea"}, nil
		},
	}, Worker: func(_ context.Context, x Execution, emit func(string, any) error) (WorkerResult, error) {
		native := &NativeCheckpoint{Backend: "codex", Model: "model", SessionID: "native", Fingerprint: "bootstrap", TurnID: x.Turn.Reference.ID}
		if err := emit(Selection, AgentSelection{Backend: native.Backend, Model: native.Model, SessionID: native.SessionID}); err != nil {
			return WorkerResult{}, err
		}
		if x.Turn.Reference.RequestID == "empty" {
			return WorkerResult{Native: native}, nil
		}
		if err := emit(Assistant, Message{ID: "progress", Text: "Opening the idea."}); err != nil {
			return WorkerResult{}, err
		}
		var user OperatorMessage
		if err := json.Unmarshal(x.Turn.Events[0].Payload, &user); err != nil {
			return WorkerResult{}, err
		}
		action := Action{ID: "open", MessageID: user.MessageID, Kind: "open_idea", Target: "alpha/idea", Arguments: json.RawMessage(`{}`)}
		if _, err := c.Do(t.Context(), x.Generation, action); err != nil {
			return WorkerResult{}, err
		}
		return WorkerResult{Native: native}, nil
	}})
	for _, key := range []string{"empty", "action"} {
		turn, err := c.Submit(key, "Open the idea.")
		if err != nil {
			t.Fatal(err)
		}
		sealed := awaitTerminal(t, c, turn.Reference.ID, "failed")
		if !strings.Contains(string(sealed.Events[len(sealed.Events)-1].Payload), "without an answer") {
			t.Fatalf("missing failure reason: %+v", sealed.Events)
		}
		if key == "action" && (len(sealed.Events) != 6 || sealed.Events[2].Kind != Assistant || sealed.Events[4].Kind != ActionOutcome || !strings.Contains(string(sealed.Events[4].Payload), "alpha/idea")) {
			t.Fatalf("committed progress/action lost: %+v", sealed.Events)
		}
	}
	if state, err := store.Snapshot(); err != nil || state.Native != nil || calls.Load() != 1 {
		t.Fatalf("terminal continuation or effect count: %+v, %d, %v", state.Native, calls.Load(), err)
	}
}
