package serve

import (
	"regexp"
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
		"/serve":            {"Armed", "Next ride", "Docket rides", "Agent default", "Stylesheet", "Claude", "Codex", "No rides yet"},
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
	for path, want := range map[string]string{"/chat": `placeholder="Message MoE"`, "/run/alpha/fix-it": `placeholder="Message MoE about alpha/fix-it"`, "/projects/alpha": `placeholder="Message MoE about alpha"`} {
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
