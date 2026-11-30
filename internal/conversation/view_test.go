package conversation

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/modulecollective/moe/internal/runsock/runsocktest"
)

func TestViewPagesBoundedExcerptsAndRetainsReachableOriginals(t *testing.T) {
	store := fixture(t)
	turn, err := store.Accept("long", strings.Repeat("<", 64<<10), instant)
	if err != nil {
		t.Fatal(err)
	}
	giant := strings.Repeat("original λ <tool> \x1b[2J\n", 10000)
	for _, spec := range []struct {
		kind    string
		payload any
	}{
		{Assistant, Message{ID: "long-reply", Text: strings.Repeat("Long prose λ. ", 10000)}},
		{ToolCall, Call{ID: "tool", Name: "read_context", Arguments: json.RawMessage(`{"path":"original"}`)}},
		{ToolResult, Result{CallID: "tool", Content: jsonString(t, giant)}},
		{Terminal, TurnStatus{State: "completed"}},
	} {
		turn.Events = append(turn.Events, event(t, turn, spec.kind, spec.payload))
	}
	if err := store.Checkpoint(turn.Reference.ID, turn.Events, nil); err != nil {
		t.Fatal(err)
	}
	after := uint64(0)
	excerpts := 0
	seen := 0
	for {
		page, err := store.View(EventsRequest{TurnID: turn.Reference.ID, After: after, Limit: 100})
		if err != nil {
			t.Fatal(err)
		}
		wire, err := json.Marshal(page)
		if err != nil || len(wire) >= maxLocalFrame {
			t.Fatalf("unbounded presentation: %d %v", len(wire), err)
		}
		if len(page.Events) == 0 || !page.Sealed || page.EventCount != len(turn.Events) {
			t.Fatalf("unreachable history: %+v", page)
		}
		for _, v := range page.Events {
			seen++
			if v.Sequence != after+1 {
				t.Fatal("view skipped original sequence")
			}
			after = v.Sequence
			if strings.ContainsRune(v.Text, '\x1b') || strings.ContainsRune(v.Detail, '\x1b') {
				t.Fatal("terminal control was executable")
			}
			if v.Excerpted {
				excerpts++
			}
			var original strings.Builder
			offset := 0
			for {
				chunk, err := store.EventChunk(EventRequest{TurnID: turn.Reference.ID, Sequence: v.Sequence, Offset: offset, Limit: 64 << 10})
				if err != nil {
					t.Fatal(err)
				}
				original.WriteString(chunk.Data)
				offset = chunk.Next
				if chunk.Done {
					break
				}
			}
			expected, _ := json.Marshal(turn.Events[v.Sequence-1])
			if original.String() != string(expected) || original.Len() != v.OriginalBytes {
				t.Fatal("excerpt does not lead to the full original")
			}
		}
		if !page.More {
			break
		}
	}
	if seen != len(turn.Events) || excerpts < 3 {
		t.Fatalf("coverage: seen=%d excerpts=%d", seen, excerpts)
	}
	clean(t, store)
}

func jsonString(t *testing.T, text string) json.RawMessage {
	t.Helper()
	b, err := json.Marshal(text)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func TestLocalViewUsesLiveSuffixAndOfflineViewUsesCommittedOriginal(t *testing.T) {
	network := runsocktest.New()
	t.Cleanup(SetLocalTransport(network.Listen, network.Dial))
	store := fixture(t)
	entered := make(chan Execution, 1)
	c, err := NewCoordinator(store.Root, CoordinatorOptions{Worker: func(ctx context.Context, x Execution, emit func(string, any) error) (WorkerResult, error) {
		if err := emit(Assistant, Message{ID: "partial", Text: "visible \x1b[2J evidence", Partial: true}); err != nil {
			return WorkerResult{}, err
		}
		entered <- x
		<-ctx.Done()
		return WorkerResult{}, ctx.Err()
	}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.Close() })
	endpoint, err := ListenEndpoint(c)
	if err != nil {
		t.Fatal(err)
	}
	defer endpoint.Close()
	if err := c.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	turn, err := c.Submit("live", "Original message")
	if err != nil {
		t.Fatal(err)
	}
	receive(t, entered)
	var page ViewPage
	if err := (Client{Root: store.Root}).Call(context.Background(), "view", EventsRequest{TurnID: turn.Reference.ID, Limit: 20}, &page); err != nil {
		t.Fatal(err)
	}
	if page.Sealed || len(page.Events) != 2 || page.Events[1].Text != "visible ^[[2J evidence" {
		t.Fatalf("live suffix missing/unsafe: %+v", page)
	}
	before, err := store.View(EventsRequest{TurnID: turn.Reference.ID, Limit: 20})
	if err != nil || len(before.Events) != 1 {
		t.Fatal("offline read consumed private suffix", err)
	}
	if err := c.Cancel(turn.Reference.ID); err != nil {
		t.Fatal(err)
	}
	if err := c.Close(); err != nil {
		t.Fatal(err)
	}
	after, err := store.View(EventsRequest{TurnID: turn.Reference.ID, Limit: 20})
	if err != nil || !after.Sealed || len(after.Events) != 3 {
		t.Fatal("committed original unavailable after stop", err)
	}
	clean(t, store)
}
