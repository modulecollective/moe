package serve

import (
	"io/fs"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/modulecollective/moe/internal/dash"
)

var (
	hiddenBlockRE = regexp.MustCompile(`(?s)<(script|style|svg|code|pre|title)\b.*?</(script|style|svg|code|pre|title)>`)
	// Identifiers keep their exact spelling: slugs, mono ids, crumbs and
	// nav entries that name a run.
	identRE      = regexp.MustCompile(`(?s)<(a|span|h1)\b[^>]*class="(?:[^"]*\s)?(slug|mono|label)(?:\s[^"]*)?"[^>]*>.*?</(a|span|h1)>`)
	tagRE        = regexp.MustCompile(`<[^>]*>`)
	parenCountRE = regexp.MustCompile(`\(\d+\)`)
	underscoreRE = regexp.MustCompile(`\b[A-Za-z]+_[A-Za-z_]+\b`)
)

// visibleText is what a reader sees: tags, titles, scripts and identifiers
// stripped.
func visibleText(body string) string {
	body = hiddenBlockRE.ReplaceAllString(body, " ")
	body = identRE.ReplaceAllString(body, " ")
	return tagRE.ReplaceAllString(body, " ")
}

func wordsServer(t *testing.T) *Server {
	t.Helper()
	root := t.TempDir()
	seedRun(t, root, "alpha", "fix-it", "sdlc")
	seedRun(t, root, "alpha", "my-idea", "idea")
	now := time.Now()
	return newTestServer(t, Options{Addr: "127.0.0.1:0", Root: root, Dynamic: true,
		GatherDash: func(string) ([]dash.Row, int, int, []int, error) {
			return []dash.Row{
				{Project: "alpha", Run: "fix-it", Workflow: "sdlc", Bucket: dash.BucketActiveRuns, Control: "handed_off · waiting_for_operator", When: now.Add(-3 * time.Minute)},
				{Project: "alpha", Run: "my-idea", Workflow: "idea", Bucket: dash.BucketBacklog, When: now.Add(-50 * time.Hour)},
				{Project: "alpha", Run: "done", Workflow: "sdlc", Bucket: dash.BucketCompletedRuns, When: now.Add(-30 * 24 * time.Hour)},
			}, 1, 1, nil, nil
		},
	})
}

// TestWordsFollowTheRules renders every full page and asserts over what a
// reader sees: no "(none)", no parenthesised count, no underscore outside
// an identifier, and none of the replaced labels.
func TestWordsFollowTheRules(t *testing.T) {
	s := wordsServer(t)
	retired := []string{"(none)", "(nothing waiting)", "Exchange details", "Read full original message", "Discard local retry",
		"Retry send", "Unconfirmed send", "nothing yet", "dark mode", "light mode", "asked you", "awaiting pickup",
		"your answer, in prose", "Reason (optional)", "Pause for 24 hours", "Return to stylesheet", "Use Codex for 24h",
		"close idea", "advance past", "tag sdlc", "Loading history", "Enter to send", "New messages", "Waiting for admission"}
	for _, path := range []string{"/", "/projects", "/projects/alpha", "/serve", "/input", "/run/alpha/fix-it", "/run/alpha/my-idea",
		"/search", "/search?q=fix", "/lore", "/idea/new", "/intent/new", "/chat"} {
		text := visibleText(getBody(t, s, path))
		for _, old := range retired {
			if strings.Contains(text, old) {
				t.Errorf("%s still says %q", path, old)
			}
		}
		if m := parenCountRE.FindString(text); m != "" {
			t.Errorf("%s has a parenthesised count %q", path, m)
		}
		if m := underscoreRE.FindString(text); m != "" {
			t.Errorf("%s shows an underscore in %q", path, m)
		}
	}
	// The fixed strings, where they appear.
	for path, wants := range map[string][]string{
		"/":                 {"Active", "Backlog"},
		"/projects/alpha":   {"No intents", "No chores"},
		"/serve":            {"Armed", "Next sweep", "Automatic sweeps", "Agent default", "Stylesheet", "Claude", "Codex", "No sweeps yet"},
		"/input":            {"No questions"},
		"/run/alpha/fix-it": {"Close", "Advance"},
		"/chat":             {"What would you like to work on?", "Not sent", "Discard"},
	} {
		text := visibleText(getBody(t, s, path))
		for _, want := range wants {
			if !strings.Contains(text, want) {
				t.Errorf("%s lacks %q", path, want)
			}
		}
	}
	// The run row's overlay reads in words.
	if row := htmlSection(t, getBody(t, s, "/"), `href="/run/alpha/fix-it">`, "</li>"); !strings.Contains(row, ">Handed off<") || !strings.Contains(row, "waiting for operator") {
		t.Errorf("overlay status: %s", row)
	}
	// Placeholders name the destination.
	for path, want := range map[string]string{"/chat": `placeholder="Message MoE"`, "/run/alpha/fix-it": `placeholder="Message MoE about fix-it"`, "/projects/alpha": `placeholder="Message MoE about alpha"`} {
		if !strings.Contains(getBody(t, s, path), want) {
			t.Errorf("%s lacks %s", path, want)
		}
	}
}

func TestDisplayStatusCoversEveryPhase(t *testing.T) {
	for _, p := range phaseWords {
		got := displayStatus(p.prefix + " 3m ago")
		if got.Label != p.label || got.Dot != p.dot || got.Detail != "3m ago" {
			t.Errorf("%q = %+v", p.prefix, got)
		}
		if strings.Contains(got.Label, "_") || strings.ToUpper(got.Label[:1]) != got.Label[:1] {
			t.Errorf("%q label %q is not sentence case without underscores", p.prefix, got.Label)
		}
	}
	for raw, want := range map[string]statusVM{
		"":                                    {},
		"handed_off · waiting_for_operator":   {Label: "Handed off", Dot: "dot-warn", Detail: "waiting for operator"},
		"automatic merge held — sign-off":     {Label: "Merge held", Dot: "dot-warn", Detail: "sign-off"},
		"something_new happened · extra_bits": {Label: "Something new happened", Dot: "dot-idle", Detail: "extra bits"},
		"in_progress":                         {Label: "Active", Dot: "dot-idle"},
	} {
		got := displayStatus(raw)
		if got != want {
			t.Errorf("displayStatus(%q) = %+v, want %+v", raw, got, want)
		}
	}
}

func TestRelTimeWords(t *testing.T) {
	now := time.Date(2026, 12, 2, 15, 0, 0, 0, time.Local)
	for at, want := range map[time.Time]string{
		now.Add(-20 * time.Second):    "now",
		now.Add(-3 * time.Minute):     "3m",
		now.Add(-2 * time.Hour):       "2h",
		now.Add(-50 * time.Hour):      now.Add(-50 * time.Hour).Format("Mon"),
		now.Add(-30 * 24 * time.Hour): "Nov 2, 2026",
	} {
		if got, _ := relTime(now, at); got != want {
			t.Errorf("relTime(%v) = %q, want %q", now.Sub(at), got, want)
		}
	}
}

// TestTogglesRenderOneCurrentSegment: mode, ship, agent default and theme
// each render one segmented control with one current segment, every other
// segment a submit to the existing route; sweeps is a switch.
func TestTogglesRenderOneCurrentSegment(t *testing.T) {
	s := wordsServer(t)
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
	check("/projects/alpha", "project-mode", "/projects/alpha/mode")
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
		t.Errorf("sweeps switch: %s", sw)
	}
}

// TestDocumentsShareTheProseClass: every reading surface renders its body
// inside .prose, and the stylesheet sets a sans family there and mono on
// code inside it.
func TestDocumentsShareTheProseClass(t *testing.T) {
	root := t.TempDir()
	seedRun(t, root, "alpha", "fix-it", "sdlc")
	s := newTestServer(t, Options{Addr: "127.0.0.1:0", Root: root, RunStages: ladderStages,
		CanvasCheckout: func(_, _, _ string) (string, error) { return root, nil }})
	sw := searchServer(t, 0)
	for _, c := range []struct {
		s    *Server
		path string
	}{
		{sw, "/projects/alpha/knowledge/release-train"},
		{sw, "/projects/alpha/twin/vision"},
		{sw, "/lore/git-quirk"},
	} {
		if body := getBody(t, c.s, c.path); !strings.Contains(body, `class="prose`) {
			t.Errorf("%s renders no prose body", c.path)
		}
	}
	writeCanvas(t, root, "alpha", "fix-it", "design", "# Design\n\nBody text.\n")
	for _, path := range []string{"/run/alpha/fix-it/canvas/design", "/run/alpha/fix-it"} {
		if body := getBody(t, s, path); !strings.Contains(body, `<article class="prose">`) {
			t.Errorf("%s renders no prose canvas", path)
		}
	}
	js := getBody(t, s, "/static/moe.js")
	if !strings.Contains(js, `'moe-markdown prose'`) {
		t.Error("chat replies do not render in the prose class")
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
	s := wordsServer(t)
	page := size("static/style.css") + size("static/live.js") + len(getBody(t, s, "/"))
	chat := page + size("static/moe.js") + size("static/moe.css")
	t.Logf("board page %d bytes, chat %d bytes", page, chat)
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
			case "/static/style.css", "/static/live.js", "/static/moe.js", "/static/moe.css", "/static/favicon.svg":
			default:
				t.Errorf("%s requests %s", path, m[1])
			}
		}
		if strings.Contains(body, "@font-face") || strings.Contains(body, "<img") {
			t.Errorf("%s requests a font or image", path)
		}
	}
}

// TestComposerAndCaptureSlots: run and hub pages render the page composer,
// closed runs included; an open idea and intent lead their action bar with
// Edit.
func TestComposerAndCaptureSlots(t *testing.T) {
	root := t.TempDir()
	seedRun(t, root, "alpha", "fix-it", "sdlc")
	seedRun(t, root, "alpha", "my-idea", "idea")
	seedRun(t, root, "alpha", "my-intent", "intent")
	s := newTestServer(t, Options{Addr: "127.0.0.1:0", Root: root})
	for _, path := range []string{"/run/alpha/fix-it", "/projects/alpha"} {
		form := htmlSection(t, getBody(t, s, path), `<form class="page-composer"`, "</form>")
		if !strings.Contains(form, `data-subject="`) {
			t.Errorf("%s composer lacks its subject", path)
		}
	}
	if !strings.Contains(getBody(t, s, "/run/alpha/fix-it"), `data-subject="alpha/fix-it"`) || !strings.Contains(getBody(t, s, "/projects/alpha"), `data-subject="project alpha"`) {
		t.Error("composer subjects")
	}
	for _, slug := range []string{"my-idea", "my-intent"} {
		if ids := slotIDs(t, getBody(t, s, "/run/alpha/"+slug)); len(ids) == 0 || ids[0] != "edit" {
			t.Errorf("%s first slot = %v, want edit", slug, ids)
		}
	}
	setStatus(t, root, "alpha", "fix-it", "closed")
	if !strings.Contains(getBody(t, s, "/run/alpha/fix-it"), `id="page-composer"`) {
		t.Error("a closed run lost its composer")
	}
}

// TestChatHTMLStreamsPrefixesSafely: each prefix of a document with an
// unterminated fence, emphasis, link, table and list renders without
// leaking raw markup, and the blocks before the last stay stable.
func TestChatHTMLStreamsPrefixesSafely(t *testing.T) {
	doc := "Intro with *emphasis* and a [link](https://example.com).\n\n| a | b |\n| - | - |\n| 1 | 2 |\n\n- one\n- two <script>x</script>\n\n```go\nfunc main() {}\n```\n\nTail paragraph.\n"
	var prev []string
	for i := 1; i <= len(doc); i++ {
		html := chatHTML(doc[:i])
		if strings.Contains(html, "<script>") {
			t.Fatalf("prefix %d leaked raw HTML: %s", i, html)
		}
		if strings.Count(html, "<pre")+strings.Count(html, "<table") != strings.Count(html, "</pre>")+strings.Count(html, "</table>") {
			t.Fatalf("prefix %d left a block open: %s", i, html)
		}
		blocks := topBlocks(html)
		if len(prev) > 1 && len(blocks) >= len(prev) {
			for j := 0; j < len(prev)-1; j++ {
				if prev[j] != blocks[j] {
					t.Fatalf("prefix %d rewrote finished block %d:\n%s\n%s", i, j, prev[j], blocks[j])
				}
			}
		}
		prev = blocks
	}
}

var anyTagRE = regexp.MustCompile(`<(/?)([a-zA-Z0-9]+)[^>]*?(/?)>`)

// topBlocks splits rendered HTML into its top-level elements by tag depth.
func topBlocks(html string) []string {
	void := map[string]bool{"br": true, "hr": true, "img": true, "input": true}
	var out []string
	depth, start := 0, 0
	for _, m := range anyTagRE.FindAllStringSubmatchIndex(html, -1) {
		name := strings.ToLower(html[m[4]:m[5]])
		closing, self := m[3] > m[2], m[7] > m[6]
		switch {
		case void[name] || self:
		case closing:
			depth--
			if depth == 0 {
				out = append(out, strings.TrimSpace(html[start:m[1]]))
				start = m[1]
			}
		default:
			if depth == 0 {
				start = m[0]
			}
			depth++
		}
	}
	return out
}
