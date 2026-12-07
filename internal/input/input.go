// Package input owns the run-local human-input record: prose the
// operator pushes at a run, and prose the harness asks the operator for
// when a run parks at a spent review. Both reach the run's next agent
// turn through its stage prompt.
//
// The record is projects/<project>/runs/<run>/inputs.json, sibling of
// run.json. It exists only for runs that have received something, so
// nothing pays for the feature until it is used.
//
// One entry grammar carries both directions:
//
//   - text, no question — an operator note, pending until delivered.
//   - question, empty text and withdrawn false — an open ping awaiting
//     the operator's answer.
//   - question and text — an answered ping, which is a pending note with
//     its context attached, delivered as the pair. A note added while a
//     ping is open is its answer: the operator only ever writes a note.
//   - question and withdrawn — an unanswered ping kept as history.
//
// A note may carry an anchor (comment.go): the canvas passage it is a
// comment on. An anchored note is written held — durable but inert, not
// pending — until the operator sends it (Send), and while held it can be
// edited or withdrawn. Nothing else downstream of the writer branches on
// the anchor except the prompt rendering and the canvas page. The agent
// may answer an anchored note once (Reply).
//
// Nothing here holds anything. An open ping does not stop a stage turn
// or a kick; a spent review's hold is reviewLoopHold's, read from the
// review canvas, not from the ping. The record's job is to make the
// question durable and answerable, not to enforce quiet.
//
// A run may carry at most one open ping — that is what lets a note
// answer it by addressing the run rather than an id. Notes are unlimited.
//
// Each input mutation reads and rewrites the whole record under the
// shared journal lock, preserving other writers' changes. Input writes
// start no agents.
package input

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/modulecollective/moe/internal/actionorigin"
	"github.com/modulecollective/moe/internal/journal"
	"github.com/modulecollective/moe/internal/refusal"
	"github.com/modulecollective/moe/internal/repolock"
	"github.com/modulecollective/moe/internal/run"
	"github.com/modulecollective/moe/internal/trailers"
)

// FileName is the per-run record's basename, sibling of run.json.
const FileName = "inputs.json"

var (
	// ErrMalformed reports an inputs.json that doesn't satisfy the
	// invariants below. Read as a refusal, never repaired in place: the
	// file is machine-written, so a violation is a bug to see, not
	// noise to route around.
	ErrMalformed = errors.New("input: malformed inputs.json")
	// ErrOpenPing reports an ask on a run that already has one open. One
	// open ping per run is the whole reason a reply needs no id.
	ErrOpenPing = errors.New("input: run already has an open ping")
	// ErrEmpty reports a note or question that is blank after trimming.
	ErrEmpty = errors.New("input: entry is empty")
	// ErrNotLive reports an add or ask against a run that is not
	// in progress or pushed. A terminal run has no next turn, so nothing
	// written on one could ever be delivered.
	ErrNotLive = errors.New("input: run is not in progress")
)

// Entry is one item in a run's input record. See the package comment
// for the grammar.
type Entry struct {
	// ID is one-based and dense within the file: entry n is at index
	// n-1. Ids are per-run, so an entry's address is <project>/<run>#<id>.
	ID int `json:"id"`
	// AskedBy is the qualified "<project>/<run>" of the run that asked —
	// the run itself, at a spent review park — set on pings and empty on
	// operator notes.
	AskedBy string `json:"asked_by,omitempty"`
	// AskKind identifies a harness question independently of its wording.
	AskKind string `json:"ask_kind,omitempty"`
	// Question is the asker's prose question, empty on an operator note.
	Question string `json:"question,omitempty"`
	// Text is the operator's prose — the note, or the ping's answer.
	Text string `json:"text,omitempty"`
	// Withdrawn keeps a superseded question in history.
	Withdrawn bool `json:"withdrawn,omitempty"`
	// DeliveredTo names the stage doc whose turn consumed this entry.
	// An entry with operator text is pending until this field is set.
	DeliveredTo string `json:"delivered_to,omitempty"`
	// Anchor, when set, is the canvas passage this note comments on.
	Anchor *Anchor `json:"anchor,omitempty"`
	// Held marks an anchored note saved but not yet sent: in the record
	// and on the page, and otherwise inert.
	Held bool `json:"held,omitempty"`
	// Reply is the agent's one answer to an anchored note.
	Reply string `json:"reply,omitempty"`
}

// IsPing reports whether this entry is a question put to the operator,
// answered or not.
func (e Entry) IsPing() bool { return e.Question != "" }

// Open reports whether this is a ping still awaiting the operator.
func (e Entry) Open() bool { return e.IsPing() && e.Text == "" && !e.Withdrawn }

// Pending reports whether this entry has prose no turn has consumed yet
// and nothing holds back: what a stage prompt delivers.
func (e Entry) Pending() bool { return e.Undelivered() && !e.Held }

// Undelivered reports whether this entry has prose no turn has received,
// held or not. A stage does not end past one.
func (e Entry) Undelivered() bool { return e.Text != "" && e.DeliveredTo == "" && !e.Withdrawn }

// IsComment reports whether this entry is anchored to a canvas passage.
func (e Entry) IsComment() bool { return e.Anchor != nil }

// Delivered reports whether a turn has already consumed this entry.
func (e Entry) Delivered() bool { return e.DeliveredTo != "" }

// FirstLine is the entry reduced to one identifying line, for the
// surfaces that list many at once — the CLI's queue
// view, the web queue's read-only half.
//
// A ping shows its question even once answered: the question is what
// both sides recognise the entry by, where the answer alone ("Adopt the
// new default.") reads as a fragment. A bare note has only its text.
func (e Entry) FirstLine() string {
	body := e.Question
	if body == "" {
		body = e.Text
	}
	line, _, _ := strings.Cut(body, "\n")
	return strings.TrimSpace(line)
}

const spentReviewAskKind = "spent-review"

// AnswerHint is the help text a surface with an answer box shows beside
// it, derived from the entry's AskKind rather than stored: a harness
// question states what was asked, and the hint says what a reply does.
// Empty for operator notes, unknown kinds and entries stored before
// AskKind existed, whose questions carry their own instruction.
func (e Entry) AnswerHint() string {
	switch e.AskKind {
	case spentReviewAskKind:
		return "Reply with direction for one more review turn, or close the run."
	default:
		return ""
	}
}

// OpenSpentReview reports whether this is the run's own outstanding
// spent-review question. Older self-asks need the full harness wording.
func (e Entry) OpenSpentReview(qualifiedRun string) bool {
	if !e.Open() || e.AskedBy != qualifiedRun {
		return false
	}
	switch e.AskKind {
	case spentReviewAskKind:
		return true
	case "":
		return hasLegacySpentReviewWording(e.Question)
	default:
		return false
	}
}

func hasLegacySpentReviewWording(question string) bool {
	if reason, ok := strings.CutPrefix(question, "Review is blocked and the loop has stopped: "); ok {
		reason, ok := strings.CutSuffix(reason, ".\nReply with direction and review gets one more turn with your answer; or kick it back by hand, or close the run.")
		return ok && strings.TrimSpace(reason) != ""
	}
	reason, ok := strings.CutPrefix(question, "Review stopped: ")
	if !ok {
		return false
	}
	reason, ok = strings.CutSuffix(reason, " Reply with direction for one more review turn, or close the run.")
	if !ok {
		return false
	}
	// dc0e232 always appended a period. 43aa8b2 kept existing
	// punctuation, including before trailing quotes and brackets.
	last, _ := utf8.DecodeLastRuneInString(strings.TrimRight(reason, "\"'”’)]}"))
	return unicode.IsPunct(last)
}

// File is the on-disk shape of inputs.json.
type File struct {
	Notes []Entry `json:"notes"`
}

// OpenPing returns the run's single open ping, if it has one.
func (f File) OpenPing() (Entry, bool) {
	for _, e := range f.Notes {
		if e.Open() {
			return e, true
		}
	}
	return Entry{}, false
}

// Pending returns every entry carrying prose no turn has consumed,
// oldest first — what the next stage prompt delivers.
func (f File) Pending() []Entry {
	var out []Entry
	for _, e := range f.Notes {
		if e.Pending() {
			out = append(out, e)
		}
	}
	return out
}

// Undelivered returns every entry no turn has received, held or sent,
// oldest first — what the stage-end check refuses to move past.
func (f File) Undelivered() []Entry {
	var out []Entry
	for _, e := range f.Notes {
		if e.Undelivered() {
			out = append(out, e)
		}
	}
	return out
}

// Held returns the anchored entries saved but not sent, oldest first.
func (f File) Held() []Entry {
	var out []Entry
	for _, e := range f.Notes {
		if e.Held {
			out = append(out, e)
		}
	}
	return out
}

// Path returns the record's path relative to the bureaucracy root.
func Path(projectID, runID string) string {
	return filepath.Join(run.Dir(projectID, runID), FileName)
}

// Load reads a run's input history. A run with no record reads as an
// empty File and no error — the common case, and the one every caller
// walks past silently. A record that exists but violates the invariants
// is ErrMalformed: it is machine-written, so a violation is a bug.
func Load(root, projectID, runID string) (File, error) {
	return loadPath(root, Path(projectID, runID), projectID+"/"+runID)
}

// loadPath reads and validates one record; label names it in errors.
func loadPath(root, rel, label string) (File, error) {
	body, err := os.ReadFile(filepath.Join(root, rel))
	if errors.Is(err, os.ErrNotExist) {
		return File{}, nil
	}
	if err != nil {
		return File{}, fmt.Errorf("input: read %s: %w", label, err)
	}
	return parse(body, label)
}

// loadCommitted is Load through the journal: what HEAD records, or a
// *journal.Refusal when the checkout disagrees. Writers decide from this.
func loadCommitted(root, projectID, runID string) (File, error) {
	label := projectID + "/" + runID
	body, exists, err := journal.Read(root, Path(projectID, runID))
	if err != nil || !exists {
		return File{}, err
	}
	return parse(body, label)
}

func parse(body []byte, label string) (File, error) {
	var f File
	if err := json.Unmarshal(body, &f); err != nil {
		return File{}, fmt.Errorf("%w: %s: %v", ErrMalformed, label, err)
	}
	if err := f.validate(); err != nil {
		return File{}, fmt.Errorf("%w: %s: %v", ErrMalformed, label, err)
	}
	return f, nil
}

// validate enforces the file's invariants: dense one-based ids, prose in
// at least one of the two fields, no blank-but-present field (so the
// predicates above can compare against "" exactly), a delivery stamp
// only where there is text to have delivered, and at most one open ping.
func (f File) validate() error {
	open := 0
	for i, e := range f.Notes {
		if e.ID != i+1 {
			return fmt.Errorf("entry %d has id %d", i+1, e.ID)
		}
		if e.Question == "" && e.Text == "" {
			return fmt.Errorf("entry %d has neither a question nor text", e.ID)
		}
		if e.Question != "" && strings.TrimSpace(e.Question) == "" {
			return fmt.Errorf("entry %d has a blank question", e.ID)
		}
		if e.Text != "" && strings.TrimSpace(e.Text) == "" {
			return fmt.Errorf("entry %d has blank text", e.ID)
		}
		if e.Withdrawn && !e.IsComment() && (!e.IsPing() || e.Text != "" || e.Delivered()) {
			return fmt.Errorf("entry %d is withdrawn without an unanswered, undelivered question", e.ID)
		}
		if e.DeliveredTo != "" && e.Text == "" {
			return fmt.Errorf("entry %d is marked delivered with no text", e.ID)
		}
		if err := e.validateComment(); err != nil {
			return err
		}
		if e.Open() {
			open++
		}
	}
	if open > 1 {
		return fmt.Errorf("%d open pings; at most one is allowed", open)
	}
	return nil
}

// Add writes an operator note to a run's record and commits it. While the
// run has an open ping, the note is its answer, delivered with the
// question; otherwise it is appended as a fresh note.
//
// No consent trailer: a note is the operator's own act, which is the
// whole point of the record.
func Add(root, projectID, runID, text string) (Entry, error) {
	return AddWithOrigin(root, projectID, runID, text, nil, nil)
}

// AddWithOrigin adds a note exactly once for a conversation action. Receipt
// lookup and the ordinary live-run validation share the writer's existing lock.
//
// at, when set, makes the note a comment on a canvas passage or on lines
// of the run's diff: the writer resolves the canvas or the diff, refuses
// an address the run does not have, takes the quote and version itself,
// and writes the entry held. A comment
// never answers an open ping; only a plain note does.
func AddWithOrigin(root, projectID, runID, text string, origin *actionorigin.Origin, at *At) (Entry, error) {
	text = strings.TrimSpace(text)
	if text == "" {
		return Entry{}, refusal.Mark(fmt.Errorf("%w: input has no text", ErrEmpty))
	}
	bound, err := bindNoteOrigin(origin, projectID, runID, text, at)
	if err != nil {
		return Entry{}, err
	}
	var e Entry
	err = commitWithOrigin(root, Path(projectID, runID), projectID+"/"+runID, "input-add", bound, func() (File, string, error) {
		if entry, found, err := priorOriginEntry(root, projectID, runID, bound); err != nil {
			return File{}, "", err
		} else if found {
			e = entry
			return File{}, "", run.ErrNothingToCommit
		}
		md, f, err := loadLive(root, projectID, runID)
		if err != nil {
			return File{}, "", err
		}
		if at != nil {
			anchor, err := at.resolve(projectID, runID)
			if err != nil {
				return File{}, "", err
			}
			e = Entry{ID: len(f.Notes) + 1, Text: text, Anchor: anchor, Held: true}
			f.Notes = append(f.Notes, e)
			ref := fmt.Sprintf("%s/%s#%d", projectID, runID, e.ID)
			block := noteTrailers(bound, runID, projectID, md.Workflow, ref, false)
			block.Kind = trailers.KindHeld
			return f, fmt.Sprintf("Comment %s on %s\n\n", ref, anchor.Address()) + block.String(), nil
		}
		if open, ok := f.OpenPing(); ok {
			f.Notes[open.ID-1].Text = text
			e = f.Notes[open.ID-1]
			ref := fmt.Sprintf("%s/%s#%d", projectID, runID, e.ID)
			return f, fmt.Sprintf("Answer %s\n\n", ref) +
				noteTrailers(bound, runID, projectID, md.Workflow, ref, true).String(), nil
		}
		e = Entry{ID: len(f.Notes) + 1, Text: text}
		f.Notes = append(f.Notes, e)

		ref := fmt.Sprintf("%s/%s#%d", projectID, runID, e.ID)
		return f, fmt.Sprintf("Note %s\n\n", ref) +
			noteTrailers(bound, runID, projectID, md.Workflow, ref, false).String(), nil
	})
	if err != nil {
		return Entry{}, err
	}
	return e, nil
}

// Ask opens one prose ping on a run and commits it. askedBy is the
// qualified "<project>/<run>" of the asking run; consent is the
// MoE-Consent value of the walk it made the ask under, empty when no
// machine walk is running (a hand-typed cascade's spent review park).
//
// Refuses a run that isn't in progress (ErrNotLive), an empty question
// (ErrEmpty), and a run that already has one open (ErrOpenPing). All
// three are the caller's cue to warn and carry on rather than fail the
// park.
func Ask(root, projectID, runID, askedBy, question, consent string) (Entry, error) {
	return askQuestion(root, projectID, runID, askedBy, "", question, consent)
}

// AskSpentReview records a spent-review question on its own run.
func AskSpentReview(root, projectID, runID, question, consent string) (Entry, error) {
	return askQuestion(root, projectID, runID, projectID+"/"+runID, spentReviewAskKind, question, consent)
}

func askQuestion(root, projectID, runID, askedBy, kind, question, consent string) (Entry, error) {
	question = strings.TrimSpace(question)
	if question == "" {
		return Entry{}, refusal.Mark(fmt.Errorf("%w: question has no text", ErrEmpty))
	}
	var e Entry
	err := commit(root, Path(projectID, runID), projectID+"/"+runID, "input-ask", func() (File, string, error) {
		md, f, err := loadLive(root, projectID, runID)
		if err != nil {
			return File{}, "", err
		}
		if open, ok := f.OpenPing(); ok {
			return File{}, "", refusal.Mark(fmt.Errorf("%w: %s/%s#%d — %s", ErrOpenPing, projectID, runID, open.ID, open.Question))
		}
		e = Entry{ID: len(f.Notes) + 1, AskedBy: askedBy, AskKind: kind, Question: question}
		f.Notes = append(f.Notes, e)

		ref := fmt.Sprintf("%s/%s#%d", projectID, runID, e.ID)
		return f, fmt.Sprintf("Ask %s\n\n", ref) +
			trailers.Block{
				Run:        runID,
				Project:    projectID,
				Workflow:   md.Workflow,
				Consent:    consent,
				InputAsked: ref,
			}.String(), nil
	})
	if err != nil {
		return Entry{}, err
	}
	return e, nil
}

// WithdrawSpentReview withdraws the spent-review question seen by the
// reviewer if that exact entry is still eligible. An answer or newer
// question committed during the turn takes precedence.
func WithdrawSpentReview(root, projectID, runID string, id int, consent string) error {
	if id <= 0 {
		return nil
	}
	qualified := projectID + "/" + runID
	return commit(root, Path(projectID, runID), qualified, "input-withdrawn", func() (File, string, error) {
		f, err := loadCommitted(root, projectID, runID)
		if err != nil {
			return File{}, "", err
		}
		if id > len(f.Notes) || !f.Notes[id-1].OpenSpentReview(qualified) {
			return File{}, "", run.ErrNothingToCommit
		}
		md, err := run.Load(root, projectID, runID)
		if err != nil {
			return File{}, "", err
		}
		f.Notes[id-1].Withdrawn = true
		ref := fmt.Sprintf("%s#%d", qualified, id)
		// Omit MoE-Document so the withdrawal cannot count as a review turn.
		return f, fmt.Sprintf("Withdraw question %s\n\n", ref) +
			trailers.Block{
				Run:            runID,
				Project:        projectID,
				Workflow:       md.Workflow,
				Consent:        consent,
				InputWithdrawn: ref,
			}.String(), nil
	})
}

// MarkDelivered stamps docID on the entries a successful stage turn
// carried, as its own journal commit. ids are the entries the prompt
// actually rendered; anything in the list that has since been delivered,
// or that never had text, is skipped.
//
// Called after the turn rather than folded into its commit, and reading
// the record fresh rather than trusting a snapshot: the session worktree
// pulled before the turn, so a note added *mid-turn* exists on main but
// not in the worktree's copy of this file. Stamping here, from the
// canonical root the session has already pushed into, leaves that note
// pending for the following turn instead of clobbering it.
//
// A turn that failed calls nothing, so the next attempt redelivers. An
// empty id list is a no-op with no commit and no lock — what nearly
// every turn does; a list whose entries have all been delivered already
// takes the lock to find that out, and still commits nothing.
//
// consent is the caller's MoE-Consent value, empty for an operator-driven
// turn. The stage that calls this is shared between a typed `moe sdlc
// <stage>` and a heartbeat walk, so it is one of the sites walkConsent's
// rule covers: the ride level under a walk, nothing otherwise.
func MarkDelivered(root, projectID, runID, docID string, ids []int, consent string) error {
	if len(ids) == 0 {
		return nil
	}
	want := make(map[int]bool, len(ids))
	for _, id := range ids {
		want[id] = true
	}
	return commit(root, Path(projectID, runID), projectID+"/"+runID, "input-delivered", func() (File, string, error) {
		f, err := loadCommitted(root, projectID, runID)
		if err != nil {
			return File{}, "", err
		}
		var marked []string
		for i := range f.Notes {
			e := &f.Notes[i]
			if !want[e.ID] || !e.Pending() {
				continue
			}
			e.DeliveredTo = docID
			marked = append(marked, strconv.Itoa(e.ID))
		}
		if len(marked) == 0 {
			return File{}, "", run.ErrNothingToCommit
		}

		ref := fmt.Sprintf("%s/%s#%s", projectID, runID, strings.Join(marked, ","))
		// No MoE-Document trailer, deliberately: that trailer is how the
		// harness reads "this stage's doc turn happened", and a bookkeeping
		// stamp is not a turn. The doc rides the delivered value instead.
		return f, fmt.Sprintf("Deliver %s to %s\n\n", ref, docID) +
			trailers.Block{
				Run:            runID,
				Project:        projectID,
				Kind:           trailers.KindBookkeeping,
				Consent:        consent,
				InputDelivered: ref + " " + docID,
			}.String(), nil
	})
}

// Carry copies a source run's undelivered input onto a destination run
// as one journal commit on the destination's record. The promotion edge
// is the only caller: an idea's entries are addressed to work that has
// not started yet, and promoting the idea makes the destination run the
// thing that work happens on. Without this the entries would be
// stranded — a promoted idea is terminal, so Scan drops it and no turn
// ever renders them.
//
// Copy, not move: the source record is left untouched, including its
// delivery stamps (nothing consumed the entries there). While the
// source is terminal its originals are invisible to every scan, so
// nothing shows twice; and if the destination is abandoned and the idea
// reopened, the originals are live again and the next promote re-carries
// them.
//
// Pending entries ride, with their question when they have one.
// Already-delivered entries do not.
//
// consent is the caller's MoE-Consent value, empty for an operator's own
// promote. Returns the number of entries carried; zero with no error and
// no commit is the overwhelmingly common case (no record, or nothing
// left undelivered) — it costs one brief lock hold to find that out,
// since the source read has to sit under the same lock as the write.
func Carry(root, srcProject, srcRun, dstProject, dstRun, consent string) (int, error) {
	return CarryWithOrigin(root, srcProject, srcRun, dstProject, dstRun, consent, nil)
}

// CarryWithOrigin journals a promotion's input-copy substep exactly once. A
// receipt is checked before either record's mutable delivery or terminal state.
func CarryWithOrigin(root, srcProject, srcRun, dstProject, dstRun, consent string, origin *actionorigin.Origin) (int, error) {
	bound, err := bindCarryOrigin(origin, srcProject, srcRun, dstProject, dstRun, consent)
	if err != nil {
		return 0, err
	}
	var carried int
	// One prepare closure reads both records: the lock is repo-wide, so
	// a single hold covers the source read and the destination rewrite.
	err = commitWithOrigin(root, Path(dstProject, dstRun), dstProject+"/"+dstRun, "input-carry", bound, func() (File, string, error) {
		if n, found, err := priorCarryOrigin(root, srcProject, srcRun, dstProject, dstRun, bound); err != nil {
			return File{}, "", err
		} else if found {
			carried = n
			return File{}, "", run.ErrNothingToCommit
		}
		if origin != nil {
			md, err := run.Load(root, srcProject, srcRun)
			if err != nil {
				return File{}, "", err
			}
			if md.Workflow != "idea" || md.Status != run.StatusPromoted {
				return File{}, "", errors.New("input: conversation carry requires the original promoted idea")
			}
		}
		src, err := loadCommitted(root, srcProject, srcRun)
		if err != nil {
			return File{}, "", err
		}
		var carry []Entry
		for _, e := range src.Notes {
			if e.Pending() {
				carry = append(carry, e)
			}
		}
		if len(carry) == 0 {
			return File{}, "", run.ErrNothingToCommit
		}
		md, dst, err := loadLive(root, dstProject, dstRun)
		if err != nil {
			return File{}, "", err
		}

		var srcIDs, dstIDs []string
		for _, e := range carry {
			copied := Entry{ID: len(dst.Notes) + 1, AskedBy: e.AskedBy, AskKind: e.AskKind, Question: e.Question, Text: e.Text}
			dst.Notes = append(dst.Notes, copied)
			srcIDs = append(srcIDs, strconv.Itoa(e.ID))
			dstIDs = append(dstIDs, strconv.Itoa(copied.ID))
		}
		carried = len(srcIDs)

		srcRef := fmt.Sprintf("%s/%s#%s", srcProject, srcRun, strings.Join(srcIDs, ","))
		dstRef := fmt.Sprintf("%s/%s#%s", dstProject, dstRun, strings.Join(dstIDs, ","))
		bound.Run, bound.Project, bound.Workflow, bound.Consent = dstRun, dstProject, md.Workflow, consent
		bound.Kind = trailers.KindBookkeeping
		if origin != nil {
			bound.InputCarried = srcRef + " " + dstRef
		}
		return dst, fmt.Sprintf("Carry %s → %s\n\n", srcRef, dstRef) + bound.String(), nil
	})
	if err != nil {
		return 0, err
	}
	return carried, nil
}

// loadLive resolves a run that may still receive input: in progress or pushed, and
// with a readable record.
func loadLive(root, projectID, runID string) (*run.Metadata, File, error) {
	md, err := run.LoadTarget(root, projectID, runID)
	if err != nil {
		return nil, File{}, err
	}
	if md.Status != run.StatusInProgress && md.Status != run.StatusPushed {
		return nil, File{}, refusal.Mark(fmt.Errorf("%w: %s/%s is %s", ErrNotLive, projectID, runID, md.Status))
	}
	f, err := loadCommitted(root, projectID, runID)
	if err != nil {
		return nil, File{}, err
	}
	return md, f, nil
}

// testLocked, if set, fires inside the lock just before prepare runs.
// It is the seam the interleave tests use to stand in for another
// process that won an earlier hold and rewrote the record: real
// contention can't drive them, because repolock refuses a nested
// acquire from the same process. Nil in production.
var testLocked func()

// commit runs prepare under the repo lock and lands what it returns as
// one journal commit containing only the destination inputs.json.
//
// prepare rather than a ready File: every state-dependent read a verb
// makes — the record, run.json, the check-then-act refusals, the id it
// assigns — has to happen inside the lock. A read taken before the
// acquire is a snapshot, and rewriting the whole file from it silently
// drops whatever another writer landed in between.
//
// A prepare with nothing to write returns run.ErrNothingToCommit, which
// skips the commit (repolock.With passes it through untouched) and
// maps back to nil here — the no-op verbs' contract.
// journal.Commit changes nothing unless the commit lands, and decides the
// no-op against HEAD; prepare reads through loadCommitted for the same reason.
//
// rel is the record's path relative to root; label is the lock's
// advisory scope ("<project>/<run>" for a run's record).
func commit(root, rel, label, purpose string, prepare func() (File, string, error)) error {
	return commitWithOrigin(root, rel, label, purpose, trailers.Block{}, prepare)
}

func commitWithOrigin(root, rel, label, purpose string, bound trailers.Block, prepare func() (File, string, error)) error {
	return commitAll(root, rel, label, purpose, bound, nil, prepare)
}

// commitFiles is commit with other files riding the same journal commit.
func commitFiles(root, rel, label, purpose string, also map[string][]byte, prepare func() (File, string, error)) error {
	return commitAll(root, rel, label, purpose, trailers.Block{}, also, prepare)
}

func commitAll(root, rel, label, purpose string, bound trailers.Block, also map[string][]byte, prepare func() (File, string, error)) error {
	err := repolock.With(root, repolock.Options{
		Purpose: purpose,
		Run:     label,
	}, func() error {
		if testLocked != nil {
			testLocked()
		}
		f, msg, err := prepare()
		if err != nil {
			return err
		}
		body, err := json.MarshalIndent(f, "", "  ")
		if err != nil {
			return err
		}
		files := map[string][]byte{rel: append(body, '\n')}
		for path, content := range also {
			files[path] = content
		}
		res, err := journal.Commit(root, journal.Change{Message: msg, Files: files})
		if err == nil && !res.Changed {
			return run.ErrNothingToCommit
		}
		return err
	})
	if errors.Is(err, run.ErrNothingToCommit) {
		return nil
	}
	return err
}

// Waiting is one entry the board is still carrying: an open ping needing
// the operator, or a pending note needing a turn.
type Waiting struct {
	Project string
	Run     string
	Entry   Entry
	// When is the record's last git activity. Every entry in one run
	// shares it, which is enough to order runs against each other —
	// oldest queue first — and the only ordering these surfaces claim.
	// Zero when the record isn't in git yet.
	When time.Time
}

// Scan returns everything still in flight on the board, oldest first:
// open pings the operator owes an answer, and pending notes a turn owes
// a pickup. Callers partition with Entry.Open().
//
// Terminal runs drop out: their history stays visible on the run page,
// but there is nothing left to discharge and no turn left to deliver to.
//
// projectFilter scopes to one project when non-empty.
//
// A run whose record is malformed is skipped with its error collected —
// one bad file degrades to one missing row rather than an empty queue.
func Scan(root, projectFilter string) ([]Waiting, []error) {
	out, errs := scan(root, projectFilter, func(md *run.Metadata, f File) []Entry {
		if !live(md) {
			return nil
		}
		var kept []Entry
		if open, ok := f.OpenPing(); ok {
			kept = append(kept, open)
		}
		return append(kept, f.Pending()...)
	})
	activity := recordActivity(root)
	for i, w := range out {
		out[i].When = activity(w.Project, w.Run)
	}
	sort.SliceStable(out, func(i, j int) bool { return waitingBefore(out[i], out[j]) })
	return out, errs
}

// History returns every piece of input the operator has given on the
// runs still open (in progress or pushed), newest first: unsolicited
// input and answers alike, pending or delivered. Unanswered questions are
// not input and stay out; a terminal run keeps its history on its own
// page. projectFilter and malformed records behave as in Scan.
//
// When is the time the input was given (EntryTimes), read in one log for
// every run. Only an entry with no such commit (written by hand, or
// carried from an idea) costs its run a lookup of the record's last
// activity, so the page does not spend a Git call per run.
func History(root, projectFilter string) ([]Waiting, []error) {
	out, errs := scan(root, projectFilter, func(md *run.Metadata, f File) []Entry {
		if !live(md) {
			return nil
		}
		var given []Entry
		for _, e := range f.Notes {
			if e.Text != "" {
				given = append(given, e)
			}
		}
		return given
	})
	at, err := EntryTimes(root)
	if err != nil {
		errs = append(errs, err)
	}
	activity := recordActivity(root)
	for i, w := range out {
		if t, ok := at[fmt.Sprintf("%s/%s#%d", w.Project, w.Run, w.Entry.ID)]; ok {
			out[i].When = t
		} else {
			out[i].When = activity(w.Project, w.Run)
		}
	}
	sort.SliceStable(out, func(i, j int) bool { return waitingBefore(out[j], out[i]) })
	return out, errs
}

// EntryTimes maps each entry reference ("<project>/<run>#<id>") to the
// time of its latest write, from the journal's commit log
// (run.JournalCommits): when it was given (added, or answered), else when
// it was withdrawn or asked.
func EntryTimes(root string) (map[string]time.Time, error) {
	commits, err := run.JournalCommits(root)
	if err != nil {
		return nil, fmt.Errorf("input: read input times: %w", err)
	}
	at := map[string]time.Time{}
	for i := range commits {
		c := &commits[i]
		// Per commit, a given write outranks a withdrawal or a question.
		for _, key := range entryTimeKeys {
			for _, ref := range c.Values(key) {
				if _, seen := at[ref]; ref != "" && !seen {
					at[ref] = c.When
				}
			}
		}
	}
	return at, nil
}

// entryTimeKeys are the input trailers EntryTimes reads, in the order a
// commit carrying several is read.
var entryTimeKeys = []string{"MoE-Input-Added", "MoE-Input-Answered", "MoE-Input-Edited", "MoE-Input-Withdrawn", "MoE-Input-Asked"}

// live says a run still has a next turn to deliver input to.
func live(md *run.Metadata) bool {
	return md.Status == run.StatusInProgress || md.Status == run.StatusPushed
}

// lastFileActivity is run.LastFileActivity, a var so a test can count calls.
var lastFileActivity = run.LastFileActivity

// recordActivity returns a lookup of a run's input record's last activity,
// one Git call per run asked about. Best-effort: a record not yet in git
// (a write mid-flight, a hand-made fixture) is the zero time.
func recordActivity(root string) func(projectID, runID string) time.Time {
	seen := map[string]time.Time{}
	return func(projectID, runID string) time.Time {
		path := Path(projectID, runID)
		when, ok := seen[path]
		if !ok {
			when, _ = lastFileActivity(root, path)
			seen[path] = when
		}
		return when
	}
}

// scan is Scan's and History's walk: every run's record, keep's entries.
// The caller sets each row's When.
func scan(root, projectFilter string, keep func(*run.Metadata, File) []Entry) ([]Waiting, []error) {
	mds, err := run.Scan(root)
	if err != nil {
		return nil, []error{err}
	}
	var out []Waiting
	var errs []error
	for _, md := range mds {
		if projectFilter != "" && md.Project != projectFilter {
			continue
		}
		f, err := Load(root, md.Project, md.ID)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		kept := keep(md, f)
		if len(kept) == 0 {
			continue
		}
		for _, e := range kept {
			out = append(out, Waiting{Project: md.Project, Run: md.ID, Entry: e})
		}
	}
	return out, errs
}

// waitingBefore orders by record activity, then project, run and entry.
func waitingBefore(a, b Waiting) bool {
	if !a.When.Equal(b.When) {
		return a.When.Before(b.When)
	}
	if a.Project != b.Project {
		return a.Project < b.Project
	}
	if a.Run != b.Run {
		return a.Run < b.Run
	}
	return a.Entry.ID < b.Entry.ID
}

func noteTrailers(bound trailers.Block, runID, projectID, workflow, ref string, answer bool) trailers.Block {
	bound.Run, bound.Project, bound.Workflow = runID, projectID, workflow
	if answer {
		bound.InputAnswered = ref
	} else {
		bound.InputAdded = ref
	}
	return bound
}

func priorOriginEntry(root, projectID, runID string, bound trailers.Block) (Entry, bool, error) {
	receipt, found, err := actionorigin.Find(root, bound)
	if err != nil || !found {
		return Entry{}, false, err
	}
	// A note's receipt names the entry it added, or the open ping it
	// answered.
	ref := receipt.InputAdded
	if ref == "" {
		ref = receipt.InputAnswered
	}
	prefix := projectID + "/" + runID + "#"
	suffix, ok := strings.CutPrefix(ref, prefix)
	id, parseErr := strconv.Atoi(suffix)
	if !ok || parseErr != nil || receipt.Project != projectID || receipt.Run != runID {
		return Entry{}, false, errors.New("input: invalid conversation receipt")
	}
	f, err := Load(root, projectID, runID)
	if err != nil {
		return Entry{}, false, err
	}
	if id < 1 || id > len(f.Notes) {
		return Entry{}, false, errors.New("input: conversation receipt entry missing")
	}
	return f.Notes[id-1], true, nil
}

func bindNoteOrigin(origin *actionorigin.Origin, projectID, runID, text string, at *At) (trailers.Block, error) {
	if at != nil && at.Path != "" {
		return origin.Bind(struct {
			Kind, Project, Run, Text, Path, Side, Quote string
			Start, End                                  int
		}{"code-comment", projectID, runID, strings.TrimSpace(text), at.Path, at.Side, at.Quote, at.Start, at.End})
	}
	if at != nil {
		return origin.Bind(struct {
			Kind, Project, Run, Text, Stage, File, Quote string
			Start, End                                   int
		}{"comment", projectID, runID, strings.TrimSpace(text), at.Stage, at.File, at.Quote, at.Start, at.End})
	}
	return origin.Bind(struct{ Kind, Project, Run, Text string }{"note", projectID, runID, strings.TrimSpace(text)})
}

// FindNoteOrigin reads the ordinary committed receipt and current delivery state.
// It never adds a note, even if the original effect did not commit.
func FindNoteOrigin(root, projectID, runID, text string, origin *actionorigin.Origin, at *At) (Entry, bool, error) {
	bound, err := bindNoteOrigin(origin, projectID, runID, text, at)
	if err != nil {
		return Entry{}, false, err
	}
	return findOriginEntry(root, projectID, runID, bound)
}

func findOriginEntry(root, projectID, runID string, bound trailers.Block) (entry Entry, found bool, err error) {
	err = repolock.With(root, repolock.Options{Purpose: "input-reconcile", Run: projectID + "/" + runID}, func() error {
		var lookupErr error
		entry, found, lookupErr = priorOriginEntry(root, projectID, runID, bound)
		return lookupErr
	})
	return
}

func bindCarryOrigin(origin *actionorigin.Origin, srcProject, srcRun, dstProject, dstRun, consent string) (trailers.Block, error) {
	return origin.Bind(struct{ Kind, SourceProject, SourceRun, Project, Run, Consent string }{"carry", srcProject, srcRun, dstProject, dstRun, consent})
}

func priorCarryOrigin(root, srcProject, srcRun, dstProject, dstRun string, bound trailers.Block) (int, bool, error) {
	receipt, found, err := actionorigin.Find(root, bound)
	if err != nil || !found {
		return 0, false, err
	}
	source, dest, ok := strings.Cut(receipt.InputCarried, " ")
	srcIDs, srcOK := strings.CutPrefix(source, srcProject+"/"+srcRun+"#")
	dstIDs, dstOK := strings.CutPrefix(dest, dstProject+"/"+dstRun+"#")
	if !ok || !srcOK || !dstOK || receipt.Project != dstProject || receipt.Run != dstRun {
		return 0, false, errors.New("input: invalid carry receipt")
	}
	sources, destinations := strings.Split(srcIDs, ","), strings.Split(dstIDs, ",")
	if len(sources) != len(destinations) {
		return 0, false, errors.New("input: unequal carry receipt IDs")
	}
	file, err := Load(root, dstProject, dstRun)
	if err != nil {
		return 0, false, err
	}
	for i, text := range destinations {
		id, err := strconv.Atoi(text)
		srcID, srcErr := strconv.Atoi(sources[i])
		if err != nil || id <= 0 || id > len(file.Notes) || srcErr != nil || srcID <= 0 {
			return 0, false, errors.New("input: carry receipt entry missing")
		}
	}
	return len(destinations), true, nil
}

// FindCarryOrigin reads the copy receipt without appending another input entry.
func FindCarryOrigin(root, srcProject, srcRun, dstProject, dstRun, consent string, origin *actionorigin.Origin) (count int, found bool, err error) {
	bound, err := bindCarryOrigin(origin, srcProject, srcRun, dstProject, dstRun, consent)
	if err != nil {
		return 0, false, err
	}
	err = repolock.With(root, repolock.Options{Purpose: "input-carry-reconcile", Run: dstProject + "/" + dstRun}, func() error {
		var lookupErr error
		count, found, lookupErr = priorCarryOrigin(root, srcProject, srcRun, dstProject, dstRun, bound)
		return lookupErr
	})
	return
}
