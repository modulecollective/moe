package moe

import (
	"html"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
)

// The source walkthrough deck (docs/walkthrough.html) names packages and
// files by path. These checks hold those paths to the tree, keep the file
// self-contained, and pin its shape, so a rename fails here instead of
// leaving the deck pointing at code that is gone.

const walkthroughPath = "docs/walkthrough.html"

func readWalkthrough(t *testing.T) string {
	t.Helper()
	b, err := os.ReadFile(walkthroughPath)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func TestWalkthroughPathsExist(t *testing.T) {
	for _, p := range walkthroughPathProblems(readWalkthrough(t), ".") {
		t.Error(p)
	}
}

func TestWalkthroughSelfContained(t *testing.T) {
	for _, p := range walkthroughRemoteProblems(readWalkthrough(t)) {
		t.Error(p)
	}
}

func TestWalkthroughShape(t *testing.T) {
	doc := readWalkthrough(t)
	slides := walkthroughSlides(doc)
	if n := len(slides); n < 22 || n > 26 {
		t.Errorf("deck has %d slides, want 22 to 26", n)
	}
	for i, s := range slides {
		if n := len(h2Re.FindAllString(s, -1)); n != 1 {
			t.Errorf("slide %d has %d <h2>, want exactly 1", i+1, n)
		}
	}
	sum := 0
	for _, m := range minutesRe.FindAllStringSubmatch(doc, -1) {
		n, err := strconv.Atoi(m[1])
		if err != nil {
			t.Fatalf("data-minutes %q: %v", m[1], err)
		}
		sum += n
	}
	if sum != 30 {
		t.Errorf("agenda data-minutes sum to %d, want 30", sum)
	}
}

// TestWalkthroughCheckersReport is the negative control: each checker must
// report the defect it exists for, so a passing deck means something.
func TestWalkthroughCheckersReport(t *testing.T) {
	bad := `<p><code>internal/nosuchpackage/x.go</code> <code>nosuch.go</code>
<code>workflows/&lt;wf&gt;/x.md</code> <code>internal/nosuchdir/&lt;p&gt;/x</code>
<a href="../internal/nosuch.go#frag">x</a> <a href="#3">ok</a>
<text x="1" class="d-pkg">nosuchpkg</text> <text class="d-path">cmd/nosuch</text></p>`
	got := walkthroughPathProblems(bad, ".")
	for _, want := range []string{"internal/nosuchpackage/x.go", "nosuch.go", "internal/nosuchdir/", "internal/nosuch.go", "internal/nosuchpkg", "cmd/nosuch"} {
		if !containsProblem(got, want) {
			t.Errorf("path checker missed %q; reported %q", want, got)
		}
	}
	if containsProblem(got, "workflows/") {
		t.Errorf("path checker flagged a pattern under an existing directory: %q", got)
	}
	if len(got) != 6 {
		t.Errorf("path checker reported %d problems, want 6: %q", len(got), got)
	}

	remote := `<script src="https://cdn.example/reveal.js"></script>
<link rel="stylesheet" href="deck.css"><img src="data:image/png;base64,AA">
<style>@import "x.css"; .a { background: url(https://example.com/a.png) }</style>
<video src="http://example.com/v.mp4"></video>`
	got = walkthroughRemoteProblems(remote)
	for _, want := range []string{"<script src", "<link", "<img", "@import", "url(https://example.com/a.png)", "http://example.com/v.mp4"} {
		if !containsProblem(got, want) {
			t.Errorf("remote checker missed %q; reported %q", want, got)
		}
	}
	ok := `<link rel="icon" href="data:,"><a href="https://example.com/">x</a>
<style>.e { marker-end: url(#arrow) } .f { background: url(data:image/gif;base64,AA) }</style>
<script>var x = 1;</script>`
	if got := walkthroughRemoteProblems(ok); len(got) != 0 {
		t.Errorf("remote checker flagged self-contained markup: %q", got)
	}

	if n := len(walkthroughSlides(`<section class="slide title"><h2>a</h2></section><section class="slide"><h2>b</h2></section><section class="other"></section>`)); n != 2 {
		t.Errorf("slide splitter found %d slides, want 2", n)
	}
}

func containsProblem(problems []string, want string) bool {
	for _, p := range problems {
		if strings.Contains(p, want) {
			return true
		}
	}
	return false
}

var (
	codeRe     = regexp.MustCompile(`<code>([^<]*)</code>`)
	hrefRe     = regexp.MustCompile(`\shref="([^"]*)"`)
	svgTextRe  = regexp.MustCompile(`<text[^>]*\sclass="(d-pkg|d-path)"[^>]*>([^<]*)</text>`)
	slideRe    = regexp.MustCompile(`<section\s+class="slide(?:\s[^"]*)?"`)
	h2Re       = regexp.MustCompile(`<h2[\s>]`)
	minutesRe  = regexp.MustCompile(`data-minutes="([^"]*)"`)
	scriptRe   = regexp.MustCompile(`(?i)<script\b[^>]*\ssrc\s*=`)
	linkRe     = regexp.MustCompile(`(?i)<link\b[^>]*>`)
	embedRe    = regexp.MustCompile(`(?i)<(img|iframe|embed|object)\b`)
	importRe   = regexp.MustCompile(`(?i)@import`)
	cssURLRe   = regexp.MustCompile(`(?i)url\(\s*['"]?([^'")\s]*)`)
	srcHTTPRe  = regexp.MustCompile(`(?i)\ssrc\s*=\s*["']?(https?:[^"'\s>]*)`)
	repoPrefix = []string{"cmd/", "internal/", "workflows/", "skills/", "docs/"}
	rootFiles  = map[string]bool{"Makefile": true, "go.mod": true, "go.sum": true, "AGENTS.md": true, "README.md": true, "LICENSE": true}
	bareGoRe   = regexp.MustCompile(`^[A-Za-z0-9_]+\.go$`)
)

// walkthroughSlides returns each slide's markup, from its opening tag to
// the next slide's.
func walkthroughSlides(doc string) []string {
	locs := slideRe.FindAllStringIndex(doc, -1)
	out := make([]string, len(locs))
	for i, l := range locs {
		end := len(doc)
		if i+1 < len(locs) {
			end = locs[i+1][0]
		}
		out[i] = doc[l[0]:end]
	}
	return out
}

// walkthroughPathProblems reports every repo path the deck names that does
// not exist under root: a <code> whose whole text is a repo path (a known
// top-level directory prefix, a root file, or a bare Go file name, which
// is a root file), a relative href resolved from docs/, and the diagram
// labels classed d-pkg (a package under internal/) or d-path (a repo
// path). A path holding a placeholder such as <p> is checked up to its
// last literal directory.
func walkthroughPathProblems(doc, root string) []string {
	var problems []string
	check := func(where, rel string) {
		if i := strings.IndexAny(rel, "<{*"); i >= 0 {
			rel = rel[:strings.LastIndex(rel[:i], "/")+1]
			if rel == "" {
				return
			}
		}
		if _, err := os.Stat(filepath.Join(root, filepath.FromSlash(rel))); err != nil {
			problems = append(problems, where+" names "+rel+", which does not exist")
		}
	}
	for _, m := range codeRe.FindAllStringSubmatch(doc, -1) {
		text := strings.TrimSpace(html.UnescapeString(m[1]))
		if isRepoPath(text) {
			check("<code>", text)
		}
	}
	for _, m := range hrefRe.FindAllStringSubmatch(doc, -1) {
		href := html.UnescapeString(m[1])
		if strings.Contains(href, ":") || strings.HasPrefix(href, "#") || strings.HasPrefix(href, "/") {
			continue
		}
		if i := strings.IndexAny(href, "#?"); i >= 0 {
			href = href[:i]
		}
		check("href", path.Clean(path.Join("docs", href)))
	}
	for _, m := range svgTextRe.FindAllStringSubmatch(doc, -1) {
		text := strings.TrimSpace(html.UnescapeString(m[2]))
		if m[1] == "d-pkg" {
			check("diagram label", "internal/"+text)
		} else {
			check("diagram label", text)
		}
	}
	return problems
}

func isRepoPath(s string) bool {
	if strings.ContainsAny(s, " \t\n") {
		return false
	}
	for _, p := range repoPrefix {
		if strings.HasPrefix(s, p) {
			return true
		}
	}
	return rootFiles[s] || bareGoRe.MatchString(s)
}

// walkthroughRemoteProblems reports anything that would make the deck
// fetch a resource: a script or stylesheet by URL, an embedded media
// element, an @import, a CSS url() that is neither a data: URI nor a
// same-document #fragment, or an http(s) src. Absolute https anchors are
// links the reader follows, not fetches, and are allowed.
func walkthroughRemoteProblems(doc string) []string {
	var problems []string
	if m := scriptRe.FindString(doc); m != "" {
		problems = append(problems, "<script src: "+m)
	}
	for _, m := range linkRe.FindAllString(doc, -1) {
		h := hrefRe.FindStringSubmatch(m)
		if h == nil || !strings.HasPrefix(h[1], "data:") {
			problems = append(problems, "<link to a resource: "+m)
		}
	}
	for _, m := range embedRe.FindAllStringSubmatch(doc, -1) {
		problems = append(problems, "<"+strings.ToLower(m[1])+"> element")
	}
	if importRe.MatchString(doc) {
		problems = append(problems, "@import")
	}
	for _, m := range cssURLRe.FindAllStringSubmatch(doc, -1) {
		if !strings.HasPrefix(m[1], "data:") && !strings.HasPrefix(m[1], "#") {
			problems = append(problems, "url("+m[1]+")")
		}
	}
	for _, m := range srcHTTPRe.FindAllStringSubmatch(doc, -1) {
		problems = append(problems, "src "+m[1])
	}
	return problems
}
