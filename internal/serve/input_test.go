package serve

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/modulecollective/moe/internal/dash"
	"github.com/modulecollective/moe/internal/git/gittest"
	"github.com/modulecollective/moe/internal/input"
	"github.com/modulecollective/moe/internal/run"
)

// seedInputRoot stands up a git-backed bureaucracy with one in-progress
// run — the input routes write real journal commits, so a bare TempDir
// won't do.
func seedInputRoot(t *testing.T) string {
	t.Helper()
	root := newGitServeRoot(t)
	seedRun(t, root, "alpha", "fix-it", "sdlc")
	gittest.Run(t, root, "add", "-A")
	gittest.Run(t, root, "commit", "-m", "seed run")
	return root
}

func askOn(t *testing.T, root, slug, question string) input.Entry {
	t.Helper()
	e, err := input.Ask(root, "alpha", slug, "alpha/pulse-one", question, "dynamic")
	if err != nil {
		t.Fatalf("Ask: %v", err)
	}
	return e
}

// postInput drives the input route with a Referer, which is what picks
// between its two redirect destinations.
func postInput(t *testing.T, s *Server, path, referer string, form url.Values) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest("POST", path, strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	if referer != "" {
		req.Header.Set("Referer", referer)
	}
	rr := httptest.NewRecorder()
	s.Handler().ServeHTTP(rr, req)
	return rr
}

// The queue is the phone surface: every open question with its own reply
// box, posting to that run's route.
func TestInputQueueListsOpenQuestionsWithReplyBoxes(t *testing.T) {
	root := seedInputRoot(t)
	askOn(t, root, "fix-it", "Which compatibility policy?")
	s := newTestServer(t, Options{Addr: "127.0.0.1:0", Root: root})

	mustContain(t, get(t, s, "/input"),
		"alpha/fix-it",
		"Which compatibility policy?",
		`action="/run/alpha/fix-it/input"`,
		`name="ping" value="1"`,
		`name="text"`,
	)
}

func TestWithdrawnQuestionStaysInHistoryAndLeavesTheWebQueue(t *testing.T) {
	root := seedInputRoot(t)
	seedRun(t, root, "alpha", "still-asking", "sdlc")
	gittest.Run(t, root, "add", "-A")
	gittest.Run(t, root, "commit", "-m", "seed another run")
	e, err := input.AskSpentReview(root, "alpha", "fix-it", "Which policy should this review use?", "")
	if err != nil {
		t.Fatal(err)
	}
	other := askOn(t, root, "still-asking", "Should we change the default?")
	s := newTestServer(t, Options{Addr: "127.0.0.1:0", Root: root})
	mustContain(t, get(t, s, "/input"), e.Question, other.Question, `aria-label="2 waiting"`)

	if err := input.WithdrawSpentReview(root, "alpha", "fix-it", e.ID, ""); err != nil {
		t.Fatal(err)
	}
	s.refreshSnapshot()
	queue := get(t, s, "/input")
	mustContain(t, queue, other.Question, `aria-label="1 waiting"`, `action="/run/alpha/still-asking/input"`)
	if body := queue.Body.String(); strings.Contains(body, e.Question) ||
		strings.Contains(body, `action="/run/alpha/fix-it/input"`) || strings.Count(body, `name="ping"`) != 1 {
		t.Fatalf("withdrawn question in queue: %s", body)
	}
	page := get(t, s, "/run/alpha/fix-it")
	mustContain(t, page, e.Question, `<span class="badge">Withdrawn</span>`, "Note for the next turn")
	if body := page.Body.String(); strings.Contains(body, `name="ping"`) || strings.Contains(body, `class="prose-note"`) {
		t.Fatalf("withdrawn question still offers a reply or shows an answer: %s", body)
	}
	reply := postInput(t, s, "/run/alpha/fix-it/input", "http://x/input",
		url.Values{"ping": {"1"}, "text": {"A stale answer."}})
	if reply.Code != http.StatusConflict {
		t.Fatalf("stale reply returned %d, want 409: %s", reply.Code, reply.Body.String())
	}
}

// Below the questions, what has already been given and is waiting on a
// turn — so one page answers "what needs me, and what's already moving."
func TestInputQueueListsPendingNotesReadOnly(t *testing.T) {
	root := seedInputRoot(t)
	if _, err := input.Add(root, "alpha", "fix-it", "Ship behind the flag.\nDetails follow."); err != nil {
		t.Fatal(err)
	}
	s := newTestServer(t, Options{Addr: "127.0.0.1:0", Root: root})

	rr := get(t, s, "/input")
	mustContain(t, rr, "<h2>Sent", `<ul class="rows rows-stacked">`, "Ship behind the flag.\nDetails follow.")
	if n := strings.Count(rr.Body.String(), "Ship behind the flag."); n != 1 {
		t.Fatalf("a bare note should show its text once, got %d:\n%s", n, rr.Body.String())
	}
	if strings.Contains(rr.Body.String(), `name="ping"`) {
		t.Fatalf("a pending note rendered a reply box:\n%s", rr.Body.String())
	}
}

func TestInputQueueEmptyState(t *testing.T) {
	root := seedInputRoot(t)
	s := newTestServer(t, Options{Addr: "127.0.0.1:0", Root: root})
	mustContain(t, get(t, s, "/input"), "No questions")
}

// The nav's Input entry carries a count where there is something to count.
// A pending note is not something asking: it needs a turn, not a tap. The
// count rides the nav snapshot, which the sampler refreshes on change.
func TestDashLinksInputOnlyWhenSomethingIsAsking(t *testing.T) {
	root := seedInputRoot(t)
	s := newTestServer(t, Options{
		Addr: "127.0.0.1:0", Root: root,
		GatherDash: func(string) ([]dash.Row, int, int, []int, error) { return nil, 1, 0, nil, nil },
	})

	if body := get(t, s, "/").Body.String(); strings.Contains(body, `class="count-badge"`) {
		t.Fatalf("quiet board counts the queue:\n%s", body)
	}
	if _, err := input.Add(root, "alpha", "fix-it", "a note"); err != nil {
		t.Fatal(err)
	}
	s.refreshSnapshot()
	if body := get(t, s, "/").Body.String(); strings.Contains(body, `class="count-badge"`) {
		t.Fatalf("a pending note counted in the queue:\n%s", body)
	}
	askOn(t, root, "fix-it", "Which policy?")
	s.refreshSnapshot()
	mustContain(t, get(t, s, "/"), `<span class="count-badge" aria-label="1 waiting">1</span>`)
}

// The reply route is journal-only: it writes a commit, redirects, and
// starts nothing.
func TestReplyWritesCommitAndSpawnsNothing(t *testing.T) {
	root := seedInputRoot(t)
	askOn(t, root, "fix-it", "Which compatibility policy?")
	s := newTestServer(t, Options{Addr: "127.0.0.1:0", Root: root})

	rr := postInput(t, s, "/run/alpha/fix-it/input", "http://x/input",
		url.Values{"ping": {"1"}, "text": {"Adopt the new default.\r\nIt is already the docs' answer."}})
	if rr.Code != http.StatusSeeOther {
		t.Fatalf("status=%d body=%s", rr.Code, rr.Body.String())
	}
	if got := rr.Header().Get("Location"); !strings.HasPrefix(got, "/input") {
		t.Fatalf("Location = %q, want back to the queue", got)
	}
	if len(s.children.all) != 0 {
		t.Fatalf("the reply route spawned %d children", len(s.children.all))
	}

	f, err := input.Load(root, "alpha", "fix-it")
	if err != nil {
		t.Fatal(err)
	}
	// Browsers send \r\n; the record lives on disk as LF.
	if want := "Adopt the new default.\nIt is already the docs' answer."; f.Notes[0].Text != want {
		t.Fatalf("record text = %q, want %q", f.Notes[0].Text, want)
	}
	msg := gittest.Output(t, root, "log", "-1", "--format=%B")
	if !strings.Contains(msg, "MoE-Input-Answered: alpha/fix-it#1") {
		t.Fatalf("answer commit missing its trailer:\n%s", msg)
	}
}

// The same route with no ping id is an unprompted note.
func TestPostWithoutPingIDAddsANote(t *testing.T) {
	root := seedInputRoot(t)
	s := newTestServer(t, Options{Addr: "127.0.0.1:0", Root: root})

	rr := postInput(t, s, "/run/alpha/fix-it/input", "", url.Values{"text": {"Skip the flake."}})
	if rr.Code != http.StatusSeeOther {
		t.Fatalf("status=%d body=%s", rr.Code, rr.Body.String())
	}
	if got := rr.Header().Get("Location"); got != "/run/alpha/fix-it" {
		t.Fatalf("Location = %q, want the run page", got)
	}
	f, _ := input.Load(root, "alpha", "fix-it")
	if len(f.Notes) != 1 || f.Notes[0].IsPing() || f.Notes[0].Text != "Skip the flake." {
		t.Fatalf("record = %+v, want one bare note", f.Notes)
	}
	msg := gittest.Output(t, root, "log", "-1", "--format=%B")
	if !strings.Contains(msg, "MoE-Input-Added: alpha/fix-it#1") {
		t.Fatalf("note commit missing its trailer:\n%s", msg)
	}
}

func TestPostRefusesEmptyText(t *testing.T) {
	root := seedInputRoot(t)
	s := newTestServer(t, Options{Addr: "127.0.0.1:0", Root: root})
	rr := postInput(t, s, "/run/alpha/fix-it/input", "", url.Values{"text": {"   "}})
	if rr.Code != http.StatusBadRequest {
		t.Fatalf("status=%d, want 400; body=%s", rr.Code, rr.Body.String())
	}
}

// The stale-tab case the ping id exists for: a phone that has been
// showing question #1 since it was answered and replaced answers
// nothing.
func TestReplyRefusesStalePingID(t *testing.T) {
	root := seedInputRoot(t)
	askOn(t, root, "fix-it", "Which compatibility policy?")
	if _, err := input.Answer(root, "alpha", "fix-it", 1, "Adopt."); err != nil {
		t.Fatal(err)
	}
	askOn(t, root, "fix-it", "And the migration?")
	s := newTestServer(t, Options{Addr: "127.0.0.1:0", Root: root})

	rr := postInput(t, s, "/run/alpha/fix-it/input", "http://x/input",
		url.Values{"ping": {"1"}, "text": {"In place."}})
	if rr.Code != http.StatusConflict {
		t.Fatalf("status=%d, want 409; body=%s", rr.Code, rr.Body.String())
	}
	f, _ := input.Load(root, "alpha", "fix-it")
	if f.Notes[1].Text != "" {
		t.Fatalf("the newer question was answered by a stale tab: %+v", f.Notes[1])
	}
}

// The run page carries the history with its delivery markers, a reply
// box for the open question, and a box for an unprompted note.
func TestRunPageShowsInputHistoryAndForms(t *testing.T) {
	root := seedInputRoot(t)
	askOn(t, root, "fix-it", "Which compatibility policy?")
	if _, err := input.Answer(root, "alpha", "fix-it", 1, "Adopt."); err != nil {
		t.Fatal(err)
	}
	if err := input.MarkDelivered(root, "alpha", "fix-it", "code", []int{1}, ""); err != nil {
		t.Fatal(err)
	}
	askOn(t, root, "fix-it", "And the migration?")
	s := newTestServer(t, Options{Addr: "127.0.0.1:0", Root: root})

	mustContain(t, get(t, s, "/run/alpha/fix-it"),
		"<h2>Input</h2>",
		"Which compatibility policy?", "Adopt.", "Read at code",
		"And the migration?", "Unanswered",
		`name="ping" value="2"`,
		"Note for the next turn",
	)
}

// A run with no record still offers the note box while it is live: an
// unprompted note is the point.
func TestLiveRunPageOffersTheNoteBoxWithNoRecord(t *testing.T) {
	root := seedInputRoot(t)
	s := newTestServer(t, Options{Addr: "127.0.0.1:0", Root: root})
	mustContain(t, get(t, s, "/run/alpha/fix-it"), "<h2>Input</h2>", "Note for the next turn")
}

// A terminal run keeps its history and loses its forms: there is no next
// turn to deliver to.
func TestTerminalRunPageShowsHistoryWithoutForms(t *testing.T) {
	root := seedInputRoot(t)
	askOn(t, root, "fix-it", "Which compatibility policy?")
	md, err := run.Load(root, "alpha", "fix-it")
	if err != nil {
		t.Fatal(err)
	}
	md.Status = run.StatusMerged
	if err := run.Save(root, md); err != nil {
		t.Fatal(err)
	}
	s := newTestServer(t, Options{Addr: "127.0.0.1:0", Root: root})

	rr := get(t, s, "/run/alpha/fix-it")
	mustContain(t, rr, "<h2>Input</h2>", "Which compatibility policy?")
	if strings.Contains(rr.Body.String(), `/fix-it/input`) {
		t.Fatalf("a terminal run still offers input forms:\n%s", rr.Body.String())
	}
	// And it has dropped out of the queue.
	mustContain(t, get(t, s, "/input"), "No questions")
}

func TestPushedRunPageAcceptsRepairNotes(t *testing.T) {
	root := seedInputRoot(t)
	md, err := run.Load(root, "alpha", "fix-it")
	if err != nil {
		t.Fatal(err)
	}
	md.Status = run.StatusPushed
	if err := run.Save(root, md); err != nil {
		t.Fatal(err)
	}
	gittest.Run(t, root, "add", "-A")
	gittest.Run(t, root, "commit", "-m", "push fixture")
	s := newTestServer(t, Options{Addr: "127.0.0.1:0", Root: root})
	mustContain(t, get(t, s, "/run/alpha/fix-it"), `action="/run/alpha/fix-it/input"`, `name="text"`)
	rr := postInput(t, s, "/run/alpha/fix-it/input", "", url.Values{"text": {"Fix the failing CI on this PR"}})
	if rr.Code != http.StatusSeeOther {
		t.Fatalf("status=%d body=%s", rr.Code, rr.Body.String())
	}
	f, err := input.Load(root, "alpha", "fix-it")
	if err != nil || len(f.Pending()) != 1 {
		t.Fatalf("note not pending: %+v %v", f, err)
	}
	if len(s.children.all) != 0 {
		t.Fatal("adding a repair note spawned an agent")
	}
}

const spentHint = "Reply with direction for one more review turn, or close the run."

// An open spent-review question reads at body weight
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

// The input queue stacks its rows and shows a spent-review hint below
// the reply box. Sent rows show the question under "Asked", followed by
// the reply, and render backtick spans as code.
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

// Input history sits above the canvases and gives run questions their
// own label and style.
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
