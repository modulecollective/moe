package md

import (
	"strings"
	"testing"
)

// HeadingIDs gives each heading GitHub's slug, prefixed, and the first
// repeat of a slug a numeric suffix that skips any taken form.
func TestHeadingIDsSlugs(t *testing.T) {
	for _, tc := range []struct {
		name string
		src  string
		want []string
	}{
		{"words", "### Brew timing", []string{`<h3 id="user-content-brew-timing">Brew timing</h3>`}},
		{"punctuation dropped, hyphens kept", "## A & B", []string{`<h2 id="user-content-a--b">A &amp; B</h2>`}},
		{"markup dropped, code kept", "## The `moe serve` **flag**", []string{`<h2 id="user-content-the-moe-serve-flag">`}},
		{"link text kept", "## See [the walk](#the-walk)", []string{`<h2 id="user-content-see-the-walk">`}},
		{"repeat", "## Notes\n\n## Notes", []string{`id="user-content-notes">`, `id="user-content-notes-1">`}},
		{"suffix form taken", "## Notes\n\n## Notes-1\n\n## Notes", []string{
			`<h2 id="user-content-notes">Notes</h2>`,
			`<h2 id="user-content-notes-1">Notes-1</h2>`,
			`<h2 id="user-content-notes-2">Notes</h2>`,
		}},
		{"non-ASCII letters stay", "## Café Ünïcode 2", []string{`<h2 id="user-content-café-ünïcode-2">`}},
		{"underscore stays", "## snake_case name", []string{`id="user-content-snake_case-name"`}},
		{"closing hashes are not text", "## Title ##", []string{`<h2 id="user-content-title">Title</h2>`}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			out := RenderWith(tc.src, Options{HeadingIDs: true})
			last := -1
			for _, want := range tc.want {
				at := strings.Index(out, want)
				if at < 0 {
					t.Fatalf("missing %q\n%s", want, out)
				}
				if at <= last {
					t.Fatalf("%q out of order\n%s", want, out)
				}
				last = at
			}
		})
	}
}

// A heading with nothing left of its text gets no id, and does not use up
// a slug.
func TestHeadingIDsEmptySlug(t *testing.T) {
	out := RenderWith("## ???\n\n## !!", Options{HeadingIDs: true})
	if strings.Contains(out, "id=") {
		t.Fatalf("punctuation-only heading got an id:\n%s", out)
	}
	if want := "<h2>???</h2>\n<h2>!!</h2>\n"; out != want {
		t.Fatalf("got %q, want %q", out, want)
	}
}

// An in-page link is written to the prefixed, lowercased id; other links
// are untouched, and a bare "#" stays "#".
func TestHeadingIDsLinks(t *testing.T) {
	out := RenderWith("[x](#Brew-Timing) [y](https://e.com/a#b) [z](#) [w](topic.md#sec)", Options{HeadingIDs: true})
	for _, want := range []string{
		`<a href="#user-content-brew-timing">x</a>`,
		`<a href="https://e.com/a#b"` + ExternalAttrs + `>y</a>`,
		`<a href="#">z</a>`,
		`<a href="topic.md#sec">w</a>`,
	} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q\n%s", want, out)
		}
	}
	// The link and the heading meet.
	page := RenderWith("[Decision](#decision)\n\n## Decision", Options{HeadingIDs: true})
	if !strings.Contains(page, `href="#user-content-decision"`) || !strings.Contains(page, `id="user-content-decision"`) {
		t.Fatalf("link and heading do not meet:\n%s", page)
	}
}

// Without HeadingIDs nothing changes: headings carry no id and in-page
// links keep their target, byte for byte what the renderer wrote before.
func TestHeadingIDsOffUnchanged(t *testing.T) {
	src := "# Title\n\n## A & B\n\nSee [x](#Brew-Timing) and [y](#a--b).\n\n### Brew timing\n"
	want := "<h1>Title</h1>\n<h2>A &amp; B</h2>\n<p>See <a href=\"#Brew-Timing\">x</a> and <a href=\"#a--b\">y</a>.</p>\n<h3>Brew timing</h3>\n"
	if out := RenderWith(src, Options{}); out != want {
		t.Fatalf("got  %q\nwant %q", out, want)
	}
	if out := RenderWith(src, Options{}); out != want {
		t.Fatalf("Render got %q", out)
	}
	// Anchored alone adds only data-lines.
	if out := RenderWith(src, Options{Anchored: true}); strings.Contains(out, " id=") || !strings.Contains(out, `href="#Brew-Timing"`) {
		t.Fatalf("Anchored alone changed ids or links:\n%s", out)
	}
}

// Anchored and HeadingIDs together put both attributes on a heading.
func TestHeadingIDsWithAnchors(t *testing.T) {
	out := RenderWith("intro\n\n## Decision\n", Options{Anchored: true, HeadingIDs: true})
	if want := `<h2 data-lines="3-3" id="user-content-decision">Decision</h2>`; !strings.Contains(out, want) {
		t.Fatalf("missing %q\n%s", want, out)
	}
}

// slugger numbers repeats per document: a fresh one starts over.
func TestSluggerPerDocument(t *testing.T) {
	var a slugger
	if got := []string{a.Slug("Notes"), a.Slug("Notes"), a.Slug("")}; got[0] != "notes" || got[1] != "notes-1" || got[2] != "" {
		t.Fatalf("got %q", got)
	}
	var b slugger
	if got := b.Slug("Notes"); got != "notes" {
		t.Fatalf("fresh slugger: got %q", got)
	}
}
