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
	text := strings.Repeat("λ", 600000)
	c, client := localEndpoint(t, store, func(_ context.Context, _ Execution, emit func(string, any) error) (WorkerResult, error) {
		return WorkerResult{}, emit(Assistant, Message{ID: "long", Text: text})
	})
	// Each original-byte request reopens the committed 1.2 MB event.
	// Keep the whole multi-page probe bounded even under race instrumentation.
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	var turn Reference
	if err := client.Call(ctx, "submit", SubmitRequest{RequestID: "request", Text: "large reply"}, &turn); err != nil {
		t.Fatal(err)
	}
	awaitTerminal(t, c, turn.ID, "completed")
	var retry Reference
	if err := client.Call(ctx, "submit", SubmitRequest{RequestID: "request", Text: "large reply"}, &retry); err != nil || turn != retry {
		t.Fatalf("retry of oversized exchange: got %+v, want %+v, err %v", retry, turn, err)
	}
	var page ViewPage
	if err := client.Call(ctx, "view", EventsRequest{TurnID: turn.ID, Limit: 1}, &page); err != nil || len(page.Events) != 1 || !page.More {
		t.Fatalf("first event page: %+v %v", page, err)
	}
	if err := client.Call(ctx, "view", EventsRequest{TurnID: turn.ID, After: 1, Limit: 1}, &page); err != nil || len(page.Events) != 1 || !page.Events[0].Excerpted {
		t.Fatalf("oversized event not reachable by reference: %v", err)
	}
	var assembled strings.Builder
	offset := 0
	for {
		var chunk EventPage
		if err := client.Call(ctx, "event", EventRequest{TurnID: turn.ID, Sequence: 2, Offset: offset, Limit: 64 << 10}, &chunk); err != nil {
			t.Fatal(err)
		}
		assembled.WriteString(chunk.Data)
		if chunk.Done {
			break
		}
		if chunk.Next <= offset {
			t.Fatal("chunk cursor stalled")
		}
		offset = chunk.Next
	}
	var original Event
	if err := json.Unmarshal([]byte(assembled.String()), &original); err != nil {
		t.Fatal(err)
	}
	var reply Message
	if err := json.Unmarshal(original.Payload, &reply); err != nil || reply.Text != text {
		t.Fatal("oversized original was clipped or corrupted")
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
