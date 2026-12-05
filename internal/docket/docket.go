// Package docket owns the bureaucracy's docket: the operator's ordered list
// of the runs and ideas the machine may start. It lives at the bureaucracy
// root beside overrides.json, one entry per line:
//
//	<project>/<slug>
//
// The order is strict: the walker starts only the first entry, and while
// that one cannot move, nothing below it starts. Admission is what the file
// stores: nothing off it is started by the clock.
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

	"github.com/modulecollective/moe/internal/journal"
	"github.com/modulecollective/moe/internal/project"
	"github.com/modulecollective/moe/internal/refusal"
	"github.com/modulecollective/moe/internal/repolock"
	"github.com/modulecollective/moe/internal/run"
	"github.com/modulecollective/moe/internal/trailers"
)

// FileName is the docket's path relative to the bureaucracy root.
const FileName = "docket.txt"

// ErrStale refuses a write whose caller read an older docket.
var ErrStale = errors.New("docket changed since it was read; refresh and try again")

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
func (e Entry) String() string { return e.Key() }

// LineError names the line a refusal is about.
type LineError struct {
	Line   int
	Text   string
	Reason string
}

func (e *LineError) Error() string {
	if e.Line == 0 {
		return fmt.Sprintf("docket: %s: %s", e.Text, e.Reason)
	}
	return fmt.Sprintf("docket line %d (%s): %s", e.Line, e.Text, e.Reason)
}

// Refuse marks a refusal for one entry, naming its line.
func Refuse(e Entry, format string, args ...any) error {
	return refusal.Mark(&LineError{Line: e.Line, Text: e.String(), Reason: fmt.Sprintf(format, args...)})
}

// SplitRef splits "<project>/<slug>" and checks both halves.
func SplitRef(ref string) (projectID, slug string, err error) {
	p, s, ok := strings.Cut(strings.TrimSpace(ref), "/")
	if !ok || !project.ValidID(p) || !run.ValidID(s) {
		return "", "", fmt.Errorf("%q is not <project>/<slug>", ref)
	}
	return p, s, nil
}

// Parse reads the docket's bytes. Blank lines are ignored; anything after
// the reference, a malformed reference or a duplicate refuses the whole file
// and names the line. Whether a reference names live work is the caller's check.
func Parse(body []byte) ([]Entry, error) {
	var out []Entry
	seen := map[string]int{}
	for i, raw := range strings.Split(string(body), "\n") {
		line := strings.TrimSpace(raw)
		if line == "" {
			continue
		}
		fields := strings.Fields(line)
		n := i + 1
		bad := func(format string, args ...any) error {
			return refusal.Mark(&LineError{Line: n, Text: line, Reason: fmt.Sprintf(format, args...)})
		}
		p, s, err := SplitRef(fields[0])
		if err != nil {
			return nil, bad("%v", err)
		}
		e := Entry{Project: p, Slug: s, Line: n}
		if len(fields) > 1 {
			return nil, bad("unexpected %q after the reference (one <project>/<slug> per line)", fields[1])
		}
		if first, dup := seen[e.Key()]; dup {
			return nil, bad("duplicate of line %d", first)
		}
		seen[e.Key()] = n
		out = append(out, e)
	}
	return out, nil
}

// Format renders entries as the file's bytes, one canonical line each.
func Format(entries []Entry) []byte {
	var b strings.Builder
	for _, e := range entries {
		b.WriteString(e.String())
		b.WriteByte('\n')
	}
	return []byte(b.String())
}

// Hash is the content hash a writer passes back to prove what it read. A
// missing file hashes as empty.
func Hash(body []byte) string {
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
	body, err := os.ReadFile(filepath.Join(root, FileName))
	if errors.Is(err, os.ErrNotExist) {
		return Doc{Hash: Hash(nil)}, nil
	}
	if err != nil {
		return Doc{}, fmt.Errorf("docket: %w", err)
	}
	entries, err := Parse(body)
	if err != nil {
		return Doc{}, err
	}
	return Doc{Entries: entries, Hash: Hash(body), Body: body}, nil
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
	body, _, err := journal.Read(root, FileName)
	if err != nil {
		return Result{}, err
	}
	current, err := Parse(body)
	if err != nil {
		return Result{}, err
	}
	doc := Doc{Entries: current, Hash: Hash(body), Body: body}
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
	return Result{Doc: Doc{Entries: parsed, Hash: Hash(out), Body: out}, Changed: committed.Changed, Commit: committed.Commit}, nil
}

// Rewrite returns the edited docket and stamps its membership changes on
// the caller's commit trailers. The caller holds the repository lock.
func Rewrite(root string, tr *trailers.Block, fn func([]Entry) []Entry) ([]byte, bool, error) {
	body, _, err := journal.Read(root, FileName)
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

// Settle settles the entry of a run or idea leaving play, in the commit that
// takes it out. The entry from names is dropped, or, when to is non-empty,
// handed to to in the same position. It returns the new bytes and true when
// from was on the docket, stamping the membership change on tr; work that
// was not on the docket returns false and leaves tr alone. The caller holds
// the repository lock.
func Settle(root string, tr *trailers.Block, from, to string) ([]byte, bool, error) {
	doc, err := Read(root)
	if err != nil {
		return nil, false, err
	}
	if doc.Index(from) < 0 {
		return nil, false, nil
	}
	var next Entry
	if to != "" {
		p, s, err := SplitRef(to)
		if err != nil {
			return nil, false, err
		}
		next = Entry{Project: p, Slug: s}
	}
	body, changed, err := Rewrite(root, tr, func(cur []Entry) []Entry {
		i := IndexOf(cur, from)
		switch {
		case i < 0:
		case to == "" || IndexOf(cur, to) >= 0:
			cur = slices.Delete(cur, i, i+1)
		default:
			cur[i] = next
		}
		return cur
	})
	if err != nil || !changed {
		return nil, false, err
	}
	return body, true, nil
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
	body := Format(entries)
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
