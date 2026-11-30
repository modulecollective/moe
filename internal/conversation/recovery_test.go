package conversation

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/modulecollective/moe/internal/actionorigin"
	"github.com/modulecollective/moe/internal/git/gittest"
)

func interruptedAction(t *testing.T, store *Store) (Turn, Action) {
	t.Helper()
	turn := accept(t, store, "original-request")
	var message OperatorMessage
	if err := json.Unmarshal(turn.Events[0].Payload, &message); err != nil {
		t.Fatal(err)
	}
	action := Action{ID: "note-once", MessageID: message.MessageID, Kind: "note_run", Target: "moe/fix", Arguments: json.RawMessage(`{"text":"original note"}`)}
	turn.Events = append(turn.Events, event(t, turn, ActionIntent, action))
	turn.Events = append(turn.Events, event(t, turn, Terminal, TurnStatus{State: "interrupted"}))
	if err := store.Checkpoint(turn.Reference.ID, turn.Events, nil); err != nil {
		t.Fatal(err)
	}
	return turn, action
}

func TestLinkedRecoveryPreservesOriginalSealedTurnAndEntersQueuedBootstrap(t *testing.T) {
	store := fixture(t)
	original, action := interruptedAction(t, store)
	later, err := store.Accept("later-completed", "A later completed exchange.", instant)
	if err != nil {
		t.Fatal(err)
	}
	later.Events = append(later.Events, event(t, later, Assistant, Message{ID: "later-reply", Text: "original later reply"}))
	later.Events = append(later.Events, event(t, later, Terminal, TurnStatus{State: "completed"}))
	native := &NativeCheckpoint{Backend: "claude", Model: "model", SessionID: "native-session", Fingerprint: "scope", TurnID: later.Reference.ID}
	if err := store.Checkpoint(later.Reference.ID, later.Events, native); err != nil {
		t.Fatal(err)
	}
	queued, err := store.Accept("queued", "What happened to my earlier note?", instant)
	if err != nil {
		t.Fatal(err)
	}
	action.Outcome, action.Reference, action.Detail = "pending delivery", "moe/fix#1", "matched the ordinary domain receipt"
	recovered, err := store.RecordRecovery(original.Reference.ID, action, instant.Add(24*time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	if recovered.Reference.Kind != Recovery || len(recovered.Events) != 2 || recovered.Events[0].Kind != Recovery || !recovered.Sealed() {
		t.Fatalf("recovery pretended to be an operator or open model turn: %+v", recovered)
	}
	old, err := store.Read(original.Reference.ID)
	if err != nil || !sameJSON(old, original) {
		t.Fatalf("sealed original was rewritten: %+v %v", old, err)
	}
	state, err := store.Snapshot()
	if err != nil || state.Native != nil {
		t.Fatalf("native session missed linked recovery but stayed resumable: %+v %v", state, err)
	}
	head := gittest.HeadSHA(t, store.Root)
	retry, err := store.RecordRecovery(original.Reference.ID, action, instant.Add(48*time.Hour))
	if err != nil || !sameJSON(retry, recovered) || gittest.HeadSHA(t, store.Root) != head {
		t.Fatalf("recovery evidence duplicated: %+v %v", retry, err)
	}
	message := gittest.Output(t, store.Root, "log", "-1", "--format=%B")
	if !strings.Contains(message, "MoE-Conversation-Recovery: "+original.Reference.ID+"/"+action.ID) || strings.Contains(message, "MoE-Conversation-Action:") {
		t.Fatalf("recovery polluted exactly-once domain receipts: %s", message)
	}
	bootstrap, err := store.Bootstrap(queued.Reference.ID)
	if err != nil || !strings.Contains(bootstrap.History, recovered.Reference.ID) || !strings.Contains(bootstrap.History, "matched the ordinary domain receipt") || bootstrap.Current.Text != "What happened to my earlier note?" {
		t.Fatalf("queued message missed later recovery about its predecessor: %+v %v", bootstrap, err)
	}
	hits, err := store.Search(SearchRequest{Limit: 20, MessageID: action.MessageID})
	if err != nil || len(hits.Hits) != 2 || hits.Hits[0].Reference.ID != recovered.Reference.ID || hits.Hits[0].EventCount != 2 {
		t.Fatalf("linked recovery is not discoverable: %+v %v", hits, err)
	}
	executions := make(chan Execution, 2)
	c := startCoordinator(t, store, CoordinatorOptions{Worker: func(_ context.Context, x Execution, emit func(string, any) error) (WorkerResult, error) {
		executions <- x
		return WorkerResult{}, emit(Assistant, Message{ID: "new-reply", Text: "original next reply"})
	}})
	x := receive(t, executions)
	if x.Turn.Reference.ID != queued.Reference.ID || len(x.Pending) != 0 {
		t.Fatalf("recovered effect stayed unresolved or recovery itself executed: %+v", x)
	}
	awaitTerminal(t, c, queued.Reference.ID, "completed")
	if err := c.Close(); err != nil {
		t.Fatal(err)
	}
	select {
	case extra := <-executions:
		t.Fatalf("sealed system recovery ran a model: %+v", extra)
	default:
	}
	clean(t, store)
}

func TestRecoveryRejectsChangedOriginAndCannotBeExtended(t *testing.T) {
	store := fixture(t)
	original, action := interruptedAction(t, store)
	action.Outcome = "interrupted before effect"
	changed := action
	changed.Target = "moe/other"
	before := gittest.HeadSHA(t, store.Root)
	if _, err := store.RecordRecovery(original.Reference.ID, changed, instant); !errors.Is(err, ErrConflict) {
		t.Fatalf("changed recovery target accepted: %v", err)
	}
	if gittest.HeadSHA(t, store.Root) != before {
		t.Fatal("invalid recovery committed")
	}
	recovered, err := store.RecordRecovery(original.Reference.ID, action, instant)
	if err != nil {
		t.Fatal(err)
	}
	recovered.Events = append(recovered.Events, event(t, recovered, Assistant, Message{ID: "rewrite", Text: "must not append"}))
	if err := store.Checkpoint(recovered.Reference.ID, recovered.Events, nil); !errors.Is(err, ErrSealed) && !errors.Is(err, ErrMalformed) {
		t.Fatalf("sealed recovery extended: %v", err)
	}
	clean(t, store)
}

func TestUnknownRecoveryInhibitsOnlyMatchingOperation(t *testing.T) {
	store := fixture(t)
	original, action := interruptedAction(t, store)
	entered := make(chan Execution, 1)
	c := startCoordinator(t, store, CoordinatorOptions{
		ReconcileActions: map[string]ActionResolver{action.Kind: func(context.Context, Action, *actionorigin.Origin) (ActionResult, error) {
			return ActionResult{State: "unknown", Detail: "receipt host cannot be reached"}, nil
		}},
		ReadTools: map[string]ReadToolHandler{"read_state": func(context.Context, json.RawMessage) (any, error) { return "current diagnosis", nil }},
		Actions: map[string]ActionHandler{action.Kind: func(context.Context, Action, *actionorigin.Origin) (ActionResult, error) {
			return ActionResult{State: "pending delivery"}, nil
		}},
		Worker: func(ctx context.Context, x Execution, emit func(string, any) error) (WorkerResult, error) {
			if err := emit(Status, TurnStatus{State: "replying"}); err != nil {
				return WorkerResult{}, err
			}
			entered <- x
			<-ctx.Done()
			return WorkerResult{}, ctx.Err()
		},
	})
	turn, err := c.Submit("diagnose", "Inspect the unknown receipt.")
	if err != nil {
		t.Fatal(err)
	}
	x := receive(t, entered)
	if len(x.Pending) != 1 || x.Pending[0].TurnID != original.Reference.ID || x.Pending[0].Action.Outcome != "unknown" {
		t.Fatalf("lost unknown evidence: %+v", x)
	}
	if _, err := c.ReadTool(context.Background(), ReadToolRequest{Generation: x.Generation, Name: "read_state", Arguments: json.RawMessage(`{"offset":0,"limit":20}`)}); err != nil {
		t.Fatalf("read-only diagnosis blocked: %v", err)
	}
	var message OperatorMessage
	if err := json.Unmarshal(turn.Events[0].Payload, &message); err != nil {
		t.Fatal(err)
	}
	retry := action
	retry.ID, retry.MessageID = "new-id", message.MessageID
	if _, err := c.Do(context.Background(), x.Generation, retry); !errors.Is(err, ErrUnresolved) {
		t.Fatalf("new ID bypassed unknown target: %v", err)
	}
	retry.Target = "moe/independent"
	if _, err := c.Do(context.Background(), x.Generation, retry); err != nil {
		t.Fatalf("independent target blocked: %v", err)
	}
	if err := c.Close(); err != nil {
		t.Fatal(err)
	}
	clean(t, store)
}

func TestResolverFailureReleasesOwnerAndStartsNoWorker(t *testing.T) {
	store := fixture(t)
	_, action := interruptedAction(t, store)
	_, err := NewCoordinator(store.Root, CoordinatorOptions{
		Worker: func(context.Context, Execution, func(string, any) error) (WorkerResult, error) {
			t.Error("worker started before reconciliation")
			return WorkerResult{}, nil
		},
		ReconcileActions: map[string]ActionResolver{action.Kind: func(context.Context, Action, *actionorigin.Origin) (ActionResult, error) {
			return ActionResult{}, errors.New("journal unavailable")
		}},
	})
	if err == nil || !strings.Contains(err.Error(), "journal unavailable") {
		t.Fatalf("lookup failure was hidden: %v", err)
	}
	owner, err := Acquire(store.Root)
	if err != nil {
		t.Fatalf("failed startup retained lifetime guard: %v", err)
	}
	if err := owner.Close(); err != nil {
		t.Fatal(err)
	}
	clean(t, store)
}
