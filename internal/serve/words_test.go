package serve

import (
	"regexp"

	"github.com/modulecollective/moe/internal/dash"
	"github.com/modulecollective/moe/internal/git/gittest"
	"strings"
	"testing"
	"time"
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

// TestWordsFollowTheRules renders every full page and asserts over what a
// reader sees: no "(none)", no parenthesised count, no underscore outside
// an identifier, and none of the replaced labels.
func TestWordsFollowTheRules(t *testing.T) {
	s := sampleBoardServer(t)
	retired := []string{"(none)", "(nothing waiting)", "Exchange details", "Read full original message", "Discard local retry",
		"Retry send", "Unconfirmed send", "nothing yet", "dark mode", "light mode", "asked you", "awaiting pickup", "Input pending",
		"your answer, in prose", "Reason (optional)", "Pause for 24 hours", "Return to stylesheet", "Use Codex for 24h",
		"close idea", "advance past", "tag sdlc", "Loading history", "Enter to send", "New messages", "Waiting for admission"}
	for _, path := range []string{"/", "/projects", "/projects/alpha", "/serve", "/run/alpha/fix-it", "/run/alpha/tidy-logs",
		"/search", "/search?q=fix", "/lore", "/run/new", "/intent/new", "/chat"} {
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
		"/serve":            {"Armed", "Next ride", "Docket rides", "Agent default", "Stylesheet", "Claude", "Codex", "No rides yet"},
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
	if row := htmlSection(t, getBody(t, s, "/"), `href="/run/alpha/fix-it">`, "</li>"); !strings.Contains(row, ">Needs you<") || !strings.Contains(row, ">handed off<") {
		t.Errorf("overlay status: %s", row)
	}
	// Placeholders name the destination.
	for path, want := range map[string]string{"/chat": `placeholder="Message MoE"`} {
		if !strings.Contains(getBody(t, s, path), want) {
			t.Errorf("%s lacks %s", path, want)
		}
	}
}

// Every phrase folds into one of the four words, or a record state's own
// word, each with its dot. The line shows a short reason only for Needs
// you and Broken; the whole account goes on hover.
func TestDisplayStatusCoversEveryPhase(t *testing.T) {
	words := map[string]bool{wordStopped: true, wordRunning: true, wordNeedsYou: true, wordBroken: true, "Pushed": true, "Merged": true, "Closed": true, "Promoted": true}
	for _, p := range phaseWords {
		got := displayStatus(p.prefix + " 3m ago")
		if !words[got.Label] || got.Label != p.label || got.Dot == "" {
			t.Errorf("%q = %+v", p.prefix, got)
		}
		if want := strings.TrimSpace(p.detail + " 3m ago"); got.Title != want {
			t.Errorf("%q title = %q, want %q", p.prefix, got.Title, want)
		}
		if reason := got.Label == wordNeedsYou || got.Label == wordBroken; reason != (got.Detail != "") || (reason && got.Detail != p.detail) {
			t.Errorf("%q detail = %q: only Needs you and Broken carry a short reason", p.prefix, got.Detail)
		}
	}
	for raw, want := range map[string]statusVM{
		"":                           {},
		"agent running build 3m ago": {Label: "Running", Dot: "dot-live", Title: "build 3m ago"},
		"finish pending · agent running build 3m ago": {Label: "Running", Dot: "dot-live", Title: "finishing through push · build 3m ago"},
		"handed_off · waiting_for_operator":           {Label: "Needs you", Dot: "dot-warn", Detail: "handed off", Title: "handed off · asking to continue"},
		"held · agent running build 1m ago":           {Label: "Needs you", Dot: "dot-warn", Detail: "paused", Title: "paused · build 1m ago"},
		"automatic merge held — sign-off":             {Label: "Needs you", Dot: "dot-warn", Detail: "merge held", Title: "merge held — sign-off"},
		"owner unreachable · held":                    {Label: "Broken", Dot: "dot-fail", Detail: "owner unreachable", Title: "owner unreachable · paused"},
		"owned · no live status":                      {Label: "Running", Dot: "dot-live", Title: "owned · no live status"},
		"something_new happened · extra_bits":         {Label: "Something new happened", Dot: "dot-idle", Title: "extra bits"},
		"in_progress":                                 {Label: "Stopped", Dot: "dot-idle"},
		"merged":                                      {Label: "Merged", Dot: "dot-done"},
	} {
		if got := displayStatus(raw); got != want {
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

// ideaWordRE is the retired noun, any case, singular or plural.
var ideaWordRE = regexp.MustCompile(`(?i)\bideas?\b`)

// attrTextRE is the operator-facing text kept in attributes: tooltips,
// accessible names and placeholders.
var attrTextRE = regexp.MustCompile(`\s(?:title|aria-label|placeholder)="([^"]*)"`)

// TestNoPageSaysIdea: work is a run from capture on, so no page an
// operator reads — the board, a project hub, a run page, the New run and
// New intent forms, search and the serve panel — names an idea, in its
// text or its tooltips. Old idea records are the exception and are not
// rendered here.
func TestNoPageSaysIdea(t *testing.T) {
	root := newGitServeRoot(t)
	seedRun(t, root, "alpha", "fix-it", "sdlc")
	seedRun(t, root, "alpha", "tidy-logs", "sdlc")
	writeCanvas(t, root, "alpha", "tidy-logs", "design", "# Tidy logs\n")
	seedRun(t, root, "alpha", "steady", "intent")
	gittest.Commit(t, root, "seed")
	now := time.Now()
	s := newTestServer(t, Options{Addr: "127.0.0.1:0", Root: root, Dynamic: true, EditableCanvas: testEditableCanvas,
		GatherDash: func(string) ([]dash.Row, int, int, []int, error) {
			return []dash.Row{
				{Project: "alpha", Run: "fix-it", Workflow: "sdlc", Bucket: dash.BucketActiveRuns, When: now.Add(-3 * time.Minute)},
				{Project: "alpha", Run: "tidy-logs", Workflow: "sdlc", Note: "sdlc:design", Stage: "design", Bucket: dash.BucketBacklog, When: now.Add(-50 * time.Hour)},
				{Project: "alpha", Run: "steady", Workflow: "intent", Note: "Steady", Bucket: dash.BucketIntents, When: now},
				{Project: "alpha", Run: "done", Workflow: "sdlc", Bucket: dash.BucketCompletedRuns, When: now.Add(-30 * 24 * time.Hour)},
			}, 1, 1, nil, nil
		},
	})
	if !strings.Contains(getBody(t, s, "/run/alpha/tidy-logs"), `href="/run/alpha/tidy-logs/edit"`) {
		t.Fatal("fixture: the unstarted run should offer Edit")
	}
	for _, path := range []string{"/", "/?live=1", "/projects", "/projects/alpha", "/run/alpha/fix-it", "/run/alpha/tidy-logs",
		"/run/alpha/tidy-logs/edit", "/run/alpha/steady", "/run/alpha/steady/edit",
		"/run/new", "/run/new?project=alpha", "/intent/new", "/search", "/search?q=fix", "/serve", "/lore", "/chat"} {
		body := getBody(t, s, path)
		if m := ideaWordRE.FindString(visibleText(body)); m != "" {
			t.Errorf("%s says %q", path, m)
		}
		for _, attr := range attrTextRE.FindAllStringSubmatch(body, -1) {
			if ideaWordRE.MatchString(attr[1]) {
				t.Errorf("%s has a tooltip or label %q", path, attr[1])
			}
		}
	}
	// The run form's own error re-render, too.
	rr := postForm(t, s, "/run/new", "id=alpha/x&body=")
	if m := ideaWordRE.FindString(visibleText(rr.Body.String())); m != "" {
		t.Errorf("New run error page says %q", m)
	}
}
