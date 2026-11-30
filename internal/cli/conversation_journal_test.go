package cli

import (
	"testing"
	"time"

	"github.com/modulecollective/moe/internal/actionorigin"
	"github.com/modulecollective/moe/internal/conversation"
	"github.com/modulecollective/moe/internal/project"
	"github.com/modulecollective/moe/internal/run"
	"github.com/modulecollective/moe/internal/runopen"
	"github.com/modulecollective/moe/internal/trailers/trailerstest"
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

func TestConversationLaunchObservationLeavesSurveyedProjectIdle(t *testing.T) {
	root := stageWorkspaceFixture(t)
	_, _, origin := prepareConversationStart(t, root, "run", "fix-it", "build")
	store := &conversation.Store{Root: root}
	id := conversation.LaunchID(origin)
	record := func(event conversation.LaunchEvent) {
		t.Helper()
		event.At = time.Now().UTC()
		if _, err := store.AppendLaunch(id, event); err != nil {
			t.Fatal(err)
		}
	}
	record(conversation.LaunchEvent{Kind: conversation.LaunchDispatching, Host: "local-pty"})
	record(conversation.LaunchEvent{Kind: conversation.LaunchClaimed, Owner: "running-owner"})
	g := newHeartbeatGate(root)
	g.Swept("tele", true)
	if got := dueProjectsPastTheWindow(t, g); len(got) != 0 {
		t.Fatalf("fixture was already due: %v", got)
	}
	before := headSHA(t, root)
	tip, _, _, ok := projectJournalTip(root, "tele")
	if !ok {
		t.Fatal("fixture has no project history")
	}
	record(conversation.LaunchEvent{Kind: conversation.LaunchObserved, Owner: "running-owner", Detail: "matching live run owner"})
	if got, _, _, ok := projectJournalTip(root, "tele"); !ok || got != tip {
		t.Fatalf("observer receipt moved project tip from %s to %s", tip, got)
	}
	if operator, ride, mint := journalActs(root, "tele", before+"..HEAD"); operator || ride || mint {
		t.Fatalf("observer receipt counted as project work: operator=%v ride=%v mint=%v", operator, ride, mint)
	}
	if got := dueProjectsPastTheWindow(t, g); len(got) != 0 {
		t.Fatalf("observer receipt woke the surveyed project: %v", got)
	}

	trailerstest.CommitAdvanceAt(t, root, "tele", "fix-it", "sdlc", "design", time.Now())
	mark := headSHA(t, root)
	record(conversation.LaunchEvent{Kind: conversation.LaunchUnknown, Detail: "matching run owner unavailable"})
	if got, _, operator, ok := projectJournalTip(root, "tele"); !ok || !operator || got != mark {
		t.Fatalf("later observer receipt hid fileless advance %s: %s %v %v", mark, got, operator, ok)
	}
	if operator, ride, mint := journalActs(root, "tele", before+"..HEAD"); !operator || !ride || mint {
		t.Fatalf("fileless advance lost: operator=%v ride=%v mint=%v", operator, ride, mint)
	}
}
