package serve

import (
	"fmt"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/modulecollective/moe/internal/dash"
	"github.com/modulecollective/moe/internal/input"
)

// cssRuleRE matches one innermost rule: its selector list and body. An
// @media header never matches, because its body holds braces; the rules
// inside it do.
var cssRuleRE = regexp.MustCompile(`([^{}]+)\{([^{}]*)\}`)

type cssRule struct {
	Selectors []string
	Body      string
}

// cssRules reads an embedded stylesheet as rules, so assertions name a
// selector exactly rather than a substring of some other rule.
func cssRules(t *testing.T, name string) []cssRule {
	t.Helper()
	b, err := assets.ReadFile("static/" + name)
	if err != nil {
		t.Fatal(err)
	}
	src := regexp.MustCompile(`(?s)/\*.*?\*/`).ReplaceAllString(string(b), "")
	var out []cssRule
	for _, m := range cssRuleRE.FindAllStringSubmatch(src, -1) {
		var sels []string
		for _, s := range strings.Split(m[1], ",") {
			sels = append(sels, strings.Join(strings.Fields(s), " "))
		}
		out = append(out, cssRule{Selectors: sels, Body: m[2]})
	}
	if len(out) == 0 {
		t.Fatalf("no rules read from %s", name)
	}
	return out
}

func hasSelector(rules []cssRule, sel string) (cssRule, bool) {
	for _, r := range rules {
		for _, s := range r.Selectors {
			if s == sel {
				return r, true
			}
		}
	}
	return cssRule{}, false
}

// Nit 1: the chat sheet loads after style.css, so a bare .icon-btn rule
// there beat style.css's .nav-close hide and showed the drawer's close X
// at desktop width. Only the chat timeline's own buttons are resized.
func TestChatSheetLeavesShellIconButtonsAlone(t *testing.T) {
	chat := cssRules(t, "moe.css")
	for _, bare := range []string{".icon-btn", ".icon-btn:hover"} {
		if _, ok := hasSelector(chat, bare); ok {
			t.Errorf("moe.css redeclares the shared %s", bare)
		}
	}
	if r, ok := hasSelector(chat, ".moe-timeline .icon-btn"); !ok || !strings.Contains(r.Body, "1.9rem") {
		t.Errorf("moe.css lost the chat buttons' 1.9rem size: %+v", r)
	}
	if _, ok := hasSelector(chat, ".icon-btn.done"); !ok {
		t.Error("moe.css lost .icon-btn.done")
	}
	if r, ok := hasSelector(cssRules(t, "style.css"), ".nav-close"); !ok || !strings.Contains(r.Body, "display: none") {
		t.Errorf("style.css no longer hides .nav-close by default: %+v", r)
	}
}

// Nit 2: lore rows stack, and backtick spans in front matter render as
// code while everything else stays escaped text.
func TestLoreIndexStacksRowsAndRendersCodeSpans(t *testing.T) {
	root := t.TempDir()
	writeFile(t, root, "lore/json-attr.md",
		"---\ntitle: A PATH shim plus `go test -json` <b>attributes</b> it\napplies-when: a `*reflowing*` run & an *emphasis* that stays\n---\n\nbody\n")
	s := newTestServer(t, Options{Addr: "127.0.0.1:0", Root: root})
	body := get(t, s, "/lore").Body.String()

	list := htmlSection(t, body, `<ul class="rows rows-stacked">`, "</ul>")
	want := `<li class="row"><a href="/lore/json-attr">A PATH shim plus <code>go test -json</code> &lt;b&gt;attributes&lt;/b&gt; it</a>` +
		`<span class="note">a <code>*reflowing*</code> run &amp; an *emphasis* that stays</span></li>`
	if !strings.Contains(list, want) {
		t.Errorf("lore row:\n got %s\nwant %s", list, want)
	}
	if strings.Contains(list, "`") {
		t.Errorf("lore row still shows backticks: %s", list)
	}
}

func TestCodeSpansHTML(t *testing.T) {
	for in, want := range map[string]string{
		"plain & simple":       "plain &amp; simple",
		"`a` and `b<c>`":       "<code>a</code> and <code>b&lt;c&gt;</code>",
		"an unpaired ` stays":  "an unpaired ` stays",
		"`x` then ` dangling":  "<code>x</code> then ` dangling",
		"**bold** and _under_": "**bold** and _under_",
		"":                     "",
	} {
		if got := string(codeSpansHTML(in)); got != want {
			t.Errorf("codeSpansHTML(%q) = %q, want %q", in, got, want)
		}
	}
}

// Nit 3: the Board's line leads with the project counts and leaves
// serve's own state to the nav; the footer that held the counts is gone.
func TestBoardStatusLeadsWithProjectCounts(t *testing.T) {
	s := armedServer(t, true)
	for _, path := range []string{"/", "/?live=1"} {
		body := getBody(t, s, path)
		status := htmlSection(t, body, `id="board-status" data-live>`, "</p>")
		if status != "1 project, 0 with active runs" {
			t.Errorf("%s board status = %q, want the counts alone", path, status)
		}
		for _, serveState := range []string{`class="status"`, "Armed", "Next ride", "Up "} {
			if strings.Contains(status, serveState) {
				t.Errorf("%s board status repeats serve's state %q: %s", path, serveState, status)
			}
		}
		if strings.Contains(body, "page-footer") {
			t.Errorf("%s still renders the page footer", path)
		}
	}
}

// Nit 4: hover text says what happens to the run in plain words. These
// are the words that needed a tooltip of their own.
func TestTooltipsAvoidInternalVocabulary(t *testing.T) {
	banned := []string{"!!", "boundary", "status block", "floor", "licen", "owner"}
	texts := map[string]string{
		"advanceTip":    advanceTip("build"),
		"advanceAnyTip": advanceAnyTip,
		"closeRun":      closeRunTip, "closeCapture": closeCaptureTip,
		"reopenIdea": reopenIdeaTip, "reopenIntent": reopenIntentTip,
		"edit": editTip, "docket": docketTip, "undocket": undocketTip,
	}
	for k, v := range tips {
		texts["tips["+k+"]"] = v
	}
	// The run page's own bar and input section, rendered.
	root := seedInputRoot(t)
	askOn(t, root, "fix-it", "Which policy?")
	s := newTestServer(t, Options{Addr: "127.0.0.1:0", Root: root,
		RunControl: func(string, string) (RunControlView, bool, error) {
			return RunControlView{Revision: 1, Actions: []string{"pause", "handoff", "park", "finish", "hold-merge"}}, true, nil
		},
	})
	for i, m := range regexp.MustCompile(`title="([^"]*)"`).FindAllStringSubmatch(getBody(t, s, "/run/alpha/fix-it"), -1) {
		texts[fmt.Sprintf("run page title %d", i)] = m[1]
	}
	for name, text := range texts {
		lower := strings.ToLower(text)
		for _, word := range banned {
			if strings.Contains(lower, word) {
				t.Errorf("%s says %q: %s", name, word, text)
			}
		}
	}
}

// Nit 5a/5b: the Input section sits above the canvases, and a question
// reads as the run's (labelled, muted) while the operator's text does not.
func TestRunInputsSitAboveCanvasesAndMarkTheQuestion(t *testing.T) {
	root := seedInputRoot(t)
	e := askOn(t, root, "fix-it", "Which compatibility policy?")
	if _, err := input.Answer(root, "alpha", "fix-it", e.ID, "Keep the old flag."); err != nil {
		t.Fatal(err)
	}
	if _, err := input.Add(root, "alpha", "fix-it", "Skip the flake."); err != nil {
		t.Fatal(err)
	}
	writeCanvas(t, root, "alpha", "fix-it", "design", "# design body\n")
	s := newTestServer(t, Options{Addr: "127.0.0.1:0", Root: root,
		CanvasCheckout: func(_, _, _ string) (string, error) { return root, nil },
		RunStages:      func(_, _ string) ([]string, error) { return []string{"design", "code", "review", "push"}, nil },
	})
	body := getBody(t, s, "/run/alpha/fix-it")
	inputs, canvases := strings.Index(body, `<section id="run-inputs"`), strings.Index(body, `<section class="canvases"`)
	if inputs < 0 || canvases < 0 || inputs > canvases {
		t.Fatalf("want #run-inputs before the canvases: inputs=%d canvases=%d\n%s", inputs, canvases, body)
	}
	section := htmlSection(t, body, `<section id="run-inputs"`, "</section>")
	var answered, note string
	for _, li := range strings.Split(section, "<li>")[1:] {
		switch {
		case strings.Contains(li, "Keep the old flag."):
			answered = li
		case strings.Contains(li, "Skip the flake."):
			note = li
		}
	}
	if !strings.Contains(answered, `<span class="input-asked"><span class="input-asked-label">Asked</span> Which compatibility policy?</span>`) ||
		!strings.Contains(answered, `<span class="prose-note">Keep the old flag.</span>`) {
		t.Errorf("answered entry should label the question and keep the reply plain: %s", answered)
	}
	if note == "" || strings.Contains(note, "Asked") || strings.Contains(note, "input-asked") {
		t.Errorf("an operator note has no question label: %q", note)
	}
	// The live fragment carries the same section, so refresh is unchanged.
	if live := getBody(t, s, "/run/alpha/fix-it?live=1"); !strings.Contains(live, `<section id="run-inputs" data-live>`) {
		t.Errorf("live fragment lost #run-inputs: %s", live)
	}
}

// web-nits-2 #2/#5: an ACTIVE row on the Board and the hub reads as one
// status line on the right — dot, state word when there is live state,
// badges, workflow:stage as plain text, one age without "ago" — and the
// note keeps only dash.Row.Detail.
func TestBoardActiveRowsComposeFromFields(t *testing.T) {
	now := time.Now()
	rows := boardStatusRows(now)
	root := t.TempDir()
	seedProject(t, root, "alpha")
	s := newTestServer(t, Options{Addr: "127.0.0.1:0", Root: root,
		GatherDash: func(string) ([]dash.Row, int, int, []int, error) { return rows, 1, 1, nil, nil },
	})
	for _, path := range []string{"/", "/projects/alpha"} {
		body := getBody(t, s, path)
		if strings.Contains(body, "badge-stage") {
			t.Errorf("%s still renders a stage pill", path)
		}
		row := func(slug string) string {
			return htmlSection(t, body, `href="/run/alpha/`+slug+`">`, "</li>")
		}
		building := row("building")
		assertInOrder(t, path+" building row", building,
			`<span class="dot dot-live"></span><span class="status-label">Running</span></span>`,
			`<span class="badge badge-mark">Question</span>`,
			`<span class="run-stage">sdlc:build</span>`,
			`>2m</time>`)
		if !strings.Contains(building, `<span class="note">@main</span>`) {
			t.Errorf("%s building row lost its detail note:\n%s", path, building)
		}
		for _, unwanted := range []string{"running]", "ask?", "ago", "status-detail", "sdlc · build"} {
			if strings.Contains(building, unwanted) {
				t.Errorf("%s building row still carries %q:\n%s", path, unwanted, building)
			}
		}
		if n := strings.Count(building, "<time"); n != 1 {
			t.Errorf("%s building row states %d ages, want one:\n%s", path, n, building)
		}
		held := row("held")
		assertInOrder(t, path+" held row", held,
			`<span class="status-label">Running</span><span class="status-detail">held</span>`,
			`<span class="run-stage">sdlc:design</span>`, `>4m</time>`)
		waiting := row("waiting")
		assertInOrder(t, path+" quiet row", waiting,
			`<span class="status"><span class="dot dot-idle"></span></span>`,
			`<span class="badge badge-mark">Input pending</span>`, `<span class="badge badge-mark">Unfinished</span>`,
			`<span class="run-stage">sdlc:review</span>`, `>1h</time>`)
		if strings.Contains(waiting, "status-label") || strings.Contains(waiting, `class="note"`) || strings.Contains(waiting, "· input") {
			t.Errorf("%s quiet row should have a dot, no state word and no note:\n%s", path, waiting)
		}
		blocked := row("stuck")
		assertInOrder(t, path+" blocked row", blocked,
			`<span class="dot dot-idle"></span>`, `<span class="badge badge-fail">Blocked</span>`,
			`<span class="badge badge-mark">Input pending</span>`, `<span class="run-stage">sdlc:review</span>`, "<time")
		if shipped := row("shipped"); !strings.Contains(shipped, `<span class="run-stage">sdlc:awaiting merge</span>`) ||
			!strings.Contains(shipped, `<span class="note">#42</span>`) {
			t.Errorf("%s shipped row:\n%s", path, shipped)
		}
		// A completed row gives its note's workflow:state word to the stage
		// and wears the done dot (web-nits-4).
		done := row("done-one")
		assertInOrder(t, path+" completed row", done,
			`<span class="note">reopen?</span>`, `<span class="dot dot-done"></span>`, `<span class="run-stage">sdlc:merged</span>`)
	}
}

// boardStatusRows are the ACTIVE rows the board and run header tests
// share: running, running and held, quiet with marks, blocked with
// pending input, shipped with a PR, and one completed row.
func boardStatusRows(now time.Time) []dash.Row {
	return []dash.Row{
		{Project: "alpha", Run: "building", Workflow: "sdlc", Stage: "build", RunningDoc: "build",
			Note: "sdlc:build [running] · ask? @main", Detail: "@main", AwaitingAnswer: true,
			Control: "agent running build 2m ago", Bucket: dash.BucketActiveRuns, When: now.Add(-2 * time.Minute)},
		{Project: "alpha", Run: "held", Workflow: "sdlc", Stage: "design", RunningDoc: "design",
			Note: "sdlc:design [running]", Control: "agent running design 4m ago · held",
			Bucket: dash.BucketActiveRuns, When: now.Add(-10 * time.Minute)},
		{Project: "alpha", Run: "waiting", Workflow: "sdlc", Stage: "review",
			Note: "sdlc:review · input · unfinished", PendingInput: true, Unfinished: true,
			Bucket: dash.BucketActiveRuns, When: now.Add(-time.Hour)},
		{Project: "alpha", Run: "stuck", Workflow: "sdlc", Stage: "review", StageBlocked: true,
			Note: "sdlc:review · input", PendingInput: true,
			Bucket: dash.BucketActiveRuns, When: now.Add(-21 * time.Minute)},
		{Project: "alpha", Run: "shipped", Workflow: "sdlc", Stage: "awaiting merge",
			Note: "sdlc:awaiting merge: #42", Detail: "#42", Bucket: dash.BucketActiveRuns, When: now.Add(-3 * time.Hour)},
		{Project: "alpha", Run: "done-one", Workflow: "sdlc", Note: "sdlc:merged · reopen?",
			Bucket: dash.BucketCompletedRuns, When: now.Add(-5 * time.Hour)},
	}
}

// assertInOrder fails unless every want appears in s, each after the last.
func assertInOrder(t *testing.T, name, s string, wants ...string) {
	t.Helper()
	at := 0
	for _, want := range wants {
		i := strings.Index(s[at:], want)
		if i < 0 {
			t.Errorf("%s lacks %q after offset %d:\n%s", name, want, at, s)
			return
		}
		at += i + len(want)
	}
}

// web-nits-2 #5: the run page header carries the same parts as the
// board row, in the same order, with a state word always present, no
// workflow pill and no bare "input" segment.
func TestRunHeaderMatchesBoardRow(t *testing.T) {
	now := time.Now()
	rows := boardStatusRows(now)
	root := t.TempDir()
	seedProject(t, root, "alpha")
	for _, r := range rows[:4] {
		seedRun(t, root, "alpha", r.Run, "sdlc")
	}
	byRun := map[string]dash.Row{}
	for _, r := range rows {
		byRun[r.Run] = r
	}
	s := newTestServer(t, Options{Addr: "127.0.0.1:0", Root: root,
		GatherRunRow: func(_, slug string) (dash.Row, bool, error) { r, ok := byRun[slug]; return r, ok, nil },
		RunControl: func(_, slug string) (RunControlView, bool, error) {
			return RunControlView{Summary: byRun[slug].Control, StageBlocked: byRun[slug].StageBlocked}, true, nil
		},
	})
	for _, tc := range []struct {
		slug  string
		parts []string
	}{
		{"building", []string{`<span class="status-label">Running</span></span>`, `<span class="badge badge-mark">Question</span>`, `<span class="run-stage">sdlc:build</span>`, `>2m</time>`, ` · @main`}},
		{"held", []string{`<span class="status-label">Running</span><span class="status-detail">held</span>`, `<span class="run-stage">sdlc:design</span>`, `>4m</time>`}},
		{"waiting", []string{`<span class="dot dot-idle"></span><span class="status-label">Active</span>`, `<span class="badge badge-mark">Input pending</span>`, `<span class="badge badge-mark">Unfinished</span>`, `<span class="run-stage">sdlc:review</span>`, `>1h</time>`}},
		{"stuck", []string{`<span class="status-label">Active</span>`, `<span class="badge badge-fail">Blocked</span>`, `<span class="badge badge-mark">Input pending</span>`, `<span class="run-stage">sdlc:review</span>`, `>21m</time>`}},
	} {
		line := htmlSection(t, getBody(t, s, "/run/alpha/"+tc.slug), `<p class="status-line" id="run-statusline"`, "</p>")
		assertInOrder(t, tc.slug+" header", line, tc.parts...)
		for _, unwanted := range []string{`<span class="badge">sdlc</span>`, "· input", "ago", "badge-stage"} {
			if strings.Contains(line, unwanted) {
				t.Errorf("%s header still carries %q:\n%s", tc.slug, unwanted, line)
			}
		}
		if n := strings.Count(line, "Blocked"); n > 1 {
			t.Errorf("%s header repeats Blocked:\n%s", tc.slug, line)
		}
	}
}

// Nit 9: the nav head carries the full wordmark; the rail button lives in
// the foot row beside the theme switch, which keeps its label but loses
// the visible word; rail mode no longer hides that row.
func TestNavHeadWordmarkAndFootRailButton(t *testing.T) {
	s := newTestServer(t, Options{Addr: "127.0.0.1:0", Root: t.TempDir(),
		GatherDash: func(string) ([]dash.Row, int, int, []int, error) { return nil, 0, 0, nil, nil },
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
