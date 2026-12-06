package conversation_test

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/modulecollective/moe/internal/actionorigin"
	"github.com/modulecollective/moe/internal/conversation"
	"github.com/modulecollective/moe/internal/git/gittest"
	"github.com/modulecollective/moe/internal/input"
	"github.com/modulecollective/moe/internal/run"
	"github.com/modulecollective/moe/internal/runopen"
)

// Drive the production writers in order against a real repository: accepted
// message -> durable action intent -> committed domain effect -> failed outcome
// checkpoint -> owner restart. No model or fixture writer supplies the receipt.
func TestEffectSurvivesFailedConversationCheckpointAndRestart(t *testing.T) {
	root := gittest.InitSeeded(t)
	gittest.WriteAndCommit(t, root, "projects/alpha/project.json", `{"id":"alpha","submodule":"projects/alpha/src","remote":"git@example.test:alpha.git","default_branch":"main"}`, "Register alpha")
	if _, err := runopen.Open(root, "alpha", run.Options{ID: "target", Workflow: "sdlc"}); err != nil {
		t.Fatal(err)
	}
	store := &conversation.Store{Root: root}
	now := time.Now().UTC()
	turn, err := store.Accept("terminal-request", "Tell this run to keep compatibility.", now)
	if err != nil {
		t.Fatal(err)
	}
	state, err := store.Snapshot()
	if err != nil {
		t.Fatal(err)
	}
	var message conversation.OperatorMessage
	if err := json.Unmarshal(turn.Events[0].Payload, &message); err != nil {
		t.Fatal(err)
	}
	owner, err := conversation.Acquire(root)
	if err != nil {
		t.Fatal(err)
	}
	defer owner.Close()
	spool, err := owner.BeginSpool(store, turn.Reference.ID)
	if err != nil {
		t.Fatal(err)
	}
	intent := conversation.Action{ID: "note-action", MessageID: message.MessageID, Kind: "note", Target: "_cabinet/target", Arguments: json.RawMessage(`{"text":"Keep compatibility."}`)}
	if _, err := spool.Append(now, conversation.ActionIntent, intent); err != nil {
		t.Fatal(err)
	}
	if err := store.Checkpoint(turn.Reference.ID, spool.Events(), nil); err != nil {
		t.Fatal(err)
	}
	origin := &actionorigin.Origin{Conversation: state.ID, Turn: turn.Reference.ID, Message: message.MessageID, Action: intent.ID}
	noted, err := input.AddWithOrigin(root, "alpha", "target", "Keep compatibility.", origin, nil)
	if err != nil {
		t.Fatal(err)
	}
	intent.Outcome, intent.Reference = "pending delivery", "_cabinet/target#1"
	if _, err := spool.Append(now, conversation.ActionOutcome, intent); err != nil {
		t.Fatal(err)
	}
	hooks := t.TempDir()
	if err := os.WriteFile(filepath.Join(hooks, "pre-commit"), []byte("#!/bin/sh\necho rejected-conversation-checkpoint >&2\nexit 1\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	gittest.Run(t, root, "config", "core.hooksPath", hooks)
	if err := store.Checkpoint(turn.Reference.ID, spool.Events(), nil); err == nil {
		t.Fatal("checkpoint unexpectedly succeeded")
	}
	if status := gittest.Output(t, root, "status", "--porcelain"); status != "" {
		t.Fatalf("failed checkpoint dirtied journal: %s", status)
	}
	if err := spool.Close(); err != nil {
		t.Fatal(err)
	}
	if err := owner.Close(); err != nil {
		t.Fatal(err)
	}
	gittest.Run(t, root, "config", "--unset", "core.hooksPath")
	replacement, err := conversation.Acquire(root)
	if err != nil {
		t.Fatal(err)
	}
	defer replacement.Close()
	if err := replacement.Recover(store, now.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	recovered, err := store.Read(turn.Reference.ID)
	if err != nil || !recovered.Sealed() || len(recovered.Events) != 4 {
		t.Fatalf("recovered history: %+v %v", recovered, err)
	}
	head := gittest.HeadSHA(t, root)
	// The same action can recover its outcome even if its chat checkpoint was
	// lost. Domain idempotency is independent of the conversation spool.
	retried, err := input.AddWithOrigin(root, "alpha", "target", "Keep compatibility.", origin, nil)
	if err != nil || retried.ID != noted.ID || gittest.HeadSHA(t, root) != head {
		t.Fatalf("duplicate effect: %+v %v", retried, err)
	}
	record, err := input.Load(root, "alpha", "target")
	if err != nil || len(record.Notes) != 1 || !record.Notes[0].Pending() {
		t.Fatalf("domain result: %+v %v", record, err)
	}
	if status := gittest.Output(t, root, "status", "--porcelain"); status != "" {
		t.Fatalf("dirty journal: %s", status)
	}
}
