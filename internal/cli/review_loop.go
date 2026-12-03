package cli

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/modulecollective/moe/internal/input"
	"github.com/modulecollective/moe/internal/journal"
	"github.com/modulecollective/moe/internal/run"
)

// maxReviewTurns is the hard cap on the headless review → build loop:
// once a run's journal holds this many review work-turns, the machine
// never kicks it back to build again. The deepest run on record needed
// six; the cap bounds the cost of a reviewer that never escalates.
const maxReviewTurns = 10

// reviewTurns reads the run's journal for its review work-turn count
// and whether review landed the run's newest work turn of any document.
// A seam so a test can pin a count that never grows.
var reviewTurns = func(root string, md *run.Metadata) (count int, reviewLast bool, err error) {
	docs, err := run.WorkTurnDocs(root, md.Project, md.ID)
	if err != nil {
		return 0, false, err
	}
	for _, d := range docs {
		if d == "review" {
			count++
		}
	}
	return count, len(docs) > 0 && docs[0] == "review", nil
}

// reviewLoopSpent reports why the headless loop must stop kicking a
// blocked review back to build, or "" when another round may run.
// canvas is the review canvas, already known to be blocked. The
// reviewer's escalation takes precedence over the in-process and journal
// caps. A journal read error also counts as spent.
func reviewLoopSpent(root string, md *run.Metadata, canvas string, rounds int) string {
	if escalated, reason := reviewGateEscalation(canvas); escalated {
		if reason != "" {
			return "the reviewer escalated — " + reason
		}
		return "the reviewer escalated — another build round won't clear it"
	}
	if rounds >= maxReviewTurns {
		return fmt.Sprintf("%d rounds in this cascade (cap %d)", rounds, maxReviewTurns)
	}
	n, _, err := reviewTurns(root, md)
	if err != nil {
		return fmt.Sprintf("review turns could not be counted (%v)", err)
	}
	if n >= maxReviewTurns {
		return fmt.Sprintf("review has run %d times (cap %d)", n, maxReviewTurns)
	}
	return ""
}

// askSpentReview opens the operator's ping for a review the loop gave
// up on, so the park reaches every surface that projects an open
// question — the phone queue, the dash, Rex — not just a sweep's held
// line. An answer is a pending note, which reviewLoopHold releases on:
// the reply is the release.
//
// Warn-only: a refused ask is one stderr line and changes nothing about
// the park or its exit code. ErrOpenPing is the expected refusal — the
// run already has a question in front of the operator, and one open
// ping per run stays the rule.
func askSpentReview(root string, md *run.Metadata, reason string, stderr io.Writer) {
	last, _ := utf8.DecodeLastRuneInString(strings.TrimRight(reason, "\"'”’)]}"))
	if !unicode.IsPunct(last) {
		reason += "."
	}
	question := "Review stopped: " + reason + " Reply with direction for one more review turn, or close the run."
	e, err := input.AskSpentReview(root, md.Project, md.ID, question, walkConsent())
	if errors.Is(err, input.ErrOpenPing) {
		moePrintf(stderr, "cascade: review: operator already has an open question on this run\n")
		return
	}
	if err != nil {
		moePrintf(stderr, "cascade: review: could not ask the operator: %v\n", err)
		return
	}
	moePrintf(stderr, "cascade: review: asked the operator %s/%s#%d\n", md.Project, md.ID, e.ID)
}

// withdrawClearedReview runs after the outer review has landed.
func withdrawClearedReview(root string, md *run.Metadata, questionID int, stderr io.Writer) {
	body, exists, err := journal.Read(root, run.ContentPath(md.Project, md.ID, "review"))
	if err == nil && exists {
		if status, ok := stageGateStatus(string(body)); ok && status == "ready" {
			err = input.WithdrawSpentReview(root, md.Project, md.ID, questionID, walkConsent())
		}
	}
	if err != nil {
		moePrintf(stderr, "input: withdraw %s/%s#%d: %v\n", md.Project, md.ID, questionID, err)
	}
}

// reviewGateEscalation reports whether the review gate explicitly
// escalates and returns its optional single-line reason. A bad reason
// still leaves a valid escalation.
func reviewGateEscalation(canvas string) (escalated bool, reason string) {
	payload, ok := stageGateJSON(canvas)
	if !ok {
		return false, ""
	}
	var p struct {
		Status   string          `json:"status"`
		Escalate bool            `json:"escalate"`
		Reason   json.RawMessage `json:"reason"`
	}
	if err := json.Unmarshal(payload, &p); err != nil || p.Status != "blocked" || !p.Escalate {
		return false, ""
	}
	if err := json.Unmarshal(p.Reason, &reason); err != nil {
		return true, ""
	}
	return true, strings.Join(strings.Fields(reason), " ")
}

// reviewLoopHold is the kick floor's leg for a run parked at a blocked
// review the loop has given up on. Without it every armed sweep would
// re-run review on an unchanged tree and park again. Only a run whose
// newest work turn is the blocked review is held — once any later work
// turn has answered it (an operator's hand kickback to build or
// design), the run waits for review, not at it. An undelivered note
// releases it for one turn, the same release a design-only park takes.
func reviewLoopHold(root string, md *run.Metadata) string {
	if md.Workflow != "sdlc" {
		return ""
	}
	canvas := readPrintableCanvas(root, md, "review")
	if status, ok := stageGateStatus(canvas); !ok || status != "blocked" {
		return ""
	}
	if _, reviewLast, err := reviewTurns(root, md); err == nil && !reviewLast {
		return ""
	}
	reason := reviewLoopSpent(root, md, canvas, 0)
	if reason == "" || pendingInputOnRun(root, md) {
		return ""
	}
	return "is parked at a blocked review: " + reason + " — answer its question, kick it back by hand, or close it"
}
