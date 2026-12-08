package conversation

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/modulecollective/moe/internal/git/gittest"
	"github.com/modulecollective/moe/internal/repolock"
)

func own(t *testing.T, store *Store) *owner {
	t.Helper()
	owner, err := Acquire(store.Root)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := owner.Close(); err != nil {
			t.Error(err)
		}
	})
	return owner
}

func TestLifetimeOwnershipNoExpiryAndRootScope(t *testing.T) {
	store := fixture(t)
	owner := own(t, store)
	if _, err := Acquire(store.Root); !errors.Is(err, errOwned) {
		t.Fatalf("second owner: %v", err)
	}
	alias := filepath.Join(t.TempDir(), "alias")
	if err := os.Symlink(store.Root, alias); err != nil {
		t.Fatal(err)
	}
	if _, err := Acquire(alias); !errors.Is(err, errOwned) {
		t.Fatalf("alias stole owner: %v", err)
	}
	if err := owner.check(&Store{Root: t.TempDir()}); err == nil {
		t.Fatal("cross-root ownership")
	}
	if err := owner.Close(); err != nil {
		t.Fatal(err)
	}
	next := own(t, store)
	if err := next.Close(); err != nil {
		t.Fatal(err)
	}
	if err := owner.Recover(store, instant); err == nil {
		t.Fatal("closed owner recovered")
	}
}

func TestSpoolRecoveryRetainsPartialReplyAndQueuedAcceptance(t *testing.T) {
	store := fixture(t)
	owner := own(t, store)
	active := accept(t, store, "active")
	queued := accept(t, store, "queued")
	spool, err := owner.BeginSpool(store, active.Reference.ID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := spool.Append(instant, Selection, AgentSelection{Backend: "claude", Model: "model", SessionID: "native"}); err != nil {
		t.Fatal(err)
	}
	appended, err := spool.Append(instant, Assistant, Message{ID: "partial", Text: "retained partial reply", Partial: true})
	if err != nil {
		t.Fatal(err)
	}
	appended.Payload[0] = 'x'
	// No repository lock is held while waiting on model output.
	if err := repolock.With(store.Root, repolock.Options{Purpose: "another-writer"}, func() error { return nil }); err != nil {
		t.Fatal(err)
	}
	clean(t, store)
	read, err := store.Read(active.Reference.ID)
	if err != nil || len(read.Events) != 1 {
		t.Fatal("reader saw uncheckpointed suffix")
	}
	copied := spool.Events()
	copied[0].Payload[0] = 'x'
	copied[1] = Event{}
	if err := validateEvents(spool.Events()); err != nil {
		t.Fatal("caller mutated spool events")
	}
	if err := spool.Close(); err != nil {
		t.Fatal(err)
	}
	if err := owner.Close(); err != nil {
		t.Fatal(err)
	}
	owner = own(t, store)
	if _, err := owner.BeginSpool(store, active.Reference.ID); err == nil {
		t.Fatal("started unreconciled spool")
	}
	if err := owner.Recover(store, instant.Add(24*time.Hour)); err != nil {
		t.Fatal(err)
	}
	read, err = store.Read(active.Reference.ID)
	if err != nil || len(read.Events) != 4 || !read.Sealed() {
		t.Fatalf("recovery: %+v %v", read, err)
	}
	var status TurnStatus
	_ = json.Unmarshal(read.Events[3].Payload, &status)
	if status.State != "interrupted" || read.Reference.Day != active.Reference.Day {
		t.Fatalf("terminal: %+v", status)
	}
	var message Message
	_ = json.Unmarshal(read.Events[2].Payload, &message)
	if message.Text != "retained partial reply" || !message.Partial {
		t.Fatalf("lost partial: %+v", message)
	}
	read, err = store.Read(queued.Reference.ID)
	if err != nil || read.Sealed() || len(read.Events) != 1 {
		t.Fatalf("queued lost: %+v %v", read, err)
	}
	if _, err := owner.BeginSpool(store, active.Reference.ID); !errors.Is(err, ErrSealed) {
		t.Fatalf("reran interrupted turn: %v", err)
	}
	head := gittest.HeadSHA(t, store.Root)
	if err := owner.Recover(store, instant); err != nil {
		t.Fatal(err)
	}
	if head != gittest.HeadSHA(t, store.Root) {
		t.Fatal("recovery rewrote sealed turn")
	}
	clean(t, store)
}

func TestRecoveryCommitFailureKeepsSpoolForRetry(t *testing.T) {
	store := fixture(t)
	owner := own(t, store)
	turn := accept(t, store, "one")
	spool, err := owner.BeginSpool(store, turn.Reference.ID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := spool.Append(instant, Assistant, Message{ID: "reply", Text: "original reply"}); err != nil {
		t.Fatal(err)
	}
	if _, err := spool.Append(instant, Terminal, TurnStatus{State: "completed"}); err != nil {
		t.Fatal(err)
	}
	if err := spool.Close(); err != nil {
		t.Fatal(err)
	}
	path := spoolPath(store.Root, turn.Reference.ID)
	before, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	restore := gittest.FailCommits(t, store.Root)
	if err := owner.Recover(store, instant); err == nil {
		t.Fatal("recovery committed")
	}
	after, err := os.ReadFile(path)
	if err != nil || string(before) != string(after) {
		t.Fatal("failed recovery lost spool")
	}
	clean(t, store)
	restore()
	if err := owner.Recover(store, instant); err != nil {
		t.Fatal(err)
	}
	read, err := store.Read(turn.Reference.ID)
	if err != nil || !read.Sealed() || len(read.Events) != 3 {
		t.Fatalf("recovered: %+v %v", read, err)
	}
	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("checkpointed spool still present")
	}
	clean(t, store)
}

func TestPartialTrailingWriteNeverReplaysAStartedMessage(t *testing.T) {
	store := fixture(t)
	owner := own(t, store)
	turn := accept(t, store, "one")
	spool, err := owner.BeginSpool(store, turn.Reference.ID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := spool.file.Write([]byte(`{"version":1,"kind":"selection"`)); err != nil {
		t.Fatal(err)
	}
	if err := spool.Close(); err != nil {
		t.Fatal(err)
	}
	if err := owner.Recover(store, instant); err != nil {
		t.Fatal(err)
	}
	read, err := store.Read(turn.Reference.ID)
	if err != nil || !read.Sealed() {
		t.Fatalf("torn turn replayable: %+v %v", read, err)
	}
	clean(t, store)
}

func TestMalformedSpoolRefusesWithoutImportingOtherTurns(t *testing.T) {
	store := fixture(t)
	owner := own(t, store)
	for _, request := range []string{"one", "two"} {
		turn := accept(t, store, request)
		spool, err := owner.BeginSpool(store, turn.Reference.ID)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := spool.Append(instant, Assistant, Message{ID: "reply", Text: "preserve"}); err != nil {
			t.Fatal(err)
		}
		if request == "two" {
			if _, err := spool.file.Write([]byte("not-json\n")); err != nil {
				t.Fatal(err)
			}
		}
		if err := spool.Close(); err != nil {
			t.Fatal(err)
		}
	}
	head := gittest.HeadSHA(t, store.Root)
	if err := owner.Recover(store, instant); !errors.Is(err, errMalformed) {
		t.Fatalf("corruption: %v", err)
	}
	if head != gittest.HeadSHA(t, store.Root) {
		t.Fatal("imported before validating all spools")
	}
	clean(t, store)
}

func TestSpoolSeedsValidationAndRetriesRejectedEvents(t *testing.T) {
	store := fixture(t)
	owner := own(t, store)
	turn := accept(t, store, "retry")
	var operator OperatorMessage
	if err := json.Unmarshal(turn.Events[0].Payload, &operator); err != nil {
		t.Fatal(err)
	}
	call := Call{ID: "tool", Name: "read", Arguments: json.RawMessage(`{}`)}
	result := Result{CallID: call.ID, Content: json.RawMessage(`{}`)}
	intent := Action{ID: "action", MessageID: operator.MessageID, Kind: "note", Target: "moe/run", Arguments: json.RawMessage(`{}`)}
	outcome := intent
	outcome.Outcome = "done"
	otherOutcome := outcome
	otherOutcome.Target = "moe/other"
	part := Message{ID: "part", StreamID: "one", Partial: true, Text: "first λ"}
	blank := Message{ID: "blank-part", StreamID: "two", Partial: true}
	turn.Events = append(turn.Events, event(t, turn, Assistant, part))
	turn.Events = append(turn.Events, event(t, turn, ToolCall, call))
	turn.Events = append(turn.Events, event(t, turn, ActionIntent, intent))
	turn.Events = append(turn.Events, event(t, turn, Assistant, blank))
	if err := store.Checkpoint(turn.Reference.ID, turn.Events, nil); err != nil {
		t.Fatal(err)
	}
	spool, err := owner.BeginSpool(store, turn.Reference.ID)
	if err != nil {
		t.Fatal(err)
	}
	defer spool.Close()
	path := spoolPath(store.Root, turn.Reference.ID)
	readSpool := func(t *testing.T) []byte {
		t.Helper()
		body, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		return body
	}
	completed := TurnStatus{State: "completed"}
	for _, step := range []struct {
		name    string
		kind    string
		payload any
		refusal error
		detail  string
	}{
		{"duplicate message", Assistant, part, ErrConflict, "repeated message"},
		{"duplicate call", ToolCall, call, ErrConflict, "repeated call"},
		{"duplicate action", ActionIntent, intent, ErrConflict, "repeated action"},
		{"mismatched final", Assistant, Message{ID: "final-one", StreamID: "one", Text: "different"}, errMalformed, "differs"},
		{"missing call", ToolResult, Result{CallID: "other", Content: result.Content}, errMalformed, "unmatched result"},
		{"mismatched outcome", ActionOutcome, otherOutcome, errMalformed, "unmatched outcome"},
		{"correct outcome", ActionOutcome, outcome, nil, ""},
		{"duplicate outcome", ActionOutcome, outcome, errMalformed, "unmatched outcome"},
		{"missing result before unfinished streams", Terminal, completed, errIncompleteTurn, "missing tool result"},
		{"correct final reuses ID", Assistant, Message{ID: "final-one", StreamID: "one", Text: part.Text + " with a suffix"}, nil, ""},
		{"closed stream", Assistant, Message{ID: "late-part", StreamID: "one", Partial: true, Text: "late"}, errMalformed, "text after completed stream"},
		{"correct result", ToolResult, result, nil, ""},
		{"duplicate result", ToolResult, result, errMalformed, "unmatched result"},
		{"empty partial opens stream before answer check", Terminal, completed, errIncompleteTurn, "unfinished text stream"},
		{"blank final closes empty stream", Assistant, Message{ID: "final-two", StreamID: "two", Text: " "}, nil, ""},
		{"answer cleared by tool", Terminal, completed, errIncompleteTurn, "without an answer"},
		{"final answer reuses ID rejected on closed stream", Assistant, Message{ID: "late-part", Text: "Done"}, nil, ""},
		{"blank final preserves answer", Assistant, Message{ID: "blank", Text: " "}, nil, ""},
		{"standalone partial preserves answer", Assistant, Message{ID: "progress", Partial: true, Text: "still here"}, nil, ""},
		{"completed", Terminal, completed, nil, ""},
		{"sealed", Assistant, Message{ID: "after", Text: "late"}, ErrSealed, "sealed"},
	} {
		t.Run(step.name, func(t *testing.T) {
			prefix := spool.Events()
			candidate, err := NewEvent(turn.Reference.ID, uint64(len(prefix)+1), instant, step.kind, step.payload)
			if err != nil {
				t.Fatal(err)
			}
			body, err := encodeEvents(append(prefix, candidate))
			if err != nil {
				t.Fatal(err)
			}
			_, replayErr := parseEvents(body, false)
			if step.detail == "without an answer" {
				if replayErr != nil {
					t.Fatalf("replay refused a turn without an answer: %v", replayErr)
				}
			} else if !errors.Is(replayErr, step.refusal) || (replayErr != nil && !strings.Contains(replayErr.Error(), step.detail)) {
				t.Fatalf("replay error = %v, want %v (%s)", replayErr, step.refusal, step.detail)
			}
			before := readSpool(t)
			got, err := spool.Append(instant, step.kind, step.payload)
			if !errors.Is(err, step.refusal) || (err != nil && !strings.Contains(err.Error(), step.detail)) {
				t.Fatalf("append error = %v, want %v (%s)", err, step.refusal, step.detail)
			}
			if step.refusal == nil {
				if !sameJSON(got, candidate) || !bytes.Equal(readSpool(t), body) {
					t.Fatalf("accepted event did not extend the same sequence: %+v", got)
				}
			} else if !bytes.Equal(readSpool(t), before) || !sameJSON(spool.Events(), prefix) {
				t.Fatal("refused event changed the retained prefix")
			}
		})
	}
	events := spool.Events()
	if err := store.Checkpoint(turn.Reference.ID, events, nil); err != nil {
		t.Fatal(err)
	}
	read, err := store.Read(turn.Reference.ID)
	if err != nil || !read.Sealed() || !sameJSON(read.Events, events) {
		t.Fatalf("checkpoint lost accepted events: %+v %v", read, err)
	}
}

func TestSpoolSyncFailureKeepsPublishedPrefixAndAllowsRecovery(t *testing.T) {
	store := fixture(t)
	owner := own(t, store)
	turn := accept(t, store, "sync-error")
	spool, err := owner.BeginSpool(store, turn.Reference.ID)
	if err != nil {
		t.Fatal(err)
	}
	file := spool.file
	defer file.Close()
	part := Message{ID: "part", StreamID: "reply", Partial: true, Text: "first "}
	if _, err := spool.Append(instant, Assistant, part); err != nil {
		t.Fatal(err)
	}
	prefix := spool.Events()
	reader, writer, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer reader.Close()
	defer writer.Close()
	spool.file = writer
	next := Message{ID: "next", StreamID: "reply", Partial: true, Text: "second"}
	got, syncErr := spool.Append(instant, Assistant, next)
	var fileErr *os.PathError
	if !errors.As(syncErr, &fileErr) || fileErr.Op != "sync" || got.Sequence != 0 {
		t.Fatalf("failed sync published an event or reported the wrong error: %+v %v", got, syncErr)
	}
	if spool.validation != nil || !sameJSON(spool.Events(), prefix) {
		t.Fatal("failed sync advanced the spool or retained untrusted validation state")
	}
	if _, err := spool.Append(instant, Terminal, TurnStatus{State: "interrupted"}); err != syncErr {
		t.Fatalf("poisoned spool accepted another append: %v", err)
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	written, err := io.ReadAll(reader)
	if err != nil {
		t.Fatal(err)
	}
	candidate, err := NewEvent(turn.Reference.ID, uint64(len(prefix)+1), instant, Assistant, next)
	if err != nil {
		t.Fatal(err)
	}
	want, err := encodeEvents([]Event{candidate})
	if err != nil || !bytes.Equal(written, want) {
		t.Fatalf("sync failure lost or added to the single successful write: %q %v", written, err)
	}
	// Model a failed sync on disk where the full record still survived.
	if _, err := file.Write(written); err != nil {
		t.Fatal(err)
	}
	if err := file.Close(); err != nil {
		t.Fatal(err)
	}
	if err := owner.Recover(store, instant); err != nil {
		t.Fatal(err)
	}
	recovered, err := store.Read(turn.Reference.ID)
	if err != nil || !recovered.Sealed() || len(recovered.Events) != 4 || !sameJSON(recovered.Events[:3], append(prefix, candidate)) {
		t.Fatalf("recovery lost retained bytes: %+v %v", recovered, err)
	}
	var terminal TurnStatus
	if err := json.Unmarshal(recovered.Events[3].Payload, &terminal); err != nil || terminal.State != "interrupted" {
		t.Fatalf("open stream recovered with terminal %+v, %v", terminal, err)
	}
	clean(t, store)
}

func TestSpoolRejectsEventsAfterWriteFailure(t *testing.T) {
	store := fixture(t)
	owner := own(t, store)
	turn := accept(t, store, "one")
	spool, err := owner.BeginSpool(store, turn.Reference.ID)
	if err != nil {
		t.Fatal(err)
	}
	if err := spool.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := spool.Append(instant, Assistant, Message{ID: "reply", Text: "text"}); err == nil {
		t.Fatal("closed append succeeded")
	}
	if _, err := spool.Append(instant, Assistant, Message{ID: "reply-2", Text: "text"}); err == nil || !strings.Contains(err.Error(), "closed") {
		t.Fatalf("poisoned spool: %v", err)
	}
}

func TestSpoolNameMustSyncBeforePublication(t *testing.T) {
	store := fixture(t)
	owner := own(t, store)
	turn := accept(t, store, "sync-name")
	original := syncSpoolDirs
	t.Cleanup(func() { syncSpoolDirs = original })
	failure := errors.New("spool directory sync refused")
	called := false
	syncSpoolDirs = func(root string) error { called = true; return failure }
	head := gittest.HeadSHA(t, store.Root)
	if spool, err := owner.BeginSpool(store, turn.Reference.ID); !errors.Is(err, failure) || spool != nil || !called {
		t.Fatalf("unsynced spool became publishable: %v %v %v", spool, err, called)
	}
	if gittest.HeadSHA(t, store.Root) != head {
		t.Fatal("failed spool enrollment changed canonical history")
	}
	syncSpoolDirs = original
	spool, err := owner.BeginSpool(store, turn.Reference.ID)
	if err != nil {
		t.Fatal(err)
	}
	defer spool.Close()
	if _, err := spool.Append(instant, Assistant, Message{ID: "partial", Text: "original durable suffix", Partial: true}); err != nil {
		t.Fatal(err)
	}
	cwd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	rel, err := filepath.Rel(cwd, store.Root)
	if err != nil {
		t.Fatal(err)
	}
	if err := syncSpoolDirs(rel + string(os.PathSeparator)); err != nil {
		t.Fatalf("relative/trailing-root directory sync: %v", err)
	}
	clean(t, store)
}
