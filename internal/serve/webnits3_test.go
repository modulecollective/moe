package serve

import (
	"fmt"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/modulecollective/moe/internal/dash"
	"github.com/modulecollective/moe/internal/git/gittest"
	"github.com/modulecollective/moe/internal/overrides"
)

// cssScopes reads an embedded stylesheet as rules grouped by where they
// sit: "" for the top level, else the @media condition ("(min-width:
// 64rem)"). Two blocks with one condition share a key. An assertion then
// names the block a rule must live in, not just the selector.
func cssScopes(t *testing.T, name string) map[string][]cssRule {
	t.Helper()
	b, err := assets.ReadFile("static/" + name)
	if err != nil {
		t.Fatal(err)
	}
	src := regexp.MustCompile(`(?s)/\*.*?\*/`).ReplaceAllString(string(b), "")
	parse := func(text string) []cssRule {
		var out []cssRule
		for _, m := range cssRuleRE.FindAllStringSubmatch(text, -1) {
			var sels []string
			for s := range strings.SplitSeq(m[1], ",") {
				sels = append(sels, strings.Join(strings.Fields(s), " "))
			}
			out = append(out, cssRule{Selectors: sels, Body: m[2]})
		}
		return out
	}
	scopes := map[string][]cssRule{}
	var top strings.Builder
	for {
		i := strings.Index(src, "@media")
		if i < 0 {
			top.WriteString(src)
			break
		}
		top.WriteString(src[:i])
		open := strings.Index(src[i:], "{") + i
		cond := strings.TrimSpace(strings.TrimPrefix(src[i:open], "@media"))
		depth, end := 0, -1
		for j := open; j < len(src); j++ {
			switch src[j] {
			case '{':
				depth++
			case '}':
				depth--
			}
			if depth == 0 {
				end = j
				break
			}
		}
		if end < 0 {
			t.Fatalf("unclosed @media %s in %s", cond, name)
		}
		scopes[cond] = append(scopes[cond], parse(src[open+1:end])...)
		src = src[end+1:]
	}
	scopes[""] = parse(top.String())
	return scopes
}

const (
	wideMedia   = "(min-width: 64rem)"
	narrowMedia = "(max-width: 63.99rem)"
)

// Nit 8: Lore and Usage sit in the main list after Projects; the nav has
// no Library heading, and Recents is the last block before the foot.
func TestNavMainListCarriesLoreAndUsage(t *testing.T) {
	// /usage reads the journal, so the root is a repository.
	root := t.TempDir()
	gittest.InitAt(t, root)
	gittest.Commit(t, root, "seed")
	s := newTestServer(t, Options{Addr: "127.0.0.1:0", Root: root,
		GatherDash: func(string) ([]dash.Row, int, int, []int, error) { return nil, 0, 0, nil, nil }})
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

func TestNavRecentsListsThirtyAndLinksToBoard(t *testing.T) {
	now := time.Now()
	var rows []dash.Row
	for i := 39; i >= 0; i-- {
		rows = append(rows, dash.Row{Project: "alpha", Run: fmt.Sprintf("r%02d", i), Bucket: dash.BucketCompletedRuns, When: now.Add(-time.Duration(i) * time.Minute)})
	}
	var newest []string
	for i := range 30 {
		newest = append(newest, fmt.Sprintf(">alpha/r%02d<", i))
	}
	boardLink := regexp.MustCompile(`^\s*<a\b[^>]*\s+href="/"[^>]*>View All</a>\s*$`)
	for _, tc := range []struct {
		name string
		rows []dash.Row
		want []string
	}{
		{name: "populated", rows: rows, want: newest},
		{name: "empty", want: []string{">No runs yet<"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := newTestServer(t, Options{Root: t.TempDir(),
				GatherDash: func(string) ([]dash.Row, int, int, []int, error) { return tc.rows, 1, 0, nil, nil }})
			for _, path := range []string{"/lore", "/lore?live=1"} {
				t.Run(path, func(t *testing.T) {
					recents := htmlSection(t, getBody(t, s, path), `id="nav-recents"`, "</div>")
					list := htmlSection(t, recents, "<ul>", "</ul>")
					if n := strings.Count(list, "<li"); n != len(tc.want) {
						t.Errorf("Recents has %d rows, want %d:\n%s", n, len(tc.want), list)
					}
					assertInOrder(t, "recents", list, tc.want...)
					_, afterList, _ := strings.Cut(recents, "</ul>")
					if !boardLink.MatchString(afterList) || strings.Count(recents, ">View All</a>") != 1 {
						t.Errorf("Recents should have one View All link to the Board immediately after its list:\n%s", recents)
					}
				})
			}
		})
	}
}

func TestShellStylesForRecentsRailAndTopBar(t *testing.T) {
	scopes := cssScopes(t, "style.css")
	top, wide, narrow := scopes[""], scopes[wideMedia], scopes[narrowMedia]
	if len(wide) == 0 || len(narrow) == 0 {
		t.Fatalf("no wide or narrow block read: %v", scopes)
	}
	if r, ok := hasSelector(top, ".nav"); !ok || !strings.Contains(r.Body, "overflow-y: auto") {
		t.Errorf("the nav should scroll: %+v", r)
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
	if r, ok := hasSelector(narrow, "html.js .topbar .wordmark"); ok && strings.Contains(r.Body, "justify-self: center") {
		t.Errorf("the top bar wordmark should sit beside the menu: %+v", r)
	}
}

// Nit 5 and 11 in the stylesheet: the drop indicator has an after form, and
// each docket entry is a grid whose buttons take their own column on a wide
// screen.
func TestDocketRowStyles(t *testing.T) {
	scopes := cssScopes(t, "style.css")
	top := scopes[""]
	if r, ok := hasSelector(top, ".docket-row.drop-after"); !ok || !strings.Contains(r.Body, "inset 0 -2px") {
		t.Errorf("no drop-after indicator: %+v", r)
	}
	if r, ok := hasSelector(top, "#docket"); !ok || !strings.Contains(r.Body, "padding-bottom") {
		t.Errorf("the docket section needs a bottom drop target: %+v", r)
	}
	if r, ok := hasSelector(top, ".docket-rows .docket-row"); !ok || !strings.Contains(r.Body, "display: grid") {
		t.Errorf("docket rows should be a grid: %+v", r)
	}
	found := false
	for _, r := range scopes["(min-width: 48rem)"] {
		for _, sel := range r.Selectors {
			if sel == ".docket-actions" && strings.Contains(r.Body, "grid-column: 3") {
				found = true
			}
		}
	}
	if !found {
		t.Error("on a wide screen the docket buttons should take the third column")
	}
}

// Nit 9: the status link's tooltip is the status itself, the state word
// alone when nothing else is set, and the live fragment carries it too.
func TestNavStatusTitleIsTheStatus(t *testing.T) {
	s := newTestServer(t, Options{Addr: "127.0.0.1:0", Root: t.TempDir(),
		GatherDash: func(string) ([]dash.Row, int, int, []int, error) { return nil, 0, 0, nil, nil }})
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

// Nit 12: a run is never shown by its bare slug. The run page's heading,
// its composer hint and its document title carry the project; so does a
// chore page.
func TestRunPageNamesTheProject(t *testing.T) {
	s, _ := docketServer(t, &docketFake{view: DocketView{Hash: "h1"}}, nil)
	body := getBody(t, s, "/run/alpha/fix-it")
	for _, want := range []string{
		`<h1 class="mono">alpha/fix-it</h1>`,
		`placeholder="Message MoE about alpha/fix-it"`,
		`<title>alpha/fix-it · MoE</title>`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("run page lacks %s", want)
		}
	}
	if strings.Contains(body, `<h1 class="mono">fix-it</h1>`) || strings.Contains(body, "Message MoE about fix-it") {
		t.Error("run page still shows the bare slug")
	}
}
