package conversation

import (
	"context"
	"encoding/json"
	"sync"
	"testing"
	"time"
)

// The change hook fires after each publication, and by the time it fires
// the published event is readable through View: a reader woken by the
// signal never fetches the page that does not hold it yet.
func TestChangeHookFiresAfterEachPublicationIsReadable(t *testing.T) {
	store := fixture(t)
	var mu sync.Mutex
	var c *Coordinator
	var seen []int // View's event count at each signal
	var turnID string
	hook := func() {
		mu.Lock()
		id, coord := turnID, c
		mu.Unlock()
		if id == "" || coord == nil {
			return
		}
		page, err := coord.View(EventsRequest{TurnID: id, Limit: 100})
		if err != nil {
			return
		}
		mu.Lock()
		seen = append(seen, page.EventCount)
		mu.Unlock()
	}
	type step struct {
		kind    string
		payload any
	}
	steps := []step{
		{Selection, AgentSelection{Backend: "claude", Model: "m"}},
		{Status, TurnStatus{State: "replying"}},
		{Assistant, Message{ID: "p1", StreamID: "s", Partial: true, Text: "Hel"}},
		{Assistant, Message{ID: "p2", StreamID: "s", Partial: true, Text: "lo"}},
		{Assistant, Message{ID: "f", StreamID: "s", Text: "Hello"}},
		{ToolCall, Call{ID: "c1", Name: "read_state", Arguments: json.RawMessage(`{}`)}},
		{ToolResult, Result{CallID: "c1", Content: json.RawMessage(`"ok"`)}},
		{Assistant, Message{ID: "answer", Text: "done"}},
	}
	counts := make(chan int, len(steps))
	release := make(chan struct{})
	coord := startCoordinator(t, store, CoordinatorOptions{OnChange: hook, Worker: func(_ context.Context, x Execution, emit func(string, any) error) (WorkerResult, error) {
		<-release
		for _, st := range steps {
			if err := emit(st.kind, st.payload); err != nil {
				return WorkerResult{}, err
			}
			mu.Lock()
			last := 0
			if len(seen) > 0 {
				last = seen[len(seen)-1]
			}
			mu.Unlock()
			counts <- last
		}
		return WorkerResult{}, nil
	}})
	mu.Lock()
	c = coord
	mu.Unlock()
	turn, err := coord.Submit("hook", "hello")
	if err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	turnID = turn.Reference.ID
	mu.Unlock()
	close(release)
	// Each step's signal saw its own event: the accepted event is 1, and
	// every emit adds one.
	for i := range steps {
		select {
		case got := <-counts:
			if want := i + 2; got != want {
				t.Fatalf("step %d (%s): signal saw %d events, want %d", i, steps[i].kind, got, want)
			}
		case <-time.After(10 * time.Second):
			t.Fatal("worker did not finish")
		}
	}
	sealed := awaitTerminal(t, coord, turn.Reference.ID, "completed")
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		mu.Lock()
		last := seen[len(seen)-1]
		mu.Unlock()
		if last == len(sealed.Events) {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("no signal after the terminal event (%d events)", len(sealed.Events))
}

// A cancel and a submit each signal: the status line and the timeline both
// read them.
func TestChangeHookSignalsSubmitAndCancel(t *testing.T) {
	store := fixture(t)
	var mu sync.Mutex
	n := 0
	entered := make(chan struct{})
	coord := startCoordinator(t, store, CoordinatorOptions{OnChange: func() { mu.Lock(); n++; mu.Unlock() }, Worker: func(ctx context.Context, x Execution, emit func(string, any) error) (WorkerResult, error) {
		if err := emit(Selection, AgentSelection{Backend: "claude", Model: "m", SessionID: "s"}); err != nil {
			return WorkerResult{}, err
		}
		close(entered)
		<-ctx.Done()
		return WorkerResult{}, ctx.Err()
	}})
	count := func() int { mu.Lock(); defer mu.Unlock(); return n }
	turn, err := coord.Submit("cancel", "hello")
	if err != nil {
		t.Fatal(err)
	}
	if count() == 0 {
		t.Fatal("submit did not signal")
	}
	<-entered
	before := count()
	if err := coord.Cancel(turn.Reference.ID); err != nil {
		t.Fatal(err)
	}
	if count() <= before {
		t.Fatal("cancel did not signal")
	}
	awaitTerminal(t, coord, turn.Reference.ID, "cancelled")
}

// The view carries each still-open stream's text so far, and drops it when
// the stream completes.
func TestViewCarriesOpenStreamTextUntilItCompletes(t *testing.T) {
	events := []Event{}
	add := func(kind string, payload any) {
		raw, _ := json.Marshal(payload)
		events = append(events, Event{Sequence: uint64(len(events) + 1), Kind: kind, Payload: raw})
	}
	add(Accepted, OperatorMessage{MessageID: "m", Text: "hi"})
	add(Assistant, Message{ID: "a", StreamID: "s", Partial: true, Text: "# Ti"})
	add(Assistant, Message{ID: "b", StreamID: "s", Partial: true, Text: "tle\n\nbody\x1b"})
	turn := Turn{Events: events}
	page, err := viewEvents(turn, EventsRequest{Limit: 2})
	if err != nil {
		t.Fatal(err)
	}
	if got := page.OpenStreams["s"]; got != "# Ti" {
		t.Fatalf("first page open stream = %q", got)
	}
	page, err = viewEvents(turn, EventsRequest{After: 2, Limit: 10})
	if err != nil {
		t.Fatal(err)
	}
	if got := page.OpenStreams["s"]; got != "# Title\n\nbody^[" {
		t.Fatalf("open stream folds every delta from the turn's start: %q", got)
	}
	add(Assistant, Message{ID: "c", StreamID: "s", Text: "# Title\n\nbody\x1b"})
	page, err = viewEvents(Turn{Events: events}, EventsRequest{After: 3, Limit: 10})
	if err != nil {
		t.Fatal(err)
	}
	if page.OpenStreams != nil {
		t.Fatalf("completed stream still open: %v", page.OpenStreams)
	}
}
