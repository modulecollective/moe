package backlog

import (
	"slices"
	"strings"
	"testing"

	"github.com/modulecollective/moe/internal/refusal"
)

const sample = `- moe/shortcuts

# Release prep
> Small fixes from the phone walkthrough.

- moe/release-notes

## Search
- moe/search-by-title
- web/mobile-search

# Later
`

func mustParse(t *testing.T, body string) *Layout {
	t.Helper()
	l, err := Parse([]byte(body))
	if err != nil {
		t.Fatal(err)
	}
	return l
}

func TestParseAndCanonicalRoundTrip(t *testing.T) {
	l := mustParse(t, sample)
	if !slices.Equal(l.Root, []string{"moe/shortcuts"}) || len(l.Groups) != 2 {
		t.Fatalf("layout %+v", l)
	}
	rp := l.Groups[0]
	if rp.Name != "Release prep" || rp.Note != "Small fixes from the phone walkthrough." || !slices.Equal(rp.Runs, []string{"moe/release-notes"}) {
		t.Fatalf("group %+v", rp)
	}
	if len(rp.Subgroups) != 1 || rp.Subgroups[0].Name != "Search" || !slices.Equal(rp.Subgroups[0].Runs, []string{"moe/search-by-title", "web/mobile-search"}) {
		t.Fatalf("subgroup %+v", rp.Subgroups)
	}
	if got := string(l.Format()); got != sample {
		t.Fatalf("canonical form:\n%s\nwant:\n%s", got, sample)
	}
	if !slices.Equal(l.Keys(), []string{"moe/shortcuts", "moe/release-notes", "moe/search-by-title", "web/mobile-search"}) {
		t.Fatalf("keys %v", l.Keys())
	}
	// CRLF and blank lines read; the canonical write is LF.
	crlf := mustParse(t, strings.ReplaceAll(sample, "\n", "\r\n"))
	if string(crlf.Format()) != sample {
		t.Fatalf("CRLF did not canonicalize: %q", crlf.Format())
	}
}

func TestParseRefusalsNameTheLine(t *testing.T) {
	for _, tc := range []struct{ body, want string }{
		{"- moe/a\n# G\n- moe/a\n", "backlog line 3 (moe/a): duplicate of line 1"},
		{"### Deep\n", "backlog line 1 (### Deep): only # groups and ## subgroups"},
		{"## Orphan\n", "backlog line 1 (## Orphan): a ## subgroup needs a # group above it"},
		{"# \n", "backlog line 1 (#): heading has no name"},
		{"# G\n# G\n", "backlog line 2 (# G): duplicate of the group on line 1"},
		{"# G\n## S\n## S\n", "backlog line 3 (## S): duplicate of the subgroup on line 2"},
		{"# Ungrouped\n", "Ungrouped is the implicit list"},
		{"# G\n> one\n> two\n", "backlog line 3 (> two): a > note is one line"},
		{"# G\n- moe/a\n> late\n", "backlog line 3 (> late): a > note is one line"},
		{"> loose\n", "backlog line 1 (> loose): a > note is one line"},
		{"  - moe/a\n", "backlog line 1 (- moe/a): is indented"},
		{"moe/a\n", "is a bare reference"},
		{"Some words\n", "is not a - <project>/<slug> bullet"},
		{"- moe/a later\n", `unexpected "later"`},
		{"#G\n", "a heading needs a space"},
	} {
		_, err := Parse([]byte(tc.body))
		if err == nil || !strings.Contains(err.Error(), tc.want) || !refusal.Is(err) {
			t.Errorf("Parse(%q) = %v, want refusal containing %q", tc.body, err, tc.want)
		}
	}
	// A subgroup of the same name under another group is fine; so is an
	// empty layout and a heading whose note is its only line.
	for _, ok := range []string{"", "\n\n", "# A\n## S\n# B\n## S\n", "# A\n> note\n"} {
		if _, err := Parse([]byte(ok)); err != nil {
			t.Errorf("Parse(%q) = %v", ok, err)
		}
	}
}

// A note is plain text: a run reference or HTML in it is text, never a run
// and never markup, and it travels with its heading.
func TestNoteIsLiteralAndTravelsWithItsHeading(t *testing.T) {
	l := mustParse(t, "# A\n> see - web/mobile-search and <b>this</b>\n- moe/a\n# B\n")
	if len(l.Keys()) != 1 || l.Groups[0].Note != "see - web/mobile-search and <b>this</b>" {
		t.Fatalf("note parsed as %+v keys %v", l.Groups[0], l.Keys())
	}
	if err := l.MoveHeading(Place{Group: "A"}, "", ""); err != nil {
		t.Fatal(err)
	}
	if err := l.EditHeading(Place{Group: "A"}, "A2", l.Groups[1].Note); err != nil {
		t.Fatal(err)
	}
	out, err := l.Checked()
	if err != nil {
		t.Fatal(err)
	}
	want := "# B\n\n# A2\n> see - web/mobile-search and <b>this</b>\n\n- moe/a\n"
	if string(out) != want || strings.Count(string(out), "\n>") != 1 {
		t.Fatalf("got %q want %q", out, want)
	}
	// Clearing the note removes the marker.
	if err := l.EditHeading(Place{Group: "A2"}, "A2", ""); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(l.Format()), ">") {
		t.Fatalf("cleared note left a marker: %q", l.Format())
	}
	for _, bad := range []string{"two\nlines", " padded"} {
		if err := l.EditHeading(Place{Group: "A2"}, "A2", bad); err == nil {
			t.Errorf("note %q accepted", bad)
		}
	}
	for _, bad := range []string{"", "Ungrouped", "B", "two\nlines"} {
		if err := l.EditHeading(Place{Group: "A2"}, bad, ""); err == nil {
			t.Errorf("name %q accepted", bad)
		}
	}
}

func TestRemoveHeadingLiftsRunsAndPromotesSubgroups(t *testing.T) {
	l := mustParse(t, sample)
	if err := l.RemoveHeading(Place{Group: "Release prep"}, false); err == nil || !strings.Contains(err.Error(), "has a note") {
		t.Fatalf("removed a noted heading without consent: %v", err)
	}
	if err := l.RemoveHeading(Place{Group: "Release prep"}, true); err != nil {
		t.Fatal(err)
	}
	want := "- moe/shortcuts\n- moe/release-notes\n\n# Search\n- moe/search-by-title\n- web/mobile-search\n\n# Later\n"
	if got := string(l.Format()); got != want {
		t.Fatalf("got:\n%s\nwant:\n%s", got, want)
	}
	// A subgroup lifts its runs to the end of its parent's direct list.
	l = mustParse(t, "# A\n- moe/a\n## S\n> sub note\n- moe/s\n## T\n- moe/t\n")
	if err := l.RemoveHeading(Place{Group: "A", Subgroup: "S"}, true); err != nil {
		t.Fatal(err)
	}
	if got := string(l.Format()); got != "# A\n- moe/a\n- moe/s\n\n## T\n- moe/t\n" {
		t.Fatalf("got %q", got)
	}
	// Promotion keeps a subgroup's note, and a name clash asks for a rename.
	l = mustParse(t, "# A\n## S\n> kept\n- moe/s\n# S\n")
	if err := l.RemoveHeading(Place{Group: "A"}, false); err == nil || !strings.Contains(err.Error(), "rename it first") {
		t.Fatalf("promotion clash: %v", err)
	}
	if err := l.EditHeading(Place{Group: "A", Subgroup: "S"}, "S2", "kept"); err != nil {
		t.Fatal(err)
	}
	if err := l.RemoveHeading(Place{Group: "A"}, false); err != nil {
		t.Fatal(err)
	}
	if got := string(l.Format()); got != "# S2\n> kept\n\n- moe/s\n\n# S\n" {
		t.Fatalf("got %q", got)
	}
}

func TestMovesKeepHiddenSiblingsAndRefuseNonsense(t *testing.T) {
	l := mustParse(t, sample)
	// web/hidden is a saved slot the Backlog does not show now.
	l.Groups[0].Runs = append(l.Groups[0].Runs, "web/hidden")
	if err := l.MoveRun("moe/shortcuts", Place{Group: "Release prep"}, "moe/release-notes"); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(l.Groups[0].Runs, []string{"moe/shortcuts", "moe/release-notes", "web/hidden"}) || len(l.Root) != 0 {
		t.Fatalf("after move %+v root %v", l.Groups[0].Runs, l.Root)
	}
	if err := l.MoveRun("moe/new", Place{Group: "Later"}, ""); err != nil || !slices.Equal(l.Groups[1].Runs, []string{"moe/new"}) {
		t.Fatalf("append to an empty group: %v %+v", err, l.Groups[1])
	}
	if err := l.MoveRun("moe/new", Place{}, "moe/nowhere"); err == nil {
		t.Fatal("moved before a run not in the list")
	}
	if err := l.MoveRun("moe/new", Place{Group: "Nope"}, ""); err == nil {
		t.Fatal("moved into a missing group")
	}
	if err := l.MoveHeading(Place{Group: "Release prep", Subgroup: "Search"}, "Later", ""); err != nil {
		t.Fatal(err)
	}
	if len(l.Groups[0].Subgroups) != 0 || l.Groups[1].Subgroups[0].Name != "Search" {
		t.Fatalf("subgroup did not reparent: %+v", l.Groups)
	}
	if err := l.MoveHeading(Place{Group: "Later"}, "", "Release prep"); err != nil || l.Groups[0].Name != "Later" {
		t.Fatalf("group reorder: %v %+v", err, l.Groups)
	}
	if err := l.AddSubgroup("Later", "Search", ""); err == nil {
		t.Fatal("duplicate subgroup name accepted")
	}
	if err := l.AddGroup("Release prep", ""); err == nil {
		t.Fatal("duplicate group name accepted")
	}
}

// Projection shows each shown row exactly once: unlisted newest first,
// then saved root bullets, then groups; hidden slots count nowhere.
func TestProjectPlacesEveryShownRowOnce(t *testing.T) {
	l := mustParse(t, sample)
	shown := []string{"moe/new-capture", "web/mobile-search", "moe/shortcuts", "moe/release-notes"}
	v := Project(l, shown)
	if !slices.Equal(v.Unlisted, []string{"moe/new-capture"}) || !slices.Equal(v.Root, []string{"moe/shortcuts"}) {
		t.Fatalf("ungrouped %v %v", v.Unlisted, v.Root)
	}
	rp, ok := v.Heading(Place{Group: "Release prep"})
	if !ok || rp.Count != 2 || !slices.Equal(rp.Keys(), []string{"moe/release-notes", "web/mobile-search"}) {
		t.Fatalf("Release prep %+v", rp)
	}
	search, _ := v.Heading(Place{Group: "Release prep", Subgroup: "Search"})
	if search.Count != 1 || !slices.Equal(search.Keys(), []string{"web/mobile-search"}) {
		t.Fatalf("Search %+v", search)
	}
	later, ok := v.Heading(Place{Group: "Later"})
	if !ok || later.Count != 0 {
		t.Fatalf("an empty heading stays: %+v %v", later, ok)
	}
	if !slices.Equal(v.Order(), []string{"moe/new-capture", "moe/shortcuts", "moe/release-notes", "web/mobile-search"}) {
		t.Fatalf("order %v", v.Order())
	}
	// No layout keeps the recency order.
	if !slices.Equal(Project(nil, shown).Order(), shown) {
		t.Fatal("nil layout reordered")
	}
	// The visible Markdown leaves hidden keys out.
	if md := v.Markdown(); strings.Contains(md, "moe/search-by-title") || !strings.HasPrefix(md, "- moe/new-capture\n- moe/shortcuts\n\n# Release prep\n") {
		t.Fatalf("visible markdown:\n%s", md)
	}
}

// Materializing Ungrouped saves the unlisted rows in their shown order so a
// move can land between them; new captures still lead afterwards.
func TestMaterializeUngrouped(t *testing.T) {
	l := mustParse(t, "- moe/saved\n")
	l.MaterializeUngrouped([]string{"moe/b", "moe/a"})
	if err := l.MoveRun("moe/saved", Place{}, "moe/a"); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(l.Root, []string{"moe/b", "moe/saved", "moe/a"}) {
		t.Fatalf("root %v", l.Root)
	}
	v := Project(l, []string{"moe/c", "moe/a", "moe/b", "moe/saved"})
	if !slices.Equal(v.Ungrouped(), []string{"moe/c", "moe/b", "moe/saved", "moe/a"}) {
		t.Fatalf("ungrouped %v", v.Ungrouped())
	}
	if Digest([]string{"a/b", "c/d"}) == Digest([]string{"c/d", "a/b"}) {
		t.Fatal("digest ignores order")
	}
}
