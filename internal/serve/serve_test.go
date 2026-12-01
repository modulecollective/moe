package serve

import (
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"html/template"
	"io"
	"io/fs"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/modulecollective/moe/internal/chore"
	"github.com/modulecollective/moe/internal/dash"
	"github.com/modulecollective/moe/internal/git/gittest"
	"github.com/modulecollective/moe/internal/project"
	"github.com/modulecollective/moe/internal/run"
	"github.com/modulecollective/moe/internal/runopen"
	"github.com/modulecollective/moe/internal/runowner"
	"github.com/modulecollective/moe/internal/trailers/trailerstest"
)

func TestDashRouteRendersBuckets(t *testing.T) {
	now := time.Now().UTC()
	gather := func(string) ([]dash.Row, int, int, []int, error) {
		return []dash.Row{
			{Project: "p1", Run: "r1", Note: "sdlc:design", Bucket: dash.BucketActiveRuns, When: now.Add(-time.Hour)},
			{Project: "p2", Run: "r2", Note: "idea:capture", Bucket: dash.BucketBacklog, When: now.Add(-2 * time.Hour)},
			{Project: "p1", Run: "r0", Note: "sdlc:merged", Bucket: dash.BucketCompletedRuns, When: now.Add(-24 * time.Hour)},
		}, 3, 1, nil, nil
	}
	s := newTestServer(t, Options{
		Addr:       "127.0.0.1:0",
		Root:       t.TempDir(),
		GatherDash: gather,
	})

	rr := httptest.NewRecorder()
	s.Handler().ServeHTTP(rr, httptest.NewRequest("GET", "/", nil))

	if rr.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", rr.Code, rr.Body.String())
	}
	body := rr.Body.String()
	for _, want := range []string{
		"p1/r1", "p2/r2", "p1/r0",
		"active", "backlog", "completed",
		"3 projects registered",
		"sdlc:design", "idea:capture", "sdlc:merged",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("body missing %q\n%s", want, body)
		}
	}
}

// TestServePagesRenderSharedHead checks that each full page renders the
// shared head and masthead once. The embedded FS supplies the page count.
func TestServePagesRenderSharedHead(t *testing.T) {
	root := t.TempDir()
	// /usage reads the journal, so this fixture needs a real repo where
	// the others only need files on disk.
	gittest.InitAt(t, root)
	gittest.Commit(t, root, "seed")
	seedRun(t, root, "alpha", "fix-it", "sdlc")
	seedRun(t, root, "alpha", "my-idea", "idea")
	canvasPath := writeCanvas(t, root, "alpha", "fix-it", "design", "# design\n")
	writeFile(t, root, "projects/alpha/chores/readme-refresh/chore.json", `{"trigger":"README.md"}`)
	writeFile(t, root, "lore/widget-thing.md",
		"---\ntitle: Widgets jam on Tuesdays\napplies-when: a widget is involved\n---\n\n# Widgets\n\nbody.\n")
	now := time.Now().UTC()
	s := newTestServer(t, Options{
		Addr: "127.0.0.1:0",
		Root: root,
		GatherDash: func(string) ([]dash.Row, int, int, []int, error) {
			return []dash.Row{{Project: "alpha", Run: "fix-it", Bucket: dash.BucketActiveRuns, When: now}}, 1, 1, nil, nil
		},
		GatherChore: func(_, _ string) (chore.State, bool, error) {
			return dueChoreState(), true, nil
		},
		ResolveCanvas: func(_, _, _ string) (string, error) {
			return canvasPath, nil
		},
		RunStages: func(_, _ string) ([]string, error) {
			return []string{"design", "code", "test", "review", "push"}, nil
		},
	})

	paths := []string{
		"/agent",                              // stale POST readback
		"/serve/pause",                        // stale pause readback
		"/",                                   // dash
		"/chat",                               // shared conversation
		"/idea/new",                           // new_idea
		"/run/alpha/fix-it",                   // run
		"/run/alpha/fix-it/canvas/design",     // canvas
		"/run/alpha/my-idea/edit",             // edit_idea
		"/run/alpha/fix-it/transcript/design", // transcript (empty state)
		"/chore/alpha/readme-refresh",         // chore
		"/chore/alpha/readme-refresh/edit",    // chore_form
		"/serve",                              // serve
		"/lore",                               // lore_index
		"/lore/widget-thing",                  // doc
		"/projects",                           // projects_index
		"/projects/alpha",                     // project_hub
		"/projects/alpha/knowledge",           // knowledge_index
		"/input",                              // input queue (empty state)
		"/usage",                              // usage report (empty state)
	}

	// One route per full-page template, no exceptions: a template carrying
	// a doctype is a page, whether or not it remembered the head partial.
	// Counting pages here — rather than head references — is what makes a
	// page that forgot the partial entirely fail this sweep instead of
	// slipping past it.
	pages := 0
	files, err := fs.Glob(assets, "templates/*.html")
	if err != nil {
		t.Fatalf("glob templates: %v", err)
	}
	for _, name := range files {
		b, err := fs.ReadFile(assets, name)
		if err != nil {
			t.Fatalf("read %s: %v", name, err)
		}
		if strings.Contains(strings.ToLower(string(b)), "<!doctype") {
			pages++
		}
	}
	if pages != len(paths) {
		t.Fatalf("%d full-page templates but %d swept routes: every page template needs exactly one route in this list", pages, len(paths))
	}

	for _, path := range paths {
		t.Run(path, func(t *testing.T) {
			rr := httptest.NewRecorder()
			req := httptest.NewRequest("GET", path, nil)
			want := http.StatusOK
			if path == "/agent" {
				req = httptest.NewRequest("POST", path, strings.NewReader("agent=codex&revision=1"))
				req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
				want = http.StatusConflict
			}
			if path == "/serve/pause" {
				req = httptest.NewRequest("POST", path, strings.NewReader("revision=1"))
				req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
				want = http.StatusConflict
			}
			s.Handler().ServeHTTP(rr, req)
			if rr.Code != want {
				t.Fatalf("want %d, got %d body=%s", want, rr.Code, rr.Body.String())
			}
			assertSharedHead(t, rr.Body.String())
		})
	}
}

func assertSharedHead(t *testing.T, body string) {
	t.Helper()
	button := `<button id="theme-toggle" class="theme-toggle" type="button"><span class="theme-label-dark">dark mode</span><span class="theme-label-light">light mode</span></button>`
	wordmark := `<a href="/" class="banner-bar">▓▒░ MINISTRY OF EVERYTHING ░▒▓</a>`
	for _, fragment := range []string{
		`<meta charset="utf-8">`,
		`<meta name="viewport" content="width=device-width,initial-scale=1">`,
		`<link rel="icon" type="image/svg+xml" href="/static/favicon.svg">`,
		`<link rel="stylesheet" href="/static/style.css">`,
		`<script defer src="/static/header.js"></script>`,
		`localStorage.getItem('moe-theme')`,
		`<title>`,
		`<header class="page-header">`,
		wordmark,
		`<span data-clock>`,
		`<details class="menu">`,
		button,
	} {
		if got := strings.Count(body, fragment); got != 1 {
			t.Fatalf("want exactly one %q, got %d\n%s", fragment, got, body)
		}
	}
	header := pageHeader(t, body)
	banner, clock, hasClock := strings.Cut(header, `<span data-clock>`)
	menu := htmlSection(t, header, `<details class="menu">`, "</details>")
	if !hasClock || !strings.Contains(banner, wordmark) || !strings.Contains(clock, menu) || !strings.Contains(clock, "</span>") {
		t.Fatalf("expected wordmark, clock and menu in order: %s", header)
	}
	for _, want := range []string{button, "Default: stylesheet", `action="/agent"`, `name="revision" value="0"`, "Use Codex for 24h", "Use Claude for 24h", "Return to stylesheet"} {
		if !strings.Contains(menu, want) {
			t.Errorf("menu missing %q: %s", want, menu)
		}
	}
	if strings.Contains(menu, "<a ") || strings.Contains(header, "moe-nav-shortcut") {
		t.Errorf("header still carries the old navigation: %s", header)
	}
	ids := make(map[string]bool)
	for _, match := range regexp.MustCompile(`\sid="([^"]+)"`).FindAllStringSubmatch(body, -1) {
		if ids[match[1]] {
			t.Errorf("duplicate id %q", match[1])
		}
		ids[match[1]] = true
	}
}

func htmlSection(t *testing.T, body, open, close string) string {
	t.Helper()
	_, section, ok := strings.Cut(body, open)
	if !ok {
		t.Fatalf("missing %s in %s", open, body)
	}
	section, _, ok = strings.Cut(section, close)
	if !ok {
		t.Fatalf("unclosed %s in %s", open, body)
	}
	return section
}

func pageHeader(t *testing.T, body string) string {
	t.Helper()
	return htmlSection(t, body, `<header class="page-header">`, "</header>")
}

func TestBannerSubCarriesDashboardCrumb(t *testing.T) {
	root := gittest.InitSeeded(t)
	seedRun(t, root, "alpha", "fix-it", "sdlc")
	s := newTestServer(t, Options{
		Addr: "127.0.0.1:0",
		Root: root,
		GatherDash: func(string) ([]dash.Row, int, int, []int, error) {
			return nil, 0, 0, nil, nil
		},
		RunStages: func(_, _ string) ([]string, error) {
			return []string{"design", "code"}, nil
		},
	})

	for path, want := range map[string]string{
		"/":                    `dashboard → <a href="/chat">chat</a> · <a href="/projects">projects</a> · <a href="/lore">lore</a> · <a href="/usage">usage</a> · <a href="/serve">serve</a>`,
		"/chat":                `<a href="/">dashboard</a> → <span aria-current="page">chat</span>`,
		"/run/alpha/fix-it":    `<a href="/">dashboard</a> → <a href="/projects">projects</a> → <a href="/projects/alpha">alpha</a> → fix-it`,
		"/usage?project=alpha": `<a href="/">dashboard</a> → <a href="/projects">projects</a> → <a href="/projects/alpha">alpha</a> → usage`,
		"/input?project=alpha": `<a href="/">dashboard</a> → <a href="/projects/alpha">alpha</a> → input`,
	} {
		header := pageHeader(t, getBody(t, s, path))
		if got := htmlSection(t, header, `<div class="banner-sub">`, "</div>"); got != want {
			t.Errorf("%s breadcrumb = %q, want %q", path, got, want)
		}
	}
}

func TestDashRouteWithoutGatherReturns500(t *testing.T) {
	s := newTestServer(t, Options{
		Addr: "127.0.0.1:0",
		Root: t.TempDir(),
	})
	rr := httptest.NewRecorder()
	s.Handler().ServeHTTP(rr, httptest.NewRequest("GET", "/", nil))
	if rr.Code != http.StatusInternalServerError {
		t.Fatalf("want 500, got %d body=%s", rr.Code, rr.Body.String())
	}
}

// completedRows builds n top-level completed rows, newest first.
func completedRows(now time.Time, n int) []dash.Row {
	rows := make([]dash.Row, 0, n)
	for i := range n {
		rows = append(rows, dash.Row{
			Project: "p",
			Run:     fmt.Sprintf("r%d", i),
			Bucket:  dash.BucketCompletedRuns,
			When:    now,
		})
	}
	return rows
}

// serverWithRows stands a test server over a fixed row snapshot, with a
// projects/p directory so the hub route resolves too.
func serverWithRows(t *testing.T, rows []dash.Row) *Server {
	t.Helper()
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, project.Dir("p")), 0o755); err != nil {
		t.Fatalf("mkdir project: %v", err)
	}
	return newTestServer(t, Options{
		Addr: "127.0.0.1:0",
		Root: root,
		GatherDash: func(string) ([]dash.Row, int, int, []int, error) {
			return rows, 1, 0, nil, nil
		},
	})
}

// getOK fetches url and returns the body, failing on any non-200.
func getOK(t *testing.T, s *Server, url string) string {
	t.Helper()
	rr := get(t, s, url)
	if rr.Code != http.StatusOK {
		t.Fatalf("GET %s = %d, body=%s", url, rr.Code, rr.Body.String())
	}
	return rr.Body.String()
}

// countRows counts rendered completed rows by their slug links. Every
// row in these fixtures is under project p, so the anchor prefix is a
// clean row marker.
func countRows(body string) int {
	return strings.Count(body, `class="slug" href="/run/p/`)
}

// TestDashCompletedPaging walks the whole show-more contract on the
// home dash: the default cap, the link it draws, what a click asks for
// next, and the point at which the link goes away.
func TestDashCompletedPaging(t *testing.T) {
	now := time.Now().UTC()
	total := dash.CompletedCap + dash.CompletedStep + 3
	s := serverWithRows(t, completedRows(now, total))

	// Default page: CompletedCap rows, header and link both saying
	// "N of M", link asking for one step more.
	body := getOK(t, s, "/")
	if n := countRows(body); n != dash.CompletedCap {
		t.Errorf("default row count = %d, want %d", n, dash.CompletedCap)
	}
	want := fmt.Sprintf("(%d of %d)", dash.CompletedCap, total)
	if strings.Count(body, want) != 2 { // section header + link label
		t.Errorf("default render missing header/link %q\n%s", want, body)
	}
	wantHref := fmt.Sprintf(`href="?completed=%d#completed"`, dash.CompletedCap+dash.CompletedStep)
	if !strings.Contains(body, wantHref) {
		t.Errorf("show-more link missing %s\n%s", wantHref, body)
	}

	// Following that link shows a step more and offers the next step.
	body = getOK(t, s, fmt.Sprintf("/?completed=%d", dash.CompletedCap+dash.CompletedStep))
	if n, want := countRows(body), dash.CompletedCap+dash.CompletedStep; n != want {
		t.Errorf("stepped row count = %d, want %d", n, want)
	}
	wantHref = fmt.Sprintf(`href="?completed=%d#completed"`, dash.CompletedCap+2*dash.CompletedStep)
	if !strings.Contains(body, wantHref) {
		t.Errorf("stepped link missing %s\n%s", wantHref, body)
	}

	// A cap at or past the total shows everything and drops the link.
	body = getOK(t, s, fmt.Sprintf("/?completed=%d", total))
	if n := countRows(body); n != total {
		t.Errorf("full row count = %d, want %d", n, total)
	}
	// The enhancement script still names the id; it's the anchor that
	// must be gone.
	if strings.Contains(body, `<a class="show-more"`) {
		t.Errorf("show-more link survived a full page\n%s", body)
	}
	if want := fmt.Sprintf("(%d)", total); !strings.Contains(body, want) {
		t.Errorf("full render header missing %q", want)
	}
}

// TestDashCompletedCapIgnoresJunk: a garbled or hostile ?completed=
// falls back to the default cap rather than erroring or emptying the
// section, and the retired ?all=1 no longer lifts anything.
func TestDashCompletedCapIgnoresJunk(t *testing.T) {
	now := time.Now().UTC()
	total := dash.CompletedCap + 5
	s := serverWithRows(t, completedRows(now, total))

	for _, url := range []string{"/?completed=", "/?completed=abc", "/?completed=0", "/?completed=-4", "/?all=1"} {
		if n := countRows(getOK(t, s, url)); n != dash.CompletedCap {
			t.Errorf("GET %s row count = %d, want the default %d", url, n, dash.CompletedCap)
		}
	}
}

// TestCompletedFragmentIsRowsOnly: ?fragment=1 returns the chunk the
// show-more JS swaps in — the rows and the metadata it rewrites the
// link from — with none of the page around them.
func TestCompletedFragmentIsRowsOnly(t *testing.T) {
	now := time.Now().UTC()
	total := dash.CompletedCap + 10
	s := serverWithRows(t, completedRows(now, total))

	for _, url := range []string{"/?completed=7&fragment=1", "/projects/p?completed=7&fragment=1"} {
		body := getOK(t, s, url)
		if strings.Contains(body, "<html") || strings.Contains(body, "dash-section") {
			t.Errorf("GET %s returned a full page, not a fragment\n%s", url, body)
		}
		if n := countRows(body); n != 7 {
			t.Errorf("GET %s row count = %d, want 7", url, n)
		}
		for _, want := range []string{
			fmt.Sprintf(`data-next="%d"`, 7+dash.CompletedStep),
			`data-shown="7"`,
			fmt.Sprintf(`data-total="%d"`, total),
			fmt.Sprintf(`data-count="(7 of %d)"`, total),
		} {
			if !strings.Contains(body, want) {
				t.Errorf("GET %s chunk missing %s\n%s", url, want, body)
			}
		}
	}

	// At the end of the list the chunk reports no next cap, which is how
	// the JS knows to retire the link.
	body := getOK(t, s, fmt.Sprintf("/?completed=%d&fragment=1", total))
	if !strings.Contains(body, `data-next="0"`) {
		t.Errorf("exhausted chunk missing data-next=\"0\"\n%s", body)
	}
}

// TestProjectHubCompletedIsCapped: the hub used to render every
// completed run in the project. It now caps and pages like the dash,
// through the same query param.
func TestProjectHubCompletedIsCapped(t *testing.T) {
	now := time.Now().UTC()
	total := dash.CompletedCap + 20
	s := serverWithRows(t, completedRows(now, total))

	body := getOK(t, s, "/projects/p")
	if n := countRows(body); n != dash.CompletedCap {
		t.Errorf("hub row count = %d, want %d", n, dash.CompletedCap)
	}
	wantHref := fmt.Sprintf(`href="?completed=%d#completed"`, dash.CompletedCap+dash.CompletedStep)
	if !strings.Contains(body, wantHref) {
		t.Errorf("hub show-more link missing %s\n%s", wantHref, body)
	}

	// The link is relative, so it resolves against /projects/p.
	if n := countRows(getOK(t, s, "/projects/p?completed=12")); n != 12 {
		t.Errorf("hub stepped row count = %d, want 12", n)
	}
}

// artTagRE matches the band spans serve wraps art glyphs in.
var artTagRE = regexp.MustCompile(`</?span[^>]*>`)

// artText strips a rendered art line back to the glyphs underneath, so a
// test can assert on the text without pinning where the bands split it.
func artText(s string) string { return html.UnescapeString(artTagRE.ReplaceAllString(s, "")) }

// joinArt flattens a rendered art block to one string.
func joinArt(lines []template.HTML) string {
	out := make([]string, len(lines))
	for i, l := range lines {
		out[i] = string(l)
	}
	return strings.Join(out, "\n")
}

// TestBannerArtCarriesBands: the histogram's bands reach the page as
// classes pointing at the --art-* custom properties — the whole heat
// ramp plus the plasma peak — and a live run adds exactly one star.
func TestBannerArtCarriesBands(t *testing.T) {
	now := time.Now().UTC()
	rows := []dash.Row{
		{Project: "p", Run: "r1", Bucket: dash.BucketActiveRuns, Stage: "code", RunningDoc: "code", When: now},
		{Project: "p", Run: "b1", Bucket: dash.BucketBacklog, When: now},
	}
	counts := make([]int, dash.HistDays)
	counts[0] = 9 // the peak: plasma cap
	counts[1] = 8 // reaches the top row short of a full cell: bright
	counts[dash.HistDays-1] = 4
	vm := newDashVM(now, rows, 1, 1, counts, dash.CompletedCap)

	art := joinArt(vm.Histogram)
	for _, class := range []string{"art-dim", "art-mid", "art-bright", "art-plasma"} {
		if !strings.Contains(art, `<span class="`+class+`">`) {
			t.Errorf("histogram missing %s span: %q", class, art)
		}
	}
	if n := strings.Count(art, `<span class="art-star">*</span>`); n != 1 {
		t.Errorf("live histogram has %d stars, want 1: %q", n, art)
	}
}

// TestArtHTMLEscapes: art glyphs are builder-owned, but they are written
// into the page as HTML now — so span text goes through the escaper and
// nothing in a line can open a tag.
func TestArtHTMLEscapes(t *testing.T) {
	got := string(artHTML([]dash.Span{
		{Text: "<b>&", Band: dash.BandBright},
		{Text: " ", Band: dash.BandNone},
		{Text: `"x"`, Band: dash.BandNone},
	}))
	const want = `<span class="art-bright">&lt;b&gt;&amp;</span> &#34;x&#34;`
	if got != want {
		t.Errorf("artHTML = %q, want %q", got, want)
	}
	if artText(got) != `<b>& "x"` {
		t.Errorf("artHTML text = %q, want the original glyphs", artText(got))
	}
}

// TestDashRendersLiveStar drives the dash route: a board with an open
// session gets exactly one star, an idle one none, and neither carries
// the retired factory markup or any animation script. The snapshot
// carries a year of counts. The server fallback charts the trailing HistDays.
func TestDashRendersLiveStar(t *testing.T) {
	now := time.Now().UTC()
	counts := make([]int, dash.HistMaxDays)
	counts[0] = 50 // outside the charted window: must not set the peak
	counts[dash.HistMaxDays-1] = 3
	for _, tc := range []struct {
		name  string
		doc   string
		stars int
	}{{"live", "build", 1}, {"idle", "", 0}} {
		t.Run(tc.name, func(t *testing.T) {
			gather := func(string) ([]dash.Row, int, int, []int, error) {
				return []dash.Row{{Project: "p", Run: "r1", Bucket: dash.BucketActiveRuns, RunningDoc: tc.doc, When: now}}, 1, 1, counts, nil
			}
			s := newTestServer(t, Options{Addr: "127.0.0.1:0", Root: t.TempDir(), GatherDash: gather})
			rr := httptest.NewRecorder()
			s.Handler().ServeHTTP(rr, httptest.NewRequest("GET", "/", nil))
			if rr.Code != http.StatusOK {
				t.Fatalf("status=%d body=%s", rr.Code, rr.Body.String())
			}
			body := rr.Body.String()
			if n := strings.Count(body, `class="art-star"`); n != tc.stars {
				t.Errorf("%d art-star spans, want %d", n, tc.stars)
			}
			for _, gone := range []string{"factory-art", "factory-frames", "banner-art-stack"} {
				if strings.Contains(body, gone) {
					t.Errorf("page still carries %s", gone)
				}
			}
			text := artText(body)
			for _, want := range []string{"activity · last 60 days", "peak 3 runs/day"} {
				if !strings.Contains(text, want) {
					t.Errorf("page missing %q", want)
				}
			}
		})
	}
}

// TestArtStarTwinkleServed pins the star's CSS: a still bright colour
// outside any media query, and the animation only inside the
// reduced-motion opt-in block. Scoped to rule blocks, not substrings of
// the whole sheet.
func TestArtStarTwinkleServed(t *testing.T) {
	s := newTestServer(t, Options{Addr: "127.0.0.1:0", Root: t.TempDir()})
	css := getOK(t, s, "/static/style.css")
	block := func(from, open string) string {
		t.Helper()
		start := strings.Index(from, open)
		if start < 0 {
			t.Fatalf("stylesheet missing %q", open)
		}
		start += len(open)
		end := strings.Index(from[start:], "}")
		if end < 0 {
			t.Fatalf("%q unterminated", open)
		}
		return from[start : start+end]
	}
	still := block(css, ".banner-art .art-star { ")
	if !strings.Contains(still, "color: var(--art-bright);") || strings.Contains(still, "animation") {
		t.Errorf("still star rule = %q", still)
	}
	media := css[strings.Index(css, "@media (prefers-reduced-motion: no-preference) {"):]
	if anim := block(media, ".banner-art .art-star { "); !strings.Contains(anim, "animation: art-star-twinkle") {
		t.Errorf("motion star rule = %q", anim)
	}
	if strings.Count(css, "animation: art-star-twinkle") != 1 {
		t.Error("the twinkle must be declared once, inside the motion opt-in")
	}
	frames := block(css, "@keyframes art-star-twinkle {\n  0%, 100% {")
	if !strings.Contains(frames, "text-shadow") {
		t.Errorf("keyframes carry no glow: %q", frames)
	}
}

// TestNewDashVMCarriesHistogram: the VM renders the activity counts to
// chart lines through dash.BuildActivityHistogram, and an all-zero
// window collapses to the single "(quiet)" line.
func TestNewDashVMCarriesHistogram(t *testing.T) {
	now := time.Now().UTC()
	counts := make([]int, dash.HistDays)
	counts[dash.HistDays-1] = 9

	vm := newDashVM(now, nil, 1, 1, counts, dash.CompletedCap)
	if len(vm.Histogram) != dash.HistRows+2 {
		t.Fatalf("histogram line count = %d, want %d", len(vm.Histogram), dash.HistRows+2)
	}
	if caption := artText(string(vm.Histogram[dash.HistRows+1])); !strings.Contains(caption, "peak 9 runs/day") {
		t.Errorf("histogram caption missing peak: %q", caption)
	}

	quiet := newDashVM(now, nil, 1, 1, make([]int, dash.HistDays), dash.CompletedCap)
	if len(quiet.Histogram) != 1 || !strings.Contains(artText(string(quiet.Histogram[0])), "(quiet)") {
		t.Errorf("cold histogram = %q, want single (quiet) line", quiet.Histogram)
	}
}

// TestDashRendersHistogram: the handler emits the histogram in its own
// banner-art <pre>, so the caption reaches the page above the run
// sections.
func TestDashRendersHistogram(t *testing.T) {
	now := time.Now().UTC()
	counts := make([]int, dash.HistDays)
	counts[0] = 4
	gather := func(string) ([]dash.Row, int, int, []int, error) {
		return []dash.Row{{Project: "p", Run: "r1", Bucket: dash.BucketActiveRuns, When: now}}, 1, 1, counts, nil
	}
	s := newTestServer(t, Options{Addr: "127.0.0.1:0", Root: t.TempDir(), GatherDash: gather})
	rr := httptest.NewRecorder()
	s.Handler().ServeHTTP(rr, httptest.NewRequest("GET", "/", nil))
	if rr.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", rr.Code, rr.Body.String())
	}
	if !strings.Contains(artText(rr.Body.String()), "activity · last 60 days") {
		t.Fatalf("dash body missing histogram caption\n%s", rr.Body.String())
	}
}

func TestDashRouteNotFoundForUnknownPath(t *testing.T) {
	s := newTestServer(t, Options{
		Addr: "127.0.0.1:0",
		Root: t.TempDir(),
	})
	rr := httptest.NewRecorder()
	s.Handler().ServeHTTP(rr, httptest.NewRequest("GET", "/nope", nil))
	if rr.Code != http.StatusNotFound {
		t.Fatalf("want 404, got %d", rr.Code)
	}
}

func TestResolveAddrEmptyOverrideDefaultsToLoopback(t *testing.T) {
	got := resolveAddr("", 4242)
	if got != "127.0.0.1:4242" {
		t.Errorf("got %s, want 127.0.0.1:4242", got)
	}
}

func TestResolveAddrOverrideWithoutPort(t *testing.T) {
	got := resolveAddr("127.0.0.1", 4242)
	if got != "127.0.0.1:4242" {
		t.Errorf("got %s, want 127.0.0.1:4242", got)
	}
}

func TestResolveAddrOverrideWithPort(t *testing.T) {
	got := resolveAddr("127.0.0.1:9999", 4242)
	if got != "127.0.0.1:9999" {
		t.Errorf("got %s, want 127.0.0.1:9999", got)
	}
}

func TestStaticAssetServed(t *testing.T) {
	s := newTestServer(t, Options{
		Addr: "127.0.0.1:0",
		Root: t.TempDir(),
	})
	rr := httptest.NewRecorder()
	s.Handler().ServeHTTP(rr, httptest.NewRequest("GET", "/static/style.css", nil))
	if rr.Code != http.StatusOK {
		t.Fatalf("want 200, got %d", rr.Code)
	}
	if !strings.Contains(rr.Body.String(), "font-family") {
		t.Errorf("style.css missing expected content:\n%s", rr.Body.String())
	}
}

// TestHeaderWrapRulesServed pins the shared layout rules in the embedded
// stylesheet. Browser probes cover geometry; this guards their delivery at
// every width. TestServeClusterRidesTheBoardHeaders guards the DOM order.
func TestHeaderWrapRulesServed(t *testing.T) {
	s := newTestServer(t, Options{
		Addr: "127.0.0.1:0",
		Root: t.TempDir(),
	})
	rr := httptest.NewRecorder()
	s.Handler().ServeHTTP(rr, httptest.NewRequest("GET", "/static/style.css", nil))
	if rr.Code != http.StatusOK {
		t.Fatalf("want 200, got %d", rr.Code)
	}
	css := rr.Body.String()
	// Scope declarations to their selector block so unrelated rules (or
	// border: 1px) cannot satisfy an assertion. Narrow main keeps status
	// below the banner/menu; only the wide-main breakpoint restores it.
	base, _, _ := strings.Cut(css, "@media")
	block := func(scope, selector string) string {
		_, rest, found := strings.Cut(scope, selector)
		if !found {
			t.Fatalf("stylesheet scope lost its %s rule", selector)
		}
		rule, _, found := strings.Cut(rest, "}")
		if !found {
			t.Fatalf("%s rule is unterminated", selector)
		}
		return rule
	}
	for selector, declarations := range map[string][]string{
		".page-header {":  {"flex-wrap: wrap;", "row-gap: 0.2rem;"},
		".banner-serve {": {"order: 1;", "flex-basis: 100%;", "line-height: inherit;", "min-width: 0;", "overflow-wrap: anywhere;"},
		"a.banner-bar {":  {"overflow-wrap: anywhere;", "font-weight: 600;", "color: var(--fg);", "border-bottom: none;"},
		".banner-sub {":   {"overflow-wrap: anywhere;"},
	} {
		rule := block(base, selector)
		for _, decl := range declarations {
			if !strings.Contains(rule, decl) {
				t.Errorf("base %s is missing %q: %q", selector, decl, rule)
			}
		}
	}
	logo := block(base, "a.banner-bar {")
	for _, decl := range []string{"white-space: nowrap;", "overflow-x: auto;"} {
		if strings.Contains(logo, decl) {
			t.Errorf("logo still scrolls instead of wrapping: %q", decl)
		}
	}
	_, wide, found := strings.Cut(css, "@media (min-width: 64rem) {")
	if !found {
		t.Fatal("stylesheet lost its wide-main breakpoint")
	}
	// The unindented closing brace ends this media query, so later
	// selector blocks cannot satisfy a missing wide rule.
	wide, _, found = strings.Cut(wide, "\n}")
	if !found {
		t.Fatal("wide-main breakpoint is unterminated")
	}
	rule := block(wide, ".banner-serve {")
	for _, decl := range []string{"order: 0;", "flex-basis: auto;", "max-width: 50%;", "line-height: 2rem;"} {
		if !strings.Contains(rule, decl) {
			t.Errorf("wide .banner-serve is missing %q: %q", decl, rule)
		}
	}
}

func TestFaviconServed(t *testing.T) {
	s := newTestServer(t, Options{
		Addr: "127.0.0.1:0",
		Root: t.TempDir(),
	})
	rr := httptest.NewRecorder()
	s.Handler().ServeHTTP(rr, httptest.NewRequest("GET", "/static/favicon.svg", nil))
	if rr.Code != http.StatusOK {
		t.Fatalf("want 200, got %d", rr.Code)
	}
	// Pin the content-type so a build host with a missing mime registration
	// fails loudly instead of silently serving application/octet-stream.
	if ct := rr.Header().Get("Content-Type"); !strings.HasPrefix(ct, "image/svg+xml") {
		t.Errorf("want image/svg+xml content-type, got %q", ct)
	}
}

func TestNewIdeaFormEmptyRoot(t *testing.T) {
	s := newTestServer(t, Options{
		Addr: "127.0.0.1:0",
		Root: t.TempDir(),
	})
	rr := httptest.NewRecorder()
	s.Handler().ServeHTTP(rr, httptest.NewRequest("GET", "/idea/new", nil))
	if rr.Code != http.StatusOK {
		t.Fatalf("want 200, got %d body=%s", rr.Code, rr.Body.String())
	}
	body := htmlSection(t, rr.Body.String(), "</header>", "</main>")
	if !strings.Contains(body, "no projects registered") {
		t.Errorf("empty-root form should suggest `moe project add`, got:\n%s", body)
	}
	if strings.Contains(body, "<form") {
		t.Errorf("empty-root form should hide the form entirely")
	}
}

func TestNewIdeaFormWithProjects(t *testing.T) {
	root := t.TempDir()
	seedProject(t, root, "alpha")
	seedProject(t, root, "beta")
	s := newTestServer(t, Options{Addr: "127.0.0.1:0", Root: root})
	rr := httptest.NewRecorder()
	s.Handler().ServeHTTP(rr, httptest.NewRequest("GET", "/idea/new", nil))
	if rr.Code != http.StatusOK {
		t.Fatalf("want 200, got %d body=%s", rr.Code, rr.Body.String())
	}
	body := htmlSection(t, rr.Body.String(), "</header>", "</main>")
	for _, want := range []string{
		`<form`, `action="/idea/new"`,
		`name="id"`, `name="body"`,
		`placeholder="project/slug"`,
		`<datalist`, `value="alpha/"`, `value="beta/"`,
		`<textarea`,
		// Mobile keyboard attrs on the id field — the whole point of the
		// secondary "phone fights the kebab-case pattern" fix.
		`autocapitalize="none"`,
		`autocorrect="off"`,
		`spellcheck="false"`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("form missing %q\n%s", want, body)
		}
	}
	// No split project/slug controls, and no workspace/agent dropdowns —
	// idea runs have neither.
	for _, banned := range []string{
		`name="project"`, `name="slug"`, `name="workspace"`, `name="agent"`,
	} {
		if strings.Contains(body, banned) {
			t.Errorf("idea form must not have %q\n%s", banned, body)
		}
	}
}

func TestNewIdeaMethodNotAllowed(t *testing.T) {
	s := newTestServer(t, Options{
		Addr: "127.0.0.1:0",
		Root: t.TempDir(),
	})
	rr := httptest.NewRecorder()
	s.Handler().ServeHTTP(rr, httptest.NewRequest("PUT", "/idea/new", nil))
	if rr.Code != http.StatusMethodNotAllowed {
		t.Fatalf("want 405, got %d", rr.Code)
	}
	if got := rr.Header().Get("Allow"); !strings.Contains(got, "GET") || !strings.Contains(got, "POST") {
		t.Errorf("Allow header should list GET and POST, got %q", got)
	}
}

// TestNewIdeaSubmitInvalidSlug: POST with a slug that doesn't match
// the kebab-case pattern re-renders the form with the inline banner
// at 422, echoes the operator's raw id + body back into the form, and
// opens no run on disk. Mirrors the validation shape of
// handleNewRunSubmit.
func TestNewIdeaSubmitInvalidSlug(t *testing.T) {
	root := t.TempDir()
	seedProject(t, root, "alpha")
	s := newTestServer(t, Options{Addr: "127.0.0.1:0", Root: root})

	form := "id=alpha/Bad_Slug&body=keep+this+text"
	req := httptest.NewRequest("POST", "/idea/new", strings.NewReader(form))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	rr := httptest.NewRecorder()
	s.Handler().ServeHTTP(rr, req)

	if rr.Code != http.StatusUnprocessableEntity {
		t.Fatalf("want 422, got %d body=%s", rr.Code, rr.Body.String())
	}
	body := rr.Body.String()
	if !strings.Contains(body, "slug:") {
		t.Errorf("body should carry an inline 'slug:' banner, got:\n%s", body)
	}
	// The typed id and idea body survive the re-render.
	if !strings.Contains(body, `value="alpha/Bad_Slug"`) {
		t.Errorf("form should echo the raw typed id, got:\n%s", body)
	}
	if !strings.Contains(body, "keep this text") {
		t.Errorf("form should seed the typed body back into the textarea, got:\n%s", body)
	}
	// No run should have been opened.
	if _, err := os.Stat(filepath.Join(root, "projects", "alpha", "runs")); !os.IsNotExist(err) {
		t.Errorf("validation failure must not create runs dir (stat err=%v)", err)
	}
}

// TestNewIdeaSubmitMalformedID: an id with no slash can't split into
// project/slug and fails on-page with the "expected `project/slug`"
// banner.
func TestNewIdeaSubmitMalformedID(t *testing.T) {
	root := t.TempDir()
	seedProject(t, root, "alpha")
	s := newTestServer(t, Options{Addr: "127.0.0.1:0", Root: root})

	form := "id=noslash&body=hello"
	req := httptest.NewRequest("POST", "/idea/new", strings.NewReader(form))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	rr := httptest.NewRecorder()
	s.Handler().ServeHTTP(rr, req)

	if rr.Code != http.StatusUnprocessableEntity {
		t.Fatalf("want 422, got %d body=%s", rr.Code, rr.Body.String())
	}
	if !strings.Contains(rr.Body.String(), "project/slug") {
		t.Errorf("body should carry the 'expected project/slug' banner, got:\n%s", rr.Body.String())
	}
}

// TestNewIdeaSubmitUnknownProject: a well-formed id whose project isn't
// registered is rejected on-page with an "unknown project" banner
// rather than leaking a downstream open error.
func TestNewIdeaSubmitUnknownProject(t *testing.T) {
	root := t.TempDir()
	seedProject(t, root, "alpha")
	s := newTestServer(t, Options{Addr: "127.0.0.1:0", Root: root})

	form := "id=ghost/valid-slug&body=hello"
	req := httptest.NewRequest("POST", "/idea/new", strings.NewReader(form))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	rr := httptest.NewRecorder()
	s.Handler().ServeHTTP(rr, req)

	if rr.Code != http.StatusUnprocessableEntity {
		t.Fatalf("want 422, got %d body=%s", rr.Code, rr.Body.String())
	}
	if !strings.Contains(rr.Body.String(), "unknown project: ghost") {
		t.Errorf("body should carry an 'unknown project' banner, got:\n%s", rr.Body.String())
	}
}

// TestRunPageRendersDiskCanvases: the run page renders disk-backed
// status and canvases, with links to each standalone canvas route.
func TestRunPageRendersDiskCanvases(t *testing.T) {
	root := t.TempDir()
	seedRun(t, root, "alpha", "fix-it", "sdlc")
	writeCanvas(t, root, "alpha", "fix-it", "design", "# design body\n")
	writeCanvas(t, root, "alpha", "fix-it", "code", "# code body\n")

	s := newTestServer(t, Options{
		Addr: "127.0.0.1:0",
		Root: root,
		ResolveCanvas: func(p, r, stage string) (string, error) {
			return filepath.Join(root, "projects", p, "runs", r,
				"documents", stage, "content.md"), nil
		},
		RunStages: func(_, _ string) ([]string, error) {
			return []string{"design", "code", "test", "review", "push"}, nil
		},
		// One hop, so the provenance section renders and the
		// section-ordering assertion below has something to sit against.
		RunProvenance: func(_, _ string) ([]ProvHop, error) {
			return []ProvHop{{Subject: "operator", Verb: "opened", Object: "this run"}}, nil
		},
	})

	rr := httptest.NewRecorder()
	s.Handler().ServeHTTP(rr, httptest.NewRequest("GET", "/run/alpha/fix-it", nil))
	if rr.Code != http.StatusOK {
		t.Fatalf("want 200, got %d body=%s", rr.Code, rr.Body.String())
	}
	body := rr.Body.String()
	for _, want := range []string{
		`href="/run/alpha/fix-it/canvas/design"`,
		`href="/run/alpha/fix-it/canvas/code"`,
		"alpha/fix-it",
		"in_progress",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("body missing %q\n%s", want, body)
		}
	}
	// Collapsed page shape: no end-agent button, no activity log,
	// no chain-prompt section, no key/end-agent POST routes.
	for _, banned := range []string{
		"End Agent", "<h2>agent</h2>", "<h2>activity</h2>", "<h2>chain prompt</h2>",
		"/key", "/end-agent",
	} {
		if strings.Contains(body, banned) {
			t.Errorf("read-only page must not contain %q\n%s", banned, body)
		}
	}
	// Ladder ordering: design appears before code in the rendered
	// list (the test-stage canvas isn't on disk so its absence is
	// fine). A strict before-check would over-constrain; positional
	// check on just the two we wrote is enough.
	iDesign := strings.Index(body, `canvas/design`)
	iCode := strings.Index(body, `canvas/code`)
	if iDesign < 0 || iCode < 0 || iDesign > iCode {
		t.Errorf("canvas links not in ladder order; design=%d code=%d\n%s",
			iDesign, iCode, body)
	}

	// Both canvases render inline — the whole point of the section is
	// that you don't click through to read the run's own document.
	for _, want := range []string{"<h1>design body</h1>", "<h1>code body</h1>"} {
		if !strings.Contains(body, want) {
			t.Errorf("canvas body not rendered inline: missing %q\n%s", want, body)
		}
	}

	// Ladder-last open, the rest closed: code is the stage this run is
	// at, design is one toggle away. Slice each disclosure from its
	// opening tag to the stage link inside its summary.
	for _, tc := range []struct {
		stage string
		open  bool
	}{{"design", false}, {"code", true}} {
		i := strings.Index(body, "canvas/"+tc.stage)
		j := strings.LastIndex(body[:i], "<details")
		if j < 0 {
			t.Fatalf("no <details> wrapping the %s canvas\n%s", tc.stage, body)
		}
		if got := strings.Contains(body[j:i], " open"); got != tc.open {
			t.Errorf("%s disclosure open=%v, want %v; tag was %q",
				tc.stage, got, tc.open, body[j:i])
		}
	}

	// Section order: the canvases precede provenance and the trace
	// lists. Reading the run means reading its current canvas; the
	// bookkeeping sections are what you scroll past to get back to it.
	iCanvases := strings.Index(body, `<section class="canvases"`)
	iProv := strings.Index(body, `<section class="provenance"`)
	if iCanvases < 0 || iProv < 0 || iCanvases > iProv {
		t.Errorf("canvases must precede provenance; canvases=%d provenance=%d\n%s",
			iCanvases, iProv, body)
	}
}

// TestRunPageInProgressRunSurfacesWorktreeCanvas: the bug fix.
// For an in-progress run, projects/<p>/runs/<r>/ holds only run.json
// — the documents/ tree lives under .moe/worktrees/<id>/… and is
// not yet committed to the canonical root. canvasLinks must route
// through ResolveCanvas (which returns the worktree path) instead
// of doing its own ReadDir on the canonical docs dir; otherwise the
// per-run page emits no links and the operator can't reach the
// canvas they're actively editing.
func TestRunPageInProgressRunSurfacesWorktreeCanvas(t *testing.T) {
	root := t.TempDir()
	seedRun(t, root, "alpha", "fix-it", "sdlc")

	// Canonical root deliberately has no documents/ — emulates the
	// in-progress state where edits only exist in the session
	// worktree.
	docsDir := filepath.Join(root, "projects", "alpha", "runs", "fix-it", "documents")
	if _, err := os.Stat(docsDir); !os.IsNotExist(err) {
		t.Fatalf("test fixture: canonical documents/ should not exist (err=%v)", err)
	}

	// Stand-in for the worktree: a tmp dir with one stage's canvas.
	worktree := t.TempDir()
	wtCanvas := filepath.Join(worktree, "documents", "design", "content.md")
	if err := os.MkdirAll(filepath.Dir(wtCanvas), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(wtCanvas, []byte("# live edit\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	s := newTestServer(t, Options{
		Addr: "127.0.0.1:0",
		Root: root,
		ResolveCanvas: func(_, _, stage string) (string, error) {
			// Mirrors the production resolver: route the design
			// stage to the worktree, leave others pointing at the
			// (missing) canonical path so Stat fails and they're
			// skipped.
			if stage == "design" {
				return wtCanvas, nil
			}
			return filepath.Join(root, "projects", "alpha", "runs", "fix-it",
				"documents", stage, "content.md"), nil
		},
		RunStages: func(_, _ string) ([]string, error) {
			return []string{"design", "code", "test", "review", "push"}, nil
		},
	})

	rr := httptest.NewRecorder()
	s.Handler().ServeHTTP(rr, httptest.NewRequest("GET", "/run/alpha/fix-it", nil))
	if rr.Code != http.StatusOK {
		t.Fatalf("want 200, got %d body=%s", rr.Code, rr.Body.String())
	}
	body := rr.Body.String()
	if !strings.Contains(body, `href="/run/alpha/fix-it/canvas/design"`) {
		t.Errorf("in-progress run page must link to the worktree canvas, body:\n%s", body)
	}
	// And render it: the live document is what the operator opened the
	// page for, so the worktree copy has to reach the page as a body,
	// not just as a link.
	if !strings.Contains(body, "<h1>live edit</h1>") {
		t.Errorf("in-progress run page must render the worktree canvas inline, body:\n%s", body)
	}
	// The other ladder stages have no canvas yet (worktree or canonical) —
	// they should not get links. Asserting absence keeps the test honest
	// about the "stat-driven" gating.
	for _, banned := range []string{
		`href="/run/alpha/fix-it/canvas/code"`,
		`href="/run/alpha/fix-it/canvas/test"`,
		`href="/run/alpha/fix-it/canvas/push"`,
	} {
		if strings.Contains(body, banned) {
			t.Errorf("page emitted link for a stage with no canvas yet: %q", banned)
		}
	}
}

// TestRunPageMissingRun404: a slug that doesn't exist on disk and
// isn't parented returns 404, not a render with an empty header.
func TestRunPageMissingRun404(t *testing.T) {
	s := newTestServer(t, Options{
		Addr: "127.0.0.1:0",
		Root: t.TempDir(),
	})
	rr := httptest.NewRecorder()
	s.Handler().ServeHTTP(rr, httptest.NewRequest("GET", "/run/ghost/run/", nil))
	// ServeMux pattern routing strips trailing slash redirects;
	// the substantive check is the no-slash form.
	rr = httptest.NewRecorder()
	s.Handler().ServeHTTP(rr, httptest.NewRequest("GET", "/run/ghost/run", nil))
	if rr.Code != http.StatusNotFound {
		t.Fatalf("want 404, got %d body=%s", rr.Code, rr.Body.String())
	}
	if !strings.Contains(rr.Body.String(), "no such run") {
		t.Errorf("body should say 'no such run', got:\n%s", rr.Body.String())
	}
}

// TestIdeaPageRendersActionsForInProgressIdea: when the loaded run is
// an in-progress idea, the per-run page renders the edit link and the
// tag chips. The edit form lives on its own sub-page — not inline.
func TestIdeaPageRendersActionsForInProgressIdea(t *testing.T) {
	root := t.TempDir()
	seedRun(t, root, "alpha", "my-idea", "idea")

	s := newTestServer(t, Options{
		Addr: "127.0.0.1:0",
		Root: root,
	})

	rr := httptest.NewRecorder()
	s.Handler().ServeHTTP(rr, httptest.NewRequest("GET", "/run/alpha/my-idea", nil))
	if rr.Code != http.StatusOK {
		t.Fatalf("want 200, got %d body=%s", rr.Code, rr.Body.String())
	}
	body := htmlSection(t, rr.Body.String(), "</header>", "</main>")
	assertTitled(t, body, "Edit the text.", "License the machine to start this idea as a sdlc run", "License one design turn", "Close this capture")
	for _, want := range []string{
		`<section class="actions">`,
		`href="/run/alpha/my-idea/edit"`,
		`/run/alpha/my-idea/tag?workflow=sdlc`,
		`>edit idea<`,
		`>tag sdlc<`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("body missing %q\n%s", want, body)
		}
	}
	// The page never inlined the promote form, and now there is no
	// promote surface to link to at all.
	for _, banned := range []string{
		`/run/alpha/my-idea/promote`,
		`name="agent"`,
		`name="workspace"`,
	} {
		if strings.Contains(body, banned) {
			t.Errorf("idea page must not offer promotion (found %q)\n%s", banned, body)
		}
	}
}

// TestSDLCPageRendersCloseChipNotIdeaAffordances: an in-progress sdlc
// run surfaces the close-run chip (POST /close) but none of the
// idea-only affordances (edit/promote) — those must not leak across
// workflows.
func TestSDLCPageRendersCloseChipNotIdeaAffordances(t *testing.T) {
	root := t.TempDir()
	seedRun(t, root, "alpha", "fix-it", "sdlc")

	s := newTestServer(t, Options{Addr: "127.0.0.1:0", Root: root})

	rr := httptest.NewRecorder()
	s.Handler().ServeHTTP(rr, httptest.NewRequest("GET", "/run/alpha/fix-it", nil))
	if rr.Code != http.StatusOK {
		t.Fatalf("want 200, got %d body=%s", rr.Code, rr.Body.String())
	}
	body := rr.Body.String()
	for _, want := range []string{
		`<section class="actions">`,
		`<form method="post" action="/run/alpha/fix-it/close"`,
		`>close run</button>`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("sdlc page missing %q\n%s", want, body)
		}
	}
	for _, banned := range []string{
		`href="/run/alpha/fix-it/promote"`,
		`href="/run/alpha/fix-it/edit"`,
	} {
		if strings.Contains(body, banned) {
			t.Errorf("sdlc page must not render idea affordance %q\n%s", banned, body)
		}
	}
}

// TestSDLCPageHidesCloseChipForTerminalRun: a merged (or otherwise
// terminal) sdlc run is past closing, so the chip drops — the action
// builder gates on in_progress.
func TestSDLCPageHidesCloseChipForTerminalRun(t *testing.T) {
	root := t.TempDir()
	seedRun(t, root, "alpha", "shipped", "sdlc")
	md, err := run.Load(root, "alpha", "shipped")
	if err != nil {
		t.Fatal(err)
	}
	md.Status = run.StatusMerged
	if err := run.Save(root, md); err != nil {
		t.Fatal(err)
	}
	s := newTestServer(t, Options{Addr: "127.0.0.1:0", Root: root})

	rr := httptest.NewRecorder()
	s.Handler().ServeHTTP(rr, httptest.NewRequest("GET", "/run/alpha/shipped", nil))
	if rr.Code != http.StatusOK {
		t.Fatalf("want 200, got %d body=%s", rr.Code, rr.Body.String())
	}
	body := rr.Body.String()
	for _, banned := range []string{
		`<section class="actions">`,
		`action="/run/alpha/shipped/close"`,
	} {
		if strings.Contains(body, banned) {
			t.Errorf("terminal sdlc page must not render the close chip (found %q)\n%s", banned, body)
		}
	}
}

// TestCloseRouteClosesSDLCRunAndRedirects: an in-progress sdlc run
// closes through the CloseRun callback and redirects.
func TestCloseRouteClosesSDLCRunAndRedirects(t *testing.T) {
	root := t.TempDir()
	seedRun(t, root, "alpha", "fix-it", "sdlc")

	var gotProject, gotRun string
	called := 0
	s := newTestServer(t, Options{
		Addr: "127.0.0.1:0",
		Root: root,
		CloseRun: func(project, runID string, _ func(func() error) error) error {
			called++
			gotProject, gotRun = project, runID
			return nil
		},
	})
	req := httptest.NewRequest("POST", "/run/alpha/fix-it/close", strings.NewReader(""))
	rr := httptest.NewRecorder()
	s.Handler().ServeHTTP(rr, req)

	if rr.Code != http.StatusSeeOther {
		t.Fatalf("want 303, got %d body=%s", rr.Code, rr.Body.String())
	}
	if got := rr.Header().Get("Location"); got != "/run/alpha/fix-it" {
		t.Fatalf("Location=%q", got)
	}
	if called != 1 || gotProject != "alpha" || gotRun != "fix-it" {
		t.Fatalf("CloseRun called=%d project=%q run=%q", called, gotProject, gotRun)
	}
}

// TestCloseRouteRefusesPushedSDLCRun: a *runopen.NotClosableError from
// the callback (pushed / terminal / wrong workflow) maps to 409 and
// surfaces the steering message in the body.
func TestCloseRouteRefusesPushedSDLCRun(t *testing.T) {
	root := t.TempDir()
	seedRun(t, root, "alpha", "fix-it", "sdlc")
	s := newTestServer(t, Options{
		Addr: "127.0.0.1:0",
		Root: root,
		CloseRun: func(project, runID string, _ func(func() error) error) error {
			return &runopen.NotClosableError{Reason: "sdlc alpha/fix-it is pushed — close the PR on GitHub and run `moe sync` to reconcile"}
		},
	})

	req := httptest.NewRequest("POST", "/run/alpha/fix-it/close", strings.NewReader(""))
	rr := httptest.NewRecorder()
	s.Handler().ServeHTTP(rr, req)

	if rr.Code != http.StatusConflict {
		t.Fatalf("want 409, got %d body=%s", rr.Code, rr.Body.String())
	}
	if !strings.Contains(rr.Body.String(), "moe sync") {
		t.Errorf("409 body should carry the steering message, got: %s", rr.Body.String())
	}
}

// TestCloseRouteCanvasEmptyMapsTo500: the canvas-empty gate (and any
// other non-state failure) comes back as a plain error from the
// callback, which the route maps to 500 — distinct from the 409 state
// refusals.
func TestCloseRouteCanvasEmptyMapsTo500(t *testing.T) {
	root := t.TempDir()
	seedRun(t, root, "alpha", "fix-it", "sdlc")
	s := newTestServer(t, Options{
		Addr: "127.0.0.1:0",
		Root: root,
		CloseRun: func(project, runID string, _ func(func() error) error) error {
			return errors.New("sdlc alpha/fix-it: canvas projects/alpha/runs/fix-it/documents/code/content.md is empty")
		},
	})

	req := httptest.NewRequest("POST", "/run/alpha/fix-it/close", strings.NewReader(""))
	rr := httptest.NewRecorder()
	s.Handler().ServeHTTP(rr, req)

	if rr.Code != http.StatusInternalServerError {
		t.Fatalf("want 500, got %d body=%s", rr.Code, rr.Body.String())
	}
	if !strings.Contains(rr.Body.String(), "is empty") {
		t.Errorf("500 body should carry the canvas-empty message, got: %s", rr.Body.String())
	}
}

// TestCloseRouteSDLCWithoutCallbackIs500: an sdlc close on a server with
// no CloseRun wired can't proceed — 500 rather than a silent no-op
// redirect.
func TestCloseRouteSDLCWithoutCallbackIs500(t *testing.T) {
	root := t.TempDir()
	seedRun(t, root, "alpha", "fix-it", "sdlc")
	s := newTestServer(t, Options{Addr: "127.0.0.1:0", Root: root})

	req := httptest.NewRequest("POST", "/run/alpha/fix-it/close", strings.NewReader(""))
	rr := httptest.NewRecorder()
	s.Handler().ServeHTTP(rr, req)

	if rr.Code != http.StatusInternalServerError {
		t.Fatalf("want 500, got %d body=%s", rr.Code, rr.Body.String())
	}
}

// TestRunPageRendersTheAdvanceMark: an in-progress sdlc run parked at a
// worked stage (next=code, with code's turn committed) surfaces the
// "advance past code" chip, ahead of the close chip. The label names
// what the click does — record this stage as done — rather than the old
// trio's "→ code", which named a stage it was about to run.
func TestRunPageRendersTheAdvanceMark(t *testing.T) {
	root := newGitServeRoot(t)
	seedRun(t, root, "alpha", "fix-it", "sdlc")
	gittest.Commit(t, root, "seed run")
	trailerstest.CommitWorkTurnAt(t, root, "alpha", "fix-it", "sdlc", "code",
		time.Now().Add(-time.Hour))
	now := time.Now().UTC()
	s := newTestServer(t, Options{
		Addr: "127.0.0.1:0",
		Root: root,
		GatherRunRow: func(p, slug string) (dash.Row, bool, error) {
			return dash.Row{Project: p, Run: slug, Note: "sdlc:code", Stage: "code",
				Bucket: dash.BucketActiveRuns, When: now}, true, nil
		},
	})

	rr := httptest.NewRecorder()
	s.Handler().ServeHTTP(rr, httptest.NewRequest("GET", "/run/alpha/fix-it", nil))
	if rr.Code != http.StatusOK {
		t.Fatalf("want 200, got %d body=%s", rr.Code, rr.Body.String())
	}
	body := rr.Body.String()
	assertTitled(t, body, "Approve the code canvas.", "Close without shipping")
	for _, want := range []string{
		`action="/run/alpha/fix-it/advance"`,
		`>advance past code</button>`,
		`action="/run/alpha/fix-it/close"`, // base close chip still present
	} {
		if !strings.Contains(body, want) {
			t.Errorf("body missing %q\n%s", want, body)
		}
	}
	// The mark renders ahead of the close chip.
	iAdv, iClose := strings.Index(body, "/fix-it/advance"), strings.Index(body, "/fix-it/close")
	if iAdv < 0 || iClose < 0 || iAdv > iClose {
		t.Errorf("advance chip should render before close chip: adv=%d close=%d", iAdv, iClose)
	}
}

// TestRunPageHidesTheMarkOnAnUnworkedStage: stageSatisfied wants a
// marker *and* a work turn, so a mark on a stage nobody has worked is
// one the ladder ignores. Don't offer it — the operator would click,
// see a redirect, and find the run exactly where they left it.
func TestRunPageHidesTheMarkOnAnUnworkedStage(t *testing.T) {
	root := newGitServeRoot(t)
	seedRun(t, root, "alpha", "fix-it", "sdlc")
	gittest.Commit(t, root, "seed run")
	now := time.Now().UTC()
	gateCalls := 0
	s := newTestServer(t, Options{
		Addr: "127.0.0.1:0",
		Root: root,
		GatherRunRow: func(p, slug string) (dash.Row, bool, error) {
			return dash.Row{Project: p, Run: slug, Note: "sdlc:design", Stage: "design",
				Bucket: dash.BucketActiveRuns, When: now}, true, nil
		},
		CheckStageGate: func(*run.Metadata, string) (bool, error) {
			gateCalls++
			return true, nil
		},
	})

	rr := httptest.NewRecorder()
	s.Handler().ServeHTTP(rr, httptest.NewRequest("GET", "/run/alpha/fix-it", nil))
	if rr.Code != http.StatusOK {
		t.Fatalf("want 200, got %d body=%s", rr.Code, rr.Body.String())
	}
	if body := rr.Body.String(); strings.Contains(body, "/fix-it/advance") {
		t.Errorf("a never-worked stage must not offer the mark\n%s", body)
	}
	// The gate read is a canvas read; it trails the work-turn check so
	// an unworked stage never pays for it.
	if gateCalls != 0 {
		t.Errorf("gate consulted %d times on an unworked stage, want 0", gateCalls)
	}
}

// TestRunPageHidesTheMarkOnABlockedStageGate is this run's headline: a
// worked test stage whose canvas fence says blocked has a work turn, so
// the old chip offered "advance past test" — and the mark landed inert,
// because stageSatisfied ANDs the gate in. The operator got a redirect
// and a run sitting exactly where they left it. No chip is the honest
// answer; the canvas they just read already says blocked.
func TestRunPageHidesTheMarkOnABlockedStageGate(t *testing.T) {
	root := newGitServeRoot(t)
	seedRun(t, root, "alpha", "fix-it", "sdlc")
	gittest.Commit(t, root, "seed run")
	trailerstest.CommitWorkTurnAt(t, root, "alpha", "fix-it", "sdlc", "test",
		time.Now().Add(-time.Hour))
	now := time.Now().UTC()
	var gotStage string
	s := newTestServer(t, Options{
		Addr: "127.0.0.1:0",
		Root: root,
		GatherRunRow: func(p, slug string) (dash.Row, bool, error) {
			return dash.Row{Project: p, Run: slug, Note: "sdlc:test", Stage: "test",
				Bucket: dash.BucketActiveRuns, When: now}, true, nil
		},
		CheckStageGate: func(md *run.Metadata, stage string) (bool, error) {
			gotStage = stage
			return false, nil
		},
	})

	rr := httptest.NewRecorder()
	s.Handler().ServeHTTP(rr, httptest.NewRequest("GET", "/run/alpha/fix-it", nil))
	if rr.Code != http.StatusOK {
		t.Fatalf("want 200, got %d body=%s", rr.Code, rr.Body.String())
	}
	body := rr.Body.String()
	if strings.Contains(body, "/fix-it/advance") {
		t.Errorf("a blocked stage gate must not offer the mark\n%s", body)
	}
	if gotStage != "test" {
		t.Errorf("gate asked about stage %q, want %q", gotStage, "test")
	}
	// The close chip is unaffected — the gate governs advancing, not
	// the run's lifecycle.
	if !strings.Contains(body, "/fix-it/close") {
		t.Errorf("gate-blocked run should still show the close chip\n%s", body)
	}
}

// TestRunPageHidesTheMarkOnAGateReadError: an unreadable canvas reads
// as "no", the same log-and-false rule stageWorked applies. Offering a
// mark the route would refuse is worse than not offering it.
func TestRunPageHidesTheMarkOnAGateReadError(t *testing.T) {
	root := newGitServeRoot(t)
	seedRun(t, root, "alpha", "fix-it", "sdlc")
	gittest.Commit(t, root, "seed run")
	trailerstest.CommitWorkTurnAt(t, root, "alpha", "fix-it", "sdlc", "test",
		time.Now().Add(-time.Hour))
	now := time.Now().UTC()
	s := newTestServer(t, Options{
		Addr: "127.0.0.1:0",
		Root: root,
		GatherRunRow: func(p, slug string) (dash.Row, bool, error) {
			return dash.Row{Project: p, Run: slug, Note: "sdlc:test", Stage: "test",
				Bucket: dash.BucketActiveRuns, When: now}, true, nil
		},
		CheckStageGate: func(*run.Metadata, string) (bool, error) {
			return false, errors.New("canvas unreadable")
		},
	})

	rr := httptest.NewRecorder()
	s.Handler().ServeHTTP(rr, httptest.NewRequest("GET", "/run/alpha/fix-it", nil))
	if rr.Code != http.StatusOK {
		t.Fatalf("want 200, got %d body=%s", rr.Code, rr.Body.String())
	}
	if body := rr.Body.String(); strings.Contains(body, "/fix-it/advance") {
		t.Errorf("a gate read error must not offer the mark\n%s", body)
	}
}

// TestRunPageHidesAdvanceChipsBeforePush: a run parked right before push
// (next=push) shows neither advance nor ship — push stays terminal/
// CLI-only, where the bang vocabulary collapses. The close chip stays.
func TestRunPageHidesAdvanceChipsBeforePush(t *testing.T) {
	root := t.TempDir()
	seedRun(t, root, "alpha", "fix-it", "sdlc")
	now := time.Now().UTC()
	s := newTestServer(t, Options{
		Addr: "127.0.0.1:0",
		Root: root,
		GatherRunRow: func(p, slug string) (dash.Row, bool, error) {
			return dash.Row{Project: p, Run: slug, Note: "sdlc:push", Stage: "push",
				Bucket: dash.BucketActiveRuns, When: now}, true, nil
		},
	})
	rr := httptest.NewRecorder()
	s.Handler().ServeHTTP(rr, httptest.NewRequest("GET", "/run/alpha/fix-it", nil))
	if rr.Code != http.StatusOK {
		t.Fatalf("want 200, got %d body=%s", rr.Code, rr.Body.String())
	}
	body := rr.Body.String()
	for _, banned := range []string{
		`/run/alpha/fix-it/advance`,
		`/run/alpha/fix-it/ship`,
		`/run/alpha/fix-it/chain`,
	} {
		if strings.Contains(body, banned) {
			t.Errorf("push-parked run must not render %q\n%s", banned, body)
		}
	}
	if !strings.Contains(body, `/run/alpha/fix-it/close`) {
		t.Errorf("push-parked run should still show the close chip\n%s", body)
	}
}

// TestAdvanceRefusesNonSDLC: POST /advance on an idea run is the wrong
// surface — 409, no spawn.
func TestAdvanceRefusesNonSDLC(t *testing.T) {
	root := newGitServeRoot(t)
	seedRun(t, root, "alpha", "my-idea", "idea")
	s := newTestServer(t, Options{Addr: "127.0.0.1:0", Root: root, MoeBin: "/bin/echo"})

	req := httptest.NewRequest("POST", "/run/alpha/my-idea/advance", strings.NewReader(""))
	rr := httptest.NewRecorder()
	s.Handler().ServeHTTP(rr, req)
	if rr.Code != http.StatusConflict {
		t.Fatalf("want 409, got %d body=%s", rr.Code, rr.Body.String())
	}
	if len(s.children.all) != 0 {
		t.Errorf("non-sdlc advance must not spawn; registry has %d", len(s.children.all))
	}
}

// TestAdvanceRefusesTerminalRun: a merged sdlc run is past advancing —
// 409 (not in progress), no spawn.
func TestAdvanceRefusesTerminalRun(t *testing.T) {
	root := t.TempDir()
	seedRun(t, root, "alpha", "shipped", "sdlc")
	md, err := run.Load(root, "alpha", "shipped")
	if err != nil {
		t.Fatal(err)
	}
	md.Status = run.StatusMerged
	if err := run.Save(root, md); err != nil {
		t.Fatal(err)
	}
	s := newTestServer(t, Options{Addr: "127.0.0.1:0", Root: root, MoeBin: "/bin/echo"})

	req := httptest.NewRequest("POST", "/run/alpha/shipped/advance", strings.NewReader(""))
	rr := httptest.NewRecorder()
	s.Handler().ServeHTTP(rr, req)
	if rr.Code != http.StatusConflict {
		t.Fatalf("want 409, got %d body=%s", rr.Code, rr.Body.String())
	}
}

// TestAdvanceRefusesPushStage: a run whose re-derived next stage is push
// gets 409 — push stays terminal/CLI-only even via the route, and the
// server re-derives the stage rather than trusting the caller.
func TestAdvanceRefusesPushStage(t *testing.T) {
	root := newGitServeRoot(t)
	seedRun(t, root, "alpha", "fix-it", "sdlc")
	now := time.Now().UTC()
	s := newTestServer(t, Options{
		Addr: "127.0.0.1:0", Root: root, MoeBin: "/bin/echo",
		GatherRunRow: func(p, slug string) (dash.Row, bool, error) {
			return dash.Row{Project: p, Run: slug, Stage: "push",
				Bucket: dash.BucketActiveRuns, When: now}, true, nil
		},
	})
	req := httptest.NewRequest("POST", "/run/alpha/fix-it/advance", strings.NewReader(""))
	rr := httptest.NewRecorder()
	s.Handler().ServeHTTP(rr, req)
	if rr.Code != http.StatusConflict {
		t.Fatalf("want 409, got %d body=%s", rr.Code, rr.Body.String())
	}
	if len(s.children.all) != 0 {
		t.Errorf("push-stage advance must not spawn; registry has %d", len(s.children.all))
	}
}

// TestAdvanceConsultsTheStageGate: the route re-asks the gate the chip
// asked, so the surface that can say why does. A marker landed against
// a blocked gate would be inert anyway — stageSatisfied ANDs the gate —
// so this buys honesty, not safety: a stale tab (chip rendered while the
// gate was ready, a re-run flipped it) or a hand-rolled POST gets a
// legible 409 instead of a 303 and silence.
func TestAdvanceConsultsTheStageGate(t *testing.T) {
	cases := []struct {
		name     string
		held     bool
		gate     func(*run.Metadata, string) (bool, error)
		wantCode int
		wantBody string
		wantMark bool
	}{
		{
			name:     "passing gate lands the mark",
			gate:     func(*run.Metadata, string) (bool, error) { return true, nil },
			wantCode: http.StatusSeeOther,
			wantMark: true,
		},
		{
			name:     "blocked gate refuses and names the stage",
			gate:     func(*run.Metadata, string) (bool, error) { return false, nil },
			wantCode: http.StatusConflict,
			wantBody: "run alpha/fix-it: stage test gate not satisfied",
		},
		{
			// A CLI invocation still deciding about the run (an open stage
			// or an unanswered prompt) owns it; the web cannot advance it
			// out from under that decision.
			name:     "owned run refuses",
			held:     true,
			gate:     func(*run.Metadata, string) (bool, error) { return true, nil },
			wantCode: http.StatusConflict,
			wantBody: "owned by another moe invocation",
		},
		{
			name:     "gate read error is a server error",
			gate:     func(*run.Metadata, string) (bool, error) { return false, errors.New("canvas unreadable") },
			wantCode: http.StatusInternalServerError,
			wantBody: "canvas unreadable",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			root := newGitServeRoot(t)
			seedRun(t, root, "alpha", "fix-it", "sdlc")
			gittest.Commit(t, root, "seed run")
			trailerstest.CommitWorkTurnAt(t, root, "alpha", "fix-it", "sdlc", "test",
				time.Now().Add(-time.Hour))
			now := time.Now().UTC()
			s := newTestServer(t, Options{
				Addr: "127.0.0.1:0", Root: root, MoeBin: "/bin/echo",
				GatherRunRow: func(p, slug string) (dash.Row, bool, error) {
					return dash.Row{Project: p, Run: slug, Stage: "test",
						Bucket: dash.BucketActiveRuns, When: now}, true, nil
				},
				CheckStageGate: tc.gate,
			})
			if tc.held {
				h, err := runowner.Acquire(root, "alpha", "fix-it")
				if err != nil {
					t.Fatal(err)
				}
				defer h.Release()
			}

			rr := httptest.NewRecorder()
			s.Handler().ServeHTTP(rr,
				httptest.NewRequest("POST", "/run/alpha/fix-it/advance", strings.NewReader("")))
			if rr.Code != tc.wantCode {
				t.Fatalf("want %d, got %d body=%s", tc.wantCode, rr.Code, rr.Body.String())
			}
			if tc.wantBody != "" && !strings.Contains(rr.Body.String(), tc.wantBody) {
				t.Errorf("body missing %q\ngot: %s", tc.wantBody, rr.Body.String())
			}
			sha, _, err := run.LatestAdvanceSHA(root, "alpha", "fix-it", "test")
			if err != nil {
				t.Fatal(err)
			}
			if (sha != "") != tc.wantMark {
				t.Errorf("marker present=%v, want %v", sha != "", tc.wantMark)
			}
		})
	}
}

// TestAdvanceRefusesMissingRun: an unknown slug 404s at the load step.
func TestAdvanceRefusesMissingRun(t *testing.T) {
	root := t.TempDir()
	s := newTestServer(t, Options{Addr: "127.0.0.1:0", Root: root, MoeBin: "/bin/echo"})
	req := httptest.NewRequest("POST", "/run/ghost/ghost/advance", strings.NewReader(""))
	rr := httptest.NewRecorder()
	s.Handler().ServeHTTP(rr, req)
	if rr.Code != http.StatusNotFound {
		t.Fatalf("want 404, got %d body=%s", rr.Code, rr.Body.String())
	}
}

// TestIdeaPageHiddenActionsForPromotedIdea: once an idea has been
// promoted, its status is no longer in_progress and the actions block
// goes away — re-promoting or editing a hand-off idea would be a foot-
// gun (the destination run already owns the canvas).
func TestIdeaPageHiddenActionsForPromotedIdea(t *testing.T) {
	root := t.TempDir()
	seedProject(t, root, "alpha")
	md := &run.Metadata{
		ID:        "old-idea",
		Project:   "alpha",
		Status:    run.StatusPromoted,
		Workflow:  "idea",
		Created:   "2026-04-01",
		Documents: map[string]*run.Document{},
	}
	if err := run.Save(root, md); err != nil {
		t.Fatal(err)
	}

	s := newTestServer(t, Options{Addr: "127.0.0.1:0", Root: root})
	rr := httptest.NewRecorder()
	s.Handler().ServeHTTP(rr, httptest.NewRequest("GET", "/run/alpha/old-idea", nil))
	if rr.Code != http.StatusOK {
		t.Fatalf("want 200, got %d body=%s", rr.Code, rr.Body.String())
	}
	body := rr.Body.String()
	for _, banned := range []string{
		`href="/run/alpha/old-idea/edit"`,
		`href="/run/alpha/old-idea/promote"`,
	} {
		if strings.Contains(body, banned) {
			t.Errorf("promoted idea must not render actions (found %q)\n%s", banned, body)
		}
	}
}

// TestRunPageRendersDashRowMeta: when GatherRunRow returns a row, the
// per-run page renders RowNote and RowWhen instead of the older
// "started X · in_progress" line. The note carries whatever the dash
// would have shown ("sdlc:design @workspace" etc.) verbatim.
func TestRunPageRendersDashRowMeta(t *testing.T) {
	root := t.TempDir()
	seedRun(t, root, "alpha", "fix-it", "sdlc")
	now := time.Now().UTC()
	s := newTestServer(t, Options{
		Addr: "127.0.0.1:0",
		Root: root,
		GatherRunRow: func(p, slug string) (dash.Row, bool, error) {
			if p != "alpha" || slug != "fix-it" {
				return dash.Row{}, false, nil
			}
			return dash.Row{
				Project: "alpha",
				Run:     "fix-it",
				Note:    "sdlc:design @workspace-name",
				When:    now.Add(-3 * time.Minute),
				Bucket:  dash.BucketActiveRuns,
			}, true, nil
		},
	})

	rr := httptest.NewRecorder()
	s.Handler().ServeHTTP(rr, httptest.NewRequest("GET", "/run/alpha/fix-it", nil))
	if rr.Code != http.StatusOK {
		t.Fatalf("want 200, got %d body=%s", rr.Code, rr.Body.String())
	}
	body := rr.Body.String()
	for _, want := range []string{
		"sdlc:design @workspace-name",
		"3m ago",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("body missing %q\n%s", want, body)
		}
	}
	// Fallback "started …" line must not render when a row is on hand.
	if strings.Contains(body, "started ") {
		t.Errorf("page rendered fallback meta despite row being available:\n%s", body)
	}
}

// TestRunPageFallbackMetaWhenNoRow: when GatherRunRow is unset (or
// returns ok=false), the per-run page falls back to the run status.
func TestRunPageFallbackMetaWhenNoRow(t *testing.T) {
	root := t.TempDir()
	seedRun(t, root, "alpha", "fix-it", "sdlc")
	s := newTestServer(t, Options{
		Addr: "127.0.0.1:0",
		Root: root,
	})

	rr := httptest.NewRecorder()
	s.Handler().ServeHTTP(rr, httptest.NewRequest("GET", "/run/alpha/fix-it", nil))
	if rr.Code != http.StatusOK {
		t.Fatalf("want 200, got %d body=%s", rr.Code, rr.Body.String())
	}
	body := rr.Body.String()
	if !strings.Contains(body, "in_progress") {
		t.Errorf("fallback meta should carry run.Status, got:\n%s", body)
	}
}

// TestIdeaEditPageRendersBody: GET /run/{p}/{s}/edit seeds the textarea
// with the on-disk canvas body.
func TestIdeaEditPageRendersBody(t *testing.T) {
	root := t.TempDir()
	seedRun(t, root, "alpha", "my-idea", "idea")
	writeCanvas(t, root, "alpha", "my-idea", "idea", "# my idea\n\nbody text\n")

	s := newTestServer(t, Options{Addr: "127.0.0.1:0", Root: root})

	rr := httptest.NewRecorder()
	s.Handler().ServeHTTP(rr, httptest.NewRequest("GET", "/run/alpha/my-idea/edit", nil))
	if rr.Code != http.StatusOK {
		t.Fatalf("want 200, got %d body=%s", rr.Code, rr.Body.String())
	}
	body := rr.Body.String()
	for _, want := range []string{
		`<textarea`,
		`action="/run/alpha/my-idea/edit"`,
		"body text",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("body missing %q\n%s", want, body)
		}
	}
}

// TestIdeaEditPageRefusesNonIdea: GET on a non-idea returns 409, same
// shape as the promote page's gate.
func TestIdeaEditPageRefusesNonIdea(t *testing.T) {
	root := t.TempDir()
	seedRun(t, root, "alpha", "fix-it", "sdlc")
	s := newTestServer(t, Options{Addr: "127.0.0.1:0", Root: root})

	rr := httptest.NewRecorder()
	s.Handler().ServeHTTP(rr, httptest.NewRequest("GET", "/run/alpha/fix-it/edit", nil))
	if rr.Code != http.StatusConflict {
		t.Fatalf("want 409, got %d body=%s", rr.Code, rr.Body.String())
	}
}

// TestPromoteRefusesMissingRun: a slug that doesn't exist on disk
// returns 404 from the load step.
func TestPromoteRefusesMissingRun(t *testing.T) {
	root := t.TempDir()
	s := newTestServer(t, Options{Addr: "127.0.0.1:0", Root: root, MoeBin: "/bin/echo"})

	req := httptest.NewRequest("POST", "/run/ghost/ghost/promote", strings.NewReader(""))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	rr := httptest.NewRecorder()
	s.Handler().ServeHTTP(rr, req)
	if rr.Code != http.StatusNotFound {
		t.Fatalf("want 404, got %d body=%s", rr.Code, rr.Body.String())
	}
}

// TestDashRowsRenderAnchors: every row — active (live + resumable),
// backlog, completed — wraps its slug in an <a> pointing at the
// per-run page, so the operator can read any run's canvases without
// the row needing a separate "view" affordance.
func TestDashRowsRenderAnchors(t *testing.T) {
	now := time.Now().UTC()
	gather := func(string) ([]dash.Row, int, int, []int, error) {
		return []dash.Row{
			{Project: "p", Run: "live-run", Note: "sdlc:code", Bucket: dash.BucketActiveRuns, When: now.Add(-time.Hour)},
			{Project: "p", Run: "done", Note: "sdlc:merged", Bucket: dash.BucketCompletedRuns, When: now.Add(-24 * time.Hour)},
			{Project: "p", Run: "later", Note: "idea:capture", Bucket: dash.BucketBacklog, When: now.Add(-1 * time.Hour)},
		}, 1, 1, nil, nil
	}
	s := newTestServer(t, Options{
		Addr:       "127.0.0.1:0",
		Root:       t.TempDir(),
		GatherDash: gather,
	})
	rr := httptest.NewRecorder()
	s.Handler().ServeHTTP(rr, httptest.NewRequest("GET", "/", nil))
	if rr.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", rr.Code, rr.Body.String())
	}
	body := rr.Body.String()
	for _, want := range []string{
		`<a class="slug" href="/run/p/live-run">`,
		`<a class="slug" href="/run/p/done">`,
		`<a class="slug" href="/run/p/later">`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("body missing %q\n%s", want, body)
		}
	}
}

// TestMakeNotifierPostsJSON pins the whole wire shape, both ways —
// the field set as much as the values. Every child serve spawns is a
// heartbeat sweep, so the id names the swept project and there is no
// second kind to tell apart; a "kind" back on the wire could only ever
// say "heartbeat", and would read to whoever consumes the webhook as
// an invitation to branch on something that never varies.
func TestMakeNotifierPostsJSON(t *testing.T) {
	gotBody := make(chan []byte, 2)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		gotBody <- b
	}))
	defer srv.Close()

	id := heartbeatChildPrefix + "alpha"
	notify := makeNotifier(srv.URL, io.Discard)

	for _, tc := range []struct {
		name    string
		exitErr error
		want    map[string]any
	}{
		{
			name: "clean exit",
			want: map[string]any{"id": id, "status": "exited", "ok": true},
		},
		{
			name:    "failed exit",
			exitErr: errors.New("boom"),
			want:    map[string]any{"id": id, "status": "exited", "ok": false, "error": "boom"},
		},
	} {
		notify(id, tc.exitErr)
		select {
		case body := <-gotBody:
			var got map[string]any
			if err := json.Unmarshal(body, &got); err != nil {
				t.Fatalf("%s payload isn't JSON: %v: %s", tc.name, err, body)
			}
			if !maps.Equal(got, tc.want) {
				t.Errorf("%s payload = %v, want %v", tc.name, got, tc.want)
			}
		case <-time.After(2 * time.Second):
			t.Fatalf("notifier never POSTed for %s", tc.name)
		}
	}
}

// newTestServer builds an in-process server on production defaults,
// unarmed included: Dynamic stays false because no route consults it.
// What arming gates is the startup banner, the heartbeat ticker, and
// the armed cluster on the serve panel — so a test that asserts one of
// those sets Dynamic: true in its own Options literal, where the
// consent is visible at the call site.
func newTestServer(t *testing.T, opts Options) *Server {
	t.Helper()
	if opts.Logger == nil {
		opts.Logger = io.Discard
	}
	if opts.WorkflowUI == nil {
		opts.WorkflowUI = testWorkflowUI
	}
	if opts.TagWorkflows == nil {
		opts.TagWorkflows = testTagWorkflows
	}
	s, err := New(opts)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	// Serve's state-file writers outlive the assertions: a sweep watcher
	// and a child's exit hook both save after the condition a test waits
	// on, and t.TempDir's cleanup would race that write ("RemoveAll
	// cleanup: directory not empty"). Cleanups run last-registered-first,
	// and Root was already a TempDir before this call, so stopping the
	// writers here happens first. Join Rex workers through their final
	// RPCs and callbacks before their fixtures disappear. dropActivity
	// also waits out a local save in flight and prevents any later one.
	t.Cleanup(func() {
		if h := testRex(s.children); h != nil {
			h.cancel()
			waitRexWorkers(t, h)
		}
		_ = s.dropActivity()
	})
	return s
}

// testTagWorkflows mirrors the production tag-destination list
// cli/serve.go wires: sdlc, the one workflow an idea can be tagged for.
var testTagWorkflows = []string{"sdlc"}

// testWorkflowUI is the sdlc slice of the production declarations
// cli/serve.go wires (the cli registry is unreachable from here —
// internal/cli imports internal/serve): sdlc's ladder with push
// excluded, and this stub declares nothing else. Production also
// declares twin; the tests here only need one declared workflow and one
// undeclared one to cover the rendering branches. The stub-vs-production
// seam is covered cli-side by TestServeRunPageChipsComposeWithRealLookup,
// which wires the real lookup into a real server.
func testWorkflowUI(workflow string) (WorkflowUI, bool) {
	switch workflow {
	case "sdlc":
		return WorkflowUI{Stages: []string{"design", "code", "test", "review"}, Close: true}, true
	}
	return WorkflowUI{}, false
}

// seedProject lays down projects/<id>/project.json with a placeholder
// remote so project.List picks it up — same shape as the project
// package's own test fixture, just inlined here.
func seedProject(t *testing.T, root, id string) {
	t.Helper()
	dir := filepath.Join(root, "projects", id)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	md := project.Metadata{
		ID:            id,
		Remote:        "git@example.test:" + id + ".git",
		DefaultBranch: "main",
		Submodule:     "modules/" + id,
	}
	b, err := json.MarshalIndent(md, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "project.json"), b, 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestIdeaPageRendersCloseAndReopenActions(t *testing.T) {
	root := t.TempDir()
	seedRun(t, root, "alpha", "my-idea", "idea")
	s := newTestServer(t, Options{Addr: "127.0.0.1:0", Root: root})

	rr := httptest.NewRecorder()
	s.Handler().ServeHTTP(rr, httptest.NewRequest("GET", "/run/alpha/my-idea", nil))
	if rr.Code != http.StatusOK {
		t.Fatalf("want 200, got %d body=%s", rr.Code, rr.Body.String())
	}
	body := rr.Body.String()
	for _, want := range []string{
		`href="/run/alpha/my-idea/edit"`,
		`<form method="post" action="/run/alpha/my-idea/close"`,
		`>close idea</button>`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("body missing %q\n%s", want, body)
		}
	}
	if strings.Contains(body, "confirm(") || strings.Contains(body, "data-confirm") {
		t.Errorf("close action should not carry browser confirmation\n%s", body)
	}

	md, err := run.Load(root, "alpha", "my-idea")
	if err != nil {
		t.Fatal(err)
	}
	md.Status = run.StatusClosed
	if err := run.Save(root, md); err != nil {
		t.Fatal(err)
	}
	rr = httptest.NewRecorder()
	s.Handler().ServeHTTP(rr, httptest.NewRequest("GET", "/run/alpha/my-idea", nil))
	if rr.Code != http.StatusOK {
		t.Fatalf("want 200, got %d body=%s", rr.Code, rr.Body.String())
	}
	body = rr.Body.String()
	for _, want := range []string{
		`<form method="post" action="/run/alpha/my-idea/reopen"`,
		`>reopen idea</button>`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("body missing %q\n%s", want, body)
		}
	}
	for _, banned := range []string{
		`href="/run/alpha/my-idea/edit"`,
		`href="/run/alpha/my-idea/promote"`,
		`action="/run/alpha/my-idea/close"`,
	} {
		if strings.Contains(body, banned) {
			t.Errorf("closed idea page must not render %q\n%s", banned, body)
		}
	}
}

func TestIdeaCloseRouteClosesAndRedirects(t *testing.T) {
	root := newGitServeRoot(t)
	seedRun(t, root, "alpha", "my-idea", "idea")
	gittest.Commit(t, root, "seed idea")
	s := newTestServer(t, Options{Addr: "127.0.0.1:0", Root: root})

	req := httptest.NewRequest("POST", "/run/alpha/my-idea/close", strings.NewReader(""))
	rr := httptest.NewRecorder()
	s.Handler().ServeHTTP(rr, req)
	if rr.Code != http.StatusSeeOther {
		t.Fatalf("want 303, got %d body=%s", rr.Code, rr.Body.String())
	}
	if got := rr.Header().Get("Location"); got != "/run/alpha/my-idea" {
		t.Fatalf("Location=%q", got)
	}
	md, err := run.Load(root, "alpha", "my-idea")
	if err != nil {
		t.Fatal(err)
	}
	if md.Status != run.StatusClosed {
		t.Fatalf("status=%q, want closed", md.Status)
	}
}

func TestIdeaReopenRouteReopensAndRedirects(t *testing.T) {
	root := newGitServeRoot(t)
	seedRun(t, root, "alpha", "my-idea", "idea")
	md, err := run.Load(root, "alpha", "my-idea")
	if err != nil {
		t.Fatal(err)
	}
	md.Status = run.StatusClosed
	if err := run.Save(root, md); err != nil {
		t.Fatal(err)
	}
	gittest.Commit(t, root, "seed closed idea")
	s := newTestServer(t, Options{Addr: "127.0.0.1:0", Root: root})

	req := httptest.NewRequest("POST", "/run/alpha/my-idea/reopen", strings.NewReader(""))
	rr := httptest.NewRecorder()
	s.Handler().ServeHTTP(rr, req)
	if rr.Code != http.StatusSeeOther {
		t.Fatalf("want 303, got %d body=%s", rr.Code, rr.Body.String())
	}
	if got := rr.Header().Get("Location"); got != "/run/alpha/my-idea" {
		t.Fatalf("Location=%q", got)
	}
	md, err = run.Load(root, "alpha", "my-idea")
	if err != nil {
		t.Fatal(err)
	}
	if md.Status != run.StatusInProgress {
		t.Fatalf("status=%q, want in_progress", md.Status)
	}
}

func TestIdeaCloseAndReopenRoutesReturnConflictForStalePosts(t *testing.T) {
	root := newGitServeRoot(t)
	seedRun(t, root, "alpha", "my-idea", "idea")
	md, err := run.Load(root, "alpha", "my-idea")
	if err != nil {
		t.Fatal(err)
	}
	md.Status = run.StatusPromoted
	if err := run.Save(root, md); err != nil {
		t.Fatal(err)
	}
	gittest.Commit(t, root, "seed promoted idea")
	s := newTestServer(t, Options{Addr: "127.0.0.1:0", Root: root})

	for _, path := range []string{
		"/run/alpha/my-idea/close",
		"/run/alpha/my-idea/reopen",
	} {
		rr := httptest.NewRecorder()
		s.Handler().ServeHTTP(rr, httptest.NewRequest("POST", path, strings.NewReader("")))
		if rr.Code != http.StatusConflict {
			t.Fatalf("%s: want 409, got %d body=%s", path, rr.Code, rr.Body.String())
		}
	}
}

func newGitServeRoot(t *testing.T) string {
	t.Helper()
	root := t.TempDir()
	gittest.InitAt(t, root)
	gittest.Commit(t, root, "seed")
	return root
}

// TestUndeclaredWorkflowPageRendersNoChips: a workflow with no serve
// declaration (chat here) keeps today's read-only page — no spawn
// chips, no close chip — even though the workflow has a CLI close.
func TestUndeclaredWorkflowPageRendersNoChips(t *testing.T) {
	root := t.TempDir()
	seedRun(t, root, "alpha", "talk", "chat")
	s := newTestServer(t, Options{Addr: "127.0.0.1:0", Root: root})

	rr := httptest.NewRecorder()
	s.Handler().ServeHTTP(rr, httptest.NewRequest("GET", "/run/alpha/talk", nil))
	if rr.Code != http.StatusOK {
		t.Fatalf("want 200, got %d body=%s", rr.Code, rr.Body.String())
	}
	if strings.Contains(rr.Body.String(), `<section class="actions">`) {
		t.Errorf("undeclared workflow must render no action chips\n%s", rr.Body.String())
	}
}

// TestIdeaPageRendersTagChips: the tag chip is the dash face of `moe
// idea tag` — one chip per tag destination serve offers, and an untag
// chip once a tag is on. An already-tagged workflow drops its own chip:
// re-tagging it does nothing.
func TestIdeaPageRendersTagChips(t *testing.T) {
	root := t.TempDir()
	seedRun(t, root, "alpha", "my-idea", "idea")
	s := newTestServer(t, Options{Addr: "127.0.0.1:0", Root: root})

	rr := httptest.NewRecorder()
	s.Handler().ServeHTTP(rr, httptest.NewRequest("GET", "/run/alpha/my-idea", nil))
	body := rr.Body.String()
	if !strings.Contains(body, `action="/run/alpha/my-idea/tag?workflow=sdlc"`) {
		t.Errorf("untagged idea should offer the tag chip\n%s", body)
	}
	if strings.Contains(body, `action="/run/alpha/my-idea/untag"`) {
		t.Errorf("untagged idea should not offer untag\n%s", body)
	}

	md, err := run.Load(root, "alpha", "my-idea")
	if err != nil {
		t.Fatal(err)
	}
	md.PromoteTo = "sdlc"
	if err := run.Save(root, md); err != nil {
		t.Fatal(err)
	}
	rr = httptest.NewRecorder()
	s.Handler().ServeHTTP(rr, httptest.NewRequest("GET", "/run/alpha/my-idea", nil))
	body = rr.Body.String()
	if !strings.Contains(body, `action="/run/alpha/my-idea/untag"`) {
		t.Errorf("tagged idea should offer untag\n%s", body)
	}
	if strings.Contains(body, `action="/run/alpha/my-idea/tag?workflow=sdlc"`) {
		t.Errorf("tagged idea should not re-offer its own tag\n%s", body)
	}
}

// TestIdeaPageRendersDesignOnlyTagChip: the second chip is the
// phone-shaped middle rung — a licence to design and then hold, rather
// than to ship. Same route, one form value, so the pair is one write
// and the row always shows the states the idea is not in.
func TestIdeaPageRendersDesignOnlyTagChip(t *testing.T) {
	root := t.TempDir()
	seedRun(t, root, "alpha", "my-idea", "idea")
	s := newTestServer(t, Options{Addr: "127.0.0.1:0", Root: root})

	page := func() string {
		rr := httptest.NewRecorder()
		s.Handler().ServeHTTP(rr, httptest.NewRequest("GET", "/run/alpha/my-idea", nil))
		return rr.Body.String()
	}
	const plain = `action="/run/alpha/my-idea/tag?workflow=sdlc"`
	const designOnly = `action="/run/alpha/my-idea/tag?workflow=sdlc&amp;design_only=1"`

	body := page()
	if !strings.Contains(body, plain) || !strings.Contains(body, designOnly) {
		t.Errorf("untagged idea should offer both rungs\n%s", body)
	}
	if !strings.Contains(body, "tag sdlc, design only") {
		t.Errorf("design-only chip should say what it buys\n%s", body)
	}

	md, err := run.Load(root, "alpha", "my-idea")
	if err != nil {
		t.Fatal(err)
	}
	md.PromoteTo, md.DesignOnly = "sdlc", true
	if err := run.Save(root, md); err != nil {
		t.Fatal(err)
	}
	body = page()
	if strings.Contains(body, designOnly) {
		t.Errorf("a design-only idea should not re-offer the rung it is on\n%s", body)
	}
	if !strings.Contains(body, plain) {
		t.Errorf("a design-only idea should offer the plain ship licence\n%s", body)
	}
	if !strings.Contains(body, `action="/run/alpha/my-idea/untag"`) {
		t.Errorf("a design-only idea should offer untag\n%s", body)
	}
}

// TestIdeaTagChipsRenderUnarmed: tagging performs no motion — it
// parks a license the pulse acts on under its own consent — so the
// chips follow promote/edit/close rather than the dynamic-gated spawn
// trio.
func TestIdeaTagChipsRenderUnarmed(t *testing.T) {
	root := t.TempDir()
	seedRun(t, root, "alpha", "my-idea", "idea")
	s := newTestServer(t, Options{Addr: "127.0.0.1:0", Root: root})

	rr := httptest.NewRecorder()
	s.Handler().ServeHTTP(rr, httptest.NewRequest("GET", "/run/alpha/my-idea", nil))
	if !strings.Contains(rr.Body.String(), `action="/run/alpha/my-idea/tag?workflow=sdlc"`) {
		t.Errorf("an unarmed serve should still offer the tag chip\n%s", rr.Body.String())
	}
}

// TestIdeaTagRoutesWriteAndRedirect walks the round trip the chips
// drive: tag stamps promote_to, a replayed tag is still a 303 (the
// no-op commit isn't an error), and untag clears it again.
func TestIdeaTagRoutesWriteAndRedirect(t *testing.T) {
	root := newGitServeRoot(t)
	seedRun(t, root, "alpha", "my-idea", "idea")
	gittest.Commit(t, root, "seed idea")
	s := newTestServer(t, Options{Addr: "127.0.0.1:0", Root: root})

	post := func(path string) *httptest.ResponseRecorder {
		rr := httptest.NewRecorder()
		s.Handler().ServeHTTP(rr, httptest.NewRequest("POST", path, strings.NewReader("")))
		return rr
	}
	promoteTo := func() string {
		md, err := run.Load(root, "alpha", "my-idea")
		if err != nil {
			t.Fatal(err)
		}
		return md.PromoteTo
	}

	for _, path := range []string{
		"/run/alpha/my-idea/tag?workflow=sdlc",
		"/run/alpha/my-idea/tag?workflow=sdlc", // replay: already tagged
	} {
		rr := post(path)
		if rr.Code != http.StatusSeeOther {
			t.Fatalf("%s: want 303, got %d body=%s", path, rr.Code, rr.Body.String())
		}
		if got := rr.Header().Get("Location"); got != "/run/alpha/my-idea" {
			t.Fatalf("%s: Location=%q", path, got)
		}
		if got := promoteTo(); got != "sdlc" {
			t.Fatalf("%s: promote_to=%q, want sdlc", path, got)
		}
	}

	if rr := post("/run/alpha/my-idea/untag"); rr.Code != http.StatusSeeOther {
		t.Fatalf("untag: want 303, got %d body=%s", rr.Code, rr.Body.String())
	}
	if got := promoteTo(); got != "" {
		t.Fatalf("promote_to=%q after untag, want empty", got)
	}
}

// TestIdeaTagRouteCarriesDesignOnly walks the second chip's round trip:
// the same route with design_only=1 writes both fields, a plain re-tag
// clears the narrowing again (the tag is one claim, not two), and untag
// clears the pair.
func TestIdeaTagRouteCarriesDesignOnly(t *testing.T) {
	root := newGitServeRoot(t)
	seedRun(t, root, "alpha", "my-idea", "idea")
	gittest.Commit(t, root, "seed idea")
	s := newTestServer(t, Options{Addr: "127.0.0.1:0", Root: root})

	post := func(path string) {
		t.Helper()
		rr := httptest.NewRecorder()
		s.Handler().ServeHTTP(rr, httptest.NewRequest("POST", path, strings.NewReader("")))
		if rr.Code != http.StatusSeeOther {
			t.Fatalf("%s: want 303, got %d body=%s", path, rr.Code, rr.Body.String())
		}
	}
	state := func() (string, bool) {
		t.Helper()
		md, err := run.Load(root, "alpha", "my-idea")
		if err != nil {
			t.Fatal(err)
		}
		return md.PromoteTo, md.DesignOnly
	}

	post("/run/alpha/my-idea/tag?workflow=sdlc&design_only=1")
	if wf, only := state(); wf != "sdlc" || !only {
		t.Fatalf("after design-only tag: promote_to=%q design_only=%v, want sdlc/true", wf, only)
	}
	post("/run/alpha/my-idea/tag?workflow=sdlc")
	if wf, only := state(); wf != "sdlc" || only {
		t.Fatalf("after plain re-tag: promote_to=%q design_only=%v, want the narrowing cleared", wf, only)
	}
	post("/run/alpha/my-idea/tag?workflow=sdlc&design_only=1")
	post("/run/alpha/my-idea/untag")
	if wf, only := state(); wf != "" || only {
		t.Fatalf("after untag: promote_to=%q design_only=%v, want both cleared", wf, only)
	}
}

// TestIdeaTagRouteDefaultsToTheFormsFirstWorkflow: an absent workflow
// param takes the promote selector's default rather than untagging by
// accident.
func TestIdeaTagRouteDefaultsToTheFormsFirstWorkflow(t *testing.T) {
	root := newGitServeRoot(t)
	seedRun(t, root, "alpha", "my-idea", "idea")
	gittest.Commit(t, root, "seed idea")
	s := newTestServer(t, Options{Addr: "127.0.0.1:0", Root: root})

	rr := httptest.NewRecorder()
	s.Handler().ServeHTTP(rr, httptest.NewRequest("POST", "/run/alpha/my-idea/tag", strings.NewReader("")))
	if rr.Code != http.StatusSeeOther {
		t.Fatalf("want 303, got %d body=%s", rr.Code, rr.Body.String())
	}
	md, err := run.Load(root, "alpha", "my-idea")
	if err != nil {
		t.Fatal(err)
	}
	if md.PromoteTo != "sdlc" {
		t.Fatalf("promote_to=%q, want the selector default sdlc", md.PromoteTo)
	}
}

// The requested workflow must be one the selector offers. Local metadata
// edits and a terminal idea both make a tag request conflict.
func TestIdeaTagRouteRefusesUnknownWorkflowAndConflictingIdeas(t *testing.T) {
	root := newGitServeRoot(t)
	seedRun(t, root, "alpha", "my-idea", "idea")
	gittest.Commit(t, root, "seed idea")
	s := newTestServer(t, Options{Addr: "127.0.0.1:0", Root: root})

	rr := httptest.NewRecorder()
	s.Handler().ServeHTTP(rr, httptest.NewRequest("POST", "/run/alpha/my-idea/tag?workflow=nosuchflow", strings.NewReader("")))
	if rr.Code != http.StatusBadRequest {
		t.Fatalf("unknown workflow: want 400, got %d body=%s", rr.Code, rr.Body.String())
	}

	md, err := run.Load(root, "alpha", "my-idea")
	if err != nil {
		t.Fatal(err)
	}
	md.Agent = "codex"
	if err := run.Save(root, md); err != nil {
		t.Fatal(err)
	}
	postPath := "/run/alpha/my-idea/tag?workflow=sdlc"
	rr = httptest.NewRecorder()
	s.Handler().ServeHTTP(rr, httptest.NewRequest("POST", postPath, strings.NewReader("")))
	if rr.Code != http.StatusConflict || !strings.Contains(rr.Body.String(), "uncommitted edit in the checkout") {
		t.Fatalf("locally edited metadata: want 409, got %d body=%s", rr.Code, rr.Body.String())
	}

	md.Status = run.StatusPromoted
	if err := run.Save(root, md); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{
		"/run/alpha/my-idea/tag?workflow=sdlc",
		"/run/alpha/my-idea/untag",
	} {
		rr := httptest.NewRecorder()
		s.Handler().ServeHTTP(rr, httptest.NewRequest("POST", path, strings.NewReader("")))
		if rr.Code != http.StatusConflict {
			t.Fatalf("%s: want 409, got %d body=%s", path, rr.Code, rr.Body.String())
		}
	}
}

// TestNewDashVMCaptureSessionRowIsActive: the extra ACTIVE row an open
// `edit --chat` session earns a capture run needs no bespoke serve work
// — it files into .Active and links at /run/ like any other active row,
// while the capture run's standing INTENTS entry stays in its own
// bucket. This pins the generic path rather than adding one.
func TestNewDashVMCaptureSessionRowIsActive(t *testing.T) {
	now := time.Now().UTC()
	rows := []dash.Row{
		{Project: "tele", Run: "sharpen-me", Bucket: dash.BucketActiveRuns, When: now,
			Note: "intent:edit --chat [running]", Stage: dash.IntentDocID, RunningDoc: dash.IntentDocID},
		{Project: "tele", Run: "sharpen-me", Bucket: dash.BucketIntents, Note: "Sharpen me"},
	}
	vm := newDashVM(now, rows, 1, 1, nil, dash.CompletedCap)
	if len(vm.Active) != 1 {
		t.Fatalf("active len = %d, want 1", len(vm.Active))
	}
	if got := vm.Active[0].URL; got != "/run/tele/sharpen-me" {
		t.Errorf("url = %q, want /run/tele/sharpen-me", got)
	}
	if !strings.Contains(string(vm.Active[0].Note), "edit --chat") {
		t.Errorf("note = %q, want the resume verb", vm.Active[0].Note)
	}
	if len(vm.Intents) != 1 || vm.Intents[0].Run != "sharpen-me" {
		t.Errorf("intents = %+v, want the standing row intact", vm.Intents)
	}
}
