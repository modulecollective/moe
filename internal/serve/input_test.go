package serve

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"testing"
	"time"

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
	e, err := input.AskSpentReview(root, "alpha", slug, question, "dynamic")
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

// The board-wide input page is gone: the Board's badged rows and its nav
// dot say what is asking, and each run page takes the answer.
func TestInputPageIsGone(t *testing.T) {
	root := seedInputRoot(t)
	askOn(t, root, "fix-it", "Which compatibility policy?")
	s := newTestServer(t, Options{Addr: "127.0.0.1:0", Root: root})
	for _, path := range []string{"/input", "/input?project=alpha", "/input?live=1"} {
		if rr := get(t, s, path); rr.Code != http.StatusNotFound {
			t.Errorf("GET %s = %d, want 404", path, rr.Code)
		}
	}
}

// A withdrawn question stays in the run's history, offers no hint, and a
// later note is a fresh note rather than its answer.
func TestWithdrawnQuestionStaysInRunHistory(t *testing.T) {
	root := seedInputRoot(t)
	seedRun(t, root, "alpha", "still-asking", "sdlc")
	gittest.Run(t, root, "add", "-A")
	gittest.Run(t, root, "commit", "-m", "seed another run")
	e, err := input.AskSpentReview(root, "alpha", "fix-it", "Which policy should this review use?", "")
	if err != nil {
		t.Fatal(err)
	}
	askOn(t, root, "still-asking", "Should we change the default?")
	if err := input.WithdrawSpentReview(root, "alpha", "fix-it", e.ID, ""); err != nil {
		t.Fatal(err)
	}
	s := newTestServer(t, Options{Addr: "127.0.0.1:0", Root: root})
	page := get(t, s, "/run/alpha/fix-it")
	mustContain(t, page, e.Question, `<span class="badge">Withdrawn</span>`, "Input for the next turn")
	if body := page.Body.String(); strings.Contains(body, "input-hint") || strings.Contains(body, `class="prose-note"`) {
		t.Fatalf("withdrawn question still offers its hint or shows an answer: %s", body)
	}
	// A note after the withdrawal is a fresh note, not the withdrawn
	// question's answer.
	reply := postInput(t, s, "/run/alpha/fix-it/input", "", url.Values{"text": {"A later note."}})
	if reply.Code != http.StatusSeeOther {
		t.Fatalf("note returned %d: %s", reply.Code, reply.Body.String())
	}
	if f, _ := input.Load(root, "alpha", "fix-it"); len(f.Notes) != 2 || f.Notes[0].Text != "" || f.Notes[1].Text != "A later note." {
		t.Fatalf("record = %+v, want the withdrawn question kept and a fresh note", f.Notes)
	}
}

// boardEntry is the nav's Board item as a page renders it.
func boardEntry(t *testing.T, body string) string {
	t.Helper()
	return htmlSection(t, body, `<li id="nav-board" data-live>`, "</li>")
}

const askingDot = `<span class="dot dot-warn" role="img" aria-label="Waiting for input"></span>`

// The Board entry carries a dot while any board row is waiting for input,
// on every shell page and in the live fragment. A pending note is not
// something asking: it needs a turn, not the operator. The dot rides the
// nav snapshot, which the sampler refreshes on change.
func TestBoardEntryDotsOnlyWhileARowIsAsking(t *testing.T) {
	root := seedInputRoot(t)
	seedProject(t, root, "alpha")
	row := dash.Row{Project: "alpha", Run: "fix-it", Workflow: "sdlc", Bucket: dash.BucketActiveRuns, When: time.Now()}
	s := newTestServer(t, Options{
		Addr: "127.0.0.1:0", Root: root,
		GatherDash: func() ([]dash.Row, int, int, error) { return []dash.Row{row}, 1, 1, nil },
	})
	pages := []string{"/", "/projects", "/projects/alpha", "/run/alpha/fix-it", "/lore", "/serve"}

	for _, path := range pages {
		if entry := boardEntry(t, getBody(t, s, path)); strings.Contains(entry, "dot") {
			t.Errorf("%s: quiet board lights the Board entry: %s", path, entry)
		}
	}
	row.PendingInput = true
	s.refreshSnapshot()
	if entry := boardEntry(t, getBody(t, s, "/")); strings.Contains(entry, "dot") {
		t.Errorf("a pending note lit the Board entry: %s", entry)
	}
	row.AwaitingAnswer = true
	s.refreshSnapshot()
	for _, path := range pages {
		if entry := boardEntry(t, getBody(t, s, path)); !strings.Contains(entry, askingDot) {
			t.Errorf("%s: asking row left the Board entry dark: %s", path, entry)
		}
	}
	for _, path := range []string{"/?live=1", "/projects?live=1", "/run/alpha/fix-it?live=1"} {
		if entry := boardEntry(t, getBody(t, s, path)); !strings.Contains(entry, askingDot) {
			t.Errorf("%s: live fragment's Board entry has no dot: %s", path, entry)
		}
	}
}

// The dot and the Recents mark read the row flag, not the input record: a
// question still open on a run whose row carries no badge (a pushed run,
// say) lights neither, so a lit dot always has a badged row behind it.
func TestBoardDotReadsTheRowNotTheRecord(t *testing.T) {
	root := seedInputRoot(t)
	askOn(t, root, "fix-it", "Which policy?")
	s := newTestServer(t, Options{
		Addr: "127.0.0.1:0", Root: root,
		GatherDash: func() ([]dash.Row, int, int, error) {
			return []dash.Row{{Project: "alpha", Run: "fix-it", Workflow: "sdlc", Bucket: dash.BucketActiveRuns, When: time.Now()}}, 1, 1, nil
		},
	})
	body := getBody(t, s, "/")
	if entry := boardEntry(t, body); strings.Contains(entry, "dot") {
		t.Errorf("an open question with no badged row lit the Board entry: %s", entry)
	}
	if recents := htmlSection(t, body, `id="nav-recents"`, "</div>"); strings.Contains(recents, "Waiting for input") {
		t.Errorf("an open question with no badged row marked Recents: %s", recents)
	}

	// And the other way: the flag alone, with no record on disk, lights both.
	bare := t.TempDir()
	seedRun(t, bare, "alpha", "fix-it", "sdlc")
	flagged := newTestServer(t, Options{
		Addr: "127.0.0.1:0", Root: bare,
		GatherDash: func() ([]dash.Row, int, int, error) {
			return []dash.Row{{Project: "alpha", Run: "fix-it", Workflow: "sdlc", Bucket: dash.BucketActiveRuns, When: time.Now(), AwaitingAnswer: true}}, 1, 1, nil
		},
	})
	body = getBody(t, flagged, "/")
	if entry := boardEntry(t, body); !strings.Contains(entry, askingDot) {
		t.Errorf("a badged row left the Board entry dark: %s", entry)
	}
	if recents := htmlSection(t, body, `id="nav-recents"`, "</div>"); !strings.Contains(recents, askingDot) {
		t.Errorf("a badged row left its Recents item unmarked: %s", recents)
	}
}

// The note route is journal-only: it writes a commit, redirects to the
// run page whatever the Referer, and starts nothing. With a question open,
// the note is its answer.
func TestNoteOnAnOpenQuestionAnswersItAndSpawnsNothing(t *testing.T) {
	root := seedInputRoot(t)
	askOn(t, root, "fix-it", "Which compatibility policy?")
	s := newTestServer(t, Options{Addr: "127.0.0.1:0", Root: root})

	rr := postInput(t, s, "/run/alpha/fix-it/input", "http://x/input",
		url.Values{"text": {"Adopt the new default.\r\nIt is already the docs' answer."}})
	if rr.Code != http.StatusSeeOther {
		t.Fatalf("status=%d body=%s", rr.Code, rr.Body.String())
	}
	if got := rr.Header().Get("Location"); got != "/run/alpha/fix-it" {
		t.Fatalf("Location = %q, want the run page", got)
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

	// A self-ask recorded before ask_kind: only old records carry one.
	legacy := seedInputRoot(t)
	const old = "Review stopped: review has run 10 times (cap 10). " + spentHint
	record, err := json.Marshal(input.File{Notes: []input.Entry{{ID: 1, AskedBy: "alpha/fix-it", Question: old}}})
	if err != nil {
		t.Fatal(err)
	}
	gittest.WriteFile(t, filepath.Join(legacy, input.Path("alpha", "fix-it")), string(record))
	gittest.Commit(t, legacy, "Ask alpha/fix-it#1")
	ls := newTestServer(t, Options{Addr: "127.0.0.1:0", Root: legacy})
	section = htmlSection(t, getBody(t, ls, "/run/alpha/fix-it"), `<section id="run-inputs"`, "</section>")
	if !strings.Contains(section, old) || strings.Contains(section, "input-hint") || strings.Contains(section, "aria-describedby") {
		t.Errorf("legacy question should render whole with no hint:\n%s", section)
	}
}

// The run page's history renders `backtick` spans as code in the
// question and the input, and escapes the operator's markup.
func TestRunPageRendersCodeSpansInAskedAndSent(t *testing.T) {
	root := seedInputRoot(t)
	if _, err := input.AskSpentReview(root, "alpha", "fix-it", "Which `store`?", "dynamic"); err != nil {
		t.Fatal(err)
	}
	if _, err := input.Add(root, "alpha", "fix-it", "Use <the> `pg` one."); err != nil {
		t.Fatal(err)
	}
	s := newTestServer(t, Options{Addr: "127.0.0.1:0", Root: root})
	section := htmlSection(t, getBody(t, s, "/run/alpha/fix-it"), `<section id="run-inputs"`, "</section>")
	assertInOrder(t, "run inputs", section, `<ul class="rows rows-stacked">`,
		`<span class="input-asked-label">Asked</span> Which <code>store</code>?`, "Use &lt;the&gt; <code>pg</code> one.")
	if strings.Contains(section, `class="slug"`) {
		t.Errorf("a run page's own history links back to its run:\n%s", section)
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
	// Each row: badge and when, then the question it answered, then the
	// input.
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
