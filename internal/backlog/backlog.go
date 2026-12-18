// Package backlog owns the Backlog's layout: the operator's arrangement of
// the runs dash.Place puts in the Backlog, kept in backlog.md at the
// bureaucracy root beside docket.md. It uses the docket's bullet grammar
// and adds one level of groups, each heading with one optional note line.
// Groups do not nest:
//
//   - moe/shortcuts
//
//     # Release prep
//     > Small fixes from the phone walkthrough.
//
//   - moe/release-notes
//
//     # Search
//
//   - moe/search-by-title
//
// The layout only remembers positions. It never admits work, never says
// who is on the docket and never decides placement: a key here that the
// Backlog does not show (docketed, owned, asking, terminal, unknown) is a
// remembered slot, hidden until its run returns to the Backlog.
package backlog

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/modulecollective/moe/internal/docket"
	"github.com/modulecollective/moe/internal/journal"
	"github.com/modulecollective/moe/internal/refusal"
)

// FileName is the layout's path relative to the bureaucracy root.
const FileName = "backlog.md"

// Ungrouped is the implicit root list's label. No group may take it.
const Ungrouped = "Ungrouped"

// ErrStale refuses a write whose caller read an older layout.
var ErrStale = errors.New("backlog changed since it was read; refresh and try again")

// Group is one heading and the runs under it.
type Group struct {
	Name string
	Note string
	Runs []string
}

// Layout is one parse of backlog.md.
type Layout struct {
	Root   []string
	Groups []*Group
}

// Place names a list in the layout: the root (Group "" or Ungrouped) or a
// group's.
type Place struct {
	Group string
}

// IsRoot is whether p names the implicit Ungrouped list.
func (p Place) IsRoot() bool { return p.Group == "" || p.Group == Ungrouped }

func (p Place) String() string {
	if p.IsRoot() {
		return Ungrouped
	}
	return p.Group
}

// Hash is the content hash a writer passes back to prove what it read; a
// missing file hashes as empty.
func Hash(body []byte) string { return docket.Hash(body) }

// Digest is the identity of an exact ordered list of keys, the expectation
// a group admission carries.
func Digest(keys []string) string {
	sum := sha256.Sum256([]byte(strings.Join(keys, "\n")))
	return hex.EncodeToString(sum[:8])
}

func lineErr(n int, text, format string, args ...any) error {
	return docket.LineRefusal("backlog", n, text, format, args...)
}

// Parse reads backlog.md. Root bullets come first; a "# " heading opens a
// group whose bullets follow it. The first nonblank line after a heading
// may be its one "> " note. Duplicate keys anywhere, duplicate group names,
// a group named Ungrouped, a misplaced or second note, and every line the
// shared grammar refuses (a "##" or deeper heading among them), refuse the
// whole file and name the line.
func Parse(body []byte) (*Layout, error) {
	l := &Layout{}
	seen := map[string]int{}
	var group *Group
	// noteOK is whether the next nonblank line may be the current
	// heading's note.
	noteOK := false
	names := map[string]int{}
	for i, raw := range strings.Split(string(body), "\n") {
		ln, err := docket.ClassifyLine("backlog", i+1, raw)
		if err != nil {
			return nil, err
		}
		if ln.Kind == docket.KindBlank {
			continue
		}
		allowNote := noteOK
		noteOK = false
		switch ln.Kind {
		case docket.KindBullet:
			key := ln.Entry.Key()
			if first, dup := seen[key]; dup {
				return nil, lineErr(ln.N, ln.Text, "duplicate of line %d", first)
			}
			seen[key] = ln.N
			if group != nil {
				group.Runs = append(group.Runs, key)
			} else {
				l.Root = append(l.Root, key)
			}
		case docket.KindGroup:
			if ln.Value == Ungrouped {
				return nil, lineErr(ln.N, ln.Text, "%s is the implicit list of runs under no heading; pick another name", Ungrouped)
			}
			if first, dup := names[ln.Value]; dup {
				return nil, lineErr(ln.N, ln.Text, "duplicate of the group on line %d", first)
			}
			names[ln.Value] = ln.N
			group = &Group{Name: ln.Value}
			l.Groups = append(l.Groups, group)
			noteOK = true
		case docket.KindNote:
			if !allowNote {
				return nil, lineErr(ln.N, ln.Text, "a > note is one line, directly under its heading")
			}
			group.Note = ln.Value
		}
	}
	return l, nil
}

// Format renders the layout's canonical bytes: unindented lines, LF
// endings, a blank line before each heading and after each note.
func (l *Layout) Format() []byte {
	var b strings.Builder
	bullets := func(keys []string) {
		for _, k := range keys {
			b.WriteString("- ")
			b.WriteString(k)
			b.WriteByte('\n')
		}
	}
	bullets(l.Root)
	for _, g := range l.Groups {
		if b.Len() > 0 {
			b.WriteByte('\n')
		}
		b.WriteString("# " + g.Name + "\n")
		if g.Note != "" {
			b.WriteString("> " + g.Note + "\n")
			if len(g.Runs) > 0 {
				b.WriteByte('\n')
			}
		}
		bullets(g.Runs)
	}
	return []byte(b.String())
}

// Checked formats l and proves the bytes parse back to the same layout.
func (l *Layout) Checked() ([]byte, error) {
	out := l.Format()
	back, err := Parse(out)
	if err != nil {
		return nil, err
	}
	if string(back.Format()) != string(out) || !slices.Equal(back.Keys(), l.Keys()) {
		return nil, fmt.Errorf("backlog: layout does not round-trip")
	}
	return out, nil
}

// Clone is a deep copy.
func (l *Layout) Clone() *Layout {
	if l == nil {
		return &Layout{}
	}
	out := &Layout{Root: slices.Clone(l.Root)}
	for _, g := range l.Groups {
		out.Groups = append(out.Groups, g.clone())
	}
	return out
}

func (g *Group) clone() *Group {
	return &Group{Name: g.Name, Note: g.Note, Runs: slices.Clone(g.Runs)}
}

// Keys is every key in reading order.
func (l *Layout) Keys() []string {
	out := slices.Clone(l.Root)
	for _, g := range l.Groups {
		out = append(out, g.Runs...)
	}
	return out
}

// Has is whether key has a saved position.
func (l *Layout) Has(key string) bool { return slices.Contains(l.Keys(), key) }

// PlaceOf is the list holding key, and whether it has one.
func (l *Layout) PlaceOf(key string) (Place, bool) {
	if slices.Contains(l.Root, key) {
		return Place{}, true
	}
	for _, g := range l.Groups {
		if slices.Contains(g.Runs, key) {
			return Place{Group: g.Name}, true
		}
	}
	return Place{}, false
}

// Remove drops key's saved position, reporting whether it had one.
func (l *Layout) Remove(key string) bool {
	drop := func(list *[]string) bool {
		i := slices.Index(*list, key)
		if i < 0 {
			return false
		}
		*list = slices.Delete(*list, i, i+1)
		return true
	}
	if drop(&l.Root) {
		return true
	}
	for _, g := range l.Groups {
		if drop(&g.Runs) {
			return true
		}
	}
	return false
}

// Retain drops every saved position keep refuses, reporting the keys
// dropped.
func (l *Layout) Retain(keep func(string) bool) []string {
	var dropped []string
	for _, k := range l.Keys() {
		if !keep(k) {
			l.Remove(k)
			dropped = append(dropped, k)
		}
	}
	return dropped
}

func refuse(format string, args ...any) error {
	return refusal.Mark(fmt.Errorf("backlog: "+format, args...))
}

// group finds a top-level group by name.
func (l *Layout) group(name string) (*Group, int) {
	for i, g := range l.Groups {
		if g.Name == name {
			return g, i
		}
	}
	return nil, -1
}

// Heading finds the heading p names; p must not be the root.
func (l *Layout) Heading(p Place) (*Group, error) {
	if p.IsRoot() {
		return nil, refuse("%s is not a heading", Ungrouped)
	}
	g, _ := l.group(p.Group)
	if g == nil {
		return nil, refuse("no group %q", p.Group)
	}
	return g, nil
}

// list is the run list p names.
func (l *Layout) list(p Place) (*[]string, error) {
	if p.IsRoot() {
		return &l.Root, nil
	}
	g, err := l.Heading(p)
	if err != nil {
		return nil, err
	}
	return &g.Runs, nil
}

// MaterializeUngrouped saves the Backlog's unlisted rows, in the order the
// Board shows them, as root bullets ahead of the saved ones, so a move
// within Ungrouped has positions to land between.
func (l *Layout) MaterializeUngrouped(unlisted []string) {
	var add []string
	for _, k := range unlisted {
		if !l.Has(k) && !slices.Contains(add, k) {
			add = append(add, k)
		}
	}
	l.Root = append(add, l.Root...)
}

// MoveRun gives key a position in the list p names: before the key
// before, or at the list's end when before is empty. A position elsewhere
// is released; hidden siblings keep their relative order.
func (l *Layout) MoveRun(key string, p Place, before string) error {
	if before == key {
		return refuse("%s cannot go before itself", key)
	}
	if _, err := l.list(p); err != nil {
		return err
	}
	l.Remove(key)
	list, _ := l.list(p)
	if before == "" {
		*list = append(*list, key)
		return nil
	}
	i := slices.Index(*list, before)
	if i < 0 {
		return refuse("%s is not in %s", before, p)
	}
	*list = slices.Insert(*list, i, key)
	return nil
}

// CheckName refuses a heading name that is blank, multiline, not UTF-8 or
// would not survive the file's grammar.
func CheckName(name string) error {
	switch {
	case strings.TrimSpace(name) == "":
		return refuse("a heading needs a name")
	case name != strings.TrimSpace(name):
		return refuse("heading %q has leading or trailing space", name)
	case strings.ContainsAny(name, "\r\n"):
		return refuse("a heading is one line")
	case !utf8.ValidString(name):
		return refuse("heading is not valid UTF-8")
	}
	return nil
}

// CheckNote refuses a note that is multiline or not UTF-8. An empty note
// is no note.
func CheckNote(note string) error {
	switch {
	case note != strings.TrimSpace(note):
		return refuse("note has leading or trailing space")
	case strings.ContainsAny(note, "\r\n"):
		return refuse("a note is one line")
	case !utf8.ValidString(note):
		return refuse("note is not valid UTF-8")
	}
	return nil
}

func (l *Layout) checkGroupName(name string, except *Group) error {
	if err := CheckName(name); err != nil {
		return err
	}
	if name == Ungrouped {
		return refuse("%s is the implicit list of runs under no heading; pick another name", Ungrouped)
	}
	if g, _ := l.group(name); g != nil && g != except {
		return refuse("a group named %q already exists", name)
	}
	return nil
}

// AddGroup appends an empty top-level group.
func (l *Layout) AddGroup(name, note string) error {
	if err := l.checkGroupName(name, nil); err != nil {
		return err
	}
	if err := CheckNote(note); err != nil {
		return err
	}
	l.Groups = append(l.Groups, &Group{Name: name, Note: note})
	return nil
}

// EditHeading renames the heading p names and sets its note; an empty
// note removes it.
func (l *Layout) EditHeading(p Place, name, note string) error {
	h, err := l.Heading(p)
	if err != nil {
		return err
	}
	if err := l.checkGroupName(name, h); err != nil {
		return err
	}
	if err := CheckNote(note); err != nil {
		return err
	}
	h.Name, h.Note = name, note
	return nil
}

// RemoveHeading removes the group p names. Its runs go to the end of
// Ungrouped. A group with a note is removed only with dropNote, so the note
// is never lost by accident.
func (l *Layout) RemoveHeading(p Place, dropNote bool) error {
	h, err := l.Heading(p)
	if err != nil {
		return err
	}
	if h.Note != "" && !dropNote {
		return refuse("%q has a note; remove the group and its note together", p.String())
	}
	l.Root = append(l.Root, h.Runs...)
	l.Groups = slices.DeleteFunc(l.Groups, func(g *Group) bool { return g == h })
	return nil
}

// MoveHeading moves a group with its runs among the groups: before the
// group named before, or to the end.
func (l *Layout) MoveHeading(p Place, before string) error {
	h, err := l.Heading(p)
	if err != nil {
		return err
	}
	if before == p.Group {
		return refuse("%q cannot go before itself", before)
	}
	if before != "" {
		if g, _ := l.group(before); g == nil {
			return refuse("no group %q", before)
		}
	}
	l.Groups = slices.DeleteFunc(l.Groups, func(g *Group) bool { return g == h })
	if before == "" {
		l.Groups = append(l.Groups, h)
		return nil
	}
	_, j := l.group(before)
	l.Groups = slices.Insert(l.Groups, j, h)
	return nil
}

// View is the layout projected onto the rows the Backlog shows.
type View struct {
	// Unlisted are the shown rows with no saved position, newest first;
	// Root the shown saved root bullets. Together they are Ungrouped.
	Unlisted []string
	Root     []string
	Groups   []GroupView
}

// GroupView is one group as the Backlog shows it.
type GroupView struct {
	Name, Note string
	// Runs are the group's shown runs in order, the set dragging it onto
	// the docket admits; Count is how many.
	Runs  []string
	Count int
}

// Ungrouped is the implicit list in reading order.
func (v View) Ungrouped() []string { return slices.Concat(v.Unlisted, v.Root) }

// Order is the Backlog's reading order: Ungrouped, then each group.
func (v View) Order() []string {
	out := v.Ungrouped()
	for _, g := range v.Groups {
		out = append(out, g.Runs...)
	}
	return out
}

// Heading finds the shown group p names.
func (v View) Heading(p Place) (GroupView, bool) {
	for _, g := range v.Groups {
		if g.Name == p.Group {
			return g, true
		}
	}
	return GroupView{}, false
}

// Project walks l against shown, the Backlog's rows newest first. Every
// shown row appears exactly once: in its saved slot, or unlisted. A saved
// key the Backlog does not show is hidden and counts nowhere. A nil layout
// keeps the recency order.
func Project(l *Layout, shown []string) View {
	if l == nil {
		l = &Layout{}
	}
	in := make(map[string]bool, len(shown))
	for _, k := range shown {
		in[k] = true
	}
	keep := func(keys []string) []string {
		var out []string
		for _, k := range keys {
			if in[k] {
				out = append(out, k)
			}
		}
		return out
	}
	v := View{Root: keep(l.Root)}
	for _, g := range l.Groups {
		gv := GroupView{Name: g.Name, Note: g.Note, Runs: keep(g.Runs)}
		gv.Count = len(gv.Runs)
		v.Groups = append(v.Groups, gv)
	}
	saved := map[string]bool{}
	for _, k := range l.Keys() {
		saved[k] = true
	}
	for _, k := range shown {
		if !saved[k] {
			v.Unlisted = append(v.Unlisted, k)
		}
	}
	return v
}

// Markdown renders the view as the visible Backlog: Ungrouped bullets,
// then each heading with its note and shown runs.
func (v View) Markdown() string {
	l := &Layout{Root: v.Ungrouped()}
	for _, g := range v.Groups {
		l.Groups = append(l.Groups, &Group{Name: g.Name, Note: g.Note, Runs: g.Runs})
	}
	return string(l.Format())
}

// Doc is one read of backlog.md: its bytes and revision, and the layout or
// the error that kept it from parsing.
type Doc struct {
	Body   []byte
	Hash   string
	Layout *Layout
	Err    error
}

// Read parses the checkout's layout without a lock, for readers. A missing
// file is an empty layout; an unreadable or malformed one keeps its bytes
// and reports Err, and the Backlog falls back to recency order.
func Read(root string) Doc {
	body, err := os.ReadFile(filepath.Join(root, FileName))
	if errors.Is(err, os.ErrNotExist) {
		return Doc{Hash: Hash(nil), Layout: &Layout{}}
	}
	if err != nil {
		return Doc{Err: fmt.Errorf("backlog: %w", err)}
	}
	d := Doc{Body: body, Hash: Hash(body)}
	d.Layout, d.Err = Parse(body)
	return d
}

// ReadLocked is the committed layout for a writer holding the repository
// lock. Err is a parse error; the returned error is a read refusal (an
// unsettled or locally edited file).
func ReadLocked(root string) (Doc, error) {
	body, _, err := journal.Read(root, FileName)
	if err != nil {
		return Doc{}, err
	}
	d := Doc{Body: body, Hash: Hash(body)}
	d.Layout, d.Err = Parse(body)
	return d, nil
}

// Settle is a terminal flip's optional edit: the committed layout without
// key's position, and true, when key had one. A layout that cannot be read
// settled or does not parse is left alone (false): closing work never waits
// on it, and placement hides the terminal run either way. The caller holds
// the repository lock.
func Settle(root, key string) ([]byte, bool) {
	d, err := ReadLocked(root)
	if err != nil || d.Err != nil || !d.Layout.Has(key) {
		return nil, false
	}
	next := d.Layout.Clone()
	next.Remove(key)
	out, err := next.Checked()
	if err != nil {
		return nil, false
	}
	return out, true
}
