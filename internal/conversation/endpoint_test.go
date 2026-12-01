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
	"unicode/utf8"

	"github.com/modulecollective/moe/internal/runsock/runsocktest"
)

func localEndpoint(t *testing.T, store *Store, worker Worker) (*Coordinator, Client) {
	t.Helper()
	network := runsocktest.New()
	restore := SetLocalTransport(network.Listen, network.Dial)
	t.Cleanup(restore)
	c, err := NewCoordinator(store.Root, CoordinatorOptions{Worker: worker})
	if err != nil {
		t.Fatal(err)
	}
	endpoint, err := ListenEndpoint(c)
	if err != nil {
		c.Close()
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := endpoint.Close(); err != nil {
			t.Error(err)
		}
	})
	if err := c.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	return c, Client{Root: store.Root}
}

func TestLocalEndpointAcceptRetryAndStoppedDraftBoundary(t *testing.T) {
	store := fixture(t)
	worker := func(ctx context.Context, x Execution, emit func(string, any) error) (WorkerResult, error) {
		if err := emit(Status, TurnStatus{State: "replying"}); err != nil {
			return WorkerResult{}, err
		}
		<-ctx.Done()
		return WorkerResult{}, ctx.Err()
	}
	c, client := localEndpoint(t, store, worker)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	var first, retry Reference
	req := SubmitRequest{RequestID: "client-id", Text: "original draft"}
	if err := client.Call(ctx, "submit", req, &first); err != nil {
		t.Fatal(err)
	}
	if err := client.Call(ctx, "submit", req, &retry); err != nil || first.ID != retry.ID {
		t.Fatalf("retry: %+v %v", retry, err)
	}
	req.Text = "changed draft"
	if err := client.Call(ctx, "submit", req, &retry); !errors.Is(err, ErrConflict) {
		t.Fatalf("changed retry: %v", err)
	}
	if _, err := NewCoordinator(store.Root, CoordinatorOptions{Worker: worker}); !errors.Is(err, ErrOwned) {
		t.Fatalf("second owner: %v", err)
	}
	refs, err := store.Index(0, 20)
	if err != nil || len(refs) != 1 || refs[0].ID != first.ID {
		t.Fatalf("shared index: %+v %v", refs, err)
	}
	if err := client.Call(ctx, "cancel", TurnRequest{TurnID: first.ID}, nil); err != nil {
		t.Fatal(err)
	}
	awaitTerminal(t, c, first.ID, "cancelled")
	if err := c.Close(); err != nil {
		t.Fatal(err)
	}
	req = SubmitRequest{RequestID: "unaccepted", Text: "keep this local draft"}
	if err := client.Call(ctx, "submit", req, &retry); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("stopped: %v", err)
	}
	state, err := store.Snapshot()
	if err != nil || len(state.Turns) != 1 {
		t.Fatal("queued an unaccepted stopped-server draft")
	}
	clean(t, store)
}

func TestLocalEndpointRejectsForeignIdentityAndUnknownInput(t *testing.T) {
	store := fixture(t)
	_, client := localEndpoint(t, store, func(ctx context.Context, _ Execution, _ func(string, any) error) (WorkerResult, error) {
		<-ctx.Done()
		return WorkerResult{}, ctx.Err()
	})
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	for _, frame := range []requestFrame{
		{Version: 99, Root: store.Root, Op: "status", Body: json.RawMessage(`{}`)},
		{Version: Version, Root: "another-root", Op: "submit", Body: json.RawMessage(`{"request_id":"id","text":"text"}`)},
		{Version: Version, Root: store.Root, Op: "status", Body: json.RawMessage(`{"ignored_action":true}`)},
		{Version: Version, Root: store.Root, Op: "shell", Body: json.RawMessage(`{"command":"false"}`)},
	} {
		conn, err := dialEndpoint(ctx, EndpointPath(store.Root))
		if err != nil {
			t.Fatal(err)
		}
		_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
		if err := json.NewEncoder(conn).Encode(frame); err != nil {
			t.Fatal(err)
		}
		var reply replyFrame
		if err := readFrame(conn, &reply); err != nil {
			t.Fatal(err)
		}
		conn.Close()
		if reply.OK || reply.Error == "" {
			t.Fatalf("accepted bad local input: %+v", reply)
		}
	}
	if err := client.Call(ctx, "action", ActionRequest{Generation: "expired", Action: Action{}}, nil); !errors.Is(err, ErrExpired) {
		t.Fatalf("unscoped mutation: %v", err)
	}
	state, err := store.Snapshot()
	if err != nil || len(state.Turns) != 0 {
		t.Fatal("invalid requests committed")
	}
	clean(t, store)
}

func TestLocalEventPagingRecoversOversizedOriginalWithoutUTF8Loss(t *testing.T) {
	store := fixture(t)
	req := SubmitRequest{RequestID: "request", Text: "large reply"}
	turn, err := store.Accept(req.RequestID, req.Text, instant)
	if err != nil {
		t.Fatalf("accept fixture: %v", err)
	}
	assistant := event(t, turn, Assistant, Message{ID: "long", Text: strings.Repeat("λ", 600000)})
	turn.Events = append(turn.Events, assistant)
	turn.Events = append(turn.Events, event(t, turn, Terminal, TurnStatus{State: "completed"}))
	ref := turn.Reference
	if err := store.Checkpoint(ref.ID, turn.Events, nil); err != nil {
		t.Fatalf("seal fixture: %v", err)
	}
	original, err := json.Marshal(assistant)
	if err != nil {
		t.Fatalf("marshal fixture assistant event: %v", err)
	}
	if len(original) <= maxLocalFrame {
		t.Fatalf("fixture event has %d bytes, want more than frame limit %d", len(original), maxLocalFrame)
	}
	// Force the first request to end between the two bytes of a λ.
	limit := maxEventPage
	if utf8.RuneStart(original[limit]) {
		limit--
	}
	if utf8.RuneStart(original[limit]) {
		t.Fatalf("fixture has no split rune near byte %d", maxEventPage)
	}

	_, client := localEndpoint(t, store, func(context.Context, Execution, func(string, any) error) (WorkerResult, error) {
		t.Error("worker invoked for a sealed turn")
		return WorkerResult{}, nil
	})
	ctx := t.Context()
	var retry Reference
	if err := client.Call(ctx, "submit", req, &retry); err != nil {
		t.Fatalf("submit retry: %v", err)
	}
	if retry != ref {
		t.Fatalf("submit retry reference: got %+v, want %+v", retry, ref)
	}
	var first ViewPage
	if err := client.Call(ctx, "view", EventsRequest{TurnID: ref.ID, Limit: 1}, &first); err != nil {
		t.Fatalf("view after sequence 0: %v", err)
	}
	if len(first.Events) != 1 || !first.More || first.Events[0].Kind != Accepted || first.Events[0].Sequence != turn.Events[0].Sequence {
		t.Fatalf("view after sequence 0: got %d events, more=%t, want one accepted event with more", len(first.Events), first.More)
	}
	after := first.Events[0].Sequence
	var page ViewPage
	if err := client.Call(ctx, "view", EventsRequest{TurnID: ref.ID, After: after, Limit: 1}, &page); err != nil {
		t.Fatalf("view after sequence %d: %v", after, err)
	}
	if len(page.Events) != 1 || !page.Sealed {
		t.Fatalf("view after sequence %d: got %d events, sealed=%t, want one sealed reply event", after, len(page.Events), page.Sealed)
	}
	excerpt := page.Events[0]
	if excerpt.Kind != Assistant || !excerpt.Excerpted || excerpt.Sequence != assistant.Sequence || excerpt.OriginalBytes != len(original) {
		t.Fatalf("view after sequence %d: got kind=%q, excerpted=%t, sequence=%d, original_bytes=%d, want assistant excerpt for sequence %d with %d bytes",
			after, excerpt.Kind, excerpt.Excerpted, excerpt.Sequence, excerpt.OriginalBytes, assistant.Sequence, len(original))
	}

	var assembled strings.Builder
	assembled.Grow(len(original))
	for offset := 0; ; {
		var chunk EventPage
		if err := client.Call(ctx, "event", EventRequest{TurnID: ref.ID, Sequence: excerpt.Sequence, Offset: offset, Limit: limit}, &chunk); err != nil {
			t.Fatalf("event at byte %d: %v", offset, err)
		}
		if chunk.Next <= offset || chunk.Next > len(original) || chunk.Next-offset > limit {
			t.Fatalf("event at byte %d: invalid next offset %d (limit %d, original size %d)", offset, chunk.Next, limit, len(original))
		}
		if chunk.Next < len(original) && !utf8.RuneStart(original[chunk.Next]) {
			t.Fatalf("event at byte %d: next offset %d splits a UTF-8 rune", offset, chunk.Next)
		}
		if len(chunk.Data) != chunk.Next-offset || chunk.Done != (chunk.Next == len(original)) {
			t.Fatalf("event at byte %d: got %d bytes, next=%d, done=%t (original size %d)", offset, len(chunk.Data), chunk.Next, chunk.Done, len(original))
		}
		assembled.WriteString(chunk.Data)
		if chunk.Done {
			break
		}
		offset = chunk.Next
		limit = maxEventPage
	}
	got := assembled.String()
	for offset, want := range original {
		if got[offset] != want {
			t.Fatalf("assembled event differs from the fixture at byte %d", offset)
		}
	}
	clean(t, store)
}

func TestStoppedClientDoesNotCreateRuntimeState(t *testing.T) {
	store := fixture(t)
	network := runsocktest.New()
	restore := SetLocalTransport(network.Listen, network.Dial)
	defer restore()
	var response Reference
	err := (Client{Root: store.Root}).Call(context.Background(), "submit", SubmitRequest{RequestID: "request", Text: "draft"}, &response)
	if !errors.Is(err, ErrUnavailable) {
		t.Fatalf("missing serve: %v", err)
	}
	if _, err := os.Stat(filepath.Join(store.Root, ".moe", "conversation")); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("offline send created a coordinator/queue")
	}
}
