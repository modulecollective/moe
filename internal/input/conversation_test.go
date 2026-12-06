package input

import (
	"errors"
	"fmt"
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
	first, err := AddWithOrigin(root, "moe", "target", "preserve the current API", origin, nil)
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
	retry, err := AddWithOrigin(root, "moe", "target", "preserve the current API", origin, nil)
	if err != nil || retry.ID != first.ID {
		t.Fatalf("retry: %+v %v", retry, err)
	}
	if gittest.HeadSHA(t, root) != head {
		t.Fatal("retry duplicated effect")
	}
	if _, err := AddWithOrigin(root, "moe", "target", "changed text", origin, nil); !errors.Is(err, actionorigin.ErrConflict) {
		t.Fatalf("changed arguments: %v", err)
	}
	seedRun(t, root, "other")
	if _, err := AddWithOrigin(root, "moe", "other", "preserve the current API", origin, nil); !errors.Is(err, actionorigin.ErrConflict) {
		t.Fatalf("changed target: %v", err)
	}
	md.Status = run.StatusClosed
	if err := run.Save(root, md); err != nil {
		t.Fatal(err)
	}
	gittest.Commit(t, root, "close target")
	head = gittest.HeadSHA(t, root)
	retry, err = AddWithOrigin(root, "moe", "target", "preserve the current API", origin, nil)
	if err != nil || retry.ID != first.ID || gittest.HeadSHA(t, root) != head {
		t.Fatalf("terminal retry: %+v %v", retry, err)
	}
	if _, err := AddWithOrigin(root, "moe", "target", "new note", conversationOrigin("other"), nil); !errors.Is(err, ErrNotLive) {
		t.Fatalf("bypassed live check: %v", err)
	}
}

// A conversation note on a run with an open question answers it; its retry
// replays the receipt rather than answering a newer question.
func TestConversationNoteAnswersTheQuestionAndReplaysOnlyReceipt(t *testing.T) {
	root := seedRoot(t)
	seedRun(t, root, "target")
	first := ask(t, root, "target")
	origin := conversationOrigin("answer")
	answer, err := AddWithOrigin(root, "moe", "target", "answer", origin, nil)
	if err != nil || answer.ID != first.ID || answer.Text != "answer" {
		t.Fatalf("note on the open question: %+v %v", answer, err)
	}
	if msg := gittest.Output(t, root, "log", "-1", "--format=%B"); !strings.Contains(msg, "MoE-Input-Answered: moe/target#1") {
		t.Fatalf("answer commit lacks its trailer:\n%s", msg)
	}
	second := ask(t, root, "target")
	head := gittest.HeadSHA(t, root)
	retry, err := AddWithOrigin(root, "moe", "target", "answer", origin, nil)
	if err != nil || retry.ID != answer.ID || head != gittest.HeadSHA(t, root) {
		t.Fatalf("receipt retry: %+v %v", retry, err)
	}
	if found, ok, err := FindNoteOrigin(root, "moe", "target", "answer", origin, nil); err != nil || !ok || found.ID != first.ID {
		t.Fatalf("receipt lookup: %+v %v %v", found, ok, err)
	}
	f, err := Load(root, "moe", "target")
	if err != nil {
		t.Fatal(err)
	}
	if ping, ok := f.OpenPing(); !ok || ping.ID != second.ID {
		t.Fatal("retry answered a newer question")
	}
}

func TestConversationInputCommitFailureLeavesNoEffectReceipt(t *testing.T) {
	root := seedRoot(t)
	seedRun(t, root, "target")
	origin := conversationOrigin("note")
	restore := rejectInputCommits(t, root, "")
	if _, err := AddWithOrigin(root, "moe", "target", "note", origin, nil); err == nil {
		t.Fatal("commit succeeded")
	}
	if status := gittest.Output(t, root, "status", "--porcelain"); status != "" {
		t.Fatalf("dirty rollback: %s", status)
	}
	if receipt := gittest.Output(t, root, "log", "--format=%H", "--grep=^MoE-Conversation-Action: turn/note$"); receipt != "" {
		t.Fatal("failed effect has a receipt")
	}
	restore()
	first, err := AddWithOrigin(root, "moe", "target", "note", origin, nil)
	if err != nil || first.ID != 1 {
		t.Fatalf("retry: %+v %v", first, err)
	}
}

func TestConversationInputLostCommitAcknowledgmentPreservesCommittedEffect(t *testing.T) {
	for _, answer := range []bool{false, true} {
		t.Run(fmt.Sprintf("answer=%v", answer), func(t *testing.T) {
			root := seedRoot(t)
			seedRun(t, root, "target")
			if answer {
				ask(t, root, "target")
			}
			origin := conversationOrigin("lost-ack")
			write := func() (Entry, error) {
				return AddWithOrigin(root, "moe", "target", "original text", origin, nil)
			}
			find := func() (Entry, bool, error) {
				return FindNoteOrigin(root, "moe", "target", "original text", origin, nil)
			}
			before := gittest.HeadSHA(t, root)
			gittest.LoseCommitAcknowledgment(t)
			// HEAD, not Git's exit status, decides: the landed commit is the
			// outcome (journal condition 2).
			if _, err := write(); err != nil {
				t.Fatalf("landed commit reported as failure: %v", err)
			}
			if gittest.HeadSHA(t, root) == before {
				t.Fatal("test missed committed-effect window")
			}
			if status := gittest.Output(t, root, "status", "--porcelain"); status != "" {
				t.Fatalf("committed input was rolled back: %s", status)
			}
			head := gittest.HeadSHA(t, root)
			entry, found, err := find()
			if err != nil || !found || entry.Text != "original text" || !entry.Pending() {
				t.Fatalf("receipt lookup: %+v %v %v", entry, found, err)
			}
			if retry, err := write(); err != nil || retry.ID != entry.ID {
				t.Fatalf("retry: %+v %v", retry, err)
			}
			if gittest.HeadSHA(t, root) != head {
				t.Fatal("lookup/retry duplicated effect")
			}
		})
	}
}

func TestConversationInputReceiptLookupNeverPerformsMissingEffect(t *testing.T) {
	root := seedRoot(t)
	seedRun(t, root, "target")
	ask(t, root, "target")
	head := gittest.HeadSHA(t, root)
	if _, found, err := FindNoteOrigin(root, "moe", "target", "note", conversationOrigin("never-note"), nil); err != nil || found {
		t.Fatalf("missing note: %v %v", found, err)
	}
	if gittest.HeadSHA(t, root) != head {
		t.Fatal("receipt lookup wrote an effect")
	}
	f, err := Load(root, "moe", "target")
	if err != nil || len(f.Notes) != 1 || !f.Notes[0].Open() {
		t.Fatalf("lookup changed inputs: %+v %v", f, err)
	}
}
