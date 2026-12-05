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

// The queue is the phone surface: every open question with its run's note
// box, posting to that run's route.
func TestInputQueueListsOpenQuestionsWithInputBoxes(t *testing.T) {
	root := seedInputRoot(t)
	askOn(t, root, "fix-it", "Which compatibility policy?")
	s := newTestServer(t, Options{Addr: "127.0.0.1:0", Root: root})

	mustContain(t, get(t, s, "/input"),
		"alpha/fix-it",
		"Which compatibility policy?",
		`action="/run/alpha/fix-it/input"`,
		`name="text"`,
		`>Send input</button>`,
	)
	if body := getBody(t, s, "/input"); strings.Contains(body, `name="ping"`) || strings.Contains(body, ">Answer</button>") {
		t.Fatal("the queue still offers a separate answer box")
	}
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
		strings.Contains(body, `action="/run/alpha/fix-it/input"`) || strings.Count(body, `class="input-reply"`) != 1 {
		t.Fatalf("withdrawn question in queue: %s", body)
	}
	page := get(t, s, "/run/alpha/fix-it")
	mustContain(t, page, e.Question, `<span class="badge">Withdrawn</span>`, "Input for the next turn")
	if body := page.Body.String(); strings.Contains(body, "input-hint") || strings.Contains(body, `class="prose-note"`) {
		t.Fatalf("withdrawn question still offers its hint or shows an answer: %s", body)
	}
	// A note after the withdrawal is a fresh note, not the withdrawn
	// question's answer.
	reply := postInput(t, s, "/run/alpha/fix-it/input", "http://x/input", url.Values{"text": {"A later note."}})
	if reply.Code != http.StatusSeeOther {
		t.Fatalf("note returned %d: %s", reply.Code, reply.Body.String())
	}
	if f, _ := input.Load(root, "alpha", "fix-it"); len(f.Notes) != 2 || f.Notes[0].Text != "" || f.Notes[1].Text != "A later note." {
		t.Fatalf("record = %+v, want the withdrawn question kept and a fresh note", f.Notes)
	}
}

// Below the runs waiting for input, every piece of input given on the open
// runs: unsolicited input and answers alike, unread or read, newest first.
// Unanswered questions are not input and stay out of it, and so does a
// closed run's input, which stays on its own page.
func TestInputPageListsEveryInputGivenPendingOrRead(t *testing.T) {
	root := seedInputRoot(t)
	seedRun(t, root, "alpha", "closed", "sdlc")
	gittest.Run(t, root, "add", "-A")
	gittest.Run(t, root, "commit", "-m", "seed a second run")
	if _, err := input.Add(root, "alpha", "closed", "Read and done."); err != nil {
		t.Fatal(err)
	}
	if err := input.MarkDelivered(root, "alpha", "closed", "build", []int{1}, ""); err != nil {
		t.Fatal(err)
	}
	md, err := run.Load(root, "alpha", "closed")
	if err != nil {
		t.Fatal(err)
	}
	md.Status = run.StatusMerged
	if err := run.Save(root, md); err != nil {
		t.Fatal(err)
	}
	gittest.Run(t, root, "add", "-A")
	gittest.Run(t, root, "commit", "-m", "merge the second run")
	if _, err := input.Add(root, "alpha", "fix-it", "Start with the parser."); err != nil {
		t.Fatal(err)
	}
	if err := input.MarkDelivered(root, "alpha", "fix-it", "design", []int{1}, ""); err != nil {
		t.Fatal(err)
	}
	askOn(t, root, "fix-it", "Which compatibility policy?")
	if _, err := input.Add(root, "alpha", "fix-it", "Keep it."); err != nil {
		t.Fatal(err)
	}
	if _, err := input.Add(root, "alpha", "fix-it", "Ship behind the flag.\nDetails follow."); err != nil {
		t.Fatal(err)
	}
	askOn(t, root, "fix-it", "And the migration?")
	s := newTestServer(t, Options{Addr: "127.0.0.1:0", Root: root})

	sent := htmlSection(t, getBody(t, s, "/input"), `<section id="sent"`, "</section>")
	assertInOrder(t, "given", sent, `<h2>Given<span class="n">3</span>`,
		`<span class="badge badge-mark">Unread</span>`, "Ship behind the flag.\nDetails follow.",
		`<span class="badge badge-mark">Unread</span>`, `<span class="input-asked-label">Asked</span> Which compatibility policy?`, "Keep it.",
		`href="/run/alpha/fix-it">alpha/fix-it</a><span class="badge">Read at design</span>`, "Start with the parser.")
	if strings.Contains(sent, "alpha/closed") || strings.Contains(sent, "Read and done.") {
		t.Errorf("Given should leave a closed run's input to its own page:\n%s", sent)
	}
	if strings.Contains(sent, "And the migration?") || strings.Contains(sent, "<textarea") {
		t.Errorf("Given should hold only input, with no box:\n%s", sent)
	}
	if n := strings.Count(sent, "Ship behind the flag."); n != 1 {
		t.Errorf("unsolicited input should show its text once, got %d", n)
	}
	// Each row says when it was given, from its own input commit.
	if n := strings.Count(sent, `<time title="`); n != 3 {
		t.Errorf("want a time on each of the 3 rows, got %d:\n%s", n, sent)
	}
}

func TestInputQueueEmptyState(t *testing.T) {
	root := seedInputRoot(t)
	s := newTestServer(t, Options{Addr: "127.0.0.1:0", Root: root})
	mustContain(t, get(t, s, "/input"), "Nothing waiting for input", "No input given yet")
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

// The note route is journal-only: it writes a commit, redirects, and
// starts nothing. With a question open, the note is its answer.
func TestNoteOnAnOpenQuestionAnswersItAndSpawnsNothing(t *testing.T) {
	root := seedInputRoot(t)
	askOn(t, root, "fix-it", "Which compatibility policy?")
	s := newTestServer(t, Options{Addr: "127.0.0.1:0", Root: root})

	rr := postInput(t, s, "/run/alpha/fix-it/input", "http://x/input",
		url.Values{"text": {"Adopt the new default.\r\nIt is already the docs' answer."}})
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

// With no question open, the same route adds an unprompted note.
func TestNoteWithNoQuestionAddsANote(t *testing.T) {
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

// The run page carries the history with its delivery markers and one note
// box, which answers the open question.
func TestRunPageShowsInputHistoryAndForms(t *testing.T) {
	root := seedInputRoot(t)
	askOn(t, root, "fix-it", "Which compatibility policy?")
	if _, err := input.Add(root, "alpha", "fix-it", "Adopt."); err != nil {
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
		"Input for the next turn",
	)
	if body := getBody(t, s, "/run/alpha/fix-it"); strings.Count(body, "<textarea") != 1 || strings.Contains(body, `name="ping"`) {
		t.Fatal("a run page with an open question should carry exactly one text box")
	}
}

// A run with no record still offers the note box while it is live: an
// unprompted note is the point.
func TestLiveRunPageOffersTheNoteBoxWithNoRecord(t *testing.T) {
	root := seedInputRoot(t)
	s := newTestServer(t, Options{Addr: "127.0.0.1:0", Root: root})
	mustContain(t, get(t, s, "/run/alpha/fix-it"), "<h2>Input</h2>", "Input for the next turn")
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
	mustContain(t, get(t, s, "/input"), "Nothing waiting for input")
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
// under "Asked", and its hint sits once under the note box, which names it
// in aria-describedby. A question stored with the older wording
// renders whole, with no hint element.
func TestRunPageSeparatesQuestionFromAnswerHint(t *testing.T) {
	root := seedInputRoot(t)
	const question = "Review stopped: the reviewer escalated — pick a store."
	if _, err := input.AskSpentReview(root, "alpha", "fix-it", question, "dynamic"); err != nil {
		t.Fatal(err)
	}
	s := newTestServer(t, Options{Addr: "127.0.0.1:0", Root: root})
	section := htmlSection(t, getBody(t, s, "/run/alpha/fix-it"), `<section id="run-inputs"`, "</section>")
	if !strings.Contains(section, `<span class="note input-asked input-open"><span class="input-asked-label">Asked</span> `+question+`</span>`) {
		t.Errorf("open question should carry the open class:\n%s", section)
	}
	if n := strings.Count(section, spentHint); n != 1 {
		t.Errorf("hint appears %d times, want once:\n%s", n, section)
	}
	assertInOrder(t, "note form", section,
		`<textarea id="input-alpha-fix-it" name="text" rows="3" placeholder="Input for the next turn" required aria-describedby="input-hint-alpha-fix-it"></textarea>`,
		`<p class="input-hint" id="input-hint-alpha-fix-it">`+spentHint+`</p>`,
		`>Send input</button>`)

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
// the note box. Sent rows show the question under "Asked", followed by
// the reply, and render backtick spans as code.
func TestInputQueueStacksRowsAndShowsWhatWasSent(t *testing.T) {
	root := seedInputRoot(t)
	seedRun(t, root, "alpha", "other", "sdlc")
	if _, err := input.AskSpentReview(root, "alpha", "fix-it", "Review stopped: the reviewer escalated — `x` or `y`?", "dynamic"); err != nil {
		t.Fatal(err)
	}
	_, err := input.Ask(root, "alpha", "other", "alpha/pulse-one", "Which `store`?", "dynamic")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := input.Add(root, "alpha", "other", "Use <the> `pg` one."); err != nil {
		t.Fatal(err)
	}
	s := newTestServer(t, Options{Addr: "127.0.0.1:0", Root: root})
	body := getBody(t, s, "/input")
	questions := htmlSection(t, body, `<section id="questions"`, "</section>")
	assertInOrder(t, "questions", questions, `<ul class="rows rows-stacked">`, `href="/run/alpha/fix-it">alpha/fix-it</a>`,
		"<code>x</code> or <code>y</code>?", `aria-describedby="input-hint-alpha-fix-it"`, spentHint)
	sent := htmlSection(t, body, `<section id="sent"`, "</section>")
	assertInOrder(t, "sent", sent, `<ul class="rows rows-stacked">`, `href="/run/alpha/other">alpha/other</a>`,
		`<span class="input-asked-label">Asked</span> Which <code>store</code>?`, "Use &lt;the&gt; <code>pg</code> one.")
	if strings.Contains(sent, "<textarea") {
		t.Errorf("a sent row rendered a reply box:\n%s", sent)
	}
}

// Input history sits above the canvases and gives run questions their
// own label and style.
func TestRunInputsSitAboveCanvasesAndMarkTheQuestion(t *testing.T) {
	root := seedInputRoot(t)
	askOn(t, root, "fix-it", "Which compatibility policy?")
	if _, err := input.Add(root, "alpha", "fix-it", "Keep the old flag."); err != nil {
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
	for _, li := range strings.Split(section, `<li class="row input-entry">`)[1:] {
		switch {
		case strings.Contains(li, "Keep the old flag."):
			answered = li
		case strings.Contains(li, "Skip the flake."):
			note = li
		}
	}
	// The run page draws the same row as /input: badge and when, then the
	// question it answered, then the input.
	assertInOrder(t, "answered entry", answered, `<span class="badge badge-mark">Unread</span>`, `<time title="`,
		`<span class="note input-asked"><span class="input-asked-label">Asked</span> Which compatibility policy?</span>`,
		`<span class="note input-sent">Keep the old flag.</span>`)
	if note == "" || strings.Contains(note, "Asked") || strings.Contains(note, "input-asked") {
		t.Errorf("an operator note has no question label: %q", note)
	}
	// The live fragment carries the same section, so refresh is unchanged.
	if live := getBody(t, s, "/run/alpha/fix-it?live=1"); !strings.Contains(live, `<section id="run-inputs" data-live>`) {
		t.Errorf("live fragment lost #run-inputs: %s", live)
	}
}
