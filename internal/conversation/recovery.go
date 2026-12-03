package conversation

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/modulecollective/moe/internal/actionorigin"
	"github.com/modulecollective/moe/internal/repolock"
	"github.com/modulecollective/moe/internal/trailers"
)

// RecordRecovery appends linked system evidence without editing a sealed
// exchange or inventing another operator request. It has no domain side effects.
// Repeating identical evidence returns the same already-sealed recovery turn.
func (s *Store) RecordRecovery(originTurn string, outcome Action, at time.Time) (Turn, error) {
	if !idPattern.MatchString(originTurn) || at.IsZero() {
		return Turn{}, fmt.Errorf("%w: recovery origin/time", ErrInvalidInput)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	var result Turn
	err := repolock.With(s.Root, repolock.Options{Purpose: "conversation-recovery"}, func() error {
		head, state, err := s.snapshot()
		if err != nil {
			return err
		}
		var original Reference
		for _, ref := range state.Turns {
			if ref.ID == originTurn {
				original = ref
				break
			}
		}
		if original.ID == "" || original.Kind == Recovery {
			return fmt.Errorf("%w: original operator turn", ErrNotFound)
		}
		turn, err := readTurn(s.Root, head, original)
		if err != nil {
			return err
		}
		if !turn.Sealed() {
			return fmt.Errorf("%w: recovery requires a sealed original", ErrConflict)
		}
		intent := outcome
		intent.Outcome, intent.Reference, intent.Detail = "", "", ""
		found := false
		for _, event := range turn.Events {
			if event.Kind != ActionIntent {
				continue
			}
			var prior Action
			_ = json.Unmarshal(event.Payload, &prior)
			if prior.ID == outcome.ID && sameJSON(intent, prior) {
				found = true
				break
			}
		}
		if !found {
			return fmt.Errorf("%w: recovery differs from original action intent", ErrConflict)
		}
		identity, err := json.Marshal(struct {
			Turn   string
			Action Action
		}{originTurn, outcome})
		if err != nil {
			return err
		}
		requestID := "recovery-" + textDigest(string(identity))
		for _, ref := range state.Turns {
			if ref.Kind != Recovery || ref.RequestID != requestID {
				continue
			}
			result, err = readTurn(s.Root, head, ref)
			return err
		}
		text := "Recovery evidence for action " + originTurn + "/" + outcome.ID + "."
		ref := Reference{ID: randomID(), Day: at.UTC().Format("2006-01-02"), Sequence: state.NextAcceptance,
			RequestID: requestID, Digest: textDigest(text), Kind: Recovery}
		message := RecoveryMessage{OperatorMessage: OperatorMessage{RequestID: requestID, MessageID: randomID(), Acceptance: ref.Sequence, Text: text}, OriginTurn: originTurn, Action: outcome}
		first, err := NewEvent(ref.ID, 1, at, Recovery, message)
		if err != nil {
			return err
		}
		terminal, err := NewEvent(ref.ID, 2, at, Terminal, TurnStatus{State: "completed", Detail: "linked recovery evidence; original turn remains unchanged"})
		if err != nil {
			return err
		}
		result = Turn{Reference: ref, Events: []Event{first, terminal}}
		state.Turns = append(state.Turns, ref)
		state.NextAcceptance++
		// This native session has not seen the linked exchange. Rehydrate the
		// next explicit message from original history rather than missing it.
		state.Native = nil
		chunk, err := encodeEvents(result.Events)
		if err != nil {
			return err
		}
		body, err := json.MarshalIndent(state, "", "  ")
		if err != nil {
			return err
		}
		// Do not reuse ConversationAction: it belongs only to the domain effect
		// receipt and a second such trailer would make exactly-once lookup fail.
		msg := "Recover MoE conversation action\n\n" + (trailers.Block{Conversation: state.ID, ConversationTurn: ref.ID, ConversationRecovery: originTurn + "/" + outcome.ID}).String()
		return commitFiles(s.Root, msg, []fileUpdate{{statePath, append(body, '\n')}, {ref.Path(), chunk}})
	})
	return result, err
}

// reconcileActions runs after spool import, with the short same-process journal
// gate held. Each resolver owns its ordinary domain lock; no lock is nested.
func (c *Coordinator) reconcileActions(ctx context.Context) error {
	c.mu.Lock()
	pending := slices.Clone(c.pending)
	c.mu.Unlock()
	if len(pending) == 0 {
		return nil
	}
	state, err := c.store.Snapshot()
	if err != nil {
		return err
	}
	var unresolved []PendingAction
	for _, p := range pending {
		original, err := c.store.Read(p.TurnID)
		if err != nil {
			return err
		}
		tool, _ := c.opts.Catalog.Lookup(p.Action.Kind)
		resolver := tool.Recover
		if !original.Sealed() || resolver == nil {
			unresolved = append(unresolved, p)
			continue
		}
		intent := p.Action
		intent.Outcome, intent.Reference, intent.Detail = "", "", ""
		result, err := resolver(ctx, intent, &actionorigin.Origin{Conversation: state.ID, Turn: p.TurnID, Action: intent.ID, Message: intent.MessageID})
		if err != nil {
			return fmt.Errorf("conversation: reconcile %s/%s: %w", p.TurnID, intent.ID, err)
		}
		if result.State == "" {
			return errors.New("conversation: resolver returned no outcome")
		}
		outcome := intent
		outcome.Outcome, outcome.Reference, outcome.Detail = result.State, result.Reference, result.Detail
		if !sameJSON(outcome, p.Action) {
			if _, err := c.store.RecordRecovery(p.TurnID, outcome, time.Now().UTC()); err != nil {
				return err
			}
		}
		tracking := false
		id := LaunchID(&actionorigin.Origin{Conversation: state.ID, Turn: p.TurnID, Action: intent.ID, Message: intent.MessageID})
		if slices.Contains(state.Launches, id) {
			l, err := c.store.ReadLaunch(id)
			if err != nil && !errors.Is(err, ErrNotFound) {
				return err
			}
			tracking = err == nil && !l.Settled()
		}
		if uncertain(result.State) || tracking {
			unresolved = append(unresolved, PendingAction{TurnID: p.TurnID, Action: outcome})
		}
	}
	c.mu.Lock()
	c.pending = unresolved
	c.mu.Unlock()
	return nil
}

// RefreshActions records asynchronous outcomes only after their original reply
// is sealed. Host observers call it after their short write, never inside it.
func (c *Coordinator) RefreshActions(ctx context.Context) error {
	err := c.write(func() error {
		if err := c.available(); err != nil {
			return err
		}
		return c.reconcileActions(ctx)
	})
	if err != nil && !errors.Is(err, ErrUnavailable) {
		c.Inhibit(err)
	}
	return err
}

// waitForRepair owns the pacing boundary; tests can observe it without assuming
// that a real Git recovery finishes within a short wall-clock window.
var waitForRepair = func(ctx context.Context, wake <-chan struct{}, wait time.Duration) bool {
	timer := time.NewTimer(wait)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-wake:
		return true
	case <-timer.C:
		return true
	}
}

// repair is called only by the dispatcher, after the bounded worker drained.
// Recovery never reruns a spent message or invents another effect/launch ID.
func (c *Coordinator) repair(ctx context.Context) bool {
	for ctx.Err() == nil {
		if wait := time.Until(c.reconcileAt); wait > 0 && !waitForRepair(ctx, c.wake, wait) {
			return false
		}
		c.reconcileAt = time.Now().Add(time.Minute)
		err := c.write(func() error {
			c.mu.Lock()
			closed := c.closed
			c.mu.Unlock()
			if closed || ctx.Err() != nil {
				return ErrUnavailable
			}
			if err := c.owner.Recover(c.store, time.Now().UTC()); err != nil {
				return err
			}
			if err := c.loadPending(); err != nil {
				return err
			}
			if err := c.reconcileActions(ctx); err != nil {
				return err
			}
			c.mu.Lock()
			c.active, c.waiting, c.poison = nil, nil, nil
			c.mu.Unlock()
			c.cursor = 0
			return nil
		})
		if err == nil {
			c.changed()
			return true
		}
		if errors.Is(err, ErrUnavailable) {
			return false
		}
		c.fail(err)
	}
	return false
}
