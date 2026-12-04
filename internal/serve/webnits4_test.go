package serve

import (
	"strings"
	"testing"
	"time"

	"github.com/modulecollective/moe/internal/dash"
	"github.com/modulecollective/moe/internal/run"
)

// web-nits-4 rows: every row in every bucket draws one status line with a
// dot. A run row that is not ACTIVE gives its note's workflow:state word to
// the stage; a COMPLETED row wears the done dot; intent and chore rows keep
// their prose whole, with the idle dot and no stage or time.
func webnits4Rows(now time.Time) []dash.Row {
	return []dash.Row{
		{Project: "alpha", Run: "building", Workflow: "sdlc", Stage: "build", Note: "sdlc:build", Bucket: dash.BucketActiveRuns, When: now},
		{Project: "alpha", Run: "steady", Bucket: dash.BucketIntents, Note: "Hold the board steady", When: now},
		{Project: "alpha", Run: "readme", Bucket: dash.BucketChores, Note: "due · README is stale <3>", When: now},
		{Project: "alpha", Run: "spark", Workflow: "idea", Note: "idea:capture", Bucket: dash.BucketBacklog, When: now},
		{Project: "alpha", Run: "parent-idea", Workflow: "idea", Note: "idea:capture · spawned → alpha/kid", Bucket: dash.BucketBacklog, When: now},
		{Project: "alpha", Run: "landed", Workflow: "sdlc", Note: "sdlc:merged · reopen?", Bucket: dash.BucketCompletedRuns, When: now},
		{Project: "alpha", Run: "grown", Workflow: "idea", Note: "idea:promoted → alpha/landed", Bucket: dash.BucketCompletedRuns, When: now},
		{Project: "alpha", Run: "talk", Workflow: "chat", Note: "chat:retired · history", Bucket: dash.BucketCompletedRuns, When: now},
		{Project: "alpha", Run: "kid", Workflow: "sdlc", Note: "sdlc:closed · from alpha/parent-idea", Bucket: dash.BucketCompletedRuns, When: now, Agent: true},
	}
}

func TestEveryBoardRowDrawsOneStatusLine(t *testing.T) {
	now := time.Now()
	root := t.TempDir()
	seedProject(t, root, "alpha")
	s := newTestServer(t, Options{Addr: "127.0.0.1:0", Root: root,
		GatherDash: func(string) ([]dash.Row, int, int, []int, error) { return webnits4Rows(now), 1, 1, nil, nil },
	})
	for _, path := range []string{"/", "/?live=1", "/projects/alpha"} {
		body := getBody(t, s, path)
		row := func(href string) string {
			return htmlSection(t, body, `class="slug" href="`+href+`">`, "</li>")
		}
		hrefs := []string{"/run/alpha/building", "/run/alpha/spark", "/run/alpha/parent-idea", "/run/alpha/landed", "/run/alpha/grown", "/run/alpha/talk", "/run/alpha/kid"}
		if path == "/projects/alpha" {
			hrefs = append(hrefs, "/run/alpha/steady", "/chore/alpha/readme")
		}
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
		assertInOrder(t, path+" idea", spark, `<span class="dot dot-idle"></span>`, `<span class="run-stage">idea:capture</span>`, "<time")
		if strings.Contains(spark, `class="note"`) {
			t.Errorf("%s idea row keeps a note:\n%s", path, spark)
		}
		if p := row("/run/alpha/parent-idea"); !strings.Contains(p, `<span class="note">spawned → <a href="/run/alpha/kid">alpha/kid</a></span>`) {
			t.Errorf("%s spawning idea lost its lineage link:\n%s", path, p)
		}
		assertInOrder(t, path+" merged", row("/run/alpha/landed"),
			`<span class="note">reopen?</span>`, `<span class="dot dot-done"></span>`, `<span class="run-stage">sdlc:merged</span>`)
		assertInOrder(t, path+" promoted", row("/run/alpha/grown"),
			`<span class="note">→ <a href="/run/alpha/landed">alpha/landed</a></span>`, `<span class="dot dot-done"></span>`, `<span class="run-stage">idea:promoted</span>`)
		assertInOrder(t, path+" chat", row("/run/alpha/talk"),
			`<span class="note">history</span>`, `<span class="run-stage">chat:retired</span>`)
		assertInOrder(t, path+" spawned child", row("/run/alpha/kid"),
			`<span class="note">from alpha/parent-idea</span>`, `<span class="dot dot-done"></span>`, `<span class="badge badge-agent"`, `<span class="run-stage">sdlc:closed</span>`)

		if path != "/projects/alpha" {
			continue
		}
		for href, note := range map[string]string{"/run/alpha/steady": "Hold the board steady", "/chore/alpha/readme": "due · README is stale &lt;3&gt;"} {
			r := row(href)
			assertInOrder(t, path+" "+href, r, `<span class="note">`+note+`</span>`, `<span class="dot dot-idle"></span>`)
			if strings.Contains(r, "run-stage") || strings.Contains(r, "<time") {
				t.Errorf("%s %s: an intent or chore row has no stage and no time:\n%s", path, href, r)
			}
		}
	}
}

// A docketed idea reads as it does in Backlog. A riding entry has no state
// word, since its Running status says so; next and held keep theirs.
func TestDocketEntriesAreOneLineAndRidingHasNoStateWord(t *testing.T) {
	f := &docketFake{view: DocketView{Hash: "h1", Entries: []DocketEntryView{
		{Ref: "alpha/fix-it", State: "riding"},
		{Ref: "beta/other", State: "next"},
		{Ref: "alpha/my-idea", To: "design", Blocks: true, State: "held"},
	}}}
	now := time.Now()
	rows := []dash.Row{
		{Project: "alpha", Run: "fix-it", Workflow: "sdlc", Stage: "build", Bucket: dash.BucketActiveRuns, When: now, Control: "agent running build 1m ago"},
		{Project: "beta", Run: "other", Workflow: "sdlc", Stage: "design", Bucket: dash.BucketActiveRuns, When: now},
		{Project: "alpha", Run: "my-idea", Workflow: "idea", Note: "idea:capture", Bucket: dash.BucketBacklog, When: now},
	}
	s, _ := docketServer(t, f, rows)
	sec := htmlSection(t, getBody(t, s, "/"), `<section id="docket" data-live>`, "</section>")
	for _, gone := range []string{"docket-reason", "docket-head", "docket-body", "status-line", "waits behind", ">riding<", "docket-state riding"} {
		if strings.Contains(sec, gone) {
			t.Errorf("docket section carries %q:\n%s", gone, sec)
		}
	}
	riding := htmlSection(t, sec, `data-ref="alpha/fix-it"`, "</li>")
	assertInOrder(t, "riding", riding, `href="/run/alpha/fix-it"`, `<span class="status-label">Running</span>`, `<span class="run-stage">sdlc:build</span>`)
	assertInOrder(t, "next", htmlSection(t, sec, `data-ref="beta/other"`, "</li>"), `<span class="docket-state next">next</span>`, `<span class="status-parts">`)
	idea := htmlSection(t, sec, `data-ref="alpha/my-idea"`, "</li>")
	assertInOrder(t, "held idea", idea,
		`<div class="docket-main">`, `href="/run/alpha/my-idea"`, `<span class="docket-state held">held</span>`, ">to:design<", ">blocks<",
		`<span class="dot dot-idle"></span>`, `<span class="run-stage">idea:capture</span>`, `</div>`, `name="action" value="set"`, `name="action" value="rm"`)
	if strings.Contains(idea, `class="note"`) {
		t.Errorf("docketed idea keeps a note:\n%s", idea)
	}
}

// A run an intent links that the board has no row for still renders as a
// row: a dot from its own status and its workflow as the stage.
func TestIntentWorkFallsBackToABareRow(t *testing.T) {
	root := t.TempDir()
	seedRun(t, root, "alpha", "goal", dash.IntentWorkflow)
	for _, id := range []string{"on-board", "off-board"} {
		seedRun(t, root, "alpha", id, "sdlc")
		md, err := run.Load(root, "alpha", id)
		if err != nil {
			t.Fatal(err)
		}
		md.Intent = "alpha/goal"
		if id == "off-board" {
			md.Status = run.StatusMerged
		}
		writeRunJSON(t, root, md)
	}
	rows := []dash.Row{{Project: "alpha", Run: "on-board", Workflow: "sdlc", Stage: "build", Bucket: dash.BucketActiveRuns, When: time.Now()}}
	s := newTestServer(t, Options{Addr: "127.0.0.1:0", Root: root,
		GatherDash: func(string) ([]dash.Row, int, int, []int, error) { return rows, 1, 1, nil, nil }})
	work := htmlSection(t, getBody(t, s, "/run/alpha/goal"), `<section class="intent-work">`, "</section>")
	assertInOrder(t, "on board", htmlSection(t, work, `href="/run/alpha/on-board"`, "</li>"),
		`<span class="dot dot-idle"></span>`, `<span class="run-stage">sdlc:build</span>`)
	assertInOrder(t, "off board", htmlSection(t, work, `href="/run/alpha/off-board"`, "</li>"),
		`<span class="dot dot-done"></span><span class="status-label">Merged</span>`, `<span class="run-stage">sdlc</span>`)
	if strings.Contains(work, `<span class="badge">sdlc</span>`) || strings.Contains(work, "plain-list") {
		t.Errorf("intent work keeps the old list:\n%s", work)
	}
}

// A board hit on /search renders as its board row; a library hit keeps its
// label and title.
func TestSearchRunHitsRenderAsBoardRows(t *testing.T) {
	s := searchServer(t, 0)
	body := htmlSection(t, getBody(t, s, "/search?q=login"), `<main class="main" id="main">`, "</main>")
	for _, gone := range []string{`<span class="badge">Active</span>`, `<span class="badge">Completed</span>`} {
		if strings.Contains(body, gone) {
			t.Errorf("search still carries %s:\n%s", gone, body)
		}
	}
	assertInOrder(t, "active hit", htmlSection(t, body, `href="/run/alpha/fix-login"`, "</li>"), `<span class="status-parts">`, `<span class="dot dot-idle"></span>`)
	assertInOrder(t, "completed hit", htmlSection(t, body, `href="/run/alpha/old-fix-login"`, "</li>"), `<span class="dot dot-done"></span>`)
	lore := htmlSection(t, getBody(t, s, "/search?q=rebase"), `<main class="main" id="main">`, "</main>")
	if want := `<li class="row"><a class="slug" href="/lore/git-quirk">git-quirk</a><span class="note">Git rebase refuses on dirty files</span></li>`; !strings.Contains(lore, want) {
		t.Errorf("lore hit changed:\n%s", lore)
	}
}

func TestDocketLineAndDoneDotStyles(t *testing.T) {
	top := cssScopes(t, "style.css")[""]
	idle, ok := hasSelector(top, ".dot-idle")
	done, ok2 := hasSelector(top, ".dot-done")
	if !ok || !ok2 || idle.Body == done.Body || strings.Contains(strings.Join(done.Selectors, ","), ".dot-idle") {
		t.Errorf("done and idle dots should differ: %+v %+v", idle, done)
	}
	main, ok := hasSelector(top, ".docket-main")
	if !ok || !strings.Contains(main.Body, "display: flex") || !strings.Contains(main.Body, "flex-wrap: wrap") {
		t.Errorf(".docket-main should be a wrapping flex line: %+v", main)
	}
	for _, scope := range cssScopes(t, "style.css") {
		for _, r := range scope {
			for _, sel := range r.Selectors {
				for _, gone := range []string{".docket-head", ".docket-body", ".docket-reason"} {
					if strings.Contains(sel, gone) {
						t.Errorf("a rule still selects %s: %s", gone, sel)
					}
				}
			}
		}
	}
}
