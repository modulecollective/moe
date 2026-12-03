package serve

import (
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/modulecollective/moe/internal/dash"
	"github.com/modulecollective/moe/internal/input"
)

const spentHint = "Reply with direction for one more review turn, or close the run."

// web-nits-2 #3: intents and chores leave the board for each project hub,
// where they sit above Active, in the page and in its live response.
func TestIntentsAndChoresMoveToTheProjectHub(t *testing.T) {
	root := t.TempDir()
	seedProject(t, root, "alpha")
	seedProject(t, root, "_cabinet")
	now := time.Now()
	rows := []dash.Row{
		{Project: "alpha", Run: "fix-it", Workflow: "sdlc", Stage: "build", Bucket: dash.BucketActiveRuns, When: now},
		{Project: "alpha", Run: "ship-faster", Bucket: dash.BucketIntents, Note: "Ship faster"},
		{Project: "alpha", Run: "readme-refresh", Bucket: dash.BucketChores, Note: "weekly"},
		{Project: "_cabinet", Run: "level-up", Bucket: dash.BucketIntents, Note: "Level up"},
	}
	gather := func(project string) ([]dash.Row, int, int, []int, error) {
		if project == "" {
			return rows, 2, 1, nil, nil
		}
		var out []dash.Row
		for _, r := range rows {
			if r.Project == project {
				out = append(out, r)
			}
		}
		return out, 1, 1, nil, nil
	}
	s := newTestServer(t, Options{Addr: "127.0.0.1:0", Root: root, GatherDash: gather})

	for _, path := range []string{"/", "/?live=1"} {
		body := getBody(t, s, path)
		for _, gone := range []string{`id="intents"`, `id="chores"`, "/intent/new", "ship-faster", "readme-refresh"} {
			if strings.Contains(body, gone) {
				t.Errorf("%s still carries %q", path, gone)
			}
		}
		if !strings.Contains(body, `id="active"`) || !strings.Contains(body, `id="backlog"`) {
			t.Errorf("%s lost Active or Backlog", path)
		}
	}
	for _, path := range []string{"/intents", "/chores"} {
		if rr := get(t, s, path); rr.Code != http.StatusNotFound {
			t.Errorf("%s answered %d, want no route", path, rr.Code)
		}
	}
	nav := htmlSection(t, getBody(t, s, "/"), "<nav", "</nav>")
	if strings.Contains(nav, `href="/intents"`) || strings.Contains(nav, `href="/chores"`) {
		t.Errorf("nav grew an intents or chores entry:\n%s", nav)
	}
	for _, path := range []string{"/projects/alpha", "/projects/alpha?live=1"} {
		body := getBody(t, s, path)
		assertInOrder(t, path, body, `<section id="intents"`, "ship-faster", `<section id="chores"`, "readme-refresh", `<section id="active"`, "fix-it", `<section id="backlog"`)
		assertInOrder(t, path+" capture actions", body, `href="/intent/new?project=alpha"`, `href="/projects/alpha/chores/new"`, `href="/idea/new?project=alpha"`)
	}
	cabinet := getBody(t, s, "/projects/_cabinet")
	if !strings.Contains(htmlSection(t, cabinet, `<section id="intents"`, "</section>"), `href="/run/_cabinet/level-up"`) {
		t.Errorf("the _cabinet hub should list the top-level intents")
	}
}

// web-nits-2 #1: an open spent-review question reads at body weight
// under "Asked", and its answer hint sits once under the textarea, which
// names it in aria-describedby. A question stored with the older wording
// renders whole, with no hint element.
func TestRunPageSeparatesQuestionFromAnswerHint(t *testing.T) {
	root := seedInputRoot(t)
	const question = "Review stopped: the reviewer escalated — pick a store."
	if _, err := input.AskSpentReview(root, "alpha", "fix-it", question, "dynamic"); err != nil {
		t.Fatal(err)
	}
	s := newTestServer(t, Options{Addr: "127.0.0.1:0", Root: root})
	section := htmlSection(t, getBody(t, s, "/run/alpha/fix-it"), `<section id="run-inputs"`, "</section>")
	if !strings.Contains(section, `<span class="input-asked input-open"><span class="input-asked-label">Asked</span> `+question+`</span>`) {
		t.Errorf("open question should carry the open class:\n%s", section)
	}
	if n := strings.Count(section, spentHint); n != 1 {
		t.Errorf("hint appears %d times, want once:\n%s", n, section)
	}
	assertInOrder(t, "answer form", section,
		`<textarea id="answer-alpha-fix-it-1" name="text" rows="3" placeholder="Answer" required aria-describedby="answer-hint-alpha-fix-it-1"></textarea>`,
		`<p class="input-hint" id="answer-hint-alpha-fix-it-1">`+spentHint+`</p>`,
		`>Answer</button>`)

	legacy := seedInputRoot(t)
	const old = "Review stopped: review has run 10 times (cap 10). " + spentHint
	if _, err := input.Ask(legacy, "alpha", "fix-it", "alpha/fix-it", old, "dynamic"); err != nil {
		t.Fatal(err)
	}
	ls := newTestServer(t, Options{Addr: "127.0.0.1:0", Root: legacy})
	section = htmlSection(t, getBody(t, ls, "/run/alpha/fix-it"), `<section id="run-inputs"`, "</section>")
	if !strings.Contains(section, old) || strings.Contains(section, "input-hint") || strings.Contains(section, "aria-describedby") {
		t.Errorf("legacy question should render whole with no hint:\n%s", section)
	}
}

// web-nits-2 #1/#6: /input stacks its rows; a spent-review question shows
// its hint under the reply box; a Sent row for an answered question shows
// the question under "Asked" then the reply, and backtick spans are code.
func TestInputQueueStacksRowsAndShowsWhatWasSent(t *testing.T) {
	root := seedInputRoot(t)
	seedRun(t, root, "alpha", "other", "sdlc")
	if _, err := input.AskSpentReview(root, "alpha", "fix-it", "Review stopped: the reviewer escalated — `x` or `y`?", "dynamic"); err != nil {
		t.Fatal(err)
	}
	e, err := input.Ask(root, "alpha", "other", "alpha/pulse-one", "Which `store`?", "dynamic")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := input.Answer(root, "alpha", "other", e.ID, "Use <the> `pg` one."); err != nil {
		t.Fatal(err)
	}
	s := newTestServer(t, Options{Addr: "127.0.0.1:0", Root: root})
	body := getBody(t, s, "/input")
	questions := htmlSection(t, body, `<section id="questions"`, "</section>")
	assertInOrder(t, "questions", questions, `<ul class="rows rows-stacked">`, `href="/run/alpha/fix-it">alpha/fix-it</a>`,
		"<code>x</code> or <code>y</code>?", `aria-describedby="answer-hint-alpha-fix-it-1"`, spentHint)
	sent := htmlSection(t, body, `<section id="sent"`, "</section>")
	assertInOrder(t, "sent", sent, `<ul class="rows rows-stacked">`, `href="/run/alpha/other">alpha/other</a>`,
		`<span class="input-asked-label">Asked</span> Which <code>store</code>?`, "Use &lt;the&gt; <code>pg</code> one.")
	if strings.Contains(sent, `name="ping"`) {
		t.Errorf("a sent row rendered a reply box:\n%s", sent)
	}
}
