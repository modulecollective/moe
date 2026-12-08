package conversation

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/modulecollective/moe/internal/conversation/checkpoint"
	"github.com/modulecollective/moe/internal/repolock"
)

var errOwned = errors.New("conversation: another serve owns this conversation")

// owner holds the conversation lifetime guard. It is distinct from repolock:
// waiting for the model never locks the journal, and there is no PID/age expiry.
// The fd is close-on-exec, so a worker cannot keep a dead serve's ownership.
type owner struct {
	file *os.File
	root string
}

func Acquire(root string) (*owner, error) {
	canonical, err := LiveRoot(root)
	if err != nil {
		return nil, err
	}
	if _, err := repolock.EnsureDir(canonical); err != nil {
		return nil, err
	}
	dir := filepath.Join(canonical, ".moe", "conversation")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	if err := os.Chmod(dir, 0o700); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(filepath.Join(dir, "owner.lock"), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		f.Close()
		if errors.Is(err, syscall.EWOULDBLOCK) {
			return nil, errOwned
		}
		return nil, err
	}
	return &owner{file: f, root: canonical}, nil
}

func (o *owner) Close() error {
	if o.file == nil {
		return nil
	}
	f := o.file
	o.file = nil
	return f.Close()
}

func (o *owner) check(s *Store) error {
	if o == nil || o.file == nil {
		return errors.New("conversation: live owner required")
	}
	canonical, err := filepath.EvalSymlinks(s.Root)
	if err != nil {
		return err
	}
	if canonical != o.root {
		return errors.New("conversation: owner belongs to another bureaucracy")
	}
	return nil
}

// spool publishes no bytes itself: Append must succeed before a caller may
// stream an event. There is exactly one producer, the coordinator.
type spool struct {
	file       *os.File
	events     []Event
	validation *turnValidator
	failed     error
}

// view shares the retained prefix with internal readers. Append only writes
// new slots and never modifies a published payload. Cap the view so an append
// by a reader cannot overwrite the writer's next slot.
func (s *spool) view() []Event {
	return s.events[:len(s.events):len(s.events)]
}

func (s *spool) Events() []Event {
	return cloneEvents(s.events)
}

func (s *spool) Close() error { return s.file.Close() }

func (s *spool) Append(at time.Time, kind string, payload any) (Event, error) {
	if s.failed != nil {
		return Event{}, s.failed
	}
	e, err := marshalEvent(s.validation.turnID, s.validation.sequence+1, at, kind, payload)
	if err != nil {
		return Event{}, err
	}
	body, err := encodeEvents([]Event{e})
	if err != nil {
		return Event{}, err
	}
	if err := s.validation.add(e, true); err != nil {
		return Event{}, err
	}
	_, err = s.file.Write(body)
	if err == nil {
		err = s.file.Sync()
	}
	if err != nil {
		// Disk may contain some or all of the record. Only recovery can
		// determine the next sequence now.
		s.failed = err
		s.validation = nil
		return Event{}, err
	}
	s.events = append(s.events, e)
	e.Payload = slices.Clone(e.Payload)
	return e, nil
}

func spoolPath(root, id string) string {
	return filepath.Join(root, ".moe", "conversation", "spool", id+".jsonl")
}

// BeginSpool starts from an accepted canonical chunk. A leftover spool must be
// reconciled before new execution; BeginSpool never guesses whether to rerun it.
func (o *owner) BeginSpool(store *Store, id string) (*spool, error) {
	if err := o.check(store); err != nil {
		return nil, err
	}
	turn, err := store.Read(id)
	if err != nil {
		return nil, err
	}
	if turn.Sealed() {
		return nil, ErrSealed
	}
	validation, err := validateTurn(turn.Events)
	if err != nil {
		return nil, err
	}
	path := spoolPath(o.root, id)
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, err
	}
	body, err := encodeEvents(turn.Events)
	if err != nil {
		return nil, err
	}
	// Link a fully prepared file. Even the ignored spool never has an observable
	// empty generation, and an existing generation is never overwritten.
	temp, err := os.CreateTemp(filepath.Dir(path), ".spool-*")
	if err != nil {
		return nil, err
	}
	defer os.Remove(temp.Name())
	_, writeErr := temp.Write(body)
	syncErr := temp.Sync()
	closeErr := temp.Close()
	if err := errors.Join(writeErr, syncErr, closeErr); err != nil {
		return nil, err
	}
	if err := os.Link(temp.Name(), path); err != nil {
		if !errors.Is(err, os.ErrExist) {
			return nil, err
		}
		existing, err := os.ReadFile(path)
		if err != nil {
			return nil, err
		}
		if string(existing) != string(body) {
			return nil, errors.New("conversation: unreconciled spool; execution refused")
		}
	}
	if err := syncSpoolDirs(o.root); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return nil, err
	}
	return &spool{file: f, events: turn.Events, validation: validation}, nil
}

// The seam lets tests refuse the publication boundary without faking file I/O.
var syncSpoolDirs = func(root string) error {
	return checkpoint.SyncDirs(root, filepath.Join(root, ".moe", "conversation", "spool"))
}

// Recover imports validated suffixes before any new agent execution. Accepted
// messages with no execution evidence remain queued. Abandoned started turns
// are sealed interrupted, never automatically rerun. Action reconciliation is
// a separate mandatory step before the coordinator admits mutations.
func (o *owner) Recover(store *Store, at time.Time) error {
	if err := o.check(store); err != nil {
		return err
	}
	var head string
	var state State
	// Taking the shared write lock settles an abandoned checkpoint before the
	// pinned snapshot is used to reconcile the owner's private spools.
	store.mu.Lock()
	err := repolock.With(store.Root, repolock.Options{Purpose: "conversation-recover-checkpoint"}, func() error {
		var err error
		head, state, err = store.snapshot()
		return err
	})
	store.mu.Unlock()
	if err != nil {
		return err
	}
	type recovery struct {
		turn   Turn
		events []Event
		spool  string
	}
	var pending []recovery
	known := map[string]bool{}
	intents := map[string]Action{}
	// Validate everything before importing anything, so corrupt runtime state
	// cannot be partly consumed and then mistaken for a healthy startup.
	for _, ref := range state.Turns {
		known[ref.ID] = true
		turn, err := readTurn(store.Root, head, ref)
		if err != nil {
			return err
		}
		if ref.Kind == Recovery {
			var link RecoveryMessage
			_ = json.Unmarshal(turn.Events[0].Payload, &link)
			intent, exists := intents[link.OriginTurn+"/"+link.Action.ID]
			original := link.Action
			original.Outcome, original.Reference, original.Detail = "", "", ""
			if !exists || !sameJSON(intent, original) {
				return fmt.Errorf("%w: recovery has no preceding matching intent", ErrConflict)
			}
		}
		for _, event := range turn.Events {
			if event.Kind != ActionIntent {
				continue
			}
			var action Action
			_ = json.Unmarshal(event.Payload, &action)
			intents[ref.ID+"/"+action.ID] = action
		}
		events := turn.Events
		partialTail := false
		path := spoolPath(o.root, ref.ID)
		body, err := os.ReadFile(path)
		if err == nil {
			partialTail = len(body) > 0 && body[len(body)-1] != '\n'
			live, err := parseEvents(body, true)
			if err != nil {
				return fmt.Errorf("conversation: recover %s: %w", ref.ID, err)
			}
			n := min(len(events), len(live))
			if !sameJSON(events[:n], live[:n]) {
				return ErrConflict
			}
			if len(live) > len(events) {
				if turn.Sealed() {
					return ErrSealed
				}
				events = live
			}
		} else if !errors.Is(err, os.ErrNotExist) {
			return err
		}
		if (executionStarted(events) || partialTail) && events[len(events)-1].Kind != Terminal {
			terminal, err := NewEvent(ref.ID, uint64(len(events)+1), at, Terminal, TurnStatus{State: "interrupted", Detail: "serve stopped before a durable terminal checkpoint; partial reply and action evidence retained"})
			if err != nil {
				return err
			}
			events = append(events, terminal)
		}
		pending = append(pending, recovery{turn, events, path})
	}
	for _, id := range state.Launches {
		launch, err := readLaunch(store.Root, head, id)
		if err != nil {
			return err
		}
		intent, exists := intents[launch.Origin.Turn+"/"+launch.Origin.Action]
		if launch.Origin.Conversation != state.ID || !exists || !sameJSON(intent, launch.Action) {
			return fmt.Errorf("%w: launch has no matching committed action intent", ErrConflict)
		}
	}
	entries, err := os.ReadDir(filepath.Join(o.root, ".moe", "conversation", "spool"))
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	for _, entry := range entries {
		if entry.IsDir() || strings.HasPrefix(entry.Name(), ".spool-") {
			continue
		}
		id, ok := strings.CutSuffix(entry.Name(), ".jsonl")
		if !ok || !known[id] {
			return fmt.Errorf("conversation: unaccepted spool %q", entry.Name())
		}
	}
	for _, p := range pending {
		if err := store.Checkpoint(p.turn.Reference.ID, p.events, nil); err != nil {
			return err
		}
		// Queued acceptance-only spools can also be regenerated from Git. Remove
		// only after the suffix checkpoint succeeds; a failed commit keeps evidence.
		if err := os.Remove(p.spool); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	return nil
}
