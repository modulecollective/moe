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

var ErrOwned = errors.New("conversation: another serve owns this conversation")

// Owner holds the conversation lifetime guard. It is distinct from repolock:
// waiting for the model never locks the journal, and there is no PID/age expiry.
// The fd is close-on-exec, so a worker cannot keep a dead serve's ownership.
type Owner struct {
	file *os.File
	root string
}

func Acquire(root string) (*Owner, error) {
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
			return nil, ErrOwned
		}
		return nil, err
	}
	return &Owner{file: f, root: canonical}, nil
}

func (o *Owner) Close() error {
	if o.file == nil {
		return nil
	}
	f := o.file
	o.file = nil
	return f.Close()
}

func (o *Owner) check(s *Store) error {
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

// Spool publishes no bytes itself: Append must succeed before a caller may
// stream an event. Every record is a message/tool/action boundary and is fsynced.
// There is exactly one producer, the coordinator; checkpointing uses Events.
type Spool struct {
	file   *os.File
	events []Event
	failed error
}

func (s *Spool) Events() []Event {
	events := slices.Clone(s.events)
	for i := range events {
		events[i].Payload = slices.Clone(events[i].Payload)
	}
	return events
}

func (s *Spool) Close() error { return s.file.Close() }

func (s *Spool) Append(at time.Time, kind string, payload any) (Event, error) {
	if s.failed != nil {
		return Event{}, s.failed
	}
	e, err := NewEvent(s.events[0].TurnID, uint64(len(s.events)+1), at, kind, payload)
	if err != nil {
		return Event{}, err
	}
	events := append(slices.Clone(s.events), e)
	if err := validateEvents(events); err != nil {
		return Event{}, err
	}
	if kind == Terminal {
		var status TurnStatus
		_ = json.Unmarshal(e.Payload, &status)
		if status.State == "completed" && !hasAnswer(s.events) {
			return Event{}, fmt.Errorf("%w: turn ended without an answer", errIncompleteTurn)
		}
	}
	body, err := encodeEvents([]Event{e})
	if err != nil {
		return Event{}, err
	}
	if _, err := s.file.Write(body); err != nil {
		s.failed = err
		return Event{}, err
	}
	if err := s.file.Sync(); err != nil {
		s.failed = err
		return Event{}, err
	}
	s.events = events
	return e, nil
}

// A progress message before a tool exchange does not answer the request.
func hasAnswer(events []Event) bool {
	for _, event := range slices.Backward(events) {
		switch event.Kind {
		case Assistant:
			var message Message
			_ = json.Unmarshal(event.Payload, &message)
			if !message.Partial && strings.TrimSpace(message.Text) != "" {
				return true
			}
		case ToolCall, ToolResult, ActionIntent, ActionOutcome:
			return false
		}
	}
	return false
}

func spoolPath(root, id string) string {
	return filepath.Join(root, ".moe", "conversation", "spool", id+".jsonl")
}

// BeginSpool starts from an accepted canonical chunk. A leftover spool must be
// reconciled before new execution; BeginSpool never guesses whether to rerun it.
func (o *Owner) BeginSpool(store *Store, id string) (*Spool, error) {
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
	return &Spool{file: f, events: turn.Events}, nil
}

// The seam lets tests refuse the publication boundary without faking file I/O.
var syncSpoolDirs = func(root string) error {
	return checkpoint.SyncDirs(root, filepath.Join(root, ".moe", "conversation", "spool"))
}

// Recover imports validated suffixes before any new agent execution. Accepted
// messages with no execution evidence remain queued. Abandoned started turns
// are sealed interrupted, never automatically rerun. Action reconciliation is
// a separate mandatory step before the coordinator admits mutations.
func (o *Owner) Recover(store *Store, at time.Time) error {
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
