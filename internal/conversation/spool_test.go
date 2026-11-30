package conversation

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/modulecollective/moe/internal/git/gittest"
	"github.com/modulecollective/moe/internal/repolock"
)

func own(t *testing.T, store *Store) *Owner {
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
	if _, err := Acquire(store.Root); !errors.Is(err, ErrOwned) {
		t.Fatalf("second owner: %v", err)
	}
	alias := filepath.Join(t.TempDir(), "alias")
	if err := os.Symlink(store.Root, alias); err != nil {
		t.Fatal(err)
	}
	if _, err := Acquire(alias); !errors.Is(err, ErrOwned) {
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
	if _, err := spool.Append(instant, Assistant, Message{ID: "partial", Text: "retained partial reply", Partial: true}); err != nil {
		t.Fatal(err)
	}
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
	restore := failCommits(t, store)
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
	if err := owner.Recover(store, instant); !errors.Is(err, ErrMalformed) {
		t.Fatalf("corruption: %v", err)
	}
	if head != gittest.HeadSHA(t, store.Root) {
		t.Fatal("imported before validating all spools")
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
