package serve

import (
	"net/http"
	"net/http/httptest"
	neturl "net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/modulecollective/moe/internal/dash"
	"github.com/modulecollective/moe/internal/git/gittest"
	"github.com/modulecollective/moe/internal/run"
)

// TestIntentRowsLinkToRunPage: the INTENTS section on the project hub
// renders its slug as an anchor into the run page —
// the entry point the whole read-and-edit loop hangs off. Before this,
// the slug was an inert span and intents were CLI-only from the browser.
func TestIntentRowsLinkToRunPage(t *testing.T) {
	root := t.TempDir()
	seedProject(t, root, "alpha")
	gather := func(string) ([]dash.Row, int, int, []int, error) {
		return []dash.Row{
			{Project: "alpha", Run: "ship-faster", Bucket: dash.BucketIntents, Note: "ship faster", When: time.Now()},
		}, 0, 0, nil, nil
	}
	s := newTestServer(t, Options{Addr: "127.0.0.1:0", Root: root, GatherDash: gather})

	mustContain(t, get(t, s, "/projects/alpha"), `href="/run/alpha/ship-faster"`)
}

// TestIntentPageRendersEditAndCloseChips: an in-progress intent gets
// the same journal-only chips an idea does. Promote stays idea-only
// even here, where the server runs dynamic — an intent is never
// promoted.
func TestIntentPageRendersEditAndCloseChips(t *testing.T) {
	root := t.TempDir()
	seedRun(t, root, "alpha", "ship-faster", dash.IntentWorkflow)
	s := newTestServer(t, Options{Addr: "127.0.0.1:0", Root: root})

	rr := get(t, s, "/run/alpha/ship-faster")
	mustContain(t, rr,
		`href="/run/alpha/ship-faster/edit"`,
		`>Edit</a>`,
		`action="/run/alpha/ship-faster/close"`,
		`>Close</button>`,
	)
	if strings.Contains(rr.Body.String(), `/promote`) {
		t.Errorf("intent page must not offer promote\n%s", rr.Body.String())
	}
}

// TestClosedIntentPageOffersReopen: a closed intent gets exactly one
// chip, reopen — the web face of `moe intent reopen`, which is how the
// operator undoes a pulse's close. An open intent gets no reopen chip.
func TestClosedIntentPageOffersReopen(t *testing.T) {
	root := t.TempDir()
	seedRun(t, root, "alpha", "ship-faster", dash.IntentWorkflow)
	s := newTestServer(t, Options{Addr: "127.0.0.1:0", Root: root})
	if strings.Contains(get(t, s, "/run/alpha/ship-faster").Body.String(), `/reopen"`) {
		t.Error("an open intent must not offer reopen")
	}
	setStatus(t, root, "alpha", "ship-faster", run.StatusClosed)

	rr := get(t, s, "/run/alpha/ship-faster")
	mustContain(t, rr, `action="/run/alpha/ship-faster/reopen"`, `>Reopen</button>`)
	for _, deny := range []string{`href="/run/alpha/ship-faster/edit"`, `action="/run/alpha/ship-faster/close"`} {
		if strings.Contains(rr.Body.String(), deny) {
			t.Errorf("closed intent offers %s", deny)
		}
	}
}

// TestIntentReopenRouteKeepsLinksAndMark: POST reopen flips a pulse-closed
// intent back, leaving closed_by (the one-try mark) and the work linked to
// it, which the page lists grouped by state.
func TestIntentReopenRouteKeepsLinksAndMark(t *testing.T) {
	root := newGitServeRoot(t)
	seedRun(t, root, "alpha", "ship-faster", dash.IntentWorkflow)
	md, err := run.Load(root, "alpha", "ship-faster")
	if err != nil {
		t.Fatal(err)
	}
	md.Status, md.ClosedBy = run.StatusClosed, "_cabinet/pulse-1"
	writeRunJSON(t, root, md)
	for _, w := range []struct{ id, status string }{{"fix-a", run.StatusMerged}, {"fix-b", run.StatusInProgress}, {"unrelated", run.StatusInProgress}} {
		seedRun(t, root, "alpha", w.id, "sdlc")
		wm, _ := run.Load(root, "alpha", w.id)
		wm.Status = w.status
		if w.id != "unrelated" {
			wm.Intent = "alpha/ship-faster"
		}
		if err := run.Save(root, wm); err != nil {
			t.Fatal(err)
		}
	}
	gittest.Commit(t, root, "seed closed intent")
	s := newTestServer(t, Options{Addr: "127.0.0.1:0", Root: root})

	req := httptest.NewRequest("POST", "/run/alpha/ship-faster/reopen", strings.NewReader(""))
	rr := httptest.NewRecorder()
	s.Handler().ServeHTTP(rr, req)
	if rr.Code != http.StatusSeeOther {
		t.Fatalf("want 303, got %d body=%s", rr.Code, rr.Body.String())
	}
	md, err = run.Load(root, "alpha", "ship-faster")
	if err != nil {
		t.Fatal(err)
	}
	if md.Status != run.StatusInProgress || md.ClosedBy != "_cabinet/pulse-1" {
		t.Fatalf("reopened = %+v", md)
	}
	page := get(t, s, "/run/alpha/ship-faster")
	mustContain(t, page, `<section class="intent-work">`, `>Live</h3>`, `>Landed</h3>`,
		`href="/run/alpha/fix-a"`, `href="/run/alpha/fix-b"`)
	if strings.Contains(page.Body.String(), `href="/run/alpha/unrelated"`) {
		t.Error("unlinked run listed as the intent's work")
	}
	body := page.Body.String()
	if strings.Index(body, `href="/run/alpha/fix-b"`) > strings.Index(body, `href="/run/alpha/fix-a"`) {
		t.Error("live work should list before landed work")
	}
}

// TestIntentEditPageRendersBodyAndKind: the shared edit page seeds the
// textarea from the intent's canvas and words its chrome for intents.
func TestIntentEditPageRendersBodyAndKind(t *testing.T) {
	root := t.TempDir()
	seedRun(t, root, "alpha", "ship-faster", dash.IntentWorkflow)
	writeCanvas(t, root, "alpha", "ship-faster", dash.IntentDocID, "# ship faster\n\nstanding direction\n")
	s := newTestServer(t, Options{Addr: "127.0.0.1:0", Root: root})

	mustContain(t, get(t, s, "/run/alpha/ship-faster/edit"),
		`action="/run/alpha/ship-faster/edit"`,
		"standing direction",
		"Edit intent",
	)
}

// TestIntentEditSubmitWritesCanvasAndRedirects: the POST round-trip —
// the operator's textarea lands on disk under the intent doc id and
// commits, then bounces back to the run page.
func TestIntentEditSubmitWritesCanvasAndRedirects(t *testing.T) {
	root := newGitServeRoot(t)
	seedRun(t, root, "alpha", "ship-faster", dash.IntentWorkflow)
	writeCanvas(t, root, "alpha", "ship-faster", dash.IntentDocID, "# ship faster\n")
	gittest.Commit(t, root, "seed intent")
	s := newTestServer(t, Options{Addr: "127.0.0.1:0", Root: root})

	form := strings.NewReader("body=" + neturl.QueryEscape("# ship faster\r\n\r\nsharpened\r\n"))
	req := httptest.NewRequest("POST", "/run/alpha/ship-faster/edit", form)
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	rr := httptest.NewRecorder()
	s.Handler().ServeHTTP(rr, req)
	if rr.Code != http.StatusSeeOther {
		t.Fatalf("want 303, got %d body=%s", rr.Code, rr.Body.String())
	}
	if got := rr.Header().Get("Location"); got != "/run/alpha/ship-faster" {
		t.Fatalf("Location=%q", got)
	}
	got, err := os.ReadFile(filepath.Join(root, run.ContentPath("alpha", "ship-faster", dash.IntentDocID)))
	if err != nil {
		t.Fatal(err)
	}
	// CRLF from the browser is normalised to LF, same as the idea path.
	if string(got) != "# ship faster\n\nsharpened\n" {
		t.Fatalf("canvas=%q", got)
	}
}

// TestIntentEditRefusesClosedIntent: a replayed POST landing on a
// retired intent is refused at the handler, not silently applied.
func TestIntentEditRefusesClosedIntent(t *testing.T) {
	root := newGitServeRoot(t)
	seedRun(t, root, "alpha", "ship-faster", dash.IntentWorkflow)
	setStatus(t, root, "alpha", "ship-faster", run.StatusClosed)
	// Writers decide from what the journal committed.
	gittest.Commit(t, root, "close intent")
	s := newTestServer(t, Options{Addr: "127.0.0.1:0", Root: root})

	if rr := get(t, s, "/run/alpha/ship-faster/edit"); rr.Code != http.StatusConflict {
		t.Errorf("GET edit: want 409, got %d body=%s", rr.Code, rr.Body.String())
	}
	req := httptest.NewRequest("POST", "/run/alpha/ship-faster/edit", strings.NewReader("body=x"))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	rr := httptest.NewRecorder()
	s.Handler().ServeHTTP(rr, req)
	if rr.Code != http.StatusConflict {
		t.Errorf("POST edit: want 409, got %d body=%s", rr.Code, rr.Body.String())
	}
}

// TestIntentCloseRouteClosesAndRedirects: the close chip's POST retires
// the intent in-process, no close registration needed — before this the
// same POST 409'd with "workflow intent has no close pipeline".
func TestIntentCloseRouteClosesAndRedirects(t *testing.T) {
	root := newGitServeRoot(t)
	seedRun(t, root, "alpha", "ship-faster", dash.IntentWorkflow)
	gittest.Commit(t, root, "seed intent")
	s := newTestServer(t, Options{Addr: "127.0.0.1:0", Root: root})

	req := httptest.NewRequest("POST", "/run/alpha/ship-faster/close", strings.NewReader(""))
	rr := httptest.NewRecorder()
	s.Handler().ServeHTTP(rr, req)
	if rr.Code != http.StatusSeeOther {
		t.Fatalf("want 303, got %d body=%s", rr.Code, rr.Body.String())
	}
	md, err := run.Load(root, "alpha", "ship-faster")
	if err != nil {
		t.Fatal(err)
	}
	if md.Status != run.StatusClosed {
		t.Fatalf("status=%q, want closed", md.Status)
	}
}

// TestUnarmedServeKeepsIntentEditAndClose: edit and close are
// journal-only, so they survive an unarmed serve exactly as the idea
// pair does.
func TestUnarmedServeKeepsIntentEditAndClose(t *testing.T) {
	root := t.TempDir()
	seedRun(t, root, "alpha", "ship-faster", dash.IntentWorkflow)
	s := newTestServer(t, Options{Addr: "127.0.0.1:0", Root: root})

	mustContain(t, get(t, s, "/run/alpha/ship-faster"), `>Edit</a>`, `>Close</button>`)
}

func setStatus(t *testing.T, root, projectID, slug, status string) {
	t.Helper()
	md, err := run.Load(root, projectID, slug)
	if err != nil {
		t.Fatal(err)
	}
	md.Status = status
	writeRunJSON(t, root, md)
}

// TestNewIntentFormRendersIntentKind: /intent/new serves the shared
// capture form keyed to the intent kind — same fields as the idea
// form, but the action posts back to /intent/new and the submit verb
// is the CLI's ("park").
func TestNewIntentFormRendersIntentKind(t *testing.T) {
	root := t.TempDir()
	seedProject(t, root, "alpha")
	seedProject(t, root, "beta")
	s := newTestServer(t, Options{Addr: "127.0.0.1:0", Root: root})

	body := htmlSection(t, getBody(t, s, "/intent/new"), `<main class="main" id="main">`, "</main>")
	for _, want := range []string{
		`<form`, `action="/intent/new"`,
		`name="id"`, `name="body"`,
		`placeholder="project/slug"`,
		`<datalist`, `value="alpha/"`, `value="beta/"`,
		`<textarea`,
		`Park intent`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("intent form missing %q\n%s", want, body)
		}
	}
	for _, banned := range []string{`action="/idea/new"`, `name="workspace"`, `name="agent"`} {
		if strings.Contains(body, banned) {
			t.Errorf("intent form must not carry %q\n%s", banned, body)
		}
	}
}

func TestNewIntentFormEmptyRoot(t *testing.T) {
	s := newTestServer(t, Options{Addr: "127.0.0.1:0", Root: t.TempDir()})
	body := htmlSection(t, getBody(t, s, "/intent/new"), `<main class="main" id="main">`, "</main>")
	if !strings.Contains(body, "No projects registered") || strings.Contains(body, "<form") {
		t.Errorf("want the empty state in place of a capture form\n%s", body)
	}
}

// TestNewIntentSubmitOpensIntentRun: the POST opens a run with the
// intent workflow and the typed body on the intent canvas — the same
// shape `moe intent new` writes — then redirects to the run page.
func TestNewIntentSubmitOpensIntentRun(t *testing.T) {
	root := newGitServeRoot(t)
	seedProject(t, root, "alpha")
	gittest.Commit(t, root, "seed project")
	s := newTestServer(t, Options{Addr: "127.0.0.1:0", Root: root})

	rr := postForm(t, s, "/intent/new", "id=alpha/steer-left&body=go+left")
	if rr.Code != http.StatusSeeOther {
		t.Fatalf("want 303, got %d body=%s", rr.Code, rr.Body.String())
	}
	if got := rr.Header().Get("Location"); got != "/run/alpha/steer-left" {
		t.Fatalf("Location=%q", got)
	}
	md, err := run.Load(root, "alpha", "steer-left")
	if err != nil {
		t.Fatalf("run.Load after park: %v", err)
	}
	if md.Workflow != dash.IntentWorkflow {
		t.Errorf("workflow=%q, want %q", md.Workflow, dash.IntentWorkflow)
	}
	got, err := os.ReadFile(filepath.Join(root, run.ContentPath("alpha", "steer-left", dash.IntentDocID)))
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != "go left" {
		t.Errorf("intent canvas = %q, want %q", got, "go left")
	}
}

// TestNewIntentSubmitBlankBodyStubs: an empty textarea stubs to the
// slug heading, matching the CLI's seed.
func TestNewIntentSubmitBlankBodyStubs(t *testing.T) {
	root := newGitServeRoot(t)
	seedProject(t, root, "alpha")
	gittest.Commit(t, root, "seed project")
	s := newTestServer(t, Options{Addr: "127.0.0.1:0", Root: root})

	if rr := postForm(t, s, "/intent/new", "id=alpha/steer-left&body="); rr.Code != http.StatusSeeOther {
		t.Fatalf("want 303, got %d body=%s", rr.Code, rr.Body.String())
	}
	got, err := os.ReadFile(filepath.Join(root, run.ContentPath("alpha", "steer-left", dash.IntentDocID)))
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != "# steer-left\n" {
		t.Errorf("intent canvas = %q, want the slug stub", got)
	}
}

// TestNewIntentSubmitInvalidSlugKeepsTheIntentForm: the assertion that
// pins the kind to the error path. A rejected intent submit must
// re-render the *intent* form with the typed body intact — a re-render
// hard-coded to the idea kind would bounce the operator onto the wrong
// door with their text still in the box.
func TestNewIntentSubmitInvalidSlugKeepsTheIntentForm(t *testing.T) {
	root := t.TempDir()
	seedProject(t, root, "alpha")
	s := newTestServer(t, Options{Addr: "127.0.0.1:0", Root: root})

	rr := postForm(t, s, "/intent/new", "id=alpha/Bad_Slug&body=keep+this+text")
	if rr.Code != http.StatusUnprocessableEntity {
		t.Fatalf("want 422, got %d body=%s", rr.Code, rr.Body.String())
	}
	body := rr.Body.String()
	for _, want := range []string{"slug:", `action="/intent/new"`, `value="alpha/Bad_Slug"`, "keep this text"} {
		if !strings.Contains(body, want) {
			t.Errorf("error re-render missing %q\n%s", want, body)
		}
	}
	if strings.Contains(body, `action="/idea/new"`) {
		t.Errorf("a failed intent submit must not land on the idea form\n%s", body)
	}
	if _, err := os.Stat(filepath.Join(root, "projects", "alpha", "runs")); !os.IsNotExist(err) {
		t.Errorf("validation failure must not create runs dir (stat err=%v)", err)
	}
}

// TestNewIntentMethodNotAllowed: same 405 + Allow contract the idea
// door has, since both come off the one dispatcher.
func TestNewIntentMethodNotAllowed(t *testing.T) {
	s := newTestServer(t, Options{Addr: "127.0.0.1:0", Root: t.TempDir()})

	rr := httptest.NewRecorder()
	s.Handler().ServeHTTP(rr, httptest.NewRequest("PUT", "/intent/new", nil))
	if rr.Code != http.StatusMethodNotAllowed {
		t.Fatalf("want 405, got %d", rr.Code)
	}
	if got := rr.Header().Get("Allow"); !strings.Contains(got, "GET") || !strings.Contains(got, "POST") {
		t.Errorf("Allow header should list GET and POST, got %q", got)
	}
}

// TestCaptureLinksLiveOnTheProjectHub: the board keeps only its primary
// "New idea"; the project hub's Intents and Backlog headers carry their
// own capture links with the project prefilled, and the forms open with
// the name field holding "<project>/". An unknown project prefills
// nothing.
func TestCaptureLinksLiveOnTheProjectHub(t *testing.T) {
	root := t.TempDir()
	seedProject(t, root, "alpha")
	gather := func(string) ([]dash.Row, int, int, []int, error) { return nil, 0, 0, nil, nil }
	s := newTestServer(t, Options{Addr: "127.0.0.1:0", Root: root, GatherDash: gather})

	board := get(t, s, "/").Body.String()
	head := htmlSection(t, board, `<header class="page-head">`, "</header>")
	if !strings.Contains(head, `href="/idea/new"`) || strings.Contains(head, "/intent/new") {
		t.Errorf("board header should keep New idea and drop New intent:\n%s", head)
	}
	hub := get(t, s, "/projects/alpha").Body.String()
	intents := htmlSection(t, hub, `<section id="intents"`, "</section>")
	backlog := htmlSection(t, hub, `<section id="backlog"`, "</section>")
	if !strings.Contains(intents, `href="/intent/new?project=alpha"`) {
		t.Errorf("hub Intents header lacks its capture link:\n%s", intents)
	}
	if !strings.Contains(backlog, `href="/idea/new?project=alpha"`) {
		t.Errorf("hub Backlog header lacks its capture link:\n%s", backlog)
	}
	for _, path := range []string{"/intent/new?project=alpha", "/idea/new?project=alpha"} {
		mustContain(t, get(t, s, path), `value="alpha/"`)
	}
	if body := get(t, s, "/idea/new?project=nope").Body.String(); strings.Contains(body, `value="nope/"`) {
		t.Errorf("an unknown project should prefill nothing")
	}
}

// TestIntentPageShowsStatusBesideCanvas: an intent with a status.md
// renders the canvas and the status as two labelled sections, canvas
// first, on both the run page and the canvas route. An intent without
// one renders its canvas alone, unlabelled, as before.
func TestIntentPageShowsStatusBesideCanvas(t *testing.T) {
	root := t.TempDir()
	seedRun(t, root, "alpha", "ship-faster", dash.IntentWorkflow)
	seedRun(t, root, "alpha", "pure-direction", dash.IntentWorkflow)
	for slug, body := range map[string]string{
		"ship-faster":    "# Ship faster\n\nThe operator's words.\n",
		"pure-direction": "# Pure direction\n\nNo status.\n",
	} {
		p := filepath.Join(root, run.ContentPath("alpha", slug, dash.IntentDocID))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(root, run.StatusPath("alpha", "ship-faster")), []byte("2026-11-24, pulse\n\n- Landed: the first half.\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	s := newTestServer(t, Options{
		Addr: "127.0.0.1:0",
		Root: root,
		CanvasCheckout: func(_, _, _ string) (string, error) {
			return root, nil
		},
		RunStages: func(_, _ string) ([]string, error) { return []string{dash.IntentDocID}, nil },
	})
	// The run page's card leads with the operator's words; the canvas
	// page shows both files.
	card := get(t, s, "/run/alpha/ship-faster").Body.String()
	if !strings.Contains(card, `<p class="canvas-card-lede">The operator&#39;s words.</p>`) {
		t.Errorf("intent card does not lead with the intent:\n%s", card)
	}
	for _, path := range []string{"/run/alpha/ship-faster/canvas/intent"} {
		out := get(t, s, path).Body.String()
		last := -1
		for _, want := range []string{
			`canvas-file-label">Intent <span class="meta">content.md</span>`,
			"The operator&#39;s words.",
			`canvas-file-label">Status <span class="meta">status.md</span>`,
			"Landed: the first half.",
		} {
			at := strings.Index(out, want)
			if at < 0 {
				t.Fatalf("%s: missing %q\n%s", path, want, out)
			}
			if at < last {
				t.Fatalf("%s: %q out of order\n%s", path, want, out)
			}
			last = at
		}
	}
	for _, path := range []string{"/run/alpha/pure-direction", "/run/alpha/pure-direction/canvas/intent"} {
		out := get(t, s, path).Body.String()
		if !strings.Contains(out, "No status.") || strings.Contains(out, "canvas-file-label") {
			t.Errorf("%s: an intent without status.md should render its canvas alone\n%s", path, out)
		}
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
