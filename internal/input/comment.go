package input

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/modulecollective/moe/internal/git"
	"github.com/modulecollective/moe/internal/refusal"
	"github.com/modulecollective/moe/internal/run"
	"github.com/modulecollective/moe/internal/rundiff"
	"github.com/modulecollective/moe/internal/trailers"
)

// Comment errors. Each is a refusal: the request named something the run
// does not have, or asked for an act its state no longer allows.
var (
	// ErrBadAnchor reports a comment address the run does not have: an
	// unknown stage or file, or lines outside the file as it stands.
	ErrBadAnchor = errors.New("input: no such passage")
	ErrStaleBase = errors.New("the base file changed; refresh to review it again")
	// ErrNotHeld reports an edit or withdrawal of an entry that is not a
	// held comment. Once sent, a comment is fixed.
	ErrNotHeld = errors.New("input: entry is not a held comment")
	// errBadReply reports a reply to an address that is not a comment.
	errBadReply = errors.New("input: no such comment")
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
// A code address names Path and Side in place of Stage and File.
// The base side accepts any file at the merge base. The run side
// addresses files changed by the run.
//
// Locate resolves the checkout a stage's canvas is read from — the same
// routing the canvas page reads through, so a live session's worktree is
// read when there is one. Source resolves the run's source tree for a
// code address, as the Diff page reads it. The writer calls them under
// its lock.
type At struct {
	Stage                      string
	File                       string
	Path                       string
	Side                       string
	Start, End                 int
	Quote                      string
	ExpectedBase, ExpectedBlob string
	Locate                     func(stage string) (checkout string, err error)
	Source                     func() (rundiff.Source, error)
	// PinErr is set by the writer when a code comment's diff could not be
	// pinned in the canonical repository. The comment is saved all the
	// same, its hunk copy standing in; the caller reports the failure.
	PinErr error
}

// Anchor is the passage an entry comments on, as the writer resolved it
// at write time: lines of a canvas, or lines of a file on one side of the
// run's diff. Exactly one of Stage and Path is set.
type Anchor struct {
	Stage string `json:"stage,omitempty"`
	// File is the canvas file inside a directory-form stage, empty for a
	// file-form canvas.
	File string `json:"file,omitempty"`
	// Path is a code comment's file, in the source repository, on the
	// commented side. Side is rundiff.Base for a line of the base file,
	// empty for a line of the run's file.
	Path  string `json:"path,omitempty"`
	Side  string `json:"side,omitempty"`
	Start int    `json:"start"`
	End   int    `json:"end"`
	// Quote is the commented text: the selection, or the lines.
	Quote string `json:"quote"`
	// Blob is the Git blob id of the file as the writer read it: the hash
	// of its content, which names that exact text and survives the rebases
	// a session close, a journal pull and a push put the commit carrying
	// it through. A canvas's is empty when the canvas differed from its
	// checkout's HEAD, which Uncommitted then says; a code comment's is in
	// the source repository and always set.
	Blob string `json:"blob,omitempty"`
	// Commit is the bureaucracy commit an earlier writer recorded in
	// Blob's place. It is read so those records still load and is never
	// written: a session-branch commit does not survive the close rebase.
	Commit string `json:"commit,omitempty"`
	// Uncommitted marks a canvas read that differed from its checkout's
	// HEAD. Exactly one of Blob, Commit and Uncommitted is set.
	Uncommitted bool `json:"uncommitted,omitempty"`
	// Base and Head name the diff a code comment was made on: its merge
	// base and the run branch tip, as the writer read them. Head is
	// pinned in the canonical repository under the run's review refs.
	// Both are empty on a record written before they were kept.
	Base string `json:"base,omitempty"`
	Head string `json:"head,omitempty"`
	// Hunk is a copy of the rows the page showed around a code comment
	// on lines, kept so the comment's context outlives every tree and
	// ref. Nil for a whole-file comment and on older records.
	Hunk *Hunk `json:"hunk,omitempty"`
}

// Hunk is a stored excerpt of a diff: its `@@` header and its rows.
type Hunk struct {
	Header string    `json:"header"`
	Rows   []hunkRow `json:"rows"`
}

// hunkRow is one stored row: its kind (" ", "+" or "-"), its line
// numbers on each side (zero on the side it is not a line of) and text.
type hunkRow struct {
	Kind string `json:"k"`
	Old  int    `json:"o,omitempty"`
	New  int    `json:"n,omitempty"`
	Text string `json:"t"`
}

// Bounds on a stored hunk: rows, and bytes of row text.
const (
	maxHunkRows  = 60
	maxHunkBytes = 8 << 10
)

// storedHunk converts an excerpt to its stored form, clipping a row
// longer than the byte bound on its own.
func storedHunk(h *rundiff.Hunk) *Hunk {
	if h == nil || len(h.Rows) == 0 {
		return nil
	}
	out := &Hunk{Header: h.Header()}
	for _, r := range h.Rows {
		out.Rows = append(out.Rows, hunkRow{Kind: string(r.Kind), Old: r.Old, New: r.New, Text: clip(r.Text, maxHunkBytes)})
	}
	return out
}

// IsCode reports a comment on the run's code rather than on a canvas.
func (a Anchor) IsCode() bool { return a.Path != "" }

// IsWholeFile reports a code comment on a file as a whole rather than on
// lines of it: Start and End are zero and there is no quote. A picture or
// any other binary file takes only this kind.
func (a Anchor) IsWholeFile() bool { return a.IsCode() && a.Start == 0 }

// CanvasPath is the canvas file's path relative to the bureaucracy root.
func (a Anchor) CanvasPath(projectID, runID string) string {
	if a.File == "" {
		return run.ContentPath(projectID, runID, a.Stage)
	}
	return run.ContentFilePath(projectID, runID, a.Stage, a.File)
}

// Lines is the anchor's line range as `L<start>` or `L<start>-<end>`, or
// "(whole file)".
func (a Anchor) Lines() string {
	if a.IsWholeFile() {
		return "(whole file)"
	}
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

// Address words for a code comment: a line of the run's file, or of the
// base file.
const (
	codeWord = "code"
	baseWord = "base"
)

// Address is the anchor in the CLI's `--at` grammar.
func (a Anchor) Address() string {
	at := a.Stage
	switch {
	case a.IsCode() && a.Side == rundiff.Base:
		at = baseWord + ":" + a.Path
	case a.IsCode():
		at = codeWord + ":" + a.Path
	case a.File != "":
		at += "/" + a.File
	}
	if a.IsWholeFile() {
		return at
	}
	if a.End == a.Start {
		return fmt.Sprintf("%s:%d", at, a.Start)
	}
	return fmt.Sprintf("%s:%d-%d", at, a.Start, a.End)
}

// ParseAt reads the address grammar `moe input add --at` and the shared
// operation take: `<stage>[/<file>]:<start>[-<end>]` for canvas lines,
// `code:<path>:<start>[-<end>]` for lines of the run's file and
// `base:<path>:<start>[-<end>]` for lines of the base file, and
// `code:<path>` or `base:<path>` for the file as a whole. A canvas
// address has exactly one colon, so `code:12` is line 12 of a stage named
// code; the lines are cut at the last colon, so a path may hold one, and
// a code address whose text after its last colon is not lines names a
// whole file.
func ParseAt(spec string) (At, error) {
	spec = strings.TrimLeftFunc(spec, unicode.IsSpace)
	if !strings.HasPrefix(spec, baseWord+":") {
		spec = strings.TrimRightFunc(spec, unicode.IsSpace)
	}
	if at, ok := parseWholeFile(spec); ok {
		return at, nil
	}
	cut := strings.LastIndex(spec, ":")
	if cut < 0 {
		return At{}, refusal.Mark(fmt.Errorf("%w: %q is not <stage>[/<file>]:<start>[-<end>] or code:<path>:<start>[-<end>]", ErrBadAnchor, spec))
	}
	where, lines := spec[:cut], spec[cut+1:]
	var at At
	if word, path, code := strings.Cut(where, ":"); code {
		switch word {
		case codeWord:
			at.Side = rundiff.Run
		case baseWord:
			at.Side = rundiff.Base
		default:
			return At{}, refusal.Mark(fmt.Errorf("%w: %q: a code address starts code: or base:", ErrBadAnchor, spec))
		}
		if path == "" {
			return At{}, refusal.Mark(fmt.Errorf("%w: %q names no file", ErrBadAnchor, spec))
		}
		at.Path = path
	} else {
		if where == "" {
			return At{}, refusal.Mark(fmt.Errorf("%w: %q is not <stage>[/<file>]:<start>[-<end>]", ErrBadAnchor, spec))
		}
		at.Stage, at.File, _ = strings.Cut(where, "/")
	}
	if lines == "" {
		return At{}, refusal.Mark(fmt.Errorf("%w: %q names no lines", ErrBadAnchor, spec))
	}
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
	// Only a code address can denote a whole file. A canvas passage
	// still checks its line range when the writer resolves that canvas.
	if at.Path != "" && (start < 1 || end < start) {
		return At{}, refusal.Mark(fmt.Errorf("%w: %q: invalid line range", ErrBadAnchor, spec))
	}
	at.Start, at.End = start, end
	return at, nil
}

// parseWholeFile reads `code:<path>` or `base:<path>`: a code address
// whose text after the last colon is not a line range, and which is not
// the one-colon canvas address `code:<lines>`.
func parseWholeFile(spec string) (At, bool) {
	word, rest, ok := strings.Cut(spec, ":")
	if !ok || rest == "" || word != codeWord && word != baseWord {
		return At{}, false
	}
	cut := strings.LastIndex(rest, ":")
	if (cut >= 0 || word == codeWord) && isLines(rest[cut+1:]) {
		return At{}, false
	}
	side := rundiff.Run
	if word == baseWord {
		side = rundiff.Base
	}
	return At{Path: rest, Side: side}, true
}

// isLines reports s is `<start>[-<end>]` in digits.
func isLines(s string) bool {
	from, to, ranged := strings.Cut(s, "-")
	digits := func(v string) bool {
		return v != "" && strings.Trim(v, "0123456789") == ""
	}
	return digits(from) && (!ranged || digits(to))
}

// resolve reads the addressed passage and returns the anchor the entry
// records, or a refusal naming what was wrong.
func (at *At) resolve(projectID, runID string) (*Anchor, error) {
	if at.Path != "" {
		return at.resolveCode(runID)
	}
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
	rel := filepath.ToSlash(a.CanvasPath(projectID, runID))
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

// resolveCode reads the run's diff as the Diff page does and resolves a
// line range of one file on one side of it. The version is the blob id
// of that side of the file, so the anchor names the content commented on
// and survives the push rebase that replaces the branch's commits. The
// anchor also records the diff's two ends and a copy of the rows around
// the lines, and the diff's head is pinned in the canonical repository;
// a pin that fails is left on PinErr and the comment still resolves.
func (at *At) resolveCode(runID string) (*Anchor, error) {
	if at.Source == nil {
		return nil, errors.New("input: comment has no source tree locator")
	}
	if at.Side != rundiff.Run && at.Side != rundiff.Base {
		return nil, refusal.Mark(fmt.Errorf("%w: side %q is not base or the run's", ErrBadAnchor, at.Side))
	}
	src, err := at.Source()
	if err != nil {
		return nil, refusal.Mark(fmt.Errorf("%w: %v", ErrBadAnchor, err))
	}
	base, head, err := rundiff.Ends(src)
	switch {
	case errors.Is(err, rundiff.ErrNoTree):
		return nil, refusal.Mark(fmt.Errorf("%w: the run has no source tree on this box", ErrBadAnchor))
	case errors.Is(err, rundiff.ErrNoBranch):
		return nil, refusal.Mark(fmt.Errorf("%w: the source tree has no run branch %s", ErrBadAnchor, src.Branch))
	case err != nil:
		return nil, err
	}
	if at.Side == rundiff.Base {
		return at.resolveBase(src, runID, base, head)
	}
	d, err := rundiff.ReadBetween(src.Dir, base, head)
	if err != nil {
		return nil, err
	}
	f := d.FileOn(at.Path, at.Side)
	if f == nil {
		if other := d.FileOn(at.Path, otherSide(at.Side)); other != nil {
			return nil, refusal.Mark(fmt.Errorf("%w: %s has no %s side in the diff (it is %s)", ErrBadAnchor, at.Path, sideName(at.Side), statusWord(other.Status)))
		}
		return nil, refusal.Mark(fmt.Errorf("%w: %s is not a file of the run's diff", ErrBadAnchor, at.Path))
	}
	if at.Start == 0 && at.End == 0 {
		// The file as a whole: any file of the diff, lines or none.
		at.PinErr = rundiff.PinHead(src, runID, d.Head)
		return &Anchor{Path: at.Path, Side: at.Side, Blob: f.BlobOn(at.Side), Base: d.Base, Head: d.Head}, nil
	}
	switch {
	case f.Status == 'T':
		return nil, refusal.Mark(fmt.Errorf("%w: %s changed type and has no lines", ErrBadAnchor, at.Path))
	case f.Submodule:
		return nil, refusal.Mark(fmt.Errorf("%w: %s is a submodule pointer and has no lines", ErrBadAnchor, at.Path))
	case f.Binary:
		return nil, refusal.Mark(fmt.Errorf("%w: %s is a binary file and has no lines", ErrBadAnchor, at.Path))
	}
	blob := f.BlobOn(at.Side)
	lines, err := rundiff.Blob(src.Dir, blob)
	if err != nil {
		return nil, err
	}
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
	a := &Anchor{Path: at.Path, Side: at.Side, Start: at.Start, End: at.End, Quote: clip(quote, maxQuote), Blob: blob,
		Base: d.Base, Head: d.Head}
	if f.Lines() {
		other, err := rundiff.Blob(src.Dir, f.BlobOn(otherSide(at.Side)))
		if err == nil {
			a.Hunk = storedHunk(rundiff.Excerpt(f, other, lines, at.Side, at.Start, at.End, maxHunkRows, maxHunkBytes))
		}
	}
	at.PinErr = rundiff.PinHead(src, runID, d.Head)
	return a, nil
}

func (at *At) resolveBase(src rundiff.Source, runID, base, head string) (*Anchor, error) {
	ctx := context.Background()
	if at.ExpectedBase != "" && at.ExpectedBase != base {
		return nil, refusal.Mark(ErrStaleBase)
	}
	f, err := rundiff.ResolveBase(ctx, src.Dir, base, at.Path)
	if errors.Is(err, rundiff.ErrBasePath) {
		if at.ExpectedBlob != "" {
			return nil, refusal.Mark(ErrStaleBase)
		}
		return nil, refusal.Mark(fmt.Errorf("%w: %q: %v", ErrBadAnchor, at.Path, err))
	}
	if err != nil {
		return nil, err
	}
	if at.ExpectedBlob != "" && at.ExpectedBlob != f.Blob {
		return nil, refusal.Mark(ErrStaleBase)
	}
	a := &Anchor{Path: f.Path, Side: rundiff.Base, Blob: f.Blob, Base: base, Head: head, Start: at.Start, End: at.End}
	if !a.IsWholeFile() || a.End != 0 {
		if err := at.basePassage(ctx, src.Dir, f, a); err != nil {
			return nil, err
		}
	}
	at.PinErr = rundiff.PinHead(src, runID, head)
	return a, nil
}

func (at *At) basePassage(ctx context.Context, dir string, f rundiff.BaseFile, a *Anchor) error {
	if a.Start < 1 || a.End < a.Start {
		return refusal.Mark(fmt.Errorf("%w: invalid line range for %q", ErrBadAnchor, f.Path))
	}
	excerptStart := max(1, a.Start-rundiff.ContextLines)
	var rows []rundiff.Row
	var quote strings.Builder
	quoteEnd, quoteFull := 0, false
	last := 0
	// Keep enough of an overlong row for the excerpt limiter to see that
	// it exceeds the byte budget after backing up to a rune boundary.
	note, err := rundiff.ScanBase(ctx, dir, f, maxHunkBytes+utf8.UTFMax, func(line rundiff.BaseLine) bool {
		last = line.Number
		if line.Number >= a.Start && line.Number <= a.End {
			if quoteFull {
				if line.Nonblank {
					quoteEnd = quote.Len()
				}
			} else {
				text := line.Text
				if quote.Len() == 0 {
					text = strings.TrimLeftFunc(text, unicode.IsSpace)
					if text == "" {
						text = line.FirstContent
					}
				} else {
					quote.WriteByte('\n')
				}
				// Keep trailing space at the byte boundary if the passage
				// has more content, as when trimming before a single clip.
				if trimmed := strings.TrimRightFunc(text, unicode.IsSpace); trimmed != "" {
					quoteEnd = quote.Len() + len(trimmed)
				}
				part := clip(text, maxQuote-quote.Len())
				quote.WriteString(part)
				// A rune that did not fit leaves unused bytes. Later lines
				// must never fill that gap.
				quoteFull = quote.Len() == maxQuote || len(part) < len(text) || line.Clipped && quote.Len() > 0
			}
		}
		// Collect the row budget past the selection start so the excerpt
		// limiter can give selected lines priority over leading context.
		if line.Number >= excerptStart && len(rows) < maxHunkRows+(a.Start-excerptStart) {
			rows = append(rows, rundiff.Row{Kind: rundiff.Context, Old: line.Number, Text: line.Text})
		}
		return line.Number < a.End || line.Number-a.End < rundiff.ContextLines
	})
	if err != nil {
		return err
	}
	if last < a.End {
		return refusal.Mark(fmt.Errorf("%w: lines %d-%d are outside %q. %s", ErrBadAnchor, a.Start, a.End, a.Path, note))
	}
	if quoteEnd == 0 {
		return refusal.Mark(fmt.Errorf("%w: lines %d-%d of %q are blank", ErrBadAnchor, a.Start, a.End, a.Path))
	}
	a.Quote = quote.String()[:min(quoteEnd, quote.Len())]
	if q := strings.TrimSpace(at.Quote); q != "" {
		a.Quote = clip(q, maxQuote)
	}
	var changed *rundiff.File
	if a.Base != a.Head {
		if diff, err := rundiff.ReadBetween(dir, a.Base, a.Head); err == nil {
			changed = diff.FileOn(f.Path, rundiff.Base)
		}
	}
	a.Hunk = storedHunk(rundiff.BaseExcerpt(changed, rows, a.Start, a.End, maxHunkRows, maxHunkBytes))
	return nil
}

func otherSide(side string) string {
	if side == rundiff.Base {
		return rundiff.Run
	}
	return rundiff.Base
}

func sideName(side string) string {
	if side == rundiff.Base {
		return "base"
	}
	return "run"
}

func statusWord(status byte) string {
	switch status {
	case 'A':
		return "added"
	case 'D':
		return "deleted"
	}
	return "changed"
}

func (at *At) address() string {
	switch {
	case at.Path != "" && at.Side == rundiff.Base:
		return baseWord + ":" + at.Path
	case at.Path != "":
		return codeWord + ":" + at.Path
	case at.File == "":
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
	whole := a.IsWholeFile() && a.End == 0 && a.Quote == ""
	if (a.Stage == "") == (a.Path == "") || !whole && (a.Start < 1 || a.End < a.Start || strings.TrimSpace(a.Quote) == "") {
		return fmt.Errorf("entry %d has a malformed anchor", e.ID)
	}
	if a.File != "" && a.Stage == "" || a.Side != "" && (a.Path == "" || a.Side != rundiff.Base) {
		return fmt.Errorf("entry %d has a malformed anchor", e.ID)
	}
	if a.IsCode() && a.Blob == "" {
		return fmt.Errorf("entry %d's code anchor has no blob", e.ID)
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
		if err := checkReplies(f, projectID, runID, replies); err != nil {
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

// checkReplies refuses a reply set that addresses anything but a comment
// on this run, or that carries a blank reply. It is SetReplies' check,
// exposed so a harvest can refuse before it commits anything.
func checkReplies(f File, projectID, runID string, replies map[int]string) error {
	for id, text := range replies {
		ref := fmt.Sprintf("%s/%s#%d", projectID, runID, id)
		if id < 1 || id > len(f.Notes) || !f.Notes[id-1].IsComment() {
			return refusal.Mark(fmt.Errorf("%w: %s", errBadReply, ref))
		}
		if strings.TrimSpace(text) == "" {
			return refusal.Mark(fmt.Errorf("%w: %s has a blank reply", errBadReply, ref))
		}
	}
	return nil
}
