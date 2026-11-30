package conversation

import (
	"encoding/json"
	"errors"
	"testing"
)

func TestCheckpointPreservesToolExchangeAndBindsActionsToOriginalMessage(t *testing.T) {
	store := fixture(t)
	turn := accept(t, store, "request")
	var user OperatorMessage
	if err := json.Unmarshal(turn.Events[0].Payload, &user); err != nil {
		t.Fatal(err)
	}
	appendEvent := func(kind string, payload any) { turn.Events = append(turn.Events, event(t, turn, kind, payload)) }
	appendEvent(ToolCall, Call{ID: "call", Name: "add_note", Arguments: json.RawMessage(`{"project":"moe","run":"fix","text":"original instructions"}`)})
	intent := Action{ID: "action", MessageID: user.MessageID, Kind: "note", Target: "moe/fix", Arguments: json.RawMessage(`{"text":"original instructions"}`)}
	appendEvent(ActionIntent, intent)
	appendEvent(ActionOutcome, Action{ID: intent.ID, MessageID: intent.MessageID, Kind: intent.Kind, Target: intent.Target, Arguments: intent.Arguments, Outcome: "pending delivery", Reference: "moe/fix#1"})
	appendEvent(ToolResult, Result{CallID: "call", Content: json.RawMessage(`{"reference":"moe/fix#1","state":"pending delivery"}`)})
	appendEvent(Compaction, Boundary{Reason: "native compact boundary", SessionID: "native"})
	appendEvent(Assistant, Message{ID: "reply", Text: "Your note is pending delivery."})
	appendEvent(Terminal, TurnStatus{State: "completed"})
	if err := store.Checkpoint(turn.Reference.ID, turn.Events, nil); err != nil {
		t.Fatal(err)
	}
	read, err := store.Read(turn.Reference.ID)
	if err != nil || !sameJSON(read, turn) {
		t.Fatalf("original exchange: %+v %v", read, err)
	}
	clean(t, store)
}

func TestUnmatchedExchangeAndForeignAuthorizationRefuseBeforeCommit(t *testing.T) {
	for _, scenario := range []string{"foreign-message", "changed-target", "unmatched-result", "duplicate-call", "unknown-payload", "missing-sequence"} {
		t.Run(scenario, func(t *testing.T) {
			store := fixture(t)
			turn := accept(t, store, "request")
			var user OperatorMessage
			if err := json.Unmarshal(turn.Events[0].Payload, &user); err != nil {
				t.Fatal(err)
			}
			switch scenario {
			case "foreign-message":
				turn.Events = append(turn.Events, event(t, turn, ActionIntent, Action{ID: "action", MessageID: "old-quoted-message", Kind: "note", Target: "moe/fix", Arguments: json.RawMessage(`{}`)}))
			case "changed-target":
				turn.Events = append(turn.Events, event(t, turn, ActionIntent, Action{ID: "action", MessageID: user.MessageID, Kind: "note", Target: "moe/fix", Arguments: json.RawMessage(`{}`)}))
				turn.Events = append(turn.Events, event(t, turn, ActionOutcome, Action{ID: "action", MessageID: user.MessageID, Kind: "note", Target: "moe/other", Arguments: json.RawMessage(`{}`), Outcome: "done"}))
			case "unmatched-result":
				turn.Events = append(turn.Events, event(t, turn, ToolResult, Result{CallID: "missing", Content: json.RawMessage(`{}`)}))
			case "duplicate-call":
				call := Call{ID: "call", Name: "read", Arguments: json.RawMessage(`{}`)}
				turn.Events = append(turn.Events, event(t, turn, ToolCall, call))
				turn.Events = append(turn.Events, event(t, turn, ToolCall, call))
			case "unknown-payload":
				e := event(t, turn, Assistant, Message{ID: "reply", Text: "text"})
				e.Payload = json.RawMessage(`{"id":"reply","text":"text","secret_authorization":true}`)
				turn.Events = append(turn.Events, e)
			case "missing-sequence":
				e := event(t, turn, Assistant, Message{ID: "reply", Text: "text"})
				e.Sequence++
				turn.Events = append(turn.Events, e)
			}
			err := store.Checkpoint(turn.Reference.ID, turn.Events, nil)
			if !errors.Is(err, ErrMalformed) && !errors.Is(err, ErrConflict) {
				t.Fatalf("invalid exchange accepted: %v", err)
			}
			read, err := store.Read(turn.Reference.ID)
			if err != nil || len(read.Events) != 1 {
				t.Fatalf("bad suffix leaked: %+v %v", read, err)
			}
			clean(t, store)
		})
	}
}
