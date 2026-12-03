package conversation

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/modulecollective/moe/internal/git/gittest"
)

var instant = time.Date(2026, 11, 29, 23, 59, 59, 0, time.UTC)

func fixture(t *testing.T) *Store {
	t.Helper()
	root := gittest.InitSeeded(t)
	gittest.WriteAndCommit(t, root, "projects/alpha/project.json", `{"id":"alpha","submodule":"projects/alpha/src","remote":"git@example.test:alpha.git","default_branch":"main"}`, "Register alpha")
	return &Store{Root: root}
}

func accept(t *testing.T, store *Store, request string) Turn {
	t.Helper()
	turn, err := store.Accept(request, "original "+request+"\nwith λ and a newline", instant)
	if err != nil {
		t.Fatal(err)
	}
	return turn
}

func event(t *testing.T, turn Turn, kind string, payload any) Event {
	t.Helper()
	e, err := NewEvent(turn.Reference.ID, uint64(len(turn.Events)+1), instant.Add(time.Second), kind, payload)
	if err != nil {
		t.Fatal(err)
	}
	return e
}

func clean(t *testing.T, store *Store) {
	t.Helper()
	if status := gittest.Output(t, store.Root, "status", "--porcelain"); status != "" {
		t.Fatalf("dirty: %s", status)
	}
}

func TestAcceptanceOrderingRetryAndCommittedReaders(t *testing.T) {
	store := fixture(t)
	first := accept(t, store, "web-1")
	head := gittest.HeadSHA(t, store.Root)
	var user OperatorMessage
	if err := json.Unmarshal(first.Events[0].Payload, &user); err != nil {
		t.Fatal(err)
	}
	duplicate, err := store.Accept("web-1", user.Text, instant.Add(24*time.Hour))
	if err != nil || !sameJSON(first, duplicate) {
		t.Fatalf("retry: %#v %v", duplicate, err)
	}
	if head != gittest.HeadSHA(t, store.Root) {
		t.Fatal("retry made a commit")
	}
	if _, err := store.Accept("web-1", "different", instant); !errors.Is(err, ErrConflict) {
		t.Fatalf("changed retry: %v", err)
	}
	second, err := store.Accept("terminal-2", "second", instant.Add(2*time.Second))
	if err != nil {
		t.Fatal(err)
	}
	if second.Reference.Day != "2026-11-30" || second.Reference.Sequence != 2 {
		t.Fatalf("midnight: %+v", second.Reference)
	}
	// An unstaged edit must never masquerade as committed conversation history.
	if err := os.WriteFile(filepath.Join(store.Root, first.Reference.Path()), []byte("not committed"), 0o600); err != nil {
		t.Fatal(err)
	}
	read, err := store.Read(first.Reference.ID)
	if err != nil || !sameJSON(first, read) {
		t.Fatalf("committed read: %+v %v", read, err)
	}
	gittest.Run(t, store.Root, "restore", "--", first.Reference.Path())
	page, err := store.Index(0, 1)
	if err != nil || len(page) != 1 || page[0].ID != second.Reference.ID {
		t.Fatalf("latest: %+v %v", page, err)
	}
	page, err = store.Index(second.Reference.Sequence, 1)
	if err != nil || len(page) != 1 || page[0].ID != first.Reference.ID {
		t.Fatalf("earlier: %+v %v", page, err)
	}
	if page, err := store.Index(1, 20); err != nil || len(page) != 0 {
		t.Fatalf("oldest: %+v %v", page, err)
	}
	clean(t, store)
}

func TestConcurrentSubmissionsShareAcceptanceOrder(t *testing.T) {
	store := fixture(t)
	var wg sync.WaitGroup
	turns := make(chan Turn, 8)
	errs := make(chan error, 8)
	for i := range 8 {
		wg.Go(func() {
			turn, err := store.Accept(fmt.Sprintf("request-%d", i), fmt.Sprintf("message-%d", i), instant.Add(-time.Duration(i)*time.Hour))
			if err != nil {
				errs <- err
			} else {
				turns <- turn
			}
		})
	}
	wg.Wait()
	close(turns)
	close(errs)
	for err := range errs {
		t.Error(err)
	}
	seen := map[uint64]bool{}
	for turn := range turns {
		seen[turn.Reference.Sequence] = true
	}
	for i := uint64(1); i <= 8; i++ {
		if !seen[i] {
			t.Errorf("missing acceptance %d", i)
		}
	}
	page, err := store.Index(0, 100)
	if err != nil || len(page) != 8 {
		t.Fatalf("page: %d %v", len(page), err)
	}
	for i, turn := range page {
		if turn.Sequence != uint64(i+1) {
			t.Fatal("clock ordered turns")
		}
	}
	clean(t, store)
}

func failCommits(t *testing.T, store *Store) func() {
	t.Helper()
	hooks := t.TempDir()
	if err := os.WriteFile(filepath.Join(hooks, "pre-commit"), []byte("#!/bin/sh\necho intentional-conversation-failure >&2\nexit 1\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	gittest.Run(t, store.Root, "config", "core.hooksPath", hooks)
	return func() { gittest.Run(t, store.Root, "config", "--unset", "core.hooksPath") }
}

func TestAcceptanceCommitFailureRollsBackAndRetryWorks(t *testing.T) {
	for _, existing := range []bool{false, true} {
		t.Run(fmt.Sprint(existing), func(t *testing.T) {
			store := fixture(t)
			if existing {
				accept(t, store, "prior")
			}
			head := gittest.HeadSHA(t, store.Root)
			// An unrelated staged version and a newer working version survive rollback.
			gittest.WriteAndCommit(t, store.Root, "operator.txt", "original", "seed")
			head = gittest.HeadSHA(t, store.Root)
			if err := os.WriteFile(filepath.Join(store.Root, "operator.txt"), []byte("staged"), 0o600); err != nil {
				t.Fatal(err)
			}
			gittest.Run(t, store.Root, "add", "operator.txt")
			if err := os.WriteFile(filepath.Join(store.Root, "operator.txt"), []byte("working"), 0o600); err != nil {
				t.Fatal(err)
			}
			status := gittest.Output(t, store.Root, "status", "--porcelain")
			index := gittest.Output(t, store.Root, "show", ":operator.txt")
			restore := failCommits(t, store)
			if _, err := store.Accept("retry", "keep this draft", instant); err == nil || !strings.Contains(err.Error(), "intentional-conversation-failure") {
				t.Fatalf("failure: %v", err)
			}
			if head != gittest.HeadSHA(t, store.Root) {
				t.Fatal("failed acceptance advanced HEAD")
			}
			if got := gittest.Output(t, store.Root, "status", "--porcelain"); got != status {
				t.Fatalf("rollback: %q != %q", got, status)
			}
			if got := gittest.Output(t, store.Root, "show", ":operator.txt"); got != index {
				t.Fatal("lost staged content")
			}
			state, err := store.Snapshot()
			if err != nil || len(state.Turns) != map[bool]int{false: 0, true: 1}[existing] {
				t.Fatalf("state: %+v %v", state, err)
			}
			restore()
			if _, err := store.Accept("retry", "keep this draft", instant); err != nil {
				t.Fatal(err)
			}
			if got := gittest.Output(t, store.Root, "status", "--porcelain"); got != status {
				t.Fatalf("retry swept operator work: %s", got)
			}
		})
	}
}

func TestSuffixCheckpointSealsAndNativeCheckpointFollowsTerminal(t *testing.T) {
	store := fixture(t)
	turn := accept(t, store, "one")
	native := &NativeCheckpoint{Backend: "claude", Model: "model", SessionID: "native", Fingerprint: "bootstrap", TurnID: turn.Reference.ID}
	selection := event(t, turn, Selection, AgentSelection{Backend: "claude", Model: "model", SessionID: "native"})
	turn.Events = append(turn.Events, selection)
	if err := store.Checkpoint(turn.Reference.ID, turn.Events, native); err == nil {
		t.Fatal("nonterminal session became resumable")
	}
	if err := store.Checkpoint(turn.Reference.ID, turn.Events, nil); err != nil {
		t.Fatal(err)
	}
	turn.Events = append(turn.Events, event(t, turn, Assistant, Message{ID: "reply", Text: "kept original"}))
	turn.Events = append(turn.Events, event(t, turn, Terminal, TurnStatus{State: "completed"}))
	if err := store.Checkpoint(turn.Reference.ID, turn.Events, native); err != nil {
		t.Fatal(err)
	}
	head := gittest.HeadSHA(t, store.Root)
	if err := store.Checkpoint(turn.Reference.ID, turn.Events, native); err != nil {
		t.Fatal(err)
	}
	if head != gittest.HeadSHA(t, store.Root) {
		t.Fatal("idempotent checkpoint committed")
	}
	changed := append([]Event(nil), turn.Events...)
	changed[2].Payload = json.RawMessage(`{"id":"reply","text":"rewritten"}`)
	if err := store.Checkpoint(turn.Reference.ID, changed, nil); !errors.Is(err, ErrConflict) {
		t.Fatalf("rewrote history: %v", err)
	}
	extra := event(t, turn, Assistant, Message{ID: "late", Text: "late"})
	if err := store.Checkpoint(turn.Reference.ID, append(turn.Events, extra), nil); !errors.Is(err, ErrSealed) {
		t.Fatalf("appended after terminal: %v", err)
	}
	state, err := store.Snapshot()
	if err != nil || !sameJSON(state.Native, native) {
		t.Fatalf("native: %+v %v", state.Native, err)
	}
	next := accept(t, store, "two")
	next.Events = append(next.Events, event(t, next, Selection, AgentSelection{Backend: "codex", Model: "model"}))
	if err := store.Checkpoint(next.Reference.ID, next.Events, nil); err != nil {
		t.Fatal(err)
	}
	state, err = store.Snapshot()
	if err != nil || state.Native != nil {
		t.Fatalf("started turn left stale resume: %+v %v", state.Native, err)
	}
	clean(t, store)
}

func TestCheckpointFailureKeepsOriginalAndRetries(t *testing.T) {
	store := fixture(t)
	turn := accept(t, store, "one")
	turn.Events = append(turn.Events, event(t, turn, Assistant, Message{ID: "reply", Text: "retain me"}))
	before := gittest.HeadSHA(t, store.Root)
	restore := failCommits(t, store)
	if err := store.Checkpoint(turn.Reference.ID, turn.Events, nil); err == nil {
		t.Fatal("commit succeeded")
	}
	if before != gittest.HeadSHA(t, store.Root) {
		t.Fatal("HEAD moved")
	}
	clean(t, store)
	read, err := store.Read(turn.Reference.ID)
	if err != nil || len(read.Events) != 1 {
		t.Fatalf("failed suffix visible: %+v %v", read, err)
	}
	restore()
	if err := store.Checkpoint(turn.Reference.ID, turn.Events, nil); err != nil {
		t.Fatal(err)
	}
	clean(t, store)
}

func TestRejectUnsupportedMessagesBeforeAcceptance(t *testing.T) {
	store := fixture(t)
	head := gittest.HeadSHA(t, store.Root)
	for _, text := range []string{"", " \n", string([]byte{0xff}), strings.Repeat("λ", MaxMessageBytes/2+1)} {
		if _, err := store.Accept("request", text, instant); err == nil {
			t.Fatalf("accepted %d bytes", len(text))
		}
	}
	for _, id := range []string{"../escape", "line\nbreak", strings.Repeat("a", 129)} {
		if _, err := store.Accept(id, "text", instant); err == nil {
			t.Fatalf("accepted id %q", id)
		}
	}
	if head != gittest.HeadSHA(t, store.Root) {
		t.Fatal("refusal committed")
	}
	clean(t, store)
}

func TestOriginalReadsWithSparseOmittedChunk(t *testing.T) {
	store := fixture(t)
	turn := accept(t, store, "one")
	gittest.Run(t, store.Root, "update-index", "--skip-worktree", turn.Reference.Path())
	if err := os.Remove(filepath.Join(store.Root, turn.Reference.Path())); err != nil {
		t.Fatal(err)
	}
	read, err := store.Read(turn.Reference.ID)
	if err != nil || !sameJSON(read, turn) {
		t.Fatalf("sparse read: %+v %v", read, err)
	}
	if _, err := os.Stat(filepath.Join(store.Root, turn.Reference.Path())); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("read hydrated omitted chunk")
	}
	clean(t, store)
}

// TestAcceptBearsAnUnbornJournalWithoutSweepingStagedWork: the first
// accepted message in a journal with no commits gives it an empty first
// commit; whatever the operator staged stays staged and out of history.
func TestAcceptBearsAnUnbornJournalWithoutSweepingStagedWork(t *testing.T) {
	root := gittest.Init(t)
	if err := os.WriteFile(filepath.Join(root, "staged.txt"), []byte("draft\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gittest.Run(t, root, "add", "--", "staged.txt")
	store := &Store{Root: root}
	if _, err := store.Accept("first", "the first message", instant); err != nil {
		t.Fatal(err)
	}
	if got := gittest.Output(t, root, "log", "--format=%s", "--reverse"); !strings.HasPrefix(got, "Start the journal\n") {
		t.Fatalf("history = %q, want the empty first commit first", got)
	}
	if got := gittest.Output(t, root, "log", "--format=", "--name-only", "--", "staged.txt"); got != "" {
		t.Fatalf("staged work was committed: %q", got)
	}
	if got := gittest.Output(t, root, "diff", "--cached", "--name-only"); got != "staged.txt" {
		t.Fatalf("staged = %q, want staged.txt still staged", got)
	}
}
