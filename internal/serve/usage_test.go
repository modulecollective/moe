package serve

import (
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/modulecollective/moe/internal/dash"
	"github.com/modulecollective/moe/internal/git/gittest"
	"github.com/modulecollective/moe/internal/run"
	"github.com/modulecollective/moe/internal/usage"
)

// usageFixture is a git-backed bureaucracy with two projects, each with
// one run carrying a mirrored transcript. The journal commit is what
// dates the stage, so the fixture commits rather than just writing.
func usageFixture(t *testing.T) *server {
	t.Helper()
	root := t.TempDir()
	gittest.InitAt(t, root)
	gittest.Commit(t, root, "seed")
	seedProject(t, root, "alpha")
	seedProject(t, root, "beta")
	seedUsageRun(t, root, "alpha", "big-one", "sdlc")
	seedUsageRun(t, root, "beta", "small-one", "chat")
	gittest.Run(t, root, "add", "-A")
	gittest.Run(t, root, "commit", "-m", "seed runs")

	now := time.Now()
	// Distinct dates so run order is deterministic: beta is newer.
	seedUsageThread(t, root, "alpha", "big-one", "design",
		usageTurn("a1", "claude-opus-5", 2_000_000, 12_000), now.Add(-6*time.Hour))
	seedUsageThread(t, root, "beta", "small-one", "design",
		usageTurn("b1", "claude-opus-5", 900, 900), now.Add(-1*time.Hour))
	return newTestServer(t, Options{Addr: "127.0.0.1:0", Root: root})
}

func seedUsageRun(t *testing.T, root, projectID, runID, workflow string) {
	t.Helper()
	md := run.Metadata{
		ID: runID, Project: projectID, Status: run.StatusMerged,
		Workflow: workflow, Created: "2026-09-01",
		Documents: map[string]*run.Document{},
	}
	dir := filepath.Join(root, run.Dir(projectID, runID))
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	b, err := json.Marshal(md)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "run.json"), b, 0o644); err != nil {
		t.Fatal(err)
	}
}

func seedUsageThread(t *testing.T, root, projectID, runID, stage, body string, when time.Time) {
	t.Helper()
	abs := filepath.Join(root, run.ThreadPathFor("claude", projectID, runID, stage))
	if err := os.MkdirAll(filepath.Dir(abs), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(abs, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	gittest.Run(t, root, "add", "-A")
	date := when.Format(time.RFC3339)
	gittest.RunWithEnv(t, root, []string{"GIT_AUTHOR_DATE=" + date, "GIT_COMMITTER_DATE=" + date},
		"commit", "-m", "x"+
			"\n\nMoE-Run: "+runID+"\nMoE-Project: "+projectID+"\nMoE-Document: "+stage+"\nMoE-Kind: turn\n")
}

func usageTurn(id, model string, cacheRead, output int) string {
	return fmt.Sprintf(
		`{"type":"assistant","message":{"id":%q,"model":%q,"content":[{"type":"text","text":"x"}],`+
			`"usage":{"input_tokens":1,"cache_creation_input_tokens":0,"cache_read_input_tokens":%d,"output_tokens":%d}}}`,
		id, model, cacheRead, output) + "\n"
}

// TestUsagePageRendersBothTables: the totals strip, the bucket table and
// the runs table, with every run linking to its own page.
func TestUsagePageRendersBothTables(t *testing.T) {
	s := usageFixture(t)
	rr := get(t, s, "/usage")
	mustContain(t, rr,
		`href="/run/alpha/big-one"`,
		`href="/run/beta/small-one"`,
		"alpha/big-one",
		"beta/small-one",
		"Notional dollars are API sticker prices",
	)
	if got := strings.Count(rr.Body.String(), `class="usage-table"`); got != 2 {
		t.Errorf("usage-table count = %d, want the bucket and runs tables", got)
	}
}

// TestUsagePageCarriesRawValuesForSorting: the display is humanized, so
// the sort script needs the raw figure alongside it. Without data-v the
// column would sort lexically, which is the bug the page exists to
// avoid: 900 must not outrank 2M.
func TestUsagePageCarriesRawValuesForSorting(t *testing.T) {
	s := usageFixture(t)
	rr := get(t, s, "/usage")
	mustContain(t, rr,
		// alpha's cache reads, humanized in the cell and raw in the attr.
		`data-v="2000000">2.0M<`,
		// beta's, where display and raw agree — the discriminating pair
		// is that 900 sorts below 2000000 on the attribute, not above it
		// as "900" > "2.0M" would.
		`data-v="900">900<`,
	)
}

// TestUsagePageDefaultsToRunOrder: newest activity first, which is the
// order the dash's completed list uses — the board, with cost attached.
func TestUsagePageDefaultsToRunOrder(t *testing.T) {
	s := usageFixture(t)
	body := get(t, s, "/usage").Body.String()
	runs := body[strings.Index(body, ">Runs<"):]
	if strings.Index(runs, "beta/small-one") > strings.Index(runs, "alpha/big-one") {
		t.Errorf("runs table = %s\nwant the more recent run first", runs)
	}
}

// TestUsagePageProjectFilter: ?project scopes the report and the crumb,
// which is the whole per-project story — the hub links here rather than
// to a page of its own.
func TestUsagePageProjectFilter(t *testing.T) {
	s := usageFixture(t)
	rr := get(t, s, "/usage?project=beta")
	mustContain(t, rr,
		`<li><a href="/projects/beta">beta</a></li><li><span>Usage</span></li>`,
		"beta/small-one",
	)
	if strings.Contains(rr.Body.String(), "alpha/big-one") {
		t.Error("filtered page still lists the other project's run")
	}
}

func TestUsagePageWindowFilter(t *testing.T) {
	s := usageFixture(t)
	// Both stages are hours old, so a 2-hour window keeps only beta's.
	rr := get(t, s, "/usage?since=2h")
	mustContain(t, rr, "beta/small-one", "Last 2h")
	if strings.Contains(rr.Body.String(), "alpha/big-one") {
		t.Error("2h window still lists a 6-hour-old stage")
	}
}

// TestUsagePageRejectsBadInput mirrors the CLI: a typo'd window is an
// error, not a silent empty window, and an unknown project is a 404 like
// every other project-scoped route.
func TestUsagePageRejectsBadInput(t *testing.T) {
	s := usageFixture(t)
	for path, want := range map[string]int{
		"/usage?since=banana": http.StatusBadRequest,
		"/usage?project=nope": http.StatusNotFound,
		"/usage?project=../x": http.StatusNotFound,
	} {
		if got := get(t, s, path).Code; got != want {
			t.Errorf("GET %s = %d, want %d", path, got, want)
		}
	}
}

// The home and project breadcrumbs link to their respective usage scopes.
func TestUsageIsReachableFromTheBoards(t *testing.T) {
	root := t.TempDir()
	gittest.InitAt(t, root)
	gittest.Commit(t, root, "seed")
	seedProject(t, root, "alpha")
	s := newTestServer(t, Options{
		Addr: "127.0.0.1:0",
		Root: root,
		GatherDash: func() ([]dash.Row, int, int, error) {
			return nil, 1, 0, nil
		},
	})
	// Usage is a nav entry on every page, and the hub links its own scope.
	if nav := htmlSection(t, getBody(t, s, "/"), `<nav class="nav"`, "</nav>"); !strings.Contains(nav, `href="/usage"`) {
		t.Errorf("nav missing usage: %s", nav)
	}
	if hub := getBody(t, s, "/projects/alpha"); !strings.Contains(hub, `<a href="/usage?project=alpha">Usage</a>`) {
		t.Errorf("hub missing its usage link")
	}
}

// TestUsagePageCostSitsBesideTheLabel: the notional column reads
// immediately after the columns that name the row. Both tables are wider
// than the 38rem measure and than a phone, so whatever sits at the tail
// is behind a horizontal scroll with no visible cue — which is where the
// per-run dollar figure was, on the page whose whole job is spend.
// Sliding it forward is the fix, and column order is not something the
// other usage tests pin.
func TestUsagePageCostSitsBesideTheLabel(t *testing.T) {
	s := usageFixture(t)
	body := get(t, s, "/usage").Body.String()

	// The bucket row's label columns end at the model; the run row's at
	// the slug link. In both, the next cell is the cost.
	for _, tc := range []struct{ after, want string }{
		{`<td>claude-opus-5</td>`, `<td class="num" data-v="1.30">$1.30</td>`},
		{`>alpha/big-one</a></td>`, `<td class="num" data-v="1.30">$1.30</td>`},
	} {
		i := strings.Index(body, tc.after)
		if i < 0 {
			t.Fatalf("usage page has no %q cell", tc.after)
		}
		rest := strings.TrimSpace(body[i+len(tc.after):])
		if !strings.HasPrefix(rest, tc.want) {
			t.Errorf("cell after %q is %.60q…\nwant it to start %q", tc.after, rest, tc.want)
		}
	}
}

// TestUsageRunCellWrapRuleServed: the reorder alone still loses the cost
// when the slug is wider than the screen, so the run cell is the one
// nowrap exception. That is pure CSS — no test can prove the layout, but
// this proves the rules reach the wire. Scoped to the rule block: a
// slice that runs to EOF would pass on any stylesheet that mentions
// white-space anywhere later.
func TestUsageRunCellWrapRuleServed(t *testing.T) {
	// A bare server: the rule ships through //go:embed, so this needs no
	// fixture, only the static route.
	s := newTestServer(t, Options{Addr: "127.0.0.1:0", Root: t.TempDir()})
	css := getOK(t, s, "/static/style.css")
	const sel = ".usage-table td.run {"
	start := strings.Index(css, sel)
	if start < 0 {
		t.Fatalf("style.css lost its %s rule", sel)
	}
	start += len(sel)
	end := strings.Index(css[start:], "}")
	if end < 0 {
		t.Fatalf("%s rule is unterminated", sel)
	}
	rule := css[start : start+end]
	for _, decl := range []string{"white-space: normal;", "overflow-wrap: anywhere;", "min-width:"} {
		if !strings.Contains(rule, decl) {
			t.Errorf("%s is missing %q: %q", sel, decl, rule)
		}
	}
}

func TestUsagePageRejectsDayOverflow(t *testing.T) {
	s := usageFixture(t)
	for _, since := range []string{"-200000d", "300000d"} {
		rr := get(t, s, "/usage?since="+since)
		if rr.Code != http.StatusBadRequest {
			t.Errorf("since=%s: HTTP %d, want 400", since, rr.Code)
		}
		if body := rr.Body.String(); !strings.Contains(body, since) || !strings.Contains(body, "overflows time.Duration") {
			t.Errorf("since=%s: uninformative error %q", since, body)
		}
	}
}

// calendarFixture is a bureaucracy with a year of stages around the
// report's 30-day window: two projects' stages on one day three days
// ago, an unpriced stage 60 days ago (outside the window, inside the
// year), a stage 385 days ago (before the year, inside a 400-day
// report) and an untimed one (no journal turn dates it). It returns the
// server, the root and the 60-day-old stage's transcript path.
func calendarFixture(t *testing.T) (*server, string, string) {
	t.Helper()
	root := t.TempDir()
	gittest.InitAt(t, root)
	gittest.Commit(t, root, "seed")
	seedProject(t, root, "alpha")
	seedProject(t, root, "beta")
	seedUsageRun(t, root, "alpha", "cal-a", "sdlc")
	seedUsageRun(t, root, "alpha", "cal-old", "sdlc")
	seedUsageRun(t, root, "beta", "cal-b", "sdlc")
	seedUsageRun(t, root, "beta", "cal-untimed", "chat")
	gittest.Run(t, root, "add", "-A")
	gittest.Run(t, root, "commit", "-m", "seed runs")

	at := func(daysAgo, hour int) time.Time {
		n := time.Now()
		return time.Date(n.Year(), n.Month(), n.Day()-daysAgo, hour, 0, 0, 0, time.Local)
	}
	// 1 + 1,000 + 234 = 1,235 and 1 + 2,000 = 2,001: 3,236 on one day.
	seedUsageThread(t, root, "alpha", "cal-a", "design", usageTurn("ca", "claude-opus-5", 1000, 234), at(3, 10))
	seedUsageThread(t, root, "beta", "cal-b", "design", usageTurn("cb", "claude-opus-5", 2000, 0), at(3, 15))
	// 1 + 50,000 + 5 = 50,006, on a model with no price.
	seedUsageThread(t, root, "alpha", "cal-a", "build", usageTurn("cc", "mystery-model-1", 50000, 5), at(60, 12))
	// 9,000,001, before the year. The grid reaches back 364–370 days and
	// since=400d cuts off 9,600 hours before the request, so 385 days
	// keeps about two weeks of margin on each side at any time of day in
	// any zone; at 400 days the noon stage fell out of that report once
	// the request passed noon.
	seedUsageThread(t, root, "alpha", "cal-old", "design", usageTurn("cd", "claude-opus-5", 9_000_000, 0), at(385, 12))
	// 1 + 700 + 76 = 777, committed with no MoE trailers.
	untimed := filepath.Join(root, run.ThreadPathFor("claude", "beta", "cal-untimed", "design"))
	if err := os.MkdirAll(filepath.Dir(untimed), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(untimed, []byte(usageTurn("ce", "claude-opus-5", 700, 76)), 0o644); err != nil {
		t.Fatal(err)
	}
	gittest.Run(t, root, "add", "-A")
	gittest.Run(t, root, "commit", "-m", "untimed")

	s := newTestServer(t, Options{Addr: "127.0.0.1:0", Root: root})
	return s, root, filepath.Join(root, run.ThreadPathFor("claude", "alpha", "cal-a", "build"))
}

var calCellRE = regexp.MustCompile(`<td class="l([0-4])" aria-label="([^"]+)"( tabindex="0")?></td>`)

// calSquares reads the rendered grid: every real day's label, the labels
// of active days, and the square that holds the tab stop.
func calSquares(t *testing.T, body string) (all, active []string, tabStop string) {
	t.Helper()
	for _, m := range calCellRE.FindAllStringSubmatch(body, -1) {
		all = append(all, m[2])
		if m[1] != "0" {
			active = append(active, m[2])
		}
		if m[3] != "" {
			tabStop = m[2]
		}
	}
	return all, active, tabStop
}

func calDay(daysAgo int) string {
	n := time.Now()
	return time.Date(n.Year(), n.Month(), n.Day()-daysAgo, 12, 0, 0, 0, time.Local).Format("January 2, 2006")
}

// TestUsageCalendarFragmentMatchesByDay: the fragment's squares and
// heading are the report's ByDay over the year — same-day stages summed
// across projects, the unpriced stage outside the 30-day window counted,
// the stage before the year and the untimed one left off and the
// omission said.
func TestUsageCalendarFragmentMatchesByDay(t *testing.T) {
	s, root, _ := calendarFixture(t)
	rr := get(t, s, "/usage?fragment=calendar")
	if rr.Code != http.StatusOK {
		t.Fatalf("fragment: HTTP %d %s", rr.Code, rr.Body.String())
	}
	if cc := rr.Header().Get("Cache-Control"); cc != "no-store" {
		t.Errorf("Cache-Control = %q", cc)
	}
	body := rr.Body.String()
	if !strings.HasPrefix(body, `<section class="cal" id="usage-calendar">`) || strings.Contains(body, "<html") || strings.Contains(body, "usage-table") {
		t.Errorf("fragment is not the bare calendar: %.200s", body)
	}
	all, active, tabStop := calSquares(t, body)
	// The DOM is row-major (a weekday per row); compare as sets.
	slices.Sort(active)
	if want := int(time.Now().Weekday()) + 1 + 52*7; len(all) != want {
		t.Errorf("%d real squares, want %d", len(all), want)
	}
	wantActive := []string{"3,236 tokens on " + calDay(3), "50,006 tokens on " + calDay(60)}
	if strings.Join(active, "|") != strings.Join(wantActive, "|") {
		t.Errorf("active squares = %q\nwant %q", active, wantActive)
	}
	if want := "0 tokens on " + calDay(0); tabStop != want {
		t.Errorf("tab stop on %q, want today %q", tabStop, want)
	}
	for _, want := range []string{
		`<h2 class="cal-h" id="cal-h">53,242 tokens in the last year</h2>`,
		"1 untimed transcript is counted in the report but on no day of the calendar.",
		" · Server time</span>",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("fragment missing %q", want)
		}
	}

	// The same squares, derived from the report the CLI's BY DAY prints.
	rep, err := usage.Gather(root, usage.Filter{Cutoff: calendarStart(time.Now())}, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	var fromByDay []string
	var sum int64
	start := calendarStart(time.Now()).Format("2006-01-02")
	today := time.Now().Format("2006-01-02")
	for _, key := range slices.Sorted(maps.Keys(rep.ByDay)) {
		n := usage.Tokens(rep.ByDay[key].Usage)
		if key < start || key > today || n == 0 {
			continue
		}
		d, _ := time.ParseInLocation("2006-01-02", key, time.Local)
		fromByDay = append(fromByDay, groupDigits(n)+" tokens on "+d.Format("January 2, 2006"))
		sum += n
	}
	slices.Sort(fromByDay)
	if strings.Join(active, "|") != strings.Join(fromByDay, "|") || sum != 53242 {
		t.Errorf("ByDay squares %q (sum %d)\nrendered %q", fromByDay, sum, active)
	}
}

// TestUsageCalendarFollowsScope: the project scope sets the squares and
// the scale; the report window does not.
func TestUsageCalendarFollowsScope(t *testing.T) {
	s, _, _ := calendarFixture(t)
	beta := getOK(t, s, "/usage?fragment=calendar&project=beta&since=1h")
	if _, active, _ := calSquares(t, beta); len(active) != 1 || active[0] != "2,001 tokens on "+calDay(3) {
		t.Errorf("beta squares = %q", active)
	}
	if !strings.Contains(beta, ">2,001 tokens in the last year<") || !strings.Contains(beta, "1 untimed transcript") {
		t.Errorf("beta heading or untimed note missing")
	}
	// A lone active day takes the top shade under its own scope.
	if !strings.Contains(beta, `<td class="l4" aria-label="2,001 tokens on `+calDay(3)+`"`) {
		t.Errorf("beta's lone day is not level 4")
	}
	alpha := getOK(t, s, "/usage?fragment=calendar&project=alpha")
	if !strings.Contains(alpha, ">51,241 tokens in the last year<") || strings.Contains(alpha, "untimed") {
		t.Errorf("alpha heading or untimed note wrong")
	}
}

// TestUsageCalendarLoading: the ordinary report leaves a placeholder
// that names the fragment and the script-free link, a window that
// already covers the year draws the grid inline with no second fetch,
// ?calendar=1 draws it inline above a short report, and the calendar
// stays above an empty report.
func TestUsageCalendarLoading(t *testing.T) {
	s, _, _ := calendarFixture(t)

	def := getOK(t, s, "/usage")
	for _, want := range []string{
		`<section class="cal" id="usage-calendar" data-cal-src="/usage?fragment=calendar">`,
		`<span class="cal-loading">Loading yearly heatmap…</span><a class="cal-link" href="/usage?calendar=1&amp;since=30d">Show yearly heatmap</a>`,
		`<label>Report window`,
		`<h2>Totals<span class="n">Last 30d · 3 transcripts</span></h2>`,
		"alpha/cal-a", "beta/cal-b",
	} {
		if !strings.Contains(def, want) {
			t.Errorf("default page missing %q", want)
		}
	}
	if strings.Contains(def, "cal-grid") || strings.Contains(def, "tokens in the last year") {
		t.Error("default page drew a calendar it has not gathered")
	}
	if strings.Index(def, `id="usage-calendar"`) > strings.Index(def, ">Totals<") || strings.Index(def, `class="usage-filter"`) > strings.Index(def, `id="usage-calendar"`) {
		t.Error("calendar is not between the filters and Totals")
	}
	if !strings.Contains(def, `<link rel="stylesheet" href="/static/usage.css"><script defer src="/static/usage.js"></script>`) {
		t.Error("usage page does not load the calendar's sheet and script")
	}

	scoped := getOK(t, s, "/usage?project=beta&since=7d")
	if !strings.Contains(scoped, `data-cal-src="/usage?fragment=calendar&amp;project=beta"`) ||
		!strings.Contains(scoped, `href="/usage?calendar=1&amp;project=beta&amp;since=7d"`) {
		t.Error("scoped placeholder does not carry its project and window")
	}

	wide := getOK(t, s, "/usage?since=400d")
	if strings.Contains(wide, "data-cal-src") || !strings.Contains(wide, ">53,242 tokens in the last year<") {
		t.Error("a year-wide report did not draw its own calendar")
	}
	if !strings.Contains(wide, "alpha/cal-old") {
		t.Error("the 400-day report lost the stage before the calendar")
	}

	inline := getOK(t, s, "/usage?calendar=1")
	if strings.Contains(inline, "data-cal-src") || !strings.Contains(inline, ">53,242 tokens in the last year<") ||
		!strings.Contains(inline, "Last 30d · 3 transcripts") {
		t.Error("?calendar=1 did not draw the year above the 30-day report")
	}

	empty := getOK(t, s, "/usage?project=alpha&since=1s&calendar=1")
	if !strings.Contains(empty, "No stage transcripts in the window") || !strings.Contains(empty, ">51,241 tokens in the last year<") {
		t.Error("an empty report window lost the calendar or its empty state")
	}
}

// TestUsageCalendarNavRefresh: the shell's live refresh is the nav
// alone — no report, no year, nothing to swap the grid with — even from
// a page that asked for the year inline.
func TestUsageCalendarNavRefresh(t *testing.T) {
	s, _, _ := calendarFixture(t)
	rr := get(t, s, "/usage?calendar=1&live=1")
	if rr.Code != http.StatusOK {
		t.Fatalf("live: HTTP %d", rr.Code)
	}
	body := rr.Body.String()
	if strings.Contains(body, "usage-calendar") || strings.Contains(body, "Totals") || !strings.Contains(body, `id="nav-board" data-live`) {
		t.Errorf("live response is not nav-only: %.300s", body)
	}
}

func TestUsageCalendarRejectsBadInput(t *testing.T) {
	s, _, _ := calendarFixture(t)
	for path, want := range map[string]int{
		"/usage?fragment=calendar&project=nope": http.StatusNotFound,
		"/usage?fragment=calendar&project=../x": http.StatusNotFound,
		"/usage?calendar=1&since=banana":        http.StatusBadRequest,
		"/usage?calendar=1&project=nope":        http.StatusNotFound,
		"/usage?live=1&since=banana":            http.StatusBadRequest,
	} {
		if got := get(t, s, path).Code; got != want {
			t.Errorf("GET %s = %d, want %d", path, got, want)
		}
	}
}

// TestUsageCalendarUnreadableHistory: with a transcript inside the year
// but outside the 30-day window made unreadable, the ordinary report
// still answers — so it never opened that transcript — while the year
// fails: the fragment is an error, ?calendar=1 keeps its tables and
// shows the link with no squares, and nothing reads as zero usage.
func TestUsageCalendarUnreadableHistory(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root reads a mode-000 file")
	}
	s, _, old := calendarFixture(t)
	if err := os.Chmod(old, 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(old, 0o644) })

	def := getOK(t, s, "/usage")
	if !strings.Contains(def, "data-cal-src") || !strings.Contains(def, "alpha/cal-a") {
		t.Error("the 30-day report did not answer around unreadable annual history")
	}
	// A nav refresh reads nothing: not the year, and not a report whose
	// window would reach the unreadable transcript.
	for _, path := range []string{"/usage?live=1&calendar=1", "/usage?live=1&since=400d"} {
		if strings.Contains(getOK(t, s, path), "usage-calendar") {
			t.Errorf("%s rendered the calendar", path)
		}
	}

	frag := get(t, s, "/usage?fragment=calendar")
	if frag.Code != http.StatusInternalServerError || !strings.Contains(frag.Body.String(), "Couldn't load the yearly heatmap.") {
		t.Errorf("fragment over unreadable history: HTTP %d %q", frag.Code, frag.Body.String())
	}

	inline := getOK(t, s, "/usage?calendar=1")
	if !strings.Contains(inline, `<p class="cal-msg" role="status">Couldn't load the yearly heatmap. <a class="cal-link" href="/usage?calendar=1&amp;since=30d">Show yearly heatmap</a></p>`) {
		t.Errorf("failed inline calendar: %s", htmlSection(t, inline, `id="usage-calendar"`, "</section>"))
	}
	if strings.Contains(inline, "cal-grid") || strings.Contains(inline, "tokens in the last year") || strings.Contains(inline, "data-cal-src") {
		t.Error("a failed year drew squares or a total, or asked the script to retry")
	}
	if !strings.Contains(inline, "alpha/cal-a") || strings.Count(inline, `class="usage-table"`) != 2 {
		t.Error("the report's tables did not survive the calendar's failure")
	}

	if err := os.Chmod(old, 0o644); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(getOK(t, s, "/usage?fragment=calendar"), ">53,242 tokens in the last year<") {
		t.Error("the year did not recover once its history was readable")
	}
}

// TestUsageCalendarPalette: one set of level variables per theme feeds
// squares and legend alike; zero and level 3 are shell colours, the rest
// the design's ambers. Pinned per rule, because a substring of the sheet
// would pass on a light value sitting in the dark block.
func TestUsageCalendarPalette(t *testing.T) {
	rules := cssScopes(t, "usage.css")[""]
	want := map[string]map[string]string{
		".cal": {
			"--cal-0": "var(--surface)", "--cal-1": "#edca7b", "--cal-2": "#d79e1e",
			"--cal-3": "var(--amber)", "--cal-4": "#875308",
		},
		`[data-theme="dark"] .cal`: {
			"--cal-0": "var(--hover)", "--cal-1": "#6a471e", "--cal-2": "#9e6719",
			"--cal-3": "var(--accent)", "--cal-4": "#f1bb4f",
		},
	}
	for sel, decls := range want {
		r, ok := hasSelector(rules, sel)
		if !ok {
			t.Fatalf("usage.css has no %s rule", sel)
		}
		got := cssDecls(r.Body)
		for k, v := range decls {
			if got[k] != v {
				t.Errorf("%s %s = %q, want %q", sel, k, got[k], v)
			}
		}
	}
	for l := range 5 {
		sel := fmt.Sprintf(".cal .l%d", l)
		r, ok := hasSelector(rules, sel)
		if !ok || cssDecls(r.Body)["background"] != fmt.Sprintf("var(--cal-%d)", l) {
			t.Errorf("%s does not paint level %d from its variable", sel, l)
		}
	}
	// The shell colours the calendar borrows are the ones the design named.
	shell := cssScopes(t, "style.css")[""]
	for sel, decls := range map[string]map[string]string{
		`:root`:               {"--surface": "#f5f2e9", "--amber": "#b07800"},
		`[data-theme="dark"]`: {"--hover": "#2f2d2a", "--accent": "#d78700"},
	} {
		r, ok := hasSelector(shell, sel)
		if !ok {
			t.Fatalf("style.css has no %s rule", sel)
		}
		got := cssDecls(r.Body)
		for k, v := range decls {
			if got[k] != v {
				t.Errorf("style.css %s %s = %q, want %q", sel, k, got[k], v)
			}
		}
	}
}
