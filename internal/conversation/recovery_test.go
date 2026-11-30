package conversation

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync/atomic"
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

func TestRecoveryAndOperatorRequestIdentitiesCannotAlias(t *testing.T) {
	for _, preempt := range []bool{false, true} {
		t.Run(fmt.Sprint(preempt), func(t *testing.T) {
			store := fixture(t)
			original, action := interruptedAction(t, store)
			action.Outcome = "pending delivery"
			identity, err := json.Marshal(struct {
				Turn   string
				Action Action
			}{original.Reference.ID, action})
			if err != nil {
				t.Fatal(err)
			}
			requestID := "recovery-" + textDigest(string(identity))
			text := "Recovery evidence for action " + original.Reference.ID + "/" + action.ID + "."
			if preempt {
				if _, err := store.Accept(requestID, text, instant); err != nil {
					t.Fatal(err)
				}
			}
			recovered, err := store.RecordRecovery(original.Reference.ID, action, instant)
			if err != nil {
				t.Fatal(err)
			}
			user, err := store.Accept(requestID, text, instant)
			if err != nil || user.Reference.ID == recovered.Reference.ID || user.Events[0].Kind != Accepted || user.Reference.Kind != "" || user.Sealed() {
				t.Fatalf("operator send acknowledged a system turn: %+v %v", user, err)
			}
			head := gittest.HeadSHA(t, store.Root)
			if retry, err := store.Accept(requestID, text, instant); err != nil || retry.Reference.ID != user.Reference.ID {
				t.Fatalf("operator retry: %+v %v", retry, err)
			}
			if retry, err := store.RecordRecovery(original.Reference.ID, action, instant); err != nil || retry.Reference.ID != recovered.Reference.ID {
				t.Fatalf("system retry: %+v %v", retry, err)
			}
			if gittest.HeadSHA(t, store.Root) != head {
				t.Fatal("identity-scoped retry duplicated an exchange")
			}
			clean(t, store)
		})
	}
}

func TestRecoveryMustBeCompletedAndValidatedBeforeSpoolImport(t *testing.T) {
	store := fixture(t)
	owner := own(t, store)
	original, action := interruptedAction(t, store)
	action.Outcome = "pending delivery"
	recovered, err := store.RecordRecovery(original.Reference.ID, action, instant)
	if err != nil {
		t.Fatal(err)
	}
	incomplete := append([]Event(nil), recovered.Events...)
	incomplete[1], err = NewEvent(recovered.Reference.ID, 2, instant, Terminal, TurnStatus{State: "interrupted"})
	if err != nil {
		t.Fatal(err)
	}
	if err := validateEvents(incomplete); !errors.Is(err, ErrMalformed) {
		t.Fatalf("incomplete system evidence accepted: %v", err)
	}
	queued := accept(t, store, "queued-before-validation")
	spool, err := owner.BeginSpool(store, queued.Reference.ID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := spool.Append(instant, Assistant, Message{ID: "partial", Text: "original retained suffix", Partial: true}); err != nil {
		t.Fatal(err)
	}
	if err := spool.Close(); err != nil {
		t.Fatal(err)
	}
	var link RecoveryMessage
	if err := json.Unmarshal(recovered.Events[0].Payload, &link); err != nil {
		t.Fatal(err)
	}
	link.Action.Target = "moe/another-run"
	corrupt := append([]Event(nil), recovered.Events...)
	corrupt[0], err = NewEvent(recovered.Reference.ID, 1, instant, Recovery, link)
	if err != nil {
		t.Fatal(err)
	}
	body, err := encodeEvents(corrupt)
	if err != nil {
		t.Fatal(err)
	}
	gittest.WriteAndCommit(t, store.Root, recovered.Reference.Path(), string(body), "Corrupt linked target while retaining valid event shape")
	head := gittest.HeadSHA(t, store.Root)
	if err := owner.Recover(store, instant); !errors.Is(err, ErrConflict) {
		t.Fatalf("wrong original action accepted: %v", err)
	}
	if gittest.HeadSHA(t, store.Root) != head {
		t.Fatal("corrupt linked evidence allowed partial spool import")
	}
	untouched, err := store.Read(queued.Reference.ID)
	if err != nil || untouched.Sealed() || len(untouched.Events) != 1 {
		t.Fatalf("queued original partially imported: %+v %v", untouched, err)
	}
	body, err = encodeEvents(recovered.Events)
	if err != nil {
		t.Fatal(err)
	}
	gittest.WriteAndCommit(t, store.Root, recovered.Reference.Path(), string(body), "Restore the correct linked evidence")
	if err := owner.Recover(store, instant); err != nil {
		t.Fatal(err)
	}
	retained, err := store.Read(queued.Reference.ID)
	if err != nil || !retained.Sealed() || len(retained.Events) != 3 {
		t.Fatalf("valid retained suffix lost: %+v %v", retained, err)
	}
	clean(t, store)
}

func TestRecoveryDuringActiveReplyInvalidatesItsNativeCheckpoint(t *testing.T) {
	store := fixture(t)
	original, action := interruptedAction(t, store)
	var resolved atomic.Bool
	firstStarted := make(chan Execution, 1)
	release := make(chan struct{})
	nextHistory := make(chan Bootstrap, 1)
	c := startCoordinator(t, store, CoordinatorOptions{
		ReconcileActions: map[string]ActionResolver{action.Kind: func(context.Context, Action, *actionorigin.Origin) (ActionResult, error) {
			if resolved.Load() {
				return ActionResult{State: "pending delivery", Reference: "moe/fix#1", Detail: "found the original domain effect"}, nil
			}
			return ActionResult{State: "unknown", Detail: "still checking"}, nil
		}},
		Actions: map[string]ActionHandler{action.Kind: func(context.Context, Action, *actionorigin.Origin) (ActionResult, error) {
			t.Error("reconciliation repeated the original action")
			return ActionResult{}, errors.New("unexpected action")
		}},
		Worker: func(ctx context.Context, x Execution, emit func(string, any) error) (WorkerResult, error) {
			if err := emit(Assistant, Message{ID: "reply", Text: "original assistant reply"}); err != nil {
				return WorkerResult{}, err
			}
			native := &NativeCheckpoint{Backend: "claude", Model: "model", SessionID: "session", Fingerprint: "scope", TurnID: x.Turn.Reference.ID}
			if x.Turn.Reference.RequestID == "in-flight" {
				firstStarted <- x
				select {
				case <-release:
				case <-ctx.Done():
					return WorkerResult{}, ctx.Err()
				}
			} else {
				if x.Native != nil || len(x.Pending) != 0 {
					t.Errorf("next reply got stale resume or pending state: native=%+v pending=%+v", x.Native, x.Pending)
				}
				bootstrap, err := store.Bootstrap(x.Turn.Reference.ID)
				if err != nil {
					return WorkerResult{}, err
				}
				nextHistory <- bootstrap
			}
			return WorkerResult{Native: native}, nil
		},
	})
	first, err := c.Submit("in-flight", "Check on the note.")
	if err != nil {
		t.Fatal(err)
	}
	if x := receive(t, firstStarted); len(x.Pending) != 1 || x.Pending[0].Action.Outcome != "unknown" {
		t.Fatalf("first reply missed unresolved action: %+v", x.Pending)
	}
	next, err := c.Submit("already-queued", "Is the note recorded?")
	if err != nil {
		t.Fatal(err)
	}
	resolved.Store(true)
	if err := c.RefreshActions(context.Background()); err != nil {
		t.Fatal(err)
	}
	close(release)
	history := receive(t, nextHistory)
	if !strings.Contains(history.History, "found the original domain effect") || !strings.Contains(history.History, original.Reference.ID) {
		t.Fatalf("next bootstrap missed the linked result: %s", history.History)
	}
	awaitTerminal(t, c, first.Reference.ID, "completed")
	awaitTerminal(t, c, next.Reference.ID, "completed")
	if err := c.Close(); err != nil {
		t.Fatal(err)
	}
	state, err := store.Snapshot()
	if err != nil || state.Native == nil || state.Native.TurnID != next.Reference.ID {
		t.Fatalf("worker that received the recovery could not resume: %+v %v", state.Native, err)
	}
}

func TestRecoveryDuringSpoolPublicationReachesTheQueuedReply(t *testing.T) {
	store := fixture(t)
	original, action := interruptedAction(t, store)
	var resolved atomic.Bool
	publishing := make(chan struct{}, 1)
	release := make(chan struct{})
	nextHistory := make(chan Bootstrap, 1)
	c := startCoordinator(t, store, CoordinatorOptions{
		ReconcileActions: map[string]ActionResolver{action.Kind: func(context.Context, Action, *actionorigin.Origin) (ActionResult, error) {
			if resolved.Load() {
				return ActionResult{State: "pending delivery", Reference: "moe/fix#1", Detail: "found the original note delivery receipt"}, nil
			}
			return ActionResult{State: "unknown", Detail: "still checking"}, nil
		}},
		Worker: func(_ context.Context, x Execution, emit func(string, any) error) (WorkerResult, error) {
			text := "ordinary reply"
			if x.Turn.Reference.RequestID == "asking-about-note" {
				if x.Native != nil || len(x.Pending) != 0 {
					t.Errorf("worker received stale native or pending state: native=%+v pending=%+v", x.Native, x.Pending)
				}
				bootstrap, err := store.Bootstrap(x.Turn.Reference.ID)
				if err != nil {
					return WorkerResult{}, err
				}
				nextHistory <- bootstrap
				if x.Native == nil && strings.Contains(bootstrap.History, "found the original note delivery receipt") {
					text = "The note is pending delivery to moe/fix#1."
				}
			}
			err := emit(Assistant, Message{ID: "reply", Text: text})
			native := &NativeCheckpoint{Backend: "claude", Model: "model", SessionID: "session", Fingerprint: "scope", TurnID: x.Turn.Reference.ID}
			return WorkerResult{Native: native}, err
		},
	})
	first, err := c.Submit("first-reply", "Check current state.")
	if err != nil {
		t.Fatal(err)
	}
	awaitTerminal(t, c, first.Reference.ID, "completed")
	// Join the first reply's post-terminal work before changing the spool seam.
	if err := c.Close(); err != nil {
		t.Fatal(err)
	}
	state, err := store.Snapshot()
	if err != nil || state.Native == nil {
		t.Fatalf("missing compatible native history before recovery: %+v %v", state.Native, err)
	}

	syncDirs := syncSpoolDirs
	syncSpoolDirs = func(root string) error {
		publishing <- struct{}{}
		<-release
		return syncDirs(root)
	}
	t.Cleanup(func() { syncSpoolDirs = syncDirs })
	c = startCoordinator(t, store, c.opts)
	unblocked := false
	defer func() {
		if !unblocked {
			close(release)
		}
	}()
	next, err := c.Submit("asking-about-note", "Did my earlier note reach the run?")
	if err != nil {
		t.Fatal(err)
	}
	receive(t, publishing)
	resolved.Store(true)
	if err := c.RefreshActions(context.Background()); err != nil {
		t.Fatal(err)
	}
	close(release)
	unblocked = true
	history := receive(t, nextHistory)
	if !strings.Contains(history.History, original.Reference.ID) || !strings.Contains(history.History, "found the original note delivery receipt") {
		t.Fatalf("linked result missing from replacement bootstrap: %s", history.History)
	}
	reply := awaitTerminal(t, c, next.Reference.ID, "completed")
	if !strings.Contains(string(reply.Events[len(reply.Events)-2].Payload), "pending delivery to moe/fix#1") {
		t.Fatalf("reply missed the recovered note outcome: %+v", reply.Events)
	}
	if err := c.Close(); err != nil {
		t.Fatal(err)
	}
	state, err = store.Snapshot()
	if err != nil || state.Native == nil || state.Native.TurnID != next.Reference.ID {
		t.Fatalf("admission watermark discarded a checkpoint that saw recovery: %+v %v", state.Native, err)
	}
}
