package cli

import (
	"bytes"
	"context"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/modulecollective/moe/internal/git/gittest"
	"github.com/modulecollective/moe/internal/input"
	"github.com/modulecollective/moe/internal/run"
	"github.com/modulecollective/moe/internal/ui"
)

func TestReviewSettlementWithdrawsSpentQuestion(t *testing.T) {
	root := newTestBureaucracy(t)
	markBureaucracy(t, root)
	seedSdlcOneShotProject(t, root, "tele")
	t.Setenv("MOE_HOME", root)
	t.Setenv("MOE_FORCE_AGENT", "claude")
	t.Setenv("MOE_SERVE_AGENT", "1")
	t.Setenv("NO_COLOR", "1")
	stubEditor(t)
	suppressNextStagePrompt(t)

	result := filepath.Join(t.TempDir(), "review.md")
	t.Setenv("MOE_TEST_REVIEW_RESULT", result)
	promptFile := filepath.Join(t.TempDir(), "prompt.txt")
	t.Setenv("MOE_TEST_REVIEW_PROMPT", promptFile)
	t.Setenv("MOE_TEST_REVIEW_EXIT", "0")
	fakeClaudeOnPath(t, `#!/bin/sh
set -eu
prompt=
next=0
for a in "$@"; do
  if [ "$next" = "1" ]; then prompt=$a; next=0; fi
  case "$a" in --append-system-prompt) next=1 ;; esac
done
printf '%s\n' "$prompt" > "$MOE_TEST_REVIEW_PROMPT"
canvas=$(printf '%s' "$prompt" | awk '/Your canvas for this document is the single file:/ {getline; gsub(/^ +| +$/, ""); print; exit}')
cat "$MOE_TEST_REVIEW_RESULT" > "$canvas"
exit "$MOE_TEST_REVIEW_EXIT"
`)

	const qualified = "tele/clear-block"
	var out, errs bytes.Buffer
	if code := Run([]string{"sdlc", "new", qualified}, &out, &errs); code != 0 {
		t.Fatalf("new exit = %d: %s", code, &errs)
	}
	md, err := run.Load(root, "tele", "clear-block")
	if err != nil {
		t.Fatal(err)
	}
	writeStampedBuild(t, root, md)
	buildDir := run.DocDir(md.Project, md.ID, "build")
	gittest.Run(t, root, "add", "--", buildDir)
	gittest.Run(t, root, "commit", "-m", "Seed completed build")

	review := func(body string, flags ...string) int {
		t.Helper()
		writeFile(t, result, body)
		out.Reset()
		errs.Reset()
		args := append([]string{"--no-cooldown", "sdlc", "review", qualified}, flags...)
		return Run(args, &out, &errs)
	}
	if code := review(escalatedReviewCanvas, "--ship"); code != 1 || !strings.Contains(errs.String(), "asked the operator "+qualified+"#1") {
		t.Fatalf("spent review exit = %d, stdout = %q, stderr = %q", code, &out, &errs)
	}
	askHead := gittest.HeadSHA(t, root)
	open := openPings(t, root, md)
	if len(open) != 1 || open[0].AskKind != "spent-review" {
		t.Fatalf("spent review asked %+v", open)
	}
	question := open[0]
	assertQueue := func(t *testing.T, wantOpen bool) {
		t.Helper()
		var list, listErr bytes.Buffer
		code := Run([]string{"input", "list"}, &list, &listErr)
		if code != 0 || strings.Contains(list.String(), question.Question) != wantOpen {
			t.Fatalf("input list exit = %d, stdout = %q, stderr = %q, want open = %v", code, &list, &listErr, wantOpen)
		}
	}
	assertQueue(t, true)
	placeholderReview := strings.Replace(reviewCanvasSkeleton, `"blocked"`, `"ready"`, 1)
	if code := review(placeholderReview, "--once"); code != 1 || !strings.Contains(errs.String(), "review gate not satisfied; parked at review") {
		t.Fatalf("incomplete ready review exit = %d, stdout = %q, stderr = %q", code, &out, &errs)
	}
	if open := openPings(t, root, md); len(open) != 1 || open[0] != question {
		t.Fatalf("refused review changed the open question: %+v", open)
	}
	assertQueue(t, true)
	if commitExists(t, root, "MoE-Input-Withdrawn: "+qualified+"#1") {
		t.Fatal("refused review recorded a withdrawal")
	}
	for _, tc := range []struct {
		name, canvas, agentExit string
		wantCode                int
	}{
		{"blocked", blockedReviewCanvas, "0", 0},
		{"malformed", strings.Replace(readyReviewCanvas, `"ready"`, `"ready"`+",", 1), "0", 1},
		{"missing", "# Review\n\nVerdict still needed.\n", "0", 1},
		{"failed agent with ready canvas", readyReviewCanvas + "\nFailed attempt.\n", "3", 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("MOE_TEST_REVIEW_EXIT", tc.agentExit)
			if code := review(tc.canvas, "--once"); code != tc.wantCode {
				t.Fatalf("review exit = %d, want %d, stdout = %q, stderr = %q", code, tc.wantCode, &out, &errs)
			}
			if tc.agentExit == "3" && (!strings.Contains(errs.String(), "claude exited: exit status 3") ||
				readPrintableCanvas(root, md, "review") != tc.canvas) {
				t.Fatalf("failed review did not reach the committed ready canvas: %s", &errs)
			}
			if open := openPings(t, root, md); len(open) != 1 || open[0] != question {
				t.Fatalf("review changed the open question: %+v", open)
			}
			assertQueue(t, true)
		})
	}

	hookDir := t.TempDir()
	hook := filepath.Join(hookDir, "commit-msg")
	if err := os.WriteFile(hook, []byte("#!/bin/sh\ncase \"$(head -n 1 \"$1\")\" in\n  'Withdraw question '*) echo 'test rejected withdrawal' >&2; exit 1 ;;\nesac\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	gittest.Run(t, root, "config", "core.hooksPath", hookDir)
	if code := review(readyReviewCanvas+"\nFirst ready verdict.\n", "--once"); code != 0 ||
		!strings.Contains(errs.String(), "input: withdraw "+qualified+"#1") ||
		!strings.Contains(errs.String(), "test rejected withdrawal") {
		t.Fatalf("journal refusal exit = %d, stdout = %q, stderr = %q", code, &out, &errs)
	}
	assertQueue(t, true)
	if err := os.Remove(hook); err != nil {
		t.Fatal(err)
	}

	before, _, err := reviewTurns(root, md)
	if err != nil {
		t.Fatal(err)
	}
	if code := review(reviewCanvasWithFollowups("None.\n")+"\nSuccessful retry.\n", "--once"); code != 0 ||
		!strings.Contains(out.String(), "next: moe sdlc push "+qualified) {
		t.Fatalf("ready retry exit = %d, stdout = %q, stderr = %q", code, &out, &errs)
	}
	assertQueue(t, false)
	if after, last, err := reviewTurns(root, md); err != nil || !last || after != before+1 {
		t.Fatalf("review count after retry = %d, last = %v, err = %v, want %d", after, last, err, before+1)
	}
	prompt, err := os.ReadFile(promptFile)
	if err != nil || !strings.Contains(string(prompt), question.Question) {
		t.Fatalf("retried reviewer did not see the question: %v", err)
	}
	f, err := input.Load(root, md.Project, md.ID)
	want := question
	want.Withdrawn = true
	if err != nil || len(f.Notes) != 1 || f.Notes[0] != want || len(f.Pending()) != 0 {
		t.Fatalf("withdrawn history = %+v, err = %v, want %+v", f, err, want)
	}
	fromAsk := gittest.Output(t, root, "show", askHead+":"+input.Path(md.Project, md.ID))
	if !strings.Contains(fromAsk, `"id": 1`) || !strings.Contains(fromAsk, question.Question) || strings.Contains(fromAsk, "withdrawn") {
		t.Fatalf("original ask commit record = %s", fromAsk)
	}
	msg := gittest.Output(t, root, "log", "-1", "--format=%B")
	for _, trailer := range []string{"MoE-Input-Withdrawn: " + qualified + "#1", "MoE-Project: tele", "MoE-Run: clear-block", "MoE-Workflow: sdlc", "MoE-Consent: none"} {
		if !strings.Contains(msg, trailer) {
			t.Fatalf("withdrawal is missing %q: %s", trailer, msg)
		}
	}
	for _, trailer := range []string{"MoE-Document:", "MoE-Input-Answered:", "MoE-Input-Delivered:"} {
		if strings.Contains(msg, trailer) {
			t.Fatalf("withdrawal emitted %q: %s", trailer, msg)
		}
	}
	if code := review(readyReviewCanvas+"\nAnother review.\n", "--once"); code != 0 {
		t.Fatalf("next review exit = %d, stdout = %q, stderr = %q", code, &out, &errs)
	}
	prompt, err = os.ReadFile(promptFile)
	if err != nil || strings.Contains(string(prompt), question.Question) || strings.Contains(string(prompt), "## Operator input") {
		t.Fatalf("next review carried withdrawn input or a note: %v", err)
	}
	if commitExists(t, root, "MoE-Document: push") {
		t.Fatal("the run shipped during the review drive")
	}

	if code := Run([]string{"sdlc", "new", "tele/still-asking"}, io.Discard, &errs); code != 0 {
		t.Fatalf("second run exit = %d: %s", code, &errs)
	}
	const otherQuestion = "Which data store?"
	askOn(t, root, "tele", "still-asking", otherQuestion)
	block := pendingInputBlock(&pulseScan{root: root}, "tele")
	if strings.Contains(block, qualified) || !strings.Contains(block, otherQuestion) {
		t.Fatalf("pulse kickoff input = %q", block)
	}
	snap, err := GatherDashSnapshot(root, time.Now(), DashFilter{})
	if err != nil || len(snap.Questions) != 1 || snap.Questions["tele/still-asking"] != otherQuestion {
		t.Fatalf("dashboard questions = %v, err = %v", snap.Questions, err)
	}
	report := reportSlot(dashStatusReports(snap, nil, serveState{}, DashFilter{}), "questions")
	if strings.Contains(report.Message, qualified) || !strings.Contains(report.Message, otherQuestion) {
		t.Fatalf("Rex question report = %+v", report)
	}
	source := newUISource(root, DashFilter{}, os.Stdout)
	if err := source.refresh(context.Background()); err != nil {
		t.Fatal(err)
	}
	board := takeBoard(t, source)
	it := uiItem(t, board, "tele", "clear-block", ui.ItemRun)
	detail := strings.Join(it.Detail, "\n")
	if it.Question != nil || !strings.Contains(detail, "question #1 · Withdrawn\n"+question.Question) ||
		strings.Contains(detail, "answer:") || strings.Contains(detail, "delivered to") {
		t.Fatalf("withdrawn input in terminal: question = %+v, detail = %q", it.Question, detail)
	}
	if it := uiItem(t, board, "tele", "still-asking", ui.ItemRun); it.Question == nil || it.Question.Text != otherQuestion {
		t.Fatalf("live question in terminal: %+v", it.Question)
	}

	if code := review(escalatedReviewCanvas, "--ship"); code != 1 || !strings.Contains(errs.String(), "asked the operator "+qualified+"#2") {
		t.Fatalf("second spent park exit = %d, stdout = %q, stderr = %q", code, &out, &errs)
	}
	t.Setenv("MOE_SERVE_AGENT", "")
	if code := review(placeholderReview + "\nDirect retry.\n"); code != 0 ||
		!strings.Contains(out.String(), "review not ready — parked at review") ||
		strings.Contains(out.String(), "next: moe sdlc push") {
		t.Fatalf("incomplete direct review exit = %d, stdout = %q, stderr = %q", code, &out, &errs)
	}
	if open := openPings(t, root, md); len(open) != 1 || open[0].ID != 2 {
		t.Fatalf("refused direct review changed the open question: %+v", open)
	}
	if commitExists(t, root, "MoE-Input-Withdrawn: "+qualified+"#2") {
		t.Fatal("refused direct review recorded a withdrawal")
	}
	if code := review(reviewCanvasWithFollowups("None.") + "\nDirect review cleared the new question.\n"); code != 0 ||
		!strings.Contains(out.String(), "next: moe sdlc push "+qualified) {
		t.Fatalf("direct review exit = %d, stdout = %q, stderr = %q", code, &out, &errs)
	}
	msg = gittest.Output(t, root, "log", "-1", "--format=%B")
	if !strings.Contains(msg, "MoE-Input-Withdrawn: "+qualified+"#2") || strings.Contains(msg, "MoE-Consent:") {
		t.Fatalf("direct review withdrawal attribution: %s", msg)
	}
	if code := review(escalatedReviewCanvas, "--ship"); code != 1 || !strings.Contains(errs.String(), "asked the operator "+qualified+"#3") {
		t.Fatalf("third spent park exit = %d, stdout = %q, stderr = %q", code, &out, &errs)
	}
	closeCanvas := strings.Replace(readyReviewCanvas, `"ready"`, `"close"`, 1)
	if code := review(closeCanvas, "--once"); code != 0 || !strings.Contains(out.String(), "review nominated close") {
		t.Fatalf("review close exit = %d, stdout = %q, stderr = %q", code, &out, &errs)
	}
	if open := openPings(t, root, md); len(open) != 1 || open[0].ID != 3 {
		t.Fatalf("close gate changed the saved question: %+v", open)
	}
}
