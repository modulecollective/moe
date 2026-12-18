// Package docket owns the bureaucracy's docket: the operator's ordered list
// of the runs the machine may start. It lives at the bureaucracy root beside
// overrides.json as docket.md, one Markdown bullet per entry:
//
//   - <project>/<slug>
//
// The order is strict: the walker starts only the first entry, and while
// that one cannot move, nothing below it starts. Admission is what the file
// stores: nothing off it is started by the clock.
//
// The bullet grammar is shared with the Backlog layout (backlog.md), which
// also takes headings and notes; the docket takes bullets alone. A
// bureaucracy still holding the old docket.txt refuses every read and write
// until `moe docket migrate` converts it.
//
// Update is a locked, atomic replace shared by the CLI, web page, conversation
// and walker. Rewrite folds edits into another journal commit under the same
// repository lock. Both record membership changes in that commit's trailers.
package docket

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/modulecollective/moe/internal/journal"
	"github.com/modulecollective/moe/internal/project"
	"github.com/modulecollective/moe/internal/refusal"
	"github.com/modulecollective/moe/internal/repolock"
	"github.com/modulecollective/moe/internal/run"
	"github.com/modulecollective/moe/internal/trailers"
)

// FileName is the docket's path relative to the bureaucracy root.
const FileName = "docket.md"

// LegacyFileName is the docket's old path and bare-line format. Only
// Migrate reads it; every other reader and writer refuses while it exists.
const LegacyFileName = "docket.txt"

// ErrStale refuses a write whose caller read an older docket.
var ErrStale = errors.New("docket changed since it was read; refresh and try again")

// ErrLegacy refuses a docket read or write while the old docket.txt is
// still present: treating the missing docket.md as an empty queue would
// lose the consent docket.txt records.
var ErrLegacy = errors.New("docket: " + LegacyFileName + " is the old docket format; stop `moe serve` and run `moe docket migrate`")

// Entry is one docket line.
type Entry struct {
	Project string
	Slug    string
	// Line is the 1-based line the entry was parsed from; 0 for an entry
	// built in memory. It names the line in a refusal.
	Line int
}

// Key is the entry's reference, "<project>/<slug>".
func (e Entry) Key() string { return e.Project + "/" + e.Slug }

// String renders the entry's canonical line.
func (e Entry) String() string { return "- " + e.Key() }

// lineError names the line a refusal is about.
type lineError struct {
	File   string
	Line   int
	Text   string
	Reason string
}

func (e *lineError) Error() string {
	file := e.File
	if file == "" {
		file = "docket"
	}
	if e.Line == 0 {
		return fmt.Sprintf("%s: %s: %s", file, e.Text, e.Reason)
	}
	return fmt.Sprintf("%s line %d (%s): %s", file, e.Line, e.Text, e.Reason)
}

// Refuse marks a refusal for one entry, naming its line.
func Refuse(e Entry, format string, args ...any) error {
	return refusal.Mark(&lineError{Line: e.Line, Text: e.Key(), Reason: fmt.Sprintf(format, args...)})
}

// LineRefusal marks a refusal of one line of a list file ("docket",
// "backlog"), naming the line.
func LineRefusal(file string, n int, text, format string, args ...any) error {
	return refusal.Mark(&lineError{File: file, Line: n, Text: text, Reason: fmt.Sprintf(format, args...)})
}

// SplitRef splits "<project>/<slug>" and checks both halves.
func SplitRef(ref string) (projectID, slug string, err error) {
	p, s, ok := strings.Cut(strings.TrimSpace(ref), "/")
	if !ok || !project.ValidID(p) || !run.ValidID(s) {
		return "", "", fmt.Errorf("%q is not <project>/<slug>", ref)
	}
	return p, s, nil
}

// Kind is what one line of a list file holds.
type Kind int

const (
	KindBlank    Kind = iota
	KindBullet        // "- <project>/<slug>"
	KindGroup         // "# Name"
	KindSubgroup      // "## Name"
	KindNote          // "> text"
)

// Line is one classified line of a list file.
type Line struct {
	Kind  Kind
	N     int    // 1-based line number
	Text  string // the line, trimmed, for refusals
	Entry Entry  // KindBullet
	Value string // a heading's name or a note's text, trimmed
}

// ClassifyLine reads one line of the shared list grammar: a blank line, an
// unindented bullet holding exactly one reference, a "# " or "## " heading,
// or a "> " note. Anything else (indentation, a bare reference, words after
// the reference, a deeper heading, prose) is a refusal naming the line.
// Whether headings and notes are allowed, and where, is the file's own rule.
func ClassifyLine(file string, n int, raw string) (Line, error) {
	raw = strings.TrimRight(raw, " \t\r")
	l := Line{N: n, Text: strings.TrimSpace(raw)}
	bad := func(format string, args ...any) (Line, error) {
		return Line{}, LineRefusal(file, n, l.Text, format, args...)
	}
	if l.Text == "" {
		return l, nil
	}
	if !utf8.ValidString(raw) {
		return bad("is not valid UTF-8")
	}
	if raw != strings.TrimLeft(raw, " \t") {
		return bad("is indented; every line starts at the margin (no nesting)")
	}
	switch {
	case strings.HasPrefix(raw, "- "):
		fields := strings.Fields(raw[2:])
		if len(fields) == 0 {
			return bad("bullet names no run")
		}
		p, s, err := SplitRef(fields[0])
		if err != nil {
			return bad("%v", err)
		}
		if len(fields) > 1 {
			return bad("unexpected %q after the reference (one - <project>/<slug> per line)", fields[1])
		}
		l.Kind, l.Entry = KindBullet, Entry{Project: p, Slug: s, Line: n}
		l.Text = l.Entry.Key()
	case strings.HasPrefix(raw, "### ") || strings.HasPrefix(raw, "###"):
		return bad("only # groups and ## subgroups are allowed")
	case strings.HasPrefix(raw, "## ") || raw == "##":
		l.Kind, l.Value = KindSubgroup, strings.TrimSpace(strings.TrimPrefix(raw, "##"))
		if l.Value == "" {
			return bad("heading has no name")
		}
	case strings.HasPrefix(raw, "# ") || raw == "#":
		l.Kind, l.Value = KindGroup, strings.TrimSpace(strings.TrimPrefix(raw, "#"))
		if l.Value == "" {
			return bad("heading has no name")
		}
	case strings.HasPrefix(raw, ">"):
		l.Kind, l.Value = KindNote, strings.TrimSpace(strings.TrimPrefix(raw, ">"))
		if l.Value == "" {
			return bad("note is empty")
		}
	case strings.HasPrefix(raw, "#"):
		return bad("a heading needs a space after its # marks")
	default:
		if _, _, err := SplitRef(strings.Fields(raw)[0]); err == nil {
			return bad("is a bare reference; write it as a bullet: - %s", strings.Fields(raw)[0])
		}
		return bad("is not a - <project>/<slug> bullet")
	}
	return l, nil
}

// Parse reads the docket's bytes: one "- <project>/<slug>" bullet per
// line. Blank lines are ignored; a heading, a note, a malformed line or a
// duplicate refuses the whole file and names the line. Whether a
// reference names live work is the caller's check.
func Parse(body []byte) ([]Entry, error) {
	var out []Entry
	seen := map[string]int{}
	for i, raw := range strings.Split(string(body), "\n") {
		l, err := ClassifyLine("docket", i+1, raw)
		if err != nil {
			return nil, err
		}
		switch l.Kind {
		case KindBlank:
			continue
		case KindGroup, KindSubgroup, KindNote:
			return nil, LineRefusal("docket", l.N, l.Text, "the docket is a flat list of - <project>/<slug> bullets; headings and notes belong in the Backlog")
		}
		if first, dup := seen[l.Entry.Key()]; dup {
			return nil, LineRefusal("docket", l.N, l.Text, "duplicate of line %d", first)
		}
		seen[l.Entry.Key()] = l.N
		out = append(out, l.Entry)
	}
	return out, nil
}

// ParseLegacy reads docket.txt's old grammar, one bare reference per line,
// strictly. Only Migrate calls it.
func ParseLegacy(body []byte) ([]Entry, error) {
	var out []Entry
	seen := map[string]int{}
	for i, raw := range strings.Split(string(body), "\n") {
		line := strings.TrimSpace(raw)
		if line == "" {
			continue
		}
		fields := strings.Fields(line)
		n := i + 1
		p, s, err := SplitRef(fields[0])
		if err != nil {
			return nil, LineRefusal(LegacyFileName, n, line, "%v", err)
		}
		e := Entry{Project: p, Slug: s, Line: n}
		if len(fields) > 1 {
			return nil, LineRefusal(LegacyFileName, n, line, "unexpected %q after the reference", fields[1])
		}
		if first, dup := seen[e.Key()]; dup {
			return nil, LineRefusal(LegacyFileName, n, line, "duplicate of line %d", first)
		}
		seen[e.Key()] = n
		out = append(out, e)
	}
	return out, nil
}

// StripEditorComments blanks every line an editor buffer marks as a
// comment ("//" at the margin, after spaces), keeping line numbers. A
// "#" line is a heading, never a comment, so a group pasted into the
// docket's editor is refused rather than dropped.
func StripEditorComments(body string) string {
	lines := strings.Split(body, "\n")
	for i, line := range lines {
		if strings.HasPrefix(strings.TrimSpace(line), "//") {
			lines[i] = ""
		}
	}
	return strings.Join(lines, "\n")
}

// format renders entries as the file's bytes, one canonical line each.
func format(entries []Entry) []byte {
	var b strings.Builder
	for _, e := range entries {
		b.WriteString(e.String())
		b.WriteByte('\n')
	}
	return []byte(b.String())
}

// Format renders entries as docket.md's canonical bytes.
func Format(entries []Entry) []byte { return format(entries) }

// Hash is the content hash a writer passes back to prove what it read. A
// missing file hashes as empty.
func Hash(body []byte) string { return hash(body) }

func hash(body []byte) string {
	sum := sha256.Sum256(body)
	return hex.EncodeToString(sum[:8])
}

// Doc is one read of the docket.
type Doc struct {
	Entries []Entry
	Hash    string
	Body    []byte
}

// Index returns the position of the entry with key, or -1.
func (d Doc) Index(key string) int { return IndexOf(d.Entries, key) }

// IndexOf returns the position of the entry with key, or -1.
func IndexOf(entries []Entry, key string) int {
	for i, e := range entries {
		if e.Key() == key {
			return i
		}
	}
	return -1
}

// Read parses the checkout's docket without a lock, for readers: the walk,
// the board, `moe docket`. Writers read under the lock through Update.
func Read(root string) (Doc, error) {
	if _, err := os.Lstat(filepath.Join(root, LegacyFileName)); err == nil {
		return Doc{}, refusal.Mark(ErrLegacy)
	} else if !errors.Is(err, os.ErrNotExist) {
		return Doc{}, fmt.Errorf("docket: %w", err)
	}
	body, err := os.ReadFile(filepath.Join(root, FileName))
	if errors.Is(err, os.ErrNotExist) {
		return Doc{Hash: hash(nil)}, nil
	}
	if err != nil {
		return Doc{}, fmt.Errorf("docket: %w", err)
	}
	entries, err := Parse(body)
	if err != nil {
		return Doc{}, err
	}
	return Doc{Entries: entries, Hash: hash(body), Body: body}, nil
}

// Change is one docket write.
type Change struct {
	// Expect is the content hash the caller read. Empty skips the check:
	// only an Edit that re-derives everything from the entries it is
	// handed (the walker's) may leave it empty.
	Expect string
	// Edit returns the new entries from the current ones. Returning the
	// same entries is a no-op with no commit.
	Edit func(current []Entry) ([]Entry, error)
	// Check validates an entry that is new in this write. An entry carried
	// over is not re-checked, so a run that left
	// between walks does not refuse an unrelated write.
	Check func(Entry) error
	// Subject is the commit subject; Trailers its trailer block (the
	// writer's consent or conversation origin).
	Subject  string
	Trailers trailers.Block
	// Files are further journal paths the same commit carries.
	Files map[string][]byte
}

// Result reports a write.
type Result struct {
	Doc     Doc
	Changed bool
	Commit  string
}

// Update takes the repository lock and applies c.
func Update(root string, c Change) (Result, error) {
	var res Result
	err := repolock.With(root, repolock.Options{Purpose: "docket"}, func() error {
		var err error
		res, err = UpdateLocked(root, c)
		return err
	})
	return res, err
}

// UpdateLocked applies c under a repository lock the caller holds. It reads
// the committed file, refuses a stale hash, applies the edit, checks new and
// changed entries, and commits the replacement as one journal commit.
func UpdateLocked(root string, c Change) (Result, error) {
	body, err := readLocked(root)
	if err != nil {
		return Result{}, err
	}
	current, err := Parse(body)
	if err != nil {
		return Result{}, err
	}
	doc := Doc{Entries: current, Hash: hash(body), Body: body}
	if c.Expect != "" && c.Expect != doc.Hash {
		return Result{Doc: doc}, refusal.Mark(ErrStale)
	}
	next, err := c.Edit(append([]Entry(nil), current...))
	if err != nil {
		return Result{Doc: doc}, err
	}
	seen := map[string]bool{}
	old := map[string]Entry{}
	for _, e := range current {
		old[e.Key()] = e
	}
	for _, e := range next {
		if seen[e.Key()] {
			return Result{Doc: doc}, Refuse(e, "duplicate entry")
		}
		seen[e.Key()] = true
		if _, ok := old[e.Key()]; ok {
			continue
		}
		if c.Check != nil {
			if err := c.Check(e); err != nil {
				return Result{Doc: doc}, err
			}
		}
	}
	out, parsed, err := checkedFormat(next)
	if err != nil {
		return Result{Doc: doc}, err
	}
	if string(out) == string(body) && len(c.Files) == 0 {
		return Result{Doc: doc}, nil
	}
	if _, overlaps := c.Files[FileName]; overlaps {
		return Result{Doc: doc}, fmt.Errorf("docket: extra files may not replace %s", FileName)
	}
	files := map[string][]byte{FileName: out}
	maps.Copy(files, c.Files)
	subject := c.Subject
	if subject == "" {
		subject = "Update the docket"
	}
	recordMembership(&c.Trailers, current, parsed)
	committed, err := journal.Commit(root, journal.Change{Message: subject + "\n\n" + c.Trailers.String(), Files: files})
	if err != nil {
		return Result{Doc: doc}, err
	}
	return Result{Doc: Doc{Entries: parsed, Hash: hash(out), Body: out}, Changed: committed.Changed, Commit: committed.Commit}, nil
}

// Rewrite returns the edited docket and stamps its membership changes on
// the caller's commit trailers. The caller holds the repository lock.
func Rewrite(root string, tr *trailers.Block, fn func([]Entry) []Entry) ([]byte, bool, error) {
	body, err := readLocked(root)
	if err != nil {
		return nil, false, err
	}
	entries, err := Parse(body)
	if err != nil {
		return nil, false, err
	}
	out, next, err := checkedFormat(fn(slices.Clone(entries)))
	if err != nil {
		return nil, false, err
	}
	recordMembership(tr, entries, next)
	return out, string(out) != string(body), nil
}

// Settle drops the entry of a run leaving play, in the commit that takes
// it out. It returns the new bytes and true when the run was on the
// docket, stamping the membership change on tr; work that was not on the
// docket returns false and leaves tr alone. The caller holds the
// repository lock.
func Settle(root string, tr *trailers.Block, key string) ([]byte, bool, error) {
	doc, err := Read(root)
	if err != nil {
		return nil, false, err
	}
	if doc.Index(key) < 0 {
		return nil, false, nil
	}
	body, changed, err := Rewrite(root, tr, func(cur []Entry) []Entry {
		if i := IndexOf(cur, key); i >= 0 {
			cur = slices.Delete(cur, i, i+1)
		}
		return cur
	})
	if err != nil || !changed {
		return nil, false, err
	}
	return body, true, nil
}

// ReadLocked is the committed docket for a writer holding the repository
// lock, refused while docket.txt is still present.
func ReadLocked(root string) (Doc, error) {
	body, err := readLocked(root)
	if err != nil {
		return Doc{}, err
	}
	entries, err := Parse(body)
	if err != nil {
		return Doc{}, err
	}
	return Doc{Entries: entries, Hash: hash(body), Body: body}, nil
}

func readLocked(root string) ([]byte, error) {
	if _, legacy, err := journal.Read(root, LegacyFileName); err != nil {
		return nil, err
	} else if legacy {
		return nil, refusal.Mark(ErrLegacy)
	}
	body, _, err := journal.Read(root, FileName)
	return body, err
}

// Migrate converts docket.txt to docket.md in one journal commit: the same
// keys in the same order, and the old path deleted. It records no
// membership change, because none happened. Starting with no docket.txt
// is a no-op whether or not docket.md exists; both present, or a
// malformed docket.txt, refuses without writing. The caller holds the
// repository lock.
func Migrate(root string) (Result, error) {
	old, legacy, err := journal.Read(root, LegacyFileName)
	if err != nil {
		return Result{}, err
	}
	cur, exists, err := journal.Read(root, FileName)
	if err != nil {
		return Result{}, err
	}
	if !legacy {
		entries, err := Parse(cur)
		if err != nil {
			return Result{}, err
		}
		return Result{Doc: Doc{Entries: entries, Hash: hash(cur), Body: cur}}, nil
	}
	if exists {
		return Result{}, refusal.Mark(fmt.Errorf("docket: both %s and %s exist; keep one by hand, then migrate", LegacyFileName, FileName))
	}
	entries, err := ParseLegacy(old)
	if err != nil {
		return Result{}, err
	}
	out, parsed, err := checkedFormat(entries)
	if err != nil {
		return Result{}, err
	}
	committed, err := journal.Commit(root, journal.Change{
		Message: "Docket: migrate " + LegacyFileName + " to " + FileName,
		Files:   map[string][]byte{FileName: out, LegacyFileName: nil},
	})
	if err != nil {
		return Result{}, err
	}
	return Result{Doc: Doc{Entries: parsed, Hash: hash(out), Body: out}, Changed: committed.Changed, Commit: committed.Commit}, nil
}

func recordMembership(tr *trailers.Block, current, next []Entry) {
	oldKeys := make(map[string]bool, len(current))
	newKeys := make(map[string]bool, len(next))
	for _, e := range current {
		oldKeys[e.Key()] = true
	}
	for _, e := range next {
		key := e.Key()
		newKeys[key] = true
		if !oldKeys[key] {
			tr.DocketAdded = append(tr.DocketAdded, key)
		}
	}
	for _, e := range current {
		if !newKeys[e.Key()] {
			tr.DocketRemoved = append(tr.DocketRemoved, e.Key())
		}
	}
}

func checkedFormat(entries []Entry) ([]byte, []Entry, error) {
	body := format(entries)
	parsed, err := Parse(body)
	if err != nil {
		return nil, nil, err
	}
	if len(parsed) != len(entries) {
		return nil, nil, fmt.Errorf("docket: entries do not round-trip")
	}
	for i, row := range parsed {
		row.Line = entries[i].Line
		if row != entries[i] {
			return nil, nil, Refuse(entries[i], "entry does not round-trip")
		}
	}
	return body, parsed, nil
}
