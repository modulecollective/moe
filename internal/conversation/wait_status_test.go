package conversation

import (
	"context"
	"encoding/json"
	"testing"
	"time"
)

func TestReturnedQuotaWaitStaysVisibleAndStopsWithoutRestart(t *testing.T) {
	store := fixture(t)
	called := make(chan Execution, 4)
	reset := time.Now().Add(time.Hour).UTC()
	c := startCoordinator(t, store, CoordinatorOptions{Worker: func(_ context.Context, x Execution, emit func(string, any) error) (WorkerResult, error) {
		called <- x
		if x.Turn.Reference.RequestID == "wait" {
			return WorkerResult{Wait: &TurnStatus{State: "waiting", Detail: "known provider reset", RetryAt: reset, Backend: "claude", Model: "chosen-model"}}, nil
		}
		return WorkerResult{}, emit(Assistant, Message{ID: "reply", Text: "Next explicit message runs."})
	}})
	turn, err := c.Submit("wait", "Wait for quota.")
	if err != nil {
		t.Fatal(err)
	}
	receive(t, called)
	deadline := time.Now().Add(10 * time.Second)
	for {
		c.mu.Lock()
		waiting := c.waiting != nil && c.active == nil
		c.mu.Unlock()
		if waiting {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("worker did not enter its dormant quota wait")
		}
		time.Sleep(5 * time.Millisecond)
	}
	status := c.Status()
	if status.TurnID != turn.Reference.ID || status.State != "waiting" || status.Backend != "claude" || status.Model != "chosen-model" || status.Detail != "known provider reset" || !status.RetryAt.Equal(reset) {
		t.Fatalf("dormant wait reported ready: %+v", status)
	}
	if err := c.Cancel(turn.Reference.ID); err != nil {
		t.Fatal(err)
	}
	stopped, err := store.Read(turn.Reference.ID)
	if err != nil || !stopped.Sealed() {
		t.Fatal("stop did not seal dormant reply", err)
	}
	var terminal TurnStatus
	_ = json.Unmarshal(stopped.Events[len(stopped.Events)-1].Payload, &terminal)
	if terminal.State != "cancelled" {
		t.Fatalf("stop status: %+v", terminal)
	}
	next, err := c.Submit("next", "A new explicit message.")
	if err != nil {
		t.Fatal(err)
	}
	for {
		x := receive(t, called)
		if x.Turn.Reference.ID == turn.Reference.ID {
			t.Fatal("stopped quota message was re-enrolled")
		}
		if x.Turn.Reference.ID == next.Reference.ID {
			break
		}
	}
	awaitTerminal(t, c, next.Reference.ID, "completed")
	if err := c.Close(); err != nil {
		t.Fatal(err)
	}
	clean(t, store)
}

func TestConfiguredSelectionIsNotNativeAdmission(t *testing.T) {
	store := fixture(t)
	configured := make(chan struct{}, 1)
	c := startCoordinator(t, store, CoordinatorOptions{Worker: func(ctx context.Context, _ Execution, emit func(string, any) error) (WorkerResult, error) {
		if err := emit(Selection, AgentSelection{Backend: "claude", Model: "chosen-model"}); err != nil {
			return WorkerResult{}, err
		}
		configured <- struct{}{}
		<-ctx.Done()
		return WorkerResult{}, ctx.Err()
	}})
	turn, err := c.Submit("request", "Check quota before replying.")
	if err != nil {
		t.Fatal(err)
	}
	receive(t, configured)
	if status := c.Status(); status.State != "waiting" || status.Backend != "claude" || status.Model != "chosen-model" {
		t.Fatalf("configuration reported inference: %+v", status)
	}
	if err := c.Cancel(turn.Reference.ID); err != nil {
		t.Fatal(err)
	}
	awaitTerminal(t, c, turn.Reference.ID, "cancelled")
}
