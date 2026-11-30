package input

import (
	"errors"
	"strings"
	"testing"

	"github.com/modulecollective/moe/internal/actionorigin"
	"github.com/modulecollective/moe/internal/git/gittest"
	"github.com/modulecollective/moe/internal/run"
)

func conversationOrigin(action string) *actionorigin.Origin {
	return &actionorigin.Origin{Conversation: "conversation", Turn: "turn", Message: "message", Action: action}
}

func TestConversationNoteReceiptSurvivesLostOutcomeAndTerminalRun(t *testing.T) {
	root := seedRoot(t)
	md := seedRun(t, root, "target")
	origin := conversationOrigin("note")
	first, err := AddWithOrigin(root, "moe", "target", "preserve the current API", origin)
	if err != nil {
		t.Fatal(err)
	}
	head := gittest.HeadSHA(t, root)
	message := gittest.Output(t, root, "log", "-1", "--format=%B")
	for _, want := range []string{"MoE-Conversation: conversation", "MoE-Conversation-Action: turn/note", "MoE-Conversation-Message: message", "MoE-Input-Added: moe/target#1", "MoE-Run: target", "MoE-Project: moe"} {
		if !strings.Contains(message, want) {
			t.Errorf("missing %q: %s", want, message)
		}
	}
	retry, err := AddWithOrigin(root, "moe", "target", "preserve the current API", origin)
	if err != nil || retry.ID != first.ID {
		t.Fatalf("retry: %+v %v", retry, err)
	}
	if gittest.HeadSHA(t, root) != head {
		t.Fatal("retry duplicated effect")
	}
	if _, err := AddWithOrigin(root, "moe", "target", "changed text", origin); !errors.Is(err, actionorigin.ErrConflict) {
		t.Fatalf("changed arguments: %v", err)
	}
	seedRun(t, root, "other")
	if _, err := AddWithOrigin(root, "moe", "other", "preserve the current API", origin); !errors.Is(err, actionorigin.ErrConflict) {
		t.Fatalf("changed target: %v", err)
	}
	md.Status = run.StatusClosed
	if err := run.Save(root, md); err != nil {
		t.Fatal(err)
	}
	gittest.Commit(t, root, "close target")
	head = gittest.HeadSHA(t, root)
	retry, err = AddWithOrigin(root, "moe", "target", "preserve the current API", origin)
	if err != nil || retry.ID != first.ID || gittest.HeadSHA(t, root) != head {
		t.Fatalf("terminal retry: %+v %v", retry, err)
	}
	if _, err := AddWithOrigin(root, "moe", "target", "new note", conversationOrigin("other")); !errors.Is(err, ErrNotLive) {
		t.Fatalf("bypassed live check: %v", err)
	}
}

func TestConversationAnswerRequiresExactQuestionAndReplaysOnlyReceipt(t *testing.T) {
	root := seedRoot(t)
	seedRun(t, root, "target")
	first := ask(t, root, "target")
	origin := conversationOrigin("answer")
	if _, err := AnswerWithOrigin(root, "moe", "target", 0, "answer", origin); !errors.Is(err, ErrStalePing) {
		t.Fatalf("inexact answer: %v", err)
	}
	if _, err := AnswerWithOrigin(root, "moe", "target", first.ID+1, "answer", origin); !errors.Is(err, ErrStalePing) {
		t.Fatalf("stale answer: %v", err)
	}
	answer, err := AnswerWithOrigin(root, "moe", "target", first.ID, "answer", origin)
	if err != nil {
		t.Fatal(err)
	}
	second := ask(t, root, "target")
	head := gittest.HeadSHA(t, root)
	retry, err := AnswerWithOrigin(root, "moe", "target", first.ID, "answer", origin)
	if err != nil || retry.ID != answer.ID || head != gittest.HeadSHA(t, root) {
		t.Fatalf("receipt retry: %+v %v", retry, err)
	}
	f, err := Load(root, "moe", "target")
	if err != nil {
		t.Fatal(err)
	}
	if ping, ok := f.OpenPing(); !ok || ping.ID != second.ID {
		t.Fatal("retry answered a newer question")
	}
	if _, err := AnswerWithOrigin(root, "moe", "target", second.ID, "answer", origin); !errors.Is(err, actionorigin.ErrConflict) {
		t.Fatalf("rebound action: %v", err)
	}
	if _, err := AnswerWithOrigin(root, "moe", "target", first.ID, "answer", conversationOrigin("new")); !errors.Is(err, ErrStalePing) {
		t.Fatalf("new stale request: %v", err)
	}
}

func TestConversationInputCommitFailureLeavesNoEffectReceipt(t *testing.T) {
	root := seedRoot(t)
	seedRun(t, root, "target")
	origin := conversationOrigin("note")
	restore := rejectInputCommits(t, root, "")
	if _, err := AddWithOrigin(root, "moe", "target", "note", origin); err == nil {
		t.Fatal("commit succeeded")
	}
	if status := gittest.Output(t, root, "status", "--porcelain"); status != "" {
		t.Fatalf("dirty rollback: %s", status)
	}
	if receipt := gittest.Output(t, root, "log", "--format=%H", "--grep=^MoE-Conversation-Action: turn/note$"); receipt != "" {
		t.Fatal("failed effect has a receipt")
	}
	restore()
	first, err := AddWithOrigin(root, "moe", "target", "note", origin)
	if err != nil || first.ID != 1 {
		t.Fatalf("retry: %+v %v", first, err)
	}
}
