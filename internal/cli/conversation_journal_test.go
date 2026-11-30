package cli

import (
	"testing"
	"time"

	"github.com/modulecollective/moe/internal/actionorigin"
	"github.com/modulecollective/moe/internal/conversation"
	"github.com/modulecollective/moe/internal/project"
	"github.com/modulecollective/moe/internal/run"
	"github.com/modulecollective/moe/internal/runopen"
)

func TestConversationBookkeepingDoesNotWakeButIdeaEffectDoes(t *testing.T) {
	root := spawnFixture(t)
	if err := project.EnsureRoot(root, ""); err != nil {
		t.Fatal(err)
	}
	base, _, _, ok := projectJournalTip(root, project.RootID)
	if !ok {
		t.Fatal("missing root tip")
	}
	store := &conversation.Store{Root: root}
	turn, err := store.Accept("request", "Please open an idea", time.Now())
	if err != nil {
		t.Fatal(err)
	}
	reply, err := conversation.NewEvent(turn.Reference.ID, 2, time.Now(), conversation.Assistant, conversation.Message{ID: "reply", Text: "A reply"})
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Checkpoint(turn.Reference.ID, append(turn.Events, reply), nil); err != nil {
		t.Fatal(err)
	}
	after, _, _, ok := projectJournalTip(root, project.RootID)
	if !ok || after != base {
		t.Fatalf("bookkeeping changed pulse tip: %s != %s", after, base)
	}
	if operator, ride, mint := journalActs(root, project.RootID, base+"..HEAD"); operator || ride || mint {
		t.Fatalf("dialogue woke pulse: %v %v %v", operator, ride, mint)
	}
	origin := &actionorigin.Origin{Conversation: "conversation", Turn: turn.Reference.ID, Message: "message", Action: "idea"}
	if _, err := runopen.OpenWithOrigin(root, project.RootID, run.Options{ID: "requested", Workflow: "idea", SeedDocs: map[string]string{"idea": "# Requested\n"}}, origin); err != nil {
		t.Fatal(err)
	}
	after, _, _, ok = projectJournalTip(root, project.RootID)
	if !ok || after == base {
		t.Fatal("idea effect did not change pulse tip")
	}
	if operator, _, _ := journalActs(root, project.RootID, base+"..HEAD"); !operator {
		t.Fatal("idea effect invisible to survey")
	}
}
