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
			if ref.RequestID != requestID {
				continue
			}
			if ref.Kind != Recovery {
				return ErrConflict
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
	if err := c.loadPending(); err != nil {
		return err
	}
	state, err := c.store.Snapshot()
	if err != nil {
		return err
	}
	c.mu.Lock()
	pending := slices.Clone(c.pending)
	c.mu.Unlock()
	for _, p := range pending {
		resolver := c.opts.ReconcileActions[p.Action.Kind]
		if resolver == nil {
			continue
		} // Unknown operations remain inhibited.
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
		if sameJSON(outcome, p.Action) {
			continue
		}
		if _, err := c.store.RecordRecovery(p.TurnID, outcome, time.Now().UTC()); err != nil {
			return err
		}
	}
	return c.loadPending()
}
