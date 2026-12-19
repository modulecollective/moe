package serve

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/modulecollective/moe/internal/dash"
	"github.com/modulecollective/moe/internal/docket"
	"github.com/modulecollective/moe/internal/run"
)

// docketFake stands in for the cli: a file of entries with a hash, and a
// record of every post the server forwarded.
type docketFake struct {
	view  DocketView
	ops   []DocketOp
	hash  []string
	fail  error
	write func(op DocketOp)
	// readErr fails the read, as an unreadable docket file does.
	readErr error
}

func (f *docketFake) read() (DocketView, error) { return f.view, f.readErr }

func (f *docketFake) edit(expect string, op DocketOp) error {
	f.ops, f.hash = append(f.ops, op), append(f.hash, expect)
	if expect != f.view.Hash {
		return docket.ErrStale
	}
	if f.fail != nil {
		return f.fail
	}
	if f.write != nil {
		f.write(op)
	}
	return nil
}

// placeOnDocket ranks rows as the gather does (dash.Place): an open run
// row (top or Backlog) whose ref is an entry is a top row at its rank.
func placeOnDocket(rows []dash.Row, entries []DocketEntryView) []dash.Row {
	out := append([]dash.Row(nil), rows...)
	for i, r := range out {
		if r.Bucket != dash.BucketActiveRuns && r.Bucket != dash.BucketBacklog {
			continue
		}
		for n, e := range entries {
			if e.Ref == r.Project+"/"+r.Run {
				out[i].Bucket, out[i].DocketRank = dash.BucketActiveRuns, n+1
			}
		}
	}
	return out
}

func docketServer(t *testing.T, f *docketFake, rows []dash.Row) (*server, string) {
	t.Helper()
	rows = placeOnDocket(rows, f.view.Entries)
	root := t.TempDir()
	seedRun(t, root, "alpha", "fix-it", "sdlc")
	seedRun(t, root, "alpha", "parked", "sdlc")
	seedRun(t, root, "beta", "other", "sdlc")
	body := ""
	for _, e := range f.view.Entries {
		body += "- " + e.Ref + "\n"
	}
	if err := os.WriteFile(filepath.Join(root, docket.FileName), []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	s := newTestServer(t, Options{
		Addr: "127.0.0.1:0", Root: root,
		GatherDash: func() ([]dash.Row, int, int, error) { return rows, 2, 1, nil },
		ReadDocket: f.read,
		EditDocket: f.edit,
	})
	return s, root
}

func postDocket(t *testing.T, s *server, form url.Values) *httptest.ResponseRecorder {
	t.Helper()
	return postForm(t, s, "/docket", form.Encode())
}

// The Docket section leads the board: the active runs not on the docket
// first, a dash for their position, then each entry with its state and
// the note and status its bucket row carries. Every run shows once: an
// active run among those or at its entry, with no Active section; a
// docketed parked or pushed run only on its entry.
func TestBoardShowsEachRunOnceInTheDocket(t *testing.T) {
	f := &docketFake{view: DocketView{Hash: "h1", Entries: []DocketEntryView{
		{Ref: "alpha/fix-it", State: "next"},
		{Ref: "alpha/parked", State: "queued", Reason: "waits behind alpha/fix-it"},
		{Ref: "beta/shipped", State: "queued", Reason: "waits behind alpha/fix-it"},
	}}}
	now := time.Now()
	rows := []dash.Row{
		{Project: "alpha", Run: "fix-it", Bucket: dash.BucketActiveRuns, When: now, Detail: "ROW-DETAIL at build", Stage: "build"},
		{Project: "beta", Run: "other", Bucket: dash.BucketActiveRuns, When: now},
		{Project: "alpha", Run: "parked", Bucket: dash.BucketBacklog, When: now},
		{Project: "beta", Run: "shipped", Bucket: dash.BucketCompletedRuns, When: now, Note: "SHIPPED-NOTE"},
	}
	s, _ := docketServer(t, f, rows)
	for _, path := range []string{"/", "/?live=1"} {
		body := getBody(t, s, path)
		assertInOrder(t, path, body, `<section id="docket" data-live>`, `<li class="run-card docket-other"`, `title="Not on the docket`, ">–</span>", "beta/other",
			`<ol class="run-cards docket-rows"`, "alpha/fix-it", "alpha/parked", "beta/shipped", `<section id="backlog"`, `<section id="completed"`)
		if strings.Contains(body, `<section id="active"`) {
			t.Errorf("%s still renders an Active section beside the Docket", path)
		}
		// The nav's Recents link runs too; count the board's own sections.
		_, board, _ := strings.Cut(body, `id="board-status"`)
		for _, ref := range []string{"alpha/fix-it", "beta/other", "alpha/parked", "beta/shipped"} {
			if n := strings.Count(board, `href="/run/`+ref+`"`); n != 1 {
				t.Errorf("%s shows %s %d times, want once", path, ref, n)
			}
		}
		sec := htmlSection(t, body, `<section id="docket" data-live>`, "</section>")
		if other := htmlSection(t, sec, `<li class="run-card docket-other"`, "</li>"); !strings.Contains(other, `draggable="true" data-docket-add="beta/other"`) || strings.Contains(other, "data-ref") || strings.Contains(other, "<form") {
			t.Errorf("%s an undocketed run should drag on as an add, with no button:\n%s", path, other)
		}
		for _, want := range []string{
			`data-ref="alpha/fix-it"`, `href="/run/alpha/fix-it"`, `<span class="status-label">Next</span>`,
			`<span class="status-label">Queued</span>`,
			`name="hash" value="h1"`, `id="docket-move"`,
			"ROW-DETAIL at build", `<p class="status-parts run-card-line">`, `<span class="run-stage">build</span>`,
			"SHIPPED-NOTE",
		} {
			if !strings.Contains(sec, want) {
				t.Errorf("%s docket section missing %q:\n%s", path, want, sec)
			}
		}
		for _, gone := range []string{`value="set"`, ">Modifiers<", `name="to"`, `name="blocks"`, ">to:", ">blocks<"} {
			if strings.Contains(sec, gone) {
				t.Errorf("%s: the docket still offers modifiers (%s)", path, gone)
			}
		}
		if n := strings.Count(sec, `name="action" value="rm"`); n != 3 {
			t.Errorf("%s: %d Undocket forms, want one per entry", path, n)
		}
		if n := strings.Count(sec, `<button class="icon-btn docket-x" type="submit" title="`+undocketTip+`" aria-label="Undocket `); n != 3 || strings.Contains(sec, ">Remove<") || strings.Contains(sec, ">Undocket<") {
			t.Errorf("%s: %d × buttons, want one per entry and no worded button:\n%s", path, n, sec)
		}
		for _, gone := range []string{`value="up"`, `value="down"`, `class="docket-add"`, `placeholder="project/slug"`, ">Docket</button>"} {
			if strings.Contains(sec, gone) {
				t.Errorf("%s docket section still carries %q:\n%s", path, gone, sec)
			}
		}
		backlog := htmlSection(t, body, `<section id="backlog"`, "</section>")
		completed := htmlSection(t, body, `<section id="completed"`, "</section>")
		if strings.Contains(backlog, "alpha/parked") || strings.Contains(completed, "beta/shipped") {
			t.Errorf("%s shows a docketed parked or pushed run outside the Docket section:\n%s\n%s", path, backlog, completed)
		}
	}
	if !strings.Contains(getBody(t, s, "/"), `src="/static/docket.js"`) {
		t.Error("board does not load the drag script")
	}
}

// The Board has no Active section, even with only docketed active runs.
// When the docket cannot be read, the active runs list among the
// undocketed rows beside the error, so a broken docket never hides running
// work. An empty docket shows its one line and no form.
func TestBoardHasNoActiveSection(t *testing.T) {
	rows := []dash.Row{{Project: "alpha", Run: "fix-it", Bucket: dash.BucketActiveRuns, When: time.Now()}}
	f := &docketFake{view: DocketView{Hash: "h1", Entries: []DocketEntryView{{Ref: "alpha/fix-it", State: "riding"}}}}
	s, _ := docketServer(t, f, rows)
	_, board, _ := strings.Cut(getBody(t, s, "/"), `id="board-status"`)
	if strings.Contains(board, `<section id="active"`) || strings.Count(board, `href="/run/alpha/fix-it"`) != 1 {
		t.Errorf("a docketed active run should show once, on its entry:\n%s", board)
	}
	f.readErr = errors.New("unreadable")
	body := getBody(t, s, "/")
	sec := htmlSection(t, body, `<section id="docket" data-live>`, "</section>")
	if strings.Contains(body, `<section id="active"`) || !strings.Contains(sec, "docket: unreadable") ||
		!strings.Contains(htmlSection(t, sec, `<li class="run-card docket-other"`, "</li>"), "alpha/fix-it") {
		t.Errorf("an unreadable docket should list its active runs among the undocketed:\n%s", body)
	}
	empty := &docketFake{view: DocketView{Hash: "h0"}}
	s, _ = docketServer(t, empty, nil)
	sec = htmlSection(t, getBody(t, s, "/"), `<section id="docket" data-live>`, "</section>")
	// An empty docket keeps the hidden form, so the first entry can be
	// dragged on; it has no other form.
	if !strings.Contains(sec, "The docket is empty") || strings.Count(sec, "<form") != 1 || !strings.Contains(sec, `<form id="docket-move" method="post" action="/docket" hidden><input type="hidden" name="hash" value="h0">`) {
		t.Errorf("empty docket section:\n%s", sec)
	}
}

// Each Backlog row and each undocketed active run on the Board drags onto
// the Docket: it carries its ref for docket.js, which posts an add with
// the docket's hash and the entry it lands before. Completed rows do not,
// nor the project hub's rows, nor any row when the docket has no editor
// or could not be read. No row carries a Docket button.
func TestBoardBacklogRowsDragOntoTheDocket(t *testing.T) {
	f := &docketFake{view: DocketView{Hash: "h1", Entries: []DocketEntryView{{Ref: "alpha/first", State: "next"}}}}
	now := time.Now()
	rows := []dash.Row{
		{Project: "alpha", Run: "fix-it", Bucket: dash.BucketActiveRuns, When: now},
		{Project: "alpha", Run: "parked", Bucket: dash.BucketBacklog, When: now},
		{Project: "beta", Run: "spark", Bucket: dash.BucketBacklog, When: now},
		{Project: "beta", Run: "done", Bucket: dash.BucketCompletedRuns, When: now},
	}
	s, _ := docketServer(t, f, rows)
	for _, path := range []string{"/", "/?live=1"} {
		body := getBody(t, s, path)
		backlog := htmlSection(t, body, `<section id="backlog"`, "</section>")
		for _, ref := range []string{"alpha/parked", "beta/spark"} {
			if !strings.Contains(backlog, `<li class="run-card bl-row" id="blr-`+ref+`" draggable="true" data-docket-add="`+ref+`" data-bl-ref="`+ref+`">`) {
				t.Errorf("%s Backlog row %s does not drag onto the docket:\n%s", path, ref, backlog)
			}
		}
		if strings.Contains(backlog, "<form") || strings.Contains(backlog, ">Docket<") {
			t.Errorf("%s Backlog rows still carry a Docket button:\n%s", path, backlog)
		}
		if other := htmlSection(t, body, `<li class="run-card docket-other"`, "</li>"); !strings.Contains(other, `data-docket-add="alpha/fix-it"`) {
			t.Errorf("%s undocketed active run does not drag onto the docket:\n%s", path, other)
		}
		if sec := htmlSection(t, body, `<section id="completed"`, "</section>"); strings.Contains(sec, "data-docket-add") {
			t.Errorf("%s completed rows drag onto the docket:\n%s", path, sec)
		}
		if !strings.Contains(body, `<form id="docket-move" method="post" action="/docket" hidden><input type="hidden" name="hash" value="h1"><input type="hidden" name="action" value="move">`) {
			t.Errorf("%s lacks the form a drop posts through", path)
		}
	}
	// docket.js posts the add through the hidden form with where it landed.
	rr := postDocket(t, s, url.Values{"hash": {"h1"}, "action": {"add"}, "ref": {"beta/spark"}, "before": {"alpha/first"}})
	if rr.Code != http.StatusSeeOther || rr.Header().Get("Location") != "/" {
		t.Fatalf("dropped add post: %d → %q", rr.Code, rr.Header().Get("Location"))
	}
	if len(f.ops) != 1 || f.ops[0] != (DocketOp{Action: "add", Ref: "beta/spark", Before: "alpha/first"}) {
		t.Fatalf("forwarded %+v", f.ops)
	}
	if hub := getBody(t, s, "/projects/beta"); strings.Contains(hub, "data-docket-add") {
		t.Errorf("the project hub's Backlog drags onto a docket it does not show:\n%s", hub)
	}

	f.readErr = errors.New("unreadable")
	if body := getBody(t, s, "/"); strings.Contains(body, "data-docket-add") || strings.Contains(body, "docket-move") {
		t.Errorf("a docket read error still offers dragging:\n%s", body)
	}
	bare := newTestServer(t, Options{Addr: "127.0.0.1:0", Root: t.TempDir(),
		GatherDash: func() ([]dash.Row, int, int, error) { return rows, 2, 1, nil }})
	if body := getBody(t, bare, "/"); strings.Contains(body, "data-docket-add") {
		t.Errorf("a board without a docket editor offers dragging:\n%s", body)
	}
}

// A server built without a docket reader (as test servers are, given an
// empty one) renders the Board with an empty Docket section in place of
// an Active one: its active runs list there, undocketed.
func TestBoardRendersWithAnEmptyDocket(t *testing.T) {
	rows := []dash.Row{{Project: "alpha", Run: "fix-it", Bucket: dash.BucketActiveRuns, When: time.Now()}}
	s := newTestServer(t, Options{Addr: "127.0.0.1:0", Root: t.TempDir(),
		GatherDash: func() ([]dash.Row, int, int, error) { return rows, 1, 1, nil }})
	for _, path := range []string{"/", "/?live=1"} {
		rr := get(t, s, path)
		if rr.Code != http.StatusOK {
			t.Fatalf("%s = %d:\n%s", path, rr.Code, rr.Body.String())
		}
		body := rr.Body.String()
		sec := htmlSection(t, body, `<section id="docket" data-live>`, "</section>")
		if strings.Contains(body, `<section id="active"`) || !strings.Contains(sec, "The docket is empty") ||
			!strings.Contains(htmlSection(t, sec, `<li class="run-card docket-other"`, "</li>"), "alpha/fix-it") {
			t.Errorf("%s board with an empty docket:\n%s", path, body)
		}
	}
}

// Without a docket editor a post has nowhere to go.
func TestDocketPostWithoutEditorFails(t *testing.T) {
	s := newTestServer(t, Options{Addr: "127.0.0.1:0", Root: t.TempDir(),
		GatherDash: func() ([]dash.Row, int, int, error) { return nil, 0, 0, nil }})
	if rr := postForm(t, s, "/docket", "action=rm&ref=alpha/x&hash=h"); rr.Code != http.StatusInternalServerError {
		t.Fatalf("POST /docket without an editor = %d", rr.Code)
	}
}

// Every action is one post carrying the hash; the server forwards it whole
// and sends the browser back to where it came from.
func TestDocketPostsForwardEachAction(t *testing.T) {
	f := &docketFake{view: DocketView{Hash: "h1", Entries: []DocketEntryView{{Ref: "alpha/fix-it"}, {Ref: "beta/other"}}}}
	s, _ := docketServer(t, f, nil)
	for _, tc := range []struct {
		form url.Values
		want DocketOp
		back string
	}{
		{url.Values{"action": {"add"}, "ref": {" alpha/parked "}}, DocketOp{Action: "add", Ref: "alpha/parked"}, "/"},
		{url.Values{"action": {"rm"}, "ref": {"beta/other"}}, DocketOp{Action: "rm", Ref: "beta/other"}, "/"},
		{url.Values{"action": {"move"}, "ref": {"beta/other"}, "before": {"alpha/fix-it"}}, DocketOp{Action: "move", Ref: "beta/other", Before: "alpha/fix-it"}, "/"},
		{url.Values{"action": {"add"}, "ref": {"alpha/parked"}, "back": {"/run/alpha/parked"}}, DocketOp{Action: "add", Ref: "alpha/parked"}, "/run/alpha/parked"},
		{url.Values{"action": {"rm"}, "ref": {"alpha/parked"}, "back": {"https://evil.example/"}}, DocketOp{Action: "rm", Ref: "alpha/parked"}, "/"},
		{url.Values{"action": {"rm"}, "ref": {"alpha/parked"}, "back": {"/run/../../x/y"}}, DocketOp{Action: "rm", Ref: "alpha/parked"}, "/"},
	} {
		tc.form.Set("hash", "h1")
		f.ops = nil
		rr := postDocket(t, s, tc.form)
		if rr.Code != http.StatusSeeOther || rr.Header().Get("Location") != tc.back {
			t.Errorf("%v: %d → %q, want 303 → %q", tc.form, rr.Code, rr.Header().Get("Location"), tc.back)
		}
		if len(f.ops) != 1 || f.ops[0] != tc.want {
			t.Errorf("%v forwarded %+v, want %+v", tc.form, f.ops, tc.want)
		}
	}
}

// A post rendered from an older docket writes nothing: the browser lands on
// the current docket with a notice saying so. A refusal comes back the same
// way with its reason.
func TestDocketStaleHashRerendersWithoutWriting(t *testing.T) {
	writes := 0
	f := &docketFake{view: DocketView{Hash: "h2", Entries: []DocketEntryView{{Ref: "alpha/fix-it", State: "next"}}},
		write: func(DocketOp) { writes++ }}
	s, _ := docketServer(t, f, nil)
	rr := postDocket(t, s, url.Values{"hash": {"h1"}, "action": {"rm"}, "ref": {"alpha/fix-it"}})
	if rr.Code != http.StatusSeeOther || writes != 0 {
		t.Fatalf("stale post: %d, %d writes", rr.Code, writes)
	}
	loc := rr.Header().Get("Location")
	if loc != "/?docket=stale#docket" {
		t.Fatalf("stale post → %q", loc)
	}
	sec := htmlSection(t, getBody(t, s, strings.TrimSuffix(loc, "#docket")), `<section id="docket" data-live>`, "</section>")
	if !strings.Contains(sec, "changed since this page loaded, so nothing was written") || !strings.Contains(sec, `value="h2"`) {
		t.Fatalf("stale re-render:\n%s", sec)
	}

	f.fail = errors.New("docket: alpha/ghost names no run")
	rr = postDocket(t, s, url.Values{"hash": {"h2"}, "action": {"add"}, "ref": {"alpha/ghost"}})
	if loc := rr.Header().Get("Location"); rr.Code != http.StatusSeeOther || !strings.HasPrefix(loc, "/?docket=") {
		t.Fatalf("refused post: %d → %q", rr.Code, loc)
	}
	sec = htmlSection(t, getBody(t, s, strings.TrimSuffix(rr.Header().Get("Location"), "#docket")), `<section id="docket" data-live>`, "</section>")
	if !strings.Contains(sec, "alpha/ghost names no run") || writes != 0 {
		t.Fatalf("refusal re-render (writes %d):\n%s", writes, sec)
	}
}

// A post from another site is refused before it reaches the docket.
func TestDocketPostRefusesCrossOrigin(t *testing.T) {
	f := &docketFake{view: DocketView{Hash: "h1"}}
	s, _ := docketServer(t, f, nil)
	req := httptest.NewRequest(http.MethodPost, "/docket", strings.NewReader("hash=h1&action=add&ref=alpha/fix-it"))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Sec-Fetch-Site", "cross-site")
	rr := httptest.NewRecorder()
	s.Handler().ServeHTTP(rr, req)
	if rr.Code != http.StatusForbidden || len(f.ops) != 0 {
		t.Fatalf("cross-site post: %d, ops %+v", rr.Code, f.ops)
	}
}

// The run page carries one Docket action: add when off the docket,
// remove when on it, both posting the file's current hash.
func TestRunPageDocketSlot(t *testing.T) {
	f := &docketFake{view: DocketView{Hash: "unused", Entries: []DocketEntryView{{Ref: "alpha/fix-it"}}}}
	s, root := docketServer(t, f, nil)
	doc, err := docket.Read(root)
	if err != nil {
		t.Fatal(err)
	}
	on := actionRegion(t, getBody(t, s, "/run/alpha/fix-it"))
	for _, want := range []string{`data-slot="docket"`, `action="/docket"`, `value="rm"`, `value="` + doc.Hash + `"`, `value="/run/alpha/fix-it"`, ">Undocket<"} {
		if !strings.Contains(on, want) {
			t.Errorf("docketed run bar missing %q:\n%s", want, on)
		}
	}
	off := actionRegion(t, getBody(t, s, "/run/alpha/parked"))
	for _, want := range []string{`data-slot="docket"`, `value="add"`, `value="alpha/parked"`, ">Docket<"} {
		if !strings.Contains(off, want) {
			t.Errorf("parked run bar missing %q:\n%s", want, off)
		}
	}
}

// A closed run of the retired pulse workflow still renders its page.
func TestRunPageOfRetiredWorkflowRenders(t *testing.T) {
	s, root := docketServer(t, &docketFake{}, nil)
	writeRunJSON(t, root, &run.Metadata{ID: "pulse-old", Project: "alpha", Status: run.StatusClosed, Workflow: "pulse", Created: "2026-10-01", Documents: map[string]*run.Document{}})
	getBody(t, s, "/run/alpha/pulse-old")
}

// Board cards are the shared run cards: a drop between them is a line in
// the gap, an empty Docket outlines itself, and no column is reserved for
// status or actions.
func TestDocketRowStyles(t *testing.T) {
	top := cssScopes(t, "board.css")[""]
	if r, ok := hasSelector(top, ".drop-after::after"); !ok || !strings.Contains(r.Body, "position: absolute") || !strings.Contains(r.Body, "background: var(--fg)") {
		t.Errorf("no insertion line after a card: %+v", r)
	}
	if r, ok := hasSelector(top, "#docket"); !ok || !strings.Contains(r.Body, "padding-bottom") {
		t.Errorf("the docket section needs a bottom drop target: %+v", r)
	}
	if r, ok := hasSelector(cssScopes(t, "style.css")[""], ".run-card"); !ok || !strings.Contains(r.Body, "position: relative") {
		t.Errorf("a run card must hold its insertion line: %+v", r)
	}
	for _, sheet := range []string{"style.css", "board.css"} {
		for _, scope := range cssScopes(t, sheet) {
			for _, r := range scope {
				for _, gone := range []string{"--actions-w", "--meta-w", "grid-column: 3"} {
					if strings.Contains(r.Body, gone) {
						t.Errorf("%s %v still reserves a column: %s", sheet, r.Selectors, gone)
					}
				}
			}
		}
	}
}

// On a narrow Board a card's name, controls and PR share one line and only
// the linked name gives way, ending in an ellipsis. The age may wrap below.
// Wide Boards and the other pages' cards keep wrapping the whole name.
func TestNarrowBoardNamesEndInAnEllipsis(t *testing.T) {
	scopes := cssScopes(t, "board.css")
	for sel, want := range map[string]map[string]string{
		".run-card":                    {"min-width": "0"},
		".run-card-head":               {"flex-wrap": "wrap", "row-gap": ".5rem"},
		".run-card-name":               {"display": "flex", "align-items": "center", "flex": "1 1 9rem"},
		".docket-other .run-card-name": {"flex-basis": "11.25rem"},
		".run-card-name > .slug":       {"min-width": "0", "white-space": "nowrap", "overflow": "hidden", "text-overflow": "ellipsis"},
		".run-card-acts":               {"flex": "none", "position": "relative"},
		".docket-pr":                   {"flex": "none"},
	} {
		r, ok := hasSelector(scopes[narrowMedia], sel)
		if !ok {
			t.Errorf("board.css %s has no %s rule", narrowMedia, sel)
			continue
		}
		got := cssDecls(r.Body)
		for prop, v := range want {
			if got[prop] != v {
				t.Errorf("%s %s = %q, want %q", sel, prop, got[prop], v)
			}
		}
	}
	for _, sheet := range []string{"style.css", "board.css"} {
		for cond, rules := range cssScopes(t, sheet) {
			for _, r := range rules {
				clips := strings.Contains(r.Body, "text-overflow") || strings.Contains(r.Body, "overflow: hidden")
				for _, sel := range r.Selectors {
					if !clips || !strings.Contains(sel, "run-card") {
						continue
					}
					if sheet != "board.css" || cond != narrowMedia || sel != ".run-card-name > .slug" {
						t.Errorf("%s %q clips %s; only the narrow Board's linked name may", sheet, cond, sel)
					}
				}
			}
		}
	}
}

// A docketed parked run reads as it does in Backlog, with its docket state as
// its status. A riding entry keeps the run's own Running status.
func TestDocketEntriesAreOneLineAndRidingHasNoStateWord(t *testing.T) {
	f := &docketFake{view: DocketView{Hash: "h1", Entries: []DocketEntryView{
		{Ref: "alpha/fix-it", State: "riding"},
		{Ref: "beta/other", State: "next"},
		{Ref: "alpha/parked", State: "queued", Reason: "waits behind alpha/fix-it"},
	}}}
	now := time.Now()
	rows := []dash.Row{
		{Project: "alpha", Run: "fix-it", Workflow: "sdlc", Stage: "build", Bucket: dash.BucketActiveRuns, When: now, Control: "agent running build 1m ago"},
		{Project: "beta", Run: "other", Workflow: "sdlc", Stage: "design", Bucket: dash.BucketActiveRuns, When: now},
		{Project: "alpha", Run: "parked", Workflow: "sdlc", Stage: "design", Note: "sdlc:design", Bucket: dash.BucketBacklog, When: now},
	}
	s, _ := docketServer(t, f, rows)
	sec := htmlSection(t, getBody(t, s, "/"), `<section id="docket" data-live>`, "</section>")
	for _, gone := range []string{"docket-reason", "docket-head", "docket-body", "status-line", ">waits behind", ">riding<", "docket-state"} {
		if strings.Contains(sec, gone) {
			t.Errorf("docket section carries %q:\n%s", gone, sec)
		}
	}
	riding := htmlSection(t, sec, `data-ref="alpha/fix-it"`, "</li>")
	assertInOrder(t, "riding", riding, `href="/run/alpha/fix-it"`, `<span class="status-label">Running</span>`, `<span class="run-stage">sdlc:build</span>`)
	assertInOrder(t, "next", htmlSection(t, sec, `data-ref="beta/other"`, "</li>"), `<p class="status-parts run-card-line">`, `<span class="status-label">Next</span>`)
	entry := htmlSection(t, sec, `data-ref="alpha/parked"`, "</li>")
	assertInOrder(t, "queued parked run", entry,
		`<span class="run-card-pos">3</span>`, `<div class="run-card-main">`, `href="/run/alpha/parked"`,
		`<span class="dot dot-idle"></span><span class="status-label">Queued</span>`, `<span class="run-stage">sdlc:design</span>`, `</div>`, `name="action" value="rm"`)
	if strings.Contains(entry, `class="note"`) {
		t.Errorf("docketed parked run keeps a note:\n%s", entry)
	}
}

func TestDocketLineAndDoneDotStyles(t *testing.T) {
	top := cssScopes(t, "board.css")[""]
	shared := cssScopes(t, "style.css")[""]
	idle, ok := hasSelector(shared, ".dot-idle")
	done, ok2 := hasSelector(shared, ".dot-done")
	if !ok || !ok2 || idle.Body == done.Body || strings.Contains(strings.Join(done.Selectors, ","), ".dot-idle") {
		t.Errorf("done and idle dots should differ: %+v %+v", idle, done)
	}
	// The unranked cards sit apart from the ranked ones by a gap, not a
	// separator line.
	if r, ok := hasSelector(top, ".docket-others + .docket-rows"); !ok || !strings.Contains(r.Body, "margin-top") {
		t.Errorf("no gap between the unranked and ranked cards: %+v", r)
	}
	for _, scope := range cssScopes(t, "board.css") {
		for _, r := range scope {
			for _, sel := range r.Selectors {
				for _, gone := range []string{".docket-head", ".docket-body", ".docket-reason", ".docket-main", ".docket-actions", ":last-child"} {
					if strings.Contains(sel, gone) {
						t.Errorf("a rule still selects %s: %s", gone, sel)
					}
				}
			}
		}
	}
}

// An entry's walk state reads in a word: the head is Next, Waiting with
// what for while a machine mechanism will move it, or Needs you with
// "stuck" when only the operator can; every entry below it is Queued. The
// walk's reason goes on hover, and a leaving entry shows only a done dot.
func TestDocketStatusWords(t *testing.T) {
	for _, tc := range []struct {
		e    DocketEntryView
		want statusVM
	}{
		{DocketEntryView{State: "next"}, statusVM{Label: "Next", Dot: "dot-idle", Title: "starts on the next ride"}},
		{DocketEntryView{State: "waiting", Wait: "CI", Reason: "is pushed; awaits CI on #42"}, statusVM{Label: "Waiting", Dot: "dot-idle", Detail: "for CI", Title: "nothing below it starts until it moves: it is pushed; awaits CI on #42"}},
		{DocketEntryView{State: "waiting", Wait: "CI repair", Reason: "is pushed; CI repair retry due at 12:00"}, statusVM{Label: "Waiting", Dot: "dot-idle", Detail: "for CI repair", Title: "nothing below it starts until it moves: it is pushed; CI repair retry due at 12:00"}},
		{DocketEntryView{State: "held", Reason: "is held — paused"}, statusVM{Label: "Needs you", Dot: "dot-warn", Detail: "stuck", Title: "nothing below it starts until it moves: it is held — paused"}},
		{DocketEntryView{State: "queued", Reason: "waits behind alpha/first"}, statusVM{Label: "Queued", Dot: "dot-idle", Title: "waits behind alpha/first"}},
		{DocketEntryView{State: "leaving", Reason: "merged"}, statusVM{Dot: "dot-done", Title: "leaving: merged"}},
	} {
		if got := docketStatus(tc.e); got != tc.want {
			t.Errorf("%s %q = %+v, want %+v", tc.e.State, tc.e.Reason, got, tc.want)
		}
	}
}

// A docketed run's own status outranks the walk's: a merge hold or a
// control hold stays as the run reports it, and only a run with no word,
// or Stopped, shows its place in the queue. A stuck head with no word of
// its own reads Needs you.
func TestDocketKeepsTheRunsOwnStatus(t *testing.T) {
	f := &docketFake{view: DocketView{Hash: "h1", Entries: []DocketEntryView{
		{Ref: "alpha/first", State: "next"},
		{Ref: "alpha/shipped", State: "held", Reason: "is pushed; awaits merge"},
		{Ref: "alpha/idle", State: "queued", Reason: "waits behind alpha/first"},
		{Ref: "alpha/parked", State: "held", Reason: "is parked at its design gate"},
	}}}
	now := time.Now()
	rows := []dash.Row{
		{Project: "alpha", Run: "first", Workflow: "sdlc", Stage: "design", Stopped: true, Bucket: dash.BucketActiveRuns, When: now},
		{Project: "alpha", Run: "shipped", Workflow: "sdlc", Stage: "awaiting merge", Control: "automatic merge held — waiting on a reviewer", Bucket: dash.BucketActiveRuns, When: now},
		{Project: "alpha", Run: "idle", Workflow: "sdlc", Stage: "design", Stopped: true, Bucket: dash.BucketActiveRuns, When: now},
		{Project: "alpha", Run: "parked", Workflow: "sdlc", Stage: "design", Stopped: true, Bucket: dash.BucketActiveRuns, When: now},
	}
	s, _ := docketServer(t, f, rows)
	sec := htmlSection(t, getBody(t, s, "/"), `<section id="docket" data-live>`, "</section>")
	entry := func(ref string) string { return htmlSection(t, sec, `data-ref="`+ref+`"`, "</li>") }
	if e := entry("alpha/first"); !strings.Contains(e, `<span class="status-label">Next</span>`) {
		t.Errorf("a stopped run at the head should read Next:\n%s", e)
	}
	if e := entry("alpha/shipped"); !strings.Contains(e, `title="merge held — waiting on a reviewer"><span class="dot dot-warn"></span><span class="status-label">Needs you</span><span class="status-detail">merge held</span>`) || strings.Contains(e, "awaits merge") {
		t.Errorf("a merge hold should outrank the walk's generic hold:\n%s", e)
	}
	if e := entry("alpha/idle"); !strings.Contains(e, `title="waits behind alpha/first"><span class="dot dot-idle"></span><span class="status-label">Queued</span></span>`) {
		t.Errorf("a stopped run in line should read Queued:\n%s", e)
	}
	if e := entry("alpha/parked"); !strings.Contains(e, `<span class="dot dot-warn"></span><span class="status-label">Needs you</span><span class="status-detail">stuck</span>`) {
		t.Errorf("a stuck stopped head should read Needs you:\n%s", e)
	}
}

// A chore that opens a run shares its slug, and its registration row must
// not stand in for the run's entry: the entry shows the run's status and
// stage, never the chore's criterion.
func TestDocketEntryIgnoresAChoreSharingItsSlug(t *testing.T) {
	f := &docketFake{view: DocketView{Hash: "h1", Entries: []DocketEntryView{
		{Ref: "alpha/first", State: "next"},
		{Ref: "alpha/seed-twin", State: "queued", Reason: "waits behind alpha/first"},
	}}}
	now := time.Now()
	rows := []dash.Row{
		{Project: "alpha", Run: "first", Workflow: "sdlc", Stage: "design", Stopped: true, Bucket: dash.BucketActiveRuns, When: now},
		{Project: "alpha", Run: "seed-twin", Workflow: "sdlc", Stage: "design", Stopped: true, Bucket: dash.BucketActiveRuns, When: now},
		{Project: "alpha", Run: "seed-twin", Bucket: dash.BucketChores, Note: "open run alpha/seed-twin · once if missing: digital-twin", When: now},
	}
	s, _ := docketServer(t, f, rows)
	e := htmlSection(t, getBody(t, s, "/"), `data-ref="alpha/seed-twin"`, "</li>")
	if strings.Contains(e, "once if missing") || !strings.Contains(e, `<span class="status-label">Queued</span>`) || !strings.Contains(e, `<span class="run-stage">sdlc:design</span>`) {
		t.Errorf("the entry should read as its run, not the chore:\n%s", e)
	}
}

// copyMarkers is each Board slug's copy marker in a section, in order:
// the marker's value, after a slug link reading the same.
func copyMarkers(t *testing.T, sec string) []string {
	t.Helper()
	var out []string
	re := regexp.MustCompile(`<a class="slug" href="/run/([^"]+)">([^<]+)</a><span class="run-card-acts"><span data-copy="([^"]+)" data-copy-label="Copy run slug"></span>`)
	for _, m := range re.FindAllStringSubmatch(sec, -1) {
		if m[1] != m[2] || m[2] != m[3] {
			t.Errorf("marker %q beside slug %q linking %q", m[3], m[2], m[1])
		}
		out = append(out, m[3])
	}
	if n := strings.Count(sec, `class="slug"`); n != len(out) {
		t.Errorf("%d slugs, %d with a copy marker right after:\n%s", n, len(out), sec)
	}
	return out
}

// TestBoardSlugsCarryCopyButtons: every primary run slug on the Board —
// Docket entries (one without a board row included) and the undocketed
// rows above them, Backlog and Closed — is followed by one copy marker
// holding exactly the displayed project/slug, before any PR link, on the
// full page, the live response and the Closed fragment. A docket read
// failure keeps them; other pages' rows carry none.
func TestBoardSlugsCarryCopyButtons(t *testing.T) {
	f := &docketFake{view: DocketView{Hash: "h1", Entries: []DocketEntryView{
		{Ref: "alpha/fix-it", State: "next"},
		{Ref: "beta/gone-row", State: "queued", Reason: "waits behind alpha/fix-it"},
	}}}
	now := time.Now()
	rows := []dash.Row{
		{Project: "alpha", Run: "fix-it", Bucket: dash.BucketActiveRuns, When: now, Detail: "#7", PRURL: "https://example.test/o/r/pull/7", Stage: "build"},
		{Project: "beta", Run: "other", Bucket: dash.BucketActiveRuns, When: now, Detail: "#12", PRURL: "https://example.test/o/r/pull/12"},
		{Project: "alpha", Run: "parked", Bucket: dash.BucketBacklog, When: now},
		{Project: "beta", Run: "a-very-long-slug-that-has-to-wrap-on-a-phone-screen", Bucket: dash.BucketCompletedRuns, When: now},
	}
	s, _ := docketServer(t, f, rows)
	for _, path := range []string{"/", "/?live=1"} {
		body := getBody(t, s, path)
		docketSec := htmlSection(t, body, `<section id="docket" data-live>`, "</section>")
		if got := copyMarkers(t, docketSec); !slices.Equal(got, []string{"beta/other", "alpha/fix-it", "beta/gone-row"}) {
			t.Errorf("%s docket markers %v", path, got)
		}
		for _, want := range []string{
			`<span data-copy="beta/other" data-copy-label="Copy run slug"></span><button class="icon-btn" type="button" data-run-menu aria-haspopup="true" aria-expanded="false" aria-label="Actions for beta/other">⋯</button></span><a class="docket-pr" href="https://example.test/o/r/pull/12"`,
			`<span data-copy="alpha/fix-it" data-copy-label="Copy run slug"></span></span><a class="docket-pr" href="https://example.test/o/r/pull/7"`,
			`<span data-copy="beta/gone-row" data-copy-label="Copy run slug"></span></span></span>`,
		} {
			if !strings.Contains(docketSec, want) {
				t.Errorf("%s docket missing %q:\n%s", path, want, docketSec)
			}
		}
		if got := copyMarkers(t, htmlSection(t, body, `<section id="backlog"`, "</section>")); !slices.Equal(got, []string{"alpha/parked"}) {
			t.Errorf("%s backlog markers %v", path, got)
		}
		completed := htmlSection(t, body, `<section id="completed"`, "</section>")
		if got := copyMarkers(t, completed); len(got) != 1 || !strings.Contains(completed, `<span class="run-card-name"><a class="slug"`) || strings.Contains(completed, "data-run-menu") {
			t.Errorf("%s closed markers %v:\n%s", path, got, completed)
		}
	}
	if got := copyMarkers(t, getBody(t, s, "/?completed=7&fragment=1")); len(got) != 1 || got[0] != "beta/a-very-long-slug-that-has-to-wrap-on-a-phone-screen" {
		t.Errorf("Closed fragment markers %v", got)
	}

	f.readErr = errors.New("unreadable")
	body := getBody(t, s, "/")
	if got := copyMarkers(t, htmlSection(t, body, `<section id="docket" data-live>`, "</section>")); !slices.Equal(got, []string{"alpha/fix-it", "beta/other"}) {
		t.Errorf("docket read failure markers %v", got)
	}

	// Rows elsewhere keep their plain slug.
	if page := getBody(t, s, "/projects/alpha"); !strings.Contains(page, `<a class="slug" href="/run/alpha/parked">`) || strings.Contains(page, `data-copy=`) {
		t.Errorf("a project page's rows should keep their plain slug:\n%s", page)
	}
}
