package input

import (
	"slices"
	"testing"

	"github.com/modulecollective/moe/internal/git/gittest"
)

func TestWithdrawSpentReviewRecognizesOnlyItsOwnQuestions(t *testing.T) {
	const legacy = "Review is blocked and the loop has stopped: the reviewer escalated — another build round won't clear it.\nReply with direction and review gets one more turn with your answer; or kick it back by hand, or close the run."
	const oneLine = "Review stopped: review has run 10 times (cap 10). Reply with direction for one more review turn, or close the run."
	const reply = " Reply with direction for one more review turn, or close the run."
	for _, tc := range []struct {
		name, asker, question  string
		tagged, answered, want bool
	}{
		{name: "Telomere two-line legacy", asker: "moe/work", question: legacy, want: true},
		{name: "one-line period", asker: "moe/work", question: oneLine, want: true},
		{name: "one-line repeated punctuation", asker: "moe/work", question: "Review stopped: awaiting a decision?." + reply, want: true},
		{name: "one-line punctuation before closers", asker: "moe/work", question: "Review stopped: the reviewer escalated — (“Who owns this?”)" + reply, want: true},
		{name: "one-line period after closers", asker: "moe/work", question: "Review stopped: the reviewer escalated — “awaiting a decision”." + reply, want: true},
		{name: "one-line Unicode punctuation", asker: "moe/work", question: "Review stopped: the reviewer escalated — review still needs direction…" + reply, want: true},
		{name: "word ending lookalike", asker: "moe/work", question: "Review stopped: awaiting a decision" + reply},
		{name: "quoted word ending lookalike", asker: "moe/work", question: "Review stopped: the reviewer escalated — (“awaiting a decision”)" + reply},
		{name: "symbol ending lookalike", asker: "moe/work", question: "Review stopped: the reviewer escalated — awaiting a decision 👍" + reply},
		{name: "tagged with new prose", question: "How should we proceed?", tagged: true, want: true},
		{name: "historical pulse", asker: "_cabinet/pulse-old", question: legacy},
		{name: "different run", asker: "moe/other-work", question: oneLine},
		{name: "unrelated self ask", asker: "moe/work", question: "Which store owns writes?"},
		{name: "partial legacy", asker: "moe/work", question: "Review stopped: check the output."},
		{name: "missing reason", asker: "moe/work", question: "Review stopped:  Reply with direction for one more review turn, or close the run."},
		{name: "answered spent ask", question: "How should we proceed?", tagged: true, answered: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := seedRoot(t)
			seedRun(t, root, "work")
			var e Entry
			var err error
			if tc.tagged {
				e, err = AskSpentReview(root, "moe", "work", tc.question, "")
			} else {
				// An untagged ask is a record from before ask_kind; only
				// old records carry one.
				e = Entry{ID: 1, AskedBy: tc.asker, Question: tc.question}
				commitRecord(t, root, "work", File{Notes: []Entry{e}}, "Ask moe/work#1")
			}
			if err != nil {
				t.Fatal(err)
			}
			if tc.answered {
				e, err = Add(root, "moe", "work", "Proceed.")
				if err != nil {
					t.Fatal(err)
				}
			}
			if got := e.OpenSpentReview("moe/work"); got != tc.want {
				t.Errorf("prompt eligibility = %v, want %v for %+v", got, tc.want, e)
			}
			before := gittest.Output(t, root, "rev-parse", "HEAD")
			if err := WithdrawSpentReview(root, "moe", "work", e.ID, "dynamic"); err != nil {
				t.Fatal(err)
			}
			f, err := Load(root, "moe", "work")
			if err != nil {
				t.Fatal(err)
			}
			e.Withdrawn = tc.want
			if !slices.Equal(f.Notes, []Entry{e}) {
				t.Fatalf("record = %+v, want %+v", f.Notes, e)
			}
			if changed := gittest.Output(t, root, "rev-parse", "HEAD") != before; changed != tc.want {
				t.Fatalf("journal changed = %v, want %v", changed, tc.want)
			}
		})
	}
}

func TestWithdrawSpentReviewKeepsInputsCommittedInTheWindow(t *testing.T) {
	for _, concurrentReply := range []bool{false, true} {
		name := "note only"
		if concurrentReply {
			name = "reply and note"
		}
		t.Run(name, func(t *testing.T) {
			root := seedRoot(t)
			seedRun(t, root, "work")
			e, err := AskSpentReview(root, "moe", "work", "Choose a policy.", "")
			if err != nil {
				t.Fatal(err)
			}
			note := Entry{ID: 2, Text: "The deployment is still paused."}
			var interleavedHead string
			onceLocked(t, func() {
				if concurrentReply {
					e.Text = "Keep the existing policy."
					commitRecord(t, root, "work", File{Notes: []Entry{e}}, "Answer moe/work#1\n\nMoE-Input-Answered: moe/work#1")
				}
				commitRecord(t, root, "work", File{Notes: []Entry{e, note}}, "Note moe/work#2\n\nMoE-Input-Added: moe/work#2")
				interleavedHead = gittest.Output(t, root, "rev-parse", "HEAD")
			})
			if err := WithdrawSpentReview(root, "moe", "work", e.ID, ""); err != nil {
				t.Fatal(err)
			}
			e.Withdrawn = !concurrentReply
			f, err := Load(root, "moe", "work")
			if err != nil {
				t.Fatal(err)
			}
			if !slices.Equal(f.Notes, []Entry{e, note}) {
				t.Fatalf("record = %+v, want %+v", f.Notes, []Entry{e, note})
			}
			_, open := f.OpenPing()
			wantPending := []Entry{note}
			if concurrentReply {
				wantPending = []Entry{e, note}
			}
			if open || !slices.Equal(f.Pending(), wantPending) {
				t.Fatalf("open = %v, pending = %+v, want %+v", open, f.Pending(), wantPending)
			}
			head := gittest.Output(t, root, "rev-parse", "HEAD")
			if (head == interleavedHead) != concurrentReply {
				t.Fatalf("unexpected journal HEAD %s after intervening commit %s", head, interleavedHead)
			}
			if err := WithdrawSpentReview(root, "moe", "work", e.ID, ""); err != nil {
				t.Fatal(err)
			}
			if got := gittest.Output(t, root, "rev-parse", "HEAD"); got != head {
				t.Fatalf("replay moved HEAD from %s to %s", head, got)
			}
		})
	}
}

func TestWithdrawSpentReviewRefusesStaleRepliesAcrossReplacement(t *testing.T) {
	root := seedRoot(t)
	seedRun(t, root, "work")
	e, err := AskSpentReview(root, "moe", "work", "First question?", "")
	if err != nil {
		t.Fatal(err)
	}
	if err := WithdrawSpentReview(root, "moe", "work", e.ID, ""); err != nil {
		t.Fatal(err)
	}
	// A note after the withdrawal is a fresh note: the withdrawn question
	// stays unanswered history.
	late, err := Add(root, "moe", "work", "Late reply.")
	if err != nil || late.IsPing() || late.ID != e.ID+1 {
		t.Fatalf("late note = %+v, err = %v", late, err)
	}
	next, err := AskSpentReview(root, "moe", "work", "New question?", "")
	if err != nil || next.ID != e.ID+2 {
		t.Fatalf("new question = %+v, err = %v", next, err)
	}
	before := gittest.Output(t, root, "rev-parse", "HEAD")
	for _, id := range []int{e.ID, next.ID + 1} {
		if err := WithdrawSpentReview(root, "moe", "work", id, ""); err != nil {
			t.Fatal(err)
		}
	}
	if got := gittest.Output(t, root, "rev-parse", "HEAD"); got != before {
		t.Fatalf("stale operations moved HEAD from %s to %s", before, got)
	}
}

func TestWithdrawnEntryRequiresAnUnansweredUndeliveredQuestion(t *testing.T) {
	for _, e := range []Entry{
		{ID: 1, Text: "note", Withdrawn: true},
		{ID: 1, Question: "question?", Text: "answer", Withdrawn: true},
		{ID: 1, Question: "question?", DeliveredTo: "review", Withdrawn: true},
	} {
		if err := (File{Notes: []Entry{e}}).validate(); err == nil {
			t.Errorf("invalid withdrawn record was accepted: %+v", e)
		}
	}
}
