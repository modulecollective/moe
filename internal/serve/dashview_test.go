package serve

import (
	"strings"
	"testing"
	"time"

	"github.com/modulecollective/moe/internal/dash"
	"github.com/modulecollective/moe/internal/md"
)

// boardBucketRows covers active, backlog and completed runs alongside
// intent and chore rows.
func boardBucketRows(now time.Time) []dash.Row {
	return []dash.Row{
		{Project: "alpha", Run: "building", Workflow: "sdlc", Stage: "build", Note: "sdlc:build", Bucket: dash.BucketActiveRuns, When: now},
		{Project: "alpha", Run: "steady", Bucket: dash.BucketIntents, Note: "Hold the board steady", When: now},
		{Project: "alpha", Run: "readme", Bucket: dash.BucketChores, Note: "due · README is stale <3>", When: now},
		{Project: "alpha", Run: "spark", Workflow: "sdlc", Stage: "design", Note: "sdlc:design", Stopped: true, Bucket: dash.BucketBacklog, When: now},
		{Project: "alpha", Run: "parent", Workflow: "sdlc", Stage: "design", Note: "sdlc:design · @alpha/ws", Detail: "@alpha/ws", Bucket: dash.BucketBacklog, When: now},
		{Project: "alpha", Run: "landed", Workflow: "sdlc", Note: "sdlc:merged · reopen?", Bucket: dash.BucketCompletedRuns, When: now},
		{Project: "alpha", Run: "dropped", Workflow: "idea", Note: "idea:closed", Bucket: dash.BucketCompletedRuns, When: now},
		{Project: "alpha", Run: "talk", Workflow: "chat", Note: "chat:retired · history", Bucket: dash.BucketCompletedRuns, When: now},
		{Project: "alpha", Run: "kid", Workflow: "sdlc", Note: "sdlc:closed · reopen?", Bucket: dash.BucketCompletedRuns, When: now, StageBlocked: true},
	}
}

func TestEveryBoardRowDrawsOneStatusLine(t *testing.T) {
	now := time.Now()
	root := t.TempDir()
	seedProject(t, root, "alpha")
	s := newTestServer(t, Options{Addr: "127.0.0.1:0", Root: root,
		GatherDash: func() ([]dash.Row, int, int, error) { return boardBucketRows(now), 1, 1, nil },
	})
	for _, path := range []string{"/", "/?live=1", "/projects/alpha"} {
		body := getBody(t, s, path)
		row := func(href string) string {
			return htmlSection(t, body, `class="slug" href="`+href+`">`, "</li>")
		}
		hrefs := []string{"/run/alpha/building", "/run/alpha/spark", "/run/alpha/parent", "/run/alpha/landed", "/run/alpha/dropped", "/run/alpha/talk", "/run/alpha/kid"}
		for _, href := range hrefs {
			r := row(href)
			if n := strings.Count(r, `<span class="status-parts">`); n != 1 || !strings.Contains(r, `<span class="dot `) {
				t.Errorf("%s %s: %d status lines, want one with a dot:\n%s", path, href, n, r)
			}
		}
		if path != "/?live=1" && strings.Count(body, `<span class="row-meta"><span class="status">`) != 0 {
			t.Errorf("%s still renders the bare status fallback", path)
		}

		spark := row("/run/alpha/spark")
		assertInOrder(t, path+" parked", spark, `<span class="dot dot-idle"></span><span class="status-label">Parked</span>`, `<span class="run-stage">sdlc:design</span>`, "<time")
		if strings.Contains(spark, `class="note"`) {
			t.Errorf("%s parked row keeps a note:\n%s", path, spark)
		}
		if p := row("/run/alpha/parent"); !strings.Contains(p, `<span class="note">@alpha/ws</span>`) {
			t.Errorf("%s backlog row lost its detail note:\n%s", path, p)
		}
		assertInOrder(t, path+" merged", row("/run/alpha/landed"),
			`<span class="note">reopen?</span>`, `<span class="dot dot-done"></span><span class="status-label">Closed</span>`, `<span class="run-stage">sdlc:merged</span>`)
		// An old closed idea is a record, and still renders as one.
		assertInOrder(t, path+" old idea", row("/run/alpha/dropped"),
			`<span class="dot dot-done"></span><span class="status-label">Closed</span>`, `<span class="run-stage">idea:closed</span>`)
		assertInOrder(t, path+" chat", row("/run/alpha/talk"),
			`<span class="note">history</span>`, `<span class="run-stage">chat:retired</span>`)
		// The finished rows' section is Closed: some were abandoned, not
		// completed.
		if !strings.Contains(body, `<section id="completed" data-live>`) || !strings.Contains(body, `<h2>Closed<span class="n"`) || strings.Contains(body, "<h2>Completed") {
			t.Errorf("%s: the finished rows' section should be headed Closed", path)
		}
		// A row's badges sit before its meta column, outside it, so the
		// columns line up whatever badges a row carries.
		assertInOrder(t, path+" badged row", row("/run/alpha/kid"),
			`<span class="note">reopen?</span>`, `<span class="row-badges"><span class="badge badge-fail"`, `<span class="row-meta">`, `<span class="dot dot-done"></span>`, `<span class="run-stage">sdlc:closed</span>`)

		if path != "/projects/alpha" {
			continue
		}
		// An intent or chore row is a registration with no status word: the
		// slug and its note are the whole row, with no bare dot beside them.
		for href, note := range map[string]string{"/run/alpha/steady": "Hold the board steady", "/chore/alpha/readme": "due · README is stale &lt;3&gt;"} {
			r := row(href)
			if !strings.Contains(r, `<span class="note">`+note+`</span>`) {
				t.Errorf("%s %s: lost its note:\n%s", path, href, r)
			}
			for _, absent := range []string{`class="dot`, "row-meta", "status-parts", "run-stage", "<time"} {
				if strings.Contains(r, absent) {
					t.Errorf("%s %s: a statusless intent or chore row renders %q:\n%s", path, href, absent, r)
				}
			}
		}
		// The sections around them keep their dots.
		for _, id := range []string{"intents", "chores"} {
			if sec := htmlSection(t, body, `<section id="`+id+`"`, "</section>"); strings.Contains(sec, `class="dot`) || strings.Contains(sec, "row-meta") {
				t.Errorf("%s #%s still draws a status:\n%s", path, id, sec)
			}
		}
	}
}

// The board status line carries the project counts. Serve status lives
// in the navigation.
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

// An active row on the Board and the hub reads as one
// status line on the right — dot, state word when there is live state,
// badges, workflow:stage as plain text, one age without "ago" — and the
// note keeps only dash.Row.Detail.
func TestBoardActiveRowsComposeFromFields(t *testing.T) {
	now := time.Now()
	rows := boardStatusRows(now)
	root := t.TempDir()
	seedProject(t, root, "alpha")
	s := newTestServer(t, Options{Addr: "127.0.0.1:0", Root: root,
		GatherDash: func() ([]dash.Row, int, int, error) { return rows, 1, 1, nil },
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
			`<span class="row-badges"><span class="badge badge-mark">Waiting for input</span></span>`,
			`<span class="row-meta">`,
			`<span class="dot dot-live"></span><span class="status-label">Running</span></span>`,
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
			`<span class="status-label">Needs you</span><span class="status-detail">paused</span>`,
			`<span class="run-stage">sdlc:design</span>`, `>4m</time>`)
		waiting := row("waiting")
		assertInOrder(t, path+" quiet row", waiting,
			`<span class="badge badge-mark">Unread input</span>`, `<span class="badge badge-mark">Unfinished</span>`,
			`<span class="row-meta">`, `<span class="status"><span class="dot dot-idle"></span></span>`,
			`<span class="run-stage">sdlc:review</span>`, `>1h</time>`)
		if strings.Contains(waiting, "status-label") || strings.Contains(waiting, `class="note"`) || strings.Contains(waiting, "· input") {
			t.Errorf("%s quiet row should have a dot, no state word and no note:\n%s", path, waiting)
		}
		blocked := row("stuck")
		assertInOrder(t, path+" blocked row", blocked,
			`<span class="badge badge-fail">Blocked</span>`, `<span class="badge badge-mark">Unread input</span>`,
			`<span class="row-meta">`, `<span class="dot dot-idle"></span>`, `<span class="run-stage">sdlc:review</span>`, "<time")
		if _, meta, _ := strings.Cut(blocked, `<span class="row-meta">`); strings.Contains(meta, "badge") {
			t.Errorf("%s blocked row keeps a badge in its meta column:\n%s", path, meta)
		}
		if shipped := row("shipped"); !strings.Contains(shipped, `<span class="run-stage">sdlc:awaiting merge</span>`) ||
			!strings.Contains(shipped, `<span class="note">#42</span>`) {
			t.Errorf("%s shipped row:\n%s", path, shipped)
		}
		// A completed row gives its note's workflow:state word to the stage
		// and wears the done dot.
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

// The run page header carries the same parts as the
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
		{"building", []string{`<span class="status-label">Running</span></span>`, `<span class="badge badge-mark">Waiting for input</span>`, `<span class="run-stage">sdlc:build</span>`, `>2m</time>`, ` · @main`}},
		{"held", []string{`<span class="status-label">Needs you</span><span class="status-detail">paused</span>`, `<span class="run-stage">sdlc:design</span>`, `>4m</time>`}},
		{"waiting", []string{`<span class="dot dot-idle"></span><span class="status-label">Stopped</span>`, `<span class="badge badge-mark">Unread input</span>`, `<span class="badge badge-mark">Unfinished</span>`, `<span class="run-stage">sdlc:review</span>`, `>1h</time>`}},
		{"stuck", []string{`<span class="status-label">Stopped</span>`, `<span class="badge badge-fail">Blocked</span>`, `<span class="badge badge-mark">Unread input</span>`, `<span class="run-stage">sdlc:review</span>`, `>21m</time>`}},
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

// A run's status line answers who runs it, whether anything does, and
// which stage: the owner's running stage wins over the parked one, a
// running phase under another word folds into the age, and an in-progress
// run with no owner says Stopped, and a Backlog run, one nobody has
// started, Parked.
func TestStatusLineSaysWhoRunsWhichStage(t *testing.T) {
	now := time.Now()
	root := t.TempDir()
	seedProject(t, root, "alpha")
	rows := []dash.Row{
		{Project: "alpha", Run: "by-serve", Workflow: "sdlc", Stage: "design", RunningDoc: "build", LiveStage: "build", Driver: "serve",
			Control: "agent running build 3m ago", Bucket: dash.BucketActiveRuns, When: now.Add(-time.Hour)},
		{Project: "alpha", Run: "finishing", Workflow: "sdlc", Stage: "design", RunningDoc: "build", LiveStage: "build", Driver: "operator",
			Control: "finishing · agent running build 4m ago", Bucket: dash.BucketActiveRuns, When: now.Add(-time.Hour)},
		{Project: "alpha", Run: "idle", Workflow: "sdlc", Stage: "design", Stopped: true, Bucket: dash.BucketActiveRuns, When: now.Add(-2 * time.Hour)},
		{Project: "alpha", Run: "spark", Workflow: "sdlc", Stage: "design", Note: "sdlc:design", Stopped: true, Bucket: dash.BucketBacklog, When: now},
	}
	s := newTestServer(t, Options{Addr: "127.0.0.1:0", Root: root,
		GatherDash: func() ([]dash.Row, int, int, error) { return rows, 1, 1, nil },
	})
	body := getBody(t, s, "/")
	row := func(run string) string { return htmlSection(t, body, `href="/run/alpha/`+run+`">`, "</li>") }

	assertInOrder(t, "serve", row("by-serve"), `<span class="dot dot-live"></span><span class="status-label">Running</span>`,
		`<span class="status-who" title="Serve launched this turn headless">by serve</span>`, `<span class="run-stage">sdlc:build</span>`, `>3m</time>`)
	fin := row("finishing")
	assertInOrder(t, "finishing", fin, `<span class="status-label">Running</span>`, `by operator</span>`, `<span class="run-stage">sdlc:build</span>`, `>4m</time>`)
	if strings.Contains(fin, "status-detail") {
		t.Errorf("a finishing run should read Running with its specifics on hover:\n%s", fin)
	}
	idle := row("idle")
	assertInOrder(t, "stopped", idle, `<span class="dot dot-idle"></span><span class="status-label">Stopped</span>`, `<span class="run-stage">sdlc:design</span>`, `>2h</time>`)
	if strings.Contains(idle, "status-who") {
		t.Errorf("a stopped run names no one running it:\n%s", idle)
	}
	if r := row("spark"); !strings.Contains(r, `<span class="dot dot-idle"></span><span class="status-label">Parked</span>`) {
		t.Errorf("Backlog row spark should read Parked:\n%s", r)
	}
}

// An open row's PR number links to its recorded PR, in a new tab; nothing
// else in the note does, and a URL that is not http(s) or does not end in
// that number links nothing.
func TestDetailLinksThePRNumber(t *testing.T) {
	const pr = "https://github.com/o/r/pull/12"
	for _, tc := range []struct {
		name, detail, url string
		want              string
	}{
		{"number alone", "#12", pr, `<a href="` + pr + `"` + md.ExternalAttrs + `>#12</a>`},
		{"after a title, before a workspace", "Fix <b> · #12 @ws", pr, `Fix &lt;b&gt; · <a href="` + pr + `"` + md.ExternalAttrs + `>#12</a> @ws`},
		{"inside a longer word", "#123 · a#12", pr, `#123 · a#12`},
		{"escaped quote is not the number", `say "hi"`, "https://x/34", `say &#34;hi&#34;`},
		{"trailing slash", "#12", "https://github.com/o/r/pull/", `#12`},
		{"title that reads like the number", "#12 · #12", pr, `#12 · <a href="` + pr + `"` + md.ExternalAttrs + `>#12</a>`},
		{"no URL", "#12", "", `#12`},
		{"not http", "#12", "javascript:alert(1)//12", `#12`},
		{"other number", "#12", "https://github.com/o/r/pull/13", `#12`},
		{"quotes in the URL", "#12", `https://x/"><script>/12`, `<a href="https://x/&#34;&gt;&lt;script&gt;/12"` + md.ExternalAttrs + `>#12</a>`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := string(detailHTML(dash.Row{Detail: tc.detail, PRURL: tc.url})); got != tc.want {
				t.Errorf("detailHTML(%q, %q) = %s, want %s", tc.detail, tc.url, got, tc.want)
			}
		})
	}
}

// The Docket takes the PR number detailHTML links out of the note: the
// rest keeps every other part once, joined as dash.joinDetail joins them,
// with no separator left behind, and a row without a matching PR keeps
// its whole escaped note and no link.
func TestDocketDetailMovesThePRBesideTheSlug(t *testing.T) {
	const pr = "https://github.com/o/r/pull/12"
	for _, tc := range []struct {
		name, detail, url string
		pr                bool
		rest              string
	}{
		{"number alone", "#12", pr, true, ""},
		{"before a workspace", "#12 @ws", pr, true, "@ws"},
		{"after a title", "Fix <b> · #12", pr, true, "Fix &lt;b&gt;"},
		{"between a title and a workspace", "Fix · #12 @ws", pr, true, "Fix @ws"},
		{"before a hint", "#12 · close?", pr, true, "close?"},
		{"title that reads like the number", "#12 · #12", pr, true, "#12"},
		{"no URL", "#12 @ws", "", false, "#12 @ws"},
		{"other number", "#12", "https://github.com/o/r/pull/13", false, "#12"},
		{"not http", "#12", "javascript:alert(1)//12", false, "#12"},
		{"workspace only", "@ws", "", false, "@ws"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			link, rest := docketDetail(dash.Row{Detail: tc.detail, PRURL: tc.url})
			if (link != nil) != tc.pr || string(rest) != tc.rest {
				t.Fatalf("docketDetail(%q, %q) = %v, %q; want link %v, %q", tc.detail, tc.url, link, rest, tc.pr, tc.rest)
			}
			if link != nil && (link.URL != tc.url || link.Text != "#12") {
				t.Errorf("link = %+v", *link)
			}
		})
	}
}
