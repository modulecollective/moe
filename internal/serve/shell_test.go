package serve

import (
	"fmt"
	"html"
	"io/fs"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/modulecollective/moe/internal/dash"
	"github.com/modulecollective/moe/internal/git/gittest"
	"github.com/modulecollective/moe/internal/overrides"
)

// Lore and Usage sit in the main list after Projects. Recents is the
// last block before the foot.
func TestNavMainListCarriesLoreAndUsage(t *testing.T) {
	// /usage reads the journal, so the root is a repository.
	root := t.TempDir()
	gittest.InitAt(t, root)
	gittest.Commit(t, root, "seed")
	s := newTestServer(t, Options{Addr: "127.0.0.1:0", Root: root,
		GatherDash: func() ([]dash.Row, int, int, error) { return nil, 0, 0, nil }})
	for path, current := range map[string]string{"/lore": "/lore", "/usage": "/usage"} {
		body := getBody(t, s, path)
		nav := htmlSection(t, body, `<nav class="nav" id="nav" aria-label="Main">`, "</nav>")
		main := htmlSection(t, nav, "<ul>", "</ul>")
		assertInOrder(t, path+" main list", main, `href="/"`, `>Board</span>`, `href="/projects"`, `href="/lore"`, `href="/usage"`)
		if !strings.Contains(main, `href="`+current+`" aria-current="page"`) {
			t.Errorf("%s: aria-current is not on its own nav item:\n%s", path, main)
		}
		if strings.Contains(nav, "<h2>Library</h2>") {
			t.Errorf("%s nav still has a Library section:\n%s", path, nav)
		}
		_, afterRecents, ok := strings.Cut(nav, `id="nav-recents"`)
		if !ok {
			t.Fatalf("%s nav has no Recents", path)
		}
		_, tail, _ := strings.Cut(afterRecents, "</div>")
		if strings.Contains(tail, "nav-section") || !strings.Contains(strings.TrimSpace(tail), `<div class="nav-foot">`) {
			t.Errorf("%s: something other than the foot follows Recents:\n%s", path, tail)
		}
	}
}

// Recents is the twenty newest runs, open or finished; standing
// registrations (chores, intents) stay off it. While rows remain, a Show
// more link right after the list asks for twenty more through the page's
// own URL; View All is gone.
func TestNavRecentsCapAndShowMore(t *testing.T) {
	now := time.Now()
	buckets := []dash.Bucket{dash.BucketActiveRuns, dash.BucketBacklog, dash.BucketCompletedRuns}
	rows := []dash.Row{
		{Project: "alpha", Run: "chore", Bucket: dash.BucketChores, When: now.Add(time.Minute)},
		{Project: "alpha", Run: "intent", Bucket: dash.BucketIntents, When: now.Add(time.Minute)},
	}
	const total = 50
	for i := total - 1; i >= 0; i-- {
		rows = append(rows, dash.Row{Project: "alpha", Run: fmt.Sprintf("r%02d", i), Bucket: buckets[i%3], When: now.Add(-time.Duration(i) * time.Minute)})
	}
	newest := func(n int) []string {
		var out []string
		for i := range n {
			out = append(out, fmt.Sprintf(">alpha/r%02d<", i))
		}
		return out
	}
	more := regexp.MustCompile(`^\s*<a class="nav-item" id="nav-more" href="([^"]+)">Show more</a>\s*$`)
	for _, tc := range []struct {
		name, path string
		rows       []dash.Row
		want       []string
		next       string // the Show more href; "" for no link
	}{
		{name: "default", path: "/lore", rows: rows, want: newest(20), next: "/lore?recents=40"},
		{name: "default live", path: "/lore?live=1", rows: rows, want: newest(20), next: "/lore?recents=40"},
		{name: "board keeps its query", path: "/?completed=30", rows: rows, want: newest(20), next: "/?completed=30&recents=40"},
		{name: "expanded", path: "/lore?recents=40", rows: rows, want: newest(40), next: "/lore?recents=60"},
		{name: "expanded live keeps other params", path: "/lore?keep=yes&recents=40&live=1", rows: rows, want: newest(40), next: "/lore?keep=yes&recents=60"},
		{name: "cap at the row count", path: "/lore?recents=50", rows: rows, want: newest(total)},
		{name: "cap past the row count", path: "/lore?recents=500&live=1", rows: rows, want: newest(total)},
		{name: "unparseable", path: "/lore?recents=abc", rows: rows, want: newest(20), next: "/lore?recents=40"},
		{name: "zero", path: "/lore?recents=0", rows: rows, want: newest(20), next: "/lore?recents=40"},
		{name: "negative", path: "/lore?recents=-3&live=1", rows: rows, want: newest(20), next: "/lore?recents=40"},
		{name: "empty", path: "/lore", want: []string{">Nothing yet<"}},
		{name: "empty live", path: "/lore?live=1", want: []string{">Nothing yet<"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := newTestServer(t, Options{Root: t.TempDir(),
				GatherDash: func() ([]dash.Row, int, int, error) { return tc.rows, 1, 0, nil }})
			body := getBody(t, s, tc.path)
			recents := htmlSection(t, body, `id="nav-recents"`, "</div>")
			list := htmlSection(t, recents, "<ul>", "</ul>")
			if n := strings.Count(list, "<li"); n != len(tc.want) {
				t.Errorf("Recents has %d rows, want %d:\n%s", n, len(tc.want), list)
			}
			assertInOrder(t, "recents", list, tc.want...)
			if strings.Contains(list, "alpha/chore") || strings.Contains(list, "alpha/intent") {
				t.Errorf("Recents lists a chore or an intent:\n%s", list)
			}
			_, afterList, _ := strings.Cut(recents, "</ul>")
			m := more.FindStringSubmatch(afterList)
			switch {
			case tc.next == "" && strings.TrimSpace(afterList) != "":
				t.Errorf("Recents shows every row and should end at its list:\n%s", afterList)
			case tc.next != "" && m == nil:
				t.Errorf("Recents should have one Show more link right after its list:\n%s", afterList)
			case tc.next != "" && html.UnescapeString(m[1]) != tc.next:
				t.Errorf("Show more href = %q, want %q", html.UnescapeString(m[1]), tc.next)
			}
			if strings.Contains(body, "View All") {
				t.Errorf("View All is still rendered:\n%s", recents)
			}
		})
	}
	// A shell rendered in answer to a POST keeps the cap but offers no link
	// back to a URL that may have no GET.
	t.Run("POST render", func(t *testing.T) {
		s := newTestServer(t, Options{Root: t.TempDir(),
			GatherDash: func() ([]dash.Row, int, int, error) { return rows, 1, 0, nil }})
		vm := s.shell(httptest.NewRequest("POST", "/agent", nil), pageMeta{Title: "Agent default changed", Current: "serve"})
		if len(vm.Nav.Recents) != recentCap || vm.Nav.More != "" {
			t.Errorf("POST render: %d rows, More %q; want %d and none", len(vm.Nav.Recents), vm.Nav.More, recentCap)
		}
	})
}

// The nav is three blocks: the head and the foot, which stay put, and
// between them the one region that scrolls, holding search, the
// destinations and Recents.
func TestNavPinsHeadAndFootAroundOneScrollRegion(t *testing.T) {
	s := newTestServer(t, Options{Root: t.TempDir(),
		GatherDash: func() ([]dash.Row, int, int, error) { return nil, 0, 0, nil }})
	nav := htmlSection(t, getBody(t, s, "/lore"), `<nav class="nav" id="nav" aria-label="Main">`, "</nav>")
	// The nav's direct children are its divs at depth zero; nothing else
	// sits at that depth.
	type block struct {
		open  string
		inner string
	}
	var blocks []block
	tag := regexp.MustCompile(`<(/?)(div|form|ul)\b[^>]*>`)
	depth, from, open := 0, 0, ""
	for _, loc := range tag.FindAllStringSubmatchIndex(nav, -1) {
		closing := loc[3] > loc[2]
		if !closing {
			if depth == 0 {
				open, from = nav[loc[0]:loc[1]], loc[1]
			}
			depth++
			continue
		}
		depth--
		if depth == 0 {
			blocks = append(blocks, block{open, nav[from:loc[0]]})
		}
	}
	var opens []string
	for _, b := range blocks {
		opens = append(opens, b.open)
	}
	want := []string{`<div class="nav-head">`, `<div class="nav-scroll">`, `<div class="nav-foot">`}
	if strings.Join(opens, "\n") != strings.Join(want, "\n") {
		t.Fatalf("nav children = %q, want %q", opens, want)
	}
	assertInOrder(t, "scroll region", blocks[1].inner, `<form class="nav-search"`, `href="/projects"`, `id="nav-recents"`)
	if !strings.Contains(blocks[2].inner, `id="nav-status"`) {
		t.Errorf("the serve status is not in the foot:\n%s", blocks[2].inner)
	}
	if !strings.Contains(blocks[0].inner, "MINISTRY OF EVERYTHING") {
		t.Errorf("the wordmark is not in the head:\n%s", blocks[0].inner)
	}
}

func TestShellStylesForRecentsRailAndTopBar(t *testing.T) {
	scopes := cssScopes(t, "style.css")
	top, wide, narrow := scopes[""], scopes[wideMedia], scopes[narrowMedia]
	if len(wide) == 0 || len(narrow) == 0 {
		t.Fatalf("no wide or narrow block read: %v", scopes)
	}
	// Only the region between the head and the foot scrolls: it takes the
	// height left over and can shrink below its content, and the nav itself
	// never scrolls, so the head and the foot stay at its edges.
	if r, ok := hasSelector(top, ".nav-scroll"); !ok || !strings.Contains(r.Body, "overflow-y: auto") ||
		!strings.Contains(r.Body, "min-height: 0") || !strings.Contains(r.Body, "flex: 1 1 auto") {
		t.Errorf("the region between the head and the foot should scroll: %+v", r)
	}
	for _, sel := range []string{".nav-head", ".nav-foot"} {
		if r, ok := hasSelector(top, sel); !ok || !strings.Contains(r.Body, "flex: none") {
			t.Errorf("%s should not shrink: %+v", sel, r)
		}
	}
	for scope, rules := range scopes {
		for _, rule := range rules {
			for _, sel := range rule.Selectors {
				if strings.HasSuffix(sel, ".nav") && strings.Contains(rule.Body, "overflow") {
					t.Errorf("the nav itself should not scroll in %q: %+v", scope, rule)
				}
			}
		}
	}
	if r, ok := hasSelector(wide, ".nav"); !ok || !strings.Contains(r.Body, "position: sticky") || !strings.Contains(r.Body, "height: 100dvh") {
		t.Errorf("the wide nav should stick within the viewport: %+v", r)
	}
	if r, ok := hasSelector(narrow, "html.js .nav"); !ok || !strings.Contains(r.Body, "position: fixed") || !strings.Contains(r.Body, "inset: 0 auto 0 0") {
		t.Errorf("the narrow drawer should be fixed to the viewport top and bottom: %+v", r)
	}
	if r, ok := hasSelector(wide, "html.rail .serve-status .line"); !ok || !strings.Contains(r.Body, "justify-content: center") {
		t.Errorf("the rail should centre the serve-status dot: %+v", r)
	}
	recentsConstraint := regexp.MustCompile(`(?:^|;)\s*(?:(?:min-|max-)?height|overflow(?:-[xy])?|flex(?:-basis|-shrink)?)\s*:`)
	for scope, rules := range scopes {
		for _, rule := range rules {
			for _, sel := range rule.Selectors {
				if (strings.HasSuffix(sel, ".nav-recents") || strings.HasSuffix(sel, ".nav-recents ul")) && recentsConstraint.MatchString(rule.Body) {
					t.Errorf("Recents should grow with its list in %q: %+v", scope, rule)
				}
			}
		}
		if _, ok := hasSelector(rules, ".topbar-title"); ok {
			t.Errorf("a .topbar-title rule remains in %q", scope)
		}
		if _, ok := hasSelector(rules, ".docket-add"); ok {
			t.Errorf("a .docket-add rule remains in %q", scope)
		}
	}
	if r, ok := hasSelector(narrow, "html.js .wordmark-full"); !ok || !strings.Contains(r.Body, "3.3vw") {
		t.Errorf("the narrow wordmark should scale with the viewport: %+v", r)
	}
	if r, ok := hasSelector(narrow, "html.js .topbar"); !ok || !strings.Contains(r.Body, "display: flex") ||
		!strings.Contains(r.Body, "gap: .5rem") || !strings.Contains(r.Body, "align-items: center") || strings.Contains(r.Body, "justify-content:") {
		t.Errorf("the top bar should start at the left with a half-rem gap: %+v", r)
	}
	// The operator asked for the wordmark centred once New run took the
	// bar's right edge (moe/ux-session): equal-width buttons either side,
	// auto margins on the wordmark.
	if r, ok := hasSelector(narrow, "html.js .topbar .wordmark"); !ok || !strings.Contains(r.Body, "margin-inline: auto") {
		t.Errorf("the top bar wordmark should be centred: %+v", r)
	}
	// On a phone New run is the bar's right-edge button, and the Board's
	// own button row goes, so its title stands alone.
	if _, ok := hasSelector(narrow, ".topbar-new"); !ok {
		t.Error("the top bar's New run has no narrow rule")
	}
	if r, ok := hasSelector(narrow, "html.js .board-actions"); !ok || !strings.Contains(r.Body, "display: none") {
		t.Errorf("the narrow Board should drop its button row: %+v", r)
	}
	// Row badges sit outside the meta column, so it holds only dot, word,
	// stage and age: their own line under it on a phone, just left of it on
	// wide screens. The state word never wraps away from its dot.
	if r, ok := hasSelector(top, ".row .row-badges"); !ok || !strings.Contains(r.Body, "flex-basis: 100%") || !strings.Contains(r.Body, "order: 4") {
		t.Errorf("narrow row badges should take their own line below the meta: %+v", r)
	}
	if r, ok := hasSelector(scopes["(min-width: 48rem)"], ".row .row-badges"); !ok || !strings.Contains(r.Body, "order: 3") || !strings.Contains(r.Body, "margin-left: auto") {
		t.Errorf("wide row badges should sit just left of the meta column: %+v", r)
	}
	if r, ok := hasSelector(top, ".row .status-label"); !ok || !strings.Contains(r.Body, "white-space: nowrap") {
		t.Errorf("a row's state word should not wrap: %+v", r)
	}
	if _, ok := hasSelector(wide, "html.js .board-actions"); ok {
		t.Error("the wide Board should keep its New run button")
	}
}

// The status tooltip uses the state word and any status details in
// both full and live responses.
func TestNavStatusTitleIsTheStatus(t *testing.T) {
	s := newTestServer(t, Options{Addr: "127.0.0.1:0", Root: t.TempDir(),
		GatherDash: func() ([]dash.Row, int, int, error) { return nil, 0, 0, nil }})
	for _, path := range []string{"/lore", "/lore?live=1"} {
		link := htmlSection(t, getBody(t, s, path), `<a class="serve-status"`, ">")
		if !strings.Contains(link, `title="Unarmed"`) {
			t.Errorf("%s: unarmed status title: %s", path, link)
		}
	}

	armed := armedServer(t, true)
	if _, err := overrides.SetRidesPaused(armed.opts.Root, true, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := overrides.SetAgent(armed.opts.Root, "claude", nil); err != nil {
		t.Fatal(err)
	}
	armed.staleSnapshot()
	for _, path := range []string{"/lore", "/lore?live=1"} {
		body := getBody(t, armed, path)
		link := htmlSection(t, body, `<a class="serve-status"`, "</a>")
		title := regexp.MustCompile(`title="([^"]*)"`).FindStringSubmatch(link)
		if title == nil {
			t.Fatalf("%s: no title on the status link: %s", path, link)
		}
		parts := []string{"Armed"}
		for _, m := range regexp.MustCompile(`<span class="muted">([^<]+)</span>`).FindAllStringSubmatch(link, -1) {
			parts = append(parts, m[1])
		}
		if want := strings.Join(parts, " · "); title[1] != want {
			t.Errorf("%s: title %q, want the printed lines %q", path, title[1], want)
		}
		for _, want := range []string{"Armed · ", "Rides paused", "Claude default"} {
			if !strings.Contains(title[1], want) {
				t.Errorf("%s: title %q lacks %q", path, title[1], want)
			}
		}
		if strings.Contains(link, "Serve status") {
			t.Errorf("%s: the fixed tooltip remains: %s", path, link)
		}
	}
}

// The nav head carries the full wordmark. Rail mode keeps the rail button
// visible in the foot row and hides the theme switch.
func TestNavHeadWordmarkAndFootRailButton(t *testing.T) {
	s := newTestServer(t, Options{Addr: "127.0.0.1:0", Root: t.TempDir(),
		GatherDash: func() ([]dash.Row, int, int, error) { return nil, 0, 0, nil },
	})
	rr := httptest.NewRecorder()
	s.Handler().ServeHTTP(rr, httptest.NewRequest("GET", "/", nil))
	body := rr.Body.String()
	head := htmlSection(t, body, `<div class="nav-head">`, "</div>")
	if !strings.Contains(head, `<span class="art">▓▒░</span> MINISTRY OF EVERYTHING <span class="art">░▒▓</span>`) {
		t.Errorf("nav head lacks the full wordmark: %s", head)
	}
	if strings.Contains(head, `id="nav-rail"`) || !strings.Contains(head, `id="nav-close"`) {
		t.Errorf("nav head should hold the drawer close and not the rail button: %s", head)
	}
	foot := htmlSection(t, body, `<div class="foot-row">`, "</div>\n    </div>")
	rail, theme := strings.Index(foot, `id="nav-rail"`), strings.Index(foot, `aria-label="Theme"`)
	if rail < 0 || theme < 0 || rail > theme {
		t.Errorf("foot row wants the rail button, then the labelled theme switch: %s", foot)
	}
	if strings.Contains(body, "<span>Theme</span>") {
		t.Error("the visible Theme word is still rendered")
	}
	topbar := htmlSection(t, body, `<header class="topbar">`, "</header>")
	if !strings.Contains(topbar, `<a class="wordmark wordmark-full" href="/"><span class="art">▓▒░</span> MINISTRY OF EVERYTHING <span class="art">░▒▓</span></a>`) {
		t.Errorf("the top bar should carry the full wordmark: %s", topbar)
	}
	if !strings.Contains(topbar, `<a class="icon-btn topbar-new" href="/run/new" aria-label="New run"`) {
		t.Errorf("the top bar should carry New run: %s", topbar)
	}
	if strings.Contains(topbar, "> MoE <") || strings.Contains(topbar, "topbar-title") {
		t.Errorf("the top bar keeps the short wordmark or a page title: %s", topbar)
	}

	style := cssRules(t, "style.css")
	for _, r := range style {
		if !strings.Contains(r.Body, "display: none") {
			continue
		}
		for _, sel := range r.Selectors {
			if strings.HasPrefix(sel, "html.rail") && (strings.Contains(sel, "foot-row") || strings.Contains(sel, "nav-rail") || strings.HasSuffix(sel, ".nav-foot")) {
				t.Errorf("rail mode hides the rail button's row: %s", sel)
			}
		}
	}
	if r, ok := hasSelector(style, "html.rail #theme-toggle"); !ok || !strings.Contains(r.Body, "display: none") {
		t.Error("rail mode should hide the theme switch alone")
	}
	if r, ok := hasSelector(style, ".wordmark"); !ok || !strings.Contains(r.Body, "color: var(--amber)") {
		t.Errorf("the wordmark should be amber throughout: %+v", r)
	}
	wide := false
	for _, r := range style {
		for _, sel := range r.Selectors {
			if sel == ".app" && strings.Contains(r.Body, "grid-template-columns: max-content minmax(0, 1fr)") {
				wide = true
			}
		}
	}
	if !wide {
		t.Error("the expanded nav column should size to its content, not a fixed --nav-w")
	}
	if r, ok := hasSelector(style, "html:not(.rail) .nav > :not(.nav-head)"); !ok || !strings.Contains(r.Body, "contain: inline-size") {
		t.Error("nav blocks other than the head must not widen the column")
	}
}

// The ship route and default agent each have one selected segment.
// The browser marks the current theme, and rides have a pause switch.
func TestTogglesRenderOneCurrentSegment(t *testing.T) {
	s := sampleBoardServer(t)
	check := func(path, id, action string) {
		t.Helper()
		ctl := htmlSection(t, getBody(t, s, path), `id="`+id+`"`, "</div>")
		if n := strings.Count(ctl, `aria-pressed="true"`); n != 1 {
			t.Errorf("%s %s: %d current segments", path, id, n)
		}
		if action != "" && (!strings.Contains(ctl, `action="`+action+`"`) || !strings.Contains(ctl, `type="submit"`)) {
			t.Errorf("%s %s: segments do not post to %s: %s", path, id, action, ctl)
		}
	}
	check("/projects/alpha", "project-ship", "/projects/alpha/ship")
	check("/serve", "agent-default", "/agent")
	// Theme is client state: two segments, the current one marked by script.
	if theme := htmlSection(t, getBody(t, s, "/"), `id="theme-toggle"`, "</div>"); strings.Count(theme, "data-theme-set=") != 2 {
		t.Errorf("theme toggle: %s", theme)
	}
	if !strings.Contains(getBody(t, s, "/static/live.js"), "aria-pressed") {
		t.Error("live.js does not mark the current theme")
	}
	sw := htmlSection(t, getBody(t, s, "/serve"), `id="serve-pause"`, "</div>")
	if !strings.Contains(sw, `role="switch" aria-checked="true"`) || !strings.Contains(sw, `action="/serve/pause"`) {
		t.Errorf("rides switch: %s", sw)
	}
}

// TestFirstPartyBytesStayInBudget: the shell's own bytes, from the
// embedded files, stay under 60 KB for any page and 120 KB with chat's
// script and sheet; no font or image request beyond the favicon.
func TestFirstPartyBytesStayInBudget(t *testing.T) {
	size := func(name string) int {
		t.Helper()
		b, err := fs.ReadFile(assets, name)
		if err != nil {
			t.Fatal(err)
		}
		return len(b)
	}
	s := sampleBoardServer(t)
	page := size("static/style.css") + size("static/live.js") + len(getBody(t, s, "/"))
	chat := page + size("static/copy.js") + size("static/moe.js") + size("static/moe.css")
	t.Logf("board page %d bytes, chat %d bytes; Board-only board.css %d and docket.js %d bytes", page, chat, size("static/board.css"), size("static/docket.js"))
	if page > 60<<10 {
		t.Errorf("a page costs %d bytes, over 60 KB", page)
	}
	if chat > 120<<10 {
		t.Errorf("chat costs %d bytes, over 120 KB", chat)
	}
	for _, path := range []string{"/", "/chat", "/run/alpha/fix-it"} {
		body := getBody(t, s, path)
		for _, m := range regexp.MustCompile(`(?:src|href)="(/static/[^"]+)"`).FindAllStringSubmatch(body, -1) {
			switch m[1] {
			case "/static/style.css", "/static/live.js", "/static/copy.js", "/static/moe.js", "/static/moe.css", "/static/favicon.svg", "/static/docket.js":
			case "/static/board.css":
				// The Board's Docket and Backlog sheet, on the Board only.
				if path != "/" {
					t.Errorf("%s requests %s", path, m[1])
				}
			case "/static/run.css", "/static/run.js":
				// The staged run header's sheet and script, on its page only.
				if !strings.HasPrefix(path, "/run/") {
					t.Errorf("%s requests %s", path, m[1])
				}
			default:
				t.Errorf("%s requests %s", path, m[1])
			}
		}
		if strings.Contains(body, "@font-face") || strings.Contains(body, "<img") {
			t.Errorf("%s requests a font or image", path)
		}
	}
}

// Every scroller gets the thin, trackless bar: one top-level `*` rule
// carries it (scrollbar-width does not inherit), and no other rule in
// either stylesheet sets its own.
func TestScrollbarsAreThinAndTrackless(t *testing.T) {
	var star []map[string]string
	for _, r := range cssScopes(t, "style.css")[""] {
		if len(r.Selectors) == 1 && r.Selectors[0] == "*" {
			star = append(star, cssDecls(r.Body))
		}
	}
	if len(star) != 1 {
		t.Fatalf("want one top-level * rule in style.css, got %d", len(star))
	}
	if got := star[0]["scrollbar-width"]; got != "thin" {
		t.Errorf("scrollbar-width = %q, want thin", got)
	}
	color := star[0]["scrollbar-color"]
	if !strings.HasSuffix(color, ") transparent") || !strings.Contains(color, "var(--muted)") {
		t.Errorf("scrollbar-color = %q, want a --muted thumb on a transparent track", color)
	}
	for _, name := range []string{"style.css", "moe.css"} {
		for scope, rules := range cssScopes(t, name) {
			for _, r := range rules {
				if strings.Contains(strings.Join(r.Selectors, ","), "scrollbar") {
					t.Errorf("%s %q: a scrollbar pseudo-element rule: %v", name, scope, r.Selectors)
				}
				if len(r.Selectors) == 1 && r.Selectors[0] == "*" && scope == "" && name == "style.css" {
					continue
				}
				d := cssDecls(r.Body)
				for _, p := range []string{"scrollbar-width", "scrollbar-color"} {
					if v, ok := d[p]; ok {
						t.Errorf("%s %q %v sets its own %s: %s", name, scope, r.Selectors, p, v)
					}
				}
			}
		}
	}
}

// Every text control renders at 16px or more, or iOS zooms the page when
// it takes focus. One top-level rule in style.css carries the size, and
// no other rule that targets a control sets font-size or the font
// shorthand, which would beat the element selector and reset it.
func TestTextControlsSizeFromOneRule(t *testing.T) {
	var carriers []cssRule
	for _, r := range cssScopes(t, "style.css")[""] {
		if strings.Join(r.Selectors, ",") == "input,textarea,select" {
			carriers = append(carriers, r)
		}
	}
	if len(carriers) != 1 {
		t.Errorf("want one top-level input, textarea, select rule in style.css, got %d", len(carriers))
	} else if got := cssDecls(carriers[0].Body)["font-size"]; got != "max(1rem, 16px)" {
		t.Errorf("carrier font-size = %q, want max(1rem, 16px)", got)
	}
	compound := regexp.MustCompile(`[ >+~]+`)
	control := regexp.MustCompile(`^(input|textarea|select)([^-\w]|$)|\.field([^-\w]|$)`)
	for _, name := range []string{"style.css", "moe.css", "rail.css", "canvas.css", "diff.css", "run.css"} {
		for scope, rules := range cssScopes(t, name) {
			for _, r := range rules {
				if name == "style.css" && scope == "" && strings.Join(r.Selectors, ",") == "input,textarea,select" {
					continue
				}
				targets := false
				for _, sel := range r.Selectors {
					parts := compound.Split(sel, -1)
					if control.MatchString(parts[len(parts)-1]) {
						targets = true
					}
				}
				if !targets {
					continue
				}
				d := cssDecls(r.Body)
				for _, p := range []string{"font-size", "font"} {
					if v, ok := d[p]; ok {
						t.Errorf("%s %q %v sizes a text control with %s: %s", name, scope, r.Selectors, p, v)
					}
				}
			}
		}
	}
}
