package input

import (
	"errors"
	"fmt"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/modulecollective/moe/internal/git"
	"github.com/modulecollective/moe/internal/refusal"
	"github.com/modulecollective/moe/internal/run"
	"github.com/modulecollective/moe/internal/trailers"
)

// Comment errors. Each is a refusal: the request named something the run
// does not have, or asked for an act its state no longer allows.
var (
	// ErrBadAnchor reports a comment address the run does not have: an
	// unknown stage or file, or lines outside the file as it stands.
	ErrBadAnchor = errors.New("input: no such canvas passage")
	// ErrNotHeld reports an edit or withdrawal of an entry that is not a
	// held comment. Once sent, a comment is fixed.
	ErrNotHeld = errors.New("input: entry is not a held comment")
	// ErrBadReply reports a reply to an address that is not a comment.
	ErrBadReply = errors.New("input: no such comment")
)

// maxQuote bounds the quoted text kept on an entry. A selection longer
// than this is cut at a rune boundary; the lines still address all of it.
const maxQuote = 2000

// maxReply bounds an agent's reply: a line or two, not a second canvas.
const maxReply = 2000

// At is a comment's address as a caller gives it: the stage, the canvas
// file within the stage (empty for a file-form canvas), and the 1-based
// inclusive source line range. Quote, when set, is a selection inside
// those lines; empty means the lines themselves.
//
// Locate resolves the checkout a stage's canvas is read from — the same
// routing the canvas page reads through, so a live session's worktree is
// read when there is one. The writer calls it under its lock.
type At struct {
	Stage      string
	File       string
	Start, End int
	Quote      string
	Locate     func(stage string) (checkout string, err error)
}

// Anchor is the canvas passage an entry comments on, as the writer
// resolved it at write time.
type Anchor struct {
	Stage string `json:"stage"`
	// File is the canvas file inside a directory-form stage, empty for a
	// file-form canvas.
	File  string `json:"file,omitempty"`
	Start int    `json:"start"`
	End   int    `json:"end"`
	// Quote is the commented text: the selection, or the lines.
	Quote string `json:"quote"`
	// Blob is the Git blob id of the canvas file as the writer read it:
	// the hash of its content, which names that exact text and survives
	// the rebases a session close and a journal pull put the commit
	// carrying it through. Empty when the canvas differed from its
	// checkout's HEAD, which Uncommitted then says.
	Blob string `json:"blob,omitempty"`
	// Commit is the bureaucracy commit an earlier writer recorded in
	// Blob's place. It is read so those records still load and is never
	// written: a session-branch commit does not survive the close rebase.
	Commit string `json:"commit,omitempty"`
	// Uncommitted marks a canvas read that differed from its checkout's
	// HEAD. Exactly one of Blob, Commit and Uncommitted is set.
	Uncommitted bool `json:"uncommitted,omitempty"`
}

// Path is the canvas file's path relative to the bureaucracy root.
func (a Anchor) Path(projectID, runID string) string {
	if a.File == "" {
		return run.ContentPath(projectID, runID, a.Stage)
	}
	return run.ContentFilePath(projectID, runID, a.Stage, a.File)
}

// Lines is the anchor's line range as `L<start>` or `L<start>-<end>`.
func (a Anchor) Lines() string {
	if a.End == a.Start {
		return fmt.Sprintf("L%d", a.Start)
	}
	return fmt.Sprintf("L%d-%d", a.Start, a.End)
}

// Version is `blob <short id>`, an earlier record's short commit, or
// "(uncommitted)". The label says the id names the file's content, so
// `git show <id>` prints the canvas.
func (a Anchor) Version() string {
	switch {
	case a.Uncommitted:
		return "(uncommitted)"
	case a.Blob != "":
		return "blob " + git.ShortSHA(a.Blob)
	}
	return git.ShortSHA(a.Commit)
}

// Address is the anchor in the CLI's `--at` grammar.
func (a Anchor) Address() string {
	at := a.Stage
	if a.File != "" {
		at += "/" + a.File
	}
	if a.End == a.Start {
		return fmt.Sprintf("%s:%d", at, a.Start)
	}
	return fmt.Sprintf("%s:%d-%d", at, a.Start, a.End)
}

// ParseAt reads the `<stage>[/<file>]:<start>[-<end>]` address grammar
// that `moe input add --at` and the shared operation take.
func ParseAt(spec string) (At, error) {
	where, lines, ok := strings.Cut(strings.TrimSpace(spec), ":")
	if !ok || where == "" || lines == "" {
		return At{}, refusal.Mark(fmt.Errorf("%w: %q is not <stage>[/<file>]:<start>[-<end>]", ErrBadAnchor, spec))
	}
	stage, file, _ := strings.Cut(where, "/")
	from, to, ranged := strings.Cut(lines, "-")
	start, err := strconv.Atoi(from)
	if err != nil {
		return At{}, refusal.Mark(fmt.Errorf("%w: %q: start line is not a number", ErrBadAnchor, spec))
	}
	end := start
	if ranged {
		if end, err = strconv.Atoi(to); err != nil {
			return At{}, refusal.Mark(fmt.Errorf("%w: %q: end line is not a number", ErrBadAnchor, spec))
		}
	}
	return At{Stage: stage, File: file, Start: start, End: end}, nil
}

// resolve reads the addressed canvas and returns the anchor the entry
// records, or a refusal naming what was wrong.
func (at *At) resolve(projectID, runID string) (*Anchor, error) {
	if at.Locate == nil {
		return nil, errors.New("input: comment has no canvas locator")
	}
	if at.Stage == "" {
		return nil, refusal.Mark(fmt.Errorf("%w: no stage named", ErrBadAnchor))
	}
	checkout, err := at.Locate(at.Stage)
	if err != nil {
		return nil, refusal.Mark(fmt.Errorf("%w: %v", ErrBadAnchor, err))
	}
	files, err := run.ReadCanvasFiles(checkout, projectID, runID, at.Stage)
	if err != nil {
		return nil, refusal.Mark(fmt.Errorf("%w: %s has no canvas: %v", ErrBadAnchor, at.Stage, err))
	}
	var body []byte
	found := false
	var names []string
	for _, f := range files {
		names = append(names, f.Name)
		if f.Name == at.File {
			body, found = f.Body, true
		}
	}
	if !found {
		if at.File == "" {
			return nil, refusal.Mark(fmt.Errorf("%w: %s's canvas is a directory; name a file (have: %s)", ErrBadAnchor, at.Stage, strings.Join(names, ", ")))
		}
		return nil, refusal.Mark(fmt.Errorf("%w: %s has no canvas file %q (have: %s)", ErrBadAnchor, at.Stage, at.File, strings.Join(names, ", ")))
	}
	lines := strings.Split(strings.TrimSuffix(string(body), "\n"), "\n")
	if at.Start < 1 || at.End < at.Start || at.End > len(lines) {
		return nil, refusal.Mark(fmt.Errorf("%w: lines %d-%d are outside %s, which has %d", ErrBadAnchor, at.Start, at.End, at.address(), len(lines)))
	}
	quote := strings.TrimSpace(at.Quote)
	if quote == "" {
		quote = strings.TrimSpace(strings.Join(lines[at.Start-1:at.End], "\n"))
	}
	if quote == "" {
		return nil, refusal.Mark(fmt.Errorf("%w: lines %d-%d of %s are blank", ErrBadAnchor, at.Start, at.End, at.address()))
	}
	a := &Anchor{Stage: at.Stage, File: at.File, Start: at.Start, End: at.End, Quote: clip(quote, maxQuote)}
	// The writer, not the caller, establishes the version: the blob id
	// only when the file read is exactly what the checkout's HEAD holds,
	// so the id names an object the store has.
	a.Uncommitted = true
	rel := filepath.ToSlash(a.Path(projectID, runID))
	if head, err := git.HEAD(checkout); err == nil {
		spec := head + ":" + rel
		if committed, err := git.OutputLocal(checkout, "show", spec); err == nil && committed == string(body) {
			if blob, err := git.OutputLocal(checkout, "rev-parse", spec); err == nil {
				a.Blob, a.Uncommitted = strings.TrimSpace(blob), false
			}
		}
	}
	return a, nil
}

func (at *At) address() string {
	if at.File == "" {
		return at.Stage
	}
	return at.Stage + "/" + at.File
}

// clip cuts s to at most n bytes at a rune boundary.
func clip(s string, n int) string {
	if len(s) <= n {
		return s
	}
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:n]
}

// validateComment holds an entry's comment fields to the record's
// invariants: a hold, a reply or a comment withdrawal only on an anchored
// note, and a well-formed anchor.
func (e Entry) validateComment() error {
	if e.Anchor == nil {
		if e.Held || e.Reply != "" {
			return fmt.Errorf("entry %d is held or replied to without an anchor", e.ID)
		}
		return nil
	}
	a := e.Anchor
	if e.IsPing() || e.Text == "" {
		return fmt.Errorf("entry %d is anchored without comment text", e.ID)
	}
	if a.Stage == "" || a.Start < 1 || a.End < a.Start || strings.TrimSpace(a.Quote) == "" {
		return fmt.Errorf("entry %d has a malformed anchor", e.ID)
	}
	versions := 0
	for _, set := range []bool{a.Blob != "", a.Commit != "", a.Uncommitted} {
		if set {
			versions++
		}
	}
	if versions != 1 {
		return fmt.Errorf("entry %d's anchor needs exactly one of a blob, a commit or the uncommitted mark", e.ID)
	}
	if e.Held && (e.Delivered() || e.Withdrawn) {
		return fmt.Errorf("entry %d is held after delivery or withdrawal", e.ID)
	}
	if e.Withdrawn && e.Delivered() {
		return fmt.Errorf("entry %d is withdrawn after delivery", e.ID)
	}
	if e.Reply != "" && strings.TrimSpace(e.Reply) == "" {
		return fmt.Errorf("entry %d has a blank reply", e.ID)
	}
	return nil
}

// Send releases every held comment on the run in one journal act: from
// then they are ordinary pending input. Nothing held is a no-op with no
// commit. It returns the ids released.
//
// The commit is the operator's (no kind), so it counts as a touch and
// releases a gate park, exactly as a plain note does.
func Send(root, projectID, runID string) ([]int, error) {
	return release(root, projectID, runID, "", false)
}

// ReleaseHeld is Send on behalf of a stage that is about to move on: the
// last moment held comments can still be acted on where they were made.
// consent is the caller's MoE-Consent value; the commit is bookkeeping,
// since the operator did not send.
func ReleaseHeld(root, projectID, runID, consent string) ([]int, error) {
	return release(root, projectID, runID, consent, true)
}

func release(root, projectID, runID, consent string, bookkeeping bool) ([]int, error) {
	var sent []int
	err := commit(root, Path(projectID, runID), projectID+"/"+runID, "input-send", func() (File, string, error) {
		md, f, err := loadLive(root, projectID, runID)
		if err != nil {
			return File{}, "", err
		}
		var ids []string
		for i := range f.Notes {
			if f.Notes[i].Held {
				f.Notes[i].Held = false
				sent = append(sent, f.Notes[i].ID)
				ids = append(ids, strconv.Itoa(f.Notes[i].ID))
			}
		}
		if len(ids) == 0 {
			return File{}, "", run.ErrNothingToCommit
		}
		ref := fmt.Sprintf("%s/%s#%s", projectID, runID, strings.Join(ids, ","))
		block := trailers.Block{Run: runID, Project: projectID, Workflow: md.Workflow, Consent: consent, InputSent: ref}
		if bookkeeping {
			block.Kind = trailers.KindBookkeeping
		}
		return f, fmt.Sprintf("Send %s\n\n", ref) + block.String(), nil
	})
	if err != nil {
		return nil, err
	}
	return sent, nil
}

// Edit replaces a held comment's text. A sent comment is fixed.
func Edit(root, projectID, runID string, id int, text string) (Entry, error) {
	text = strings.TrimSpace(text)
	if text == "" {
		return Entry{}, refusal.Mark(fmt.Errorf("%w: comment has no text", ErrEmpty))
	}
	return changeHeld(root, projectID, runID, id, "input-edit", "Edit", func(e *Entry, b *trailers.Block, ref string) {
		e.Text = text
		b.InputEdited = ref
	})
}

// Withdraw takes back a held comment. It stays in the record as
// withdrawn, as a withdrawn question does, and is never delivered.
func Withdraw(root, projectID, runID string, id int) (Entry, error) {
	return changeHeld(root, projectID, runID, id, "input-withdraw", "Withdraw comment", func(e *Entry, b *trailers.Block, ref string) {
		e.Held, e.Withdrawn = false, true
		b.InputWithdrawn = ref
	})
}

func changeHeld(root, projectID, runID string, id int, purpose, verb string, change func(*Entry, *trailers.Block, string)) (Entry, error) {
	var out Entry
	err := commit(root, Path(projectID, runID), projectID+"/"+runID, purpose, func() (File, string, error) {
		md, f, err := loadLive(root, projectID, runID)
		if err != nil {
			return File{}, "", err
		}
		ref := fmt.Sprintf("%s/%s#%d", projectID, runID, id)
		if id < 1 || id > len(f.Notes) || !f.Notes[id-1].Held {
			return File{}, "", refusal.Mark(fmt.Errorf("%w: %s", ErrNotHeld, ref))
		}
		block := trailers.Block{Run: runID, Project: projectID, Workflow: md.Workflow, Kind: trailers.KindHeld}
		change(&f.Notes[id-1], &block, ref)
		out = f.Notes[id-1]
		return f, fmt.Sprintf("%s %s\n\n", verb, ref) + block.String(), nil
	})
	return out, err
}

// SetReplies attaches the agent's replies to their comments as one
// journal commit: id → reply text. A later reply replaces an earlier one.
// An id the run does not have, or that is not a comment, refuses the
// whole set and writes nothing. consent is the caller's MoE-Consent.
//
// also carries other files (relative path → content) that land in the
// same commit: the harvest's marked reply file, so the record and the
// file that nominated the replies never disagree.
func SetReplies(root, projectID, runID string, replies map[int]string, consent string, also map[string][]byte) error {
	if len(replies) == 0 {
		return nil
	}
	ids := make([]int, 0, len(replies))
	for id := range replies {
		ids = append(ids, id)
	}
	sort.Ints(ids)
	return commitFiles(root, Path(projectID, runID), projectID+"/"+runID, "input-reply", also, func() (File, string, error) {
		f, err := loadCommitted(root, projectID, runID)
		if err != nil {
			return File{}, "", err
		}
		if err := CheckReplies(f, projectID, runID, replies); err != nil {
			return File{}, "", err
		}
		var changed []string
		for _, id := range ids {
			text := clip(strings.TrimSpace(replies[id]), maxReply)
			if f.Notes[id-1].Reply == text {
				continue
			}
			f.Notes[id-1].Reply = text
			changed = append(changed, strconv.Itoa(id))
		}
		md, err := run.Load(root, projectID, runID)
		if err != nil {
			return File{}, "", err
		}
		if len(changed) == 0 {
			// The record already says this; the file may still need its marks.
			return f, fmt.Sprintf("Mark replies harvested on %s/%s\n\n", projectID, runID) + trailers.Block{
				Run: runID, Project: projectID, Workflow: md.Workflow, Consent: consent, Kind: trailers.KindBookkeeping,
			}.String(), nil
		}
		ref := fmt.Sprintf("%s/%s#%s", projectID, runID, strings.Join(changed, ","))
		return f, fmt.Sprintf("Reply %s\n\n", ref) + trailers.Block{
			Run: runID, Project: projectID, Workflow: md.Workflow, Consent: consent,
			Kind: trailers.KindBookkeeping, InputReplied: ref,
		}.String(), nil
	})
}

// CheckReplies refuses a reply set that addresses anything but a comment
// on this run, or that carries a blank reply. It is SetReplies' check,
// exposed so a harvest can refuse before it commits anything.
func CheckReplies(f File, projectID, runID string, replies map[int]string) error {
	for id, text := range replies {
		ref := fmt.Sprintf("%s/%s#%d", projectID, runID, id)
		if id < 1 || id > len(f.Notes) || !f.Notes[id-1].IsComment() {
			return refusal.Mark(fmt.Errorf("%w: %s", ErrBadReply, ref))
		}
		if strings.TrimSpace(text) == "" {
			return refusal.Mark(fmt.Errorf("%w: %s has a blank reply", ErrBadReply, ref))
		}
	}
	return nil
}
