package serve

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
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
}

func (f *docketFake) read() (DocketView, error) { return f.view, nil }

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

func docketServer(t *testing.T, f *docketFake, rows []dash.Row) (*Server, string) {
	t.Helper()
	root := t.TempDir()
	seedRun(t, root, "alpha", "fix-it", "sdlc")
	seedRun(t, root, "alpha", "my-idea", "idea")
	seedRun(t, root, "beta", "other", "sdlc")
	body := ""
	for _, e := range f.view.Entries {
		body += e.Ref + "\n"
	}
	if err := os.WriteFile(filepath.Join(root, docket.FileName), []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	s := newTestServer(t, Options{
		Addr: "127.0.0.1:0", Root: root,
		GatherDash: func(string) ([]dash.Row, int, int, []int, error) { return rows, 2, 1, nil, nil },
		ReadDocket: f.read,
		EditDocket: f.edit,
	})
	return s, root
}

func postDocket(t *testing.T, s *Server, form url.Values) *httptest.ResponseRecorder {
	t.Helper()
	return postForm(t, s, "/docket", form.Encode())
}

// The Docket section leads the board, each entry with its state and
// reason, and a docketed run or idea shows there and nowhere else — with
// the note and status its bucket row would have carried.
func TestBoardDocketSectionLeadsAndOwnsItsRows(t *testing.T) {
	f := &docketFake{view: DocketView{Hash: "h1", Summary: "next: alpha/fix-it (ride)", Entries: []DocketEntryView{
		{Ref: "alpha/fix-it", State: "next"},
		{Ref: "alpha/my-idea", To: "design", Blocks: true, State: "held", Reason: "waits behind alpha/fix-it"},
	}}}
	now := time.Now()
	rows := []dash.Row{
		{Project: "alpha", Run: "fix-it", Bucket: dash.BucketActiveRuns, When: now, Detail: "ROW-DETAIL at build", Stage: "build"},
		{Project: "beta", Run: "other", Bucket: dash.BucketActiveRuns, When: now},
		{Project: "alpha", Run: "my-idea", Bucket: dash.BucketBacklog, When: now},
	}
	s, _ := docketServer(t, f, rows)
	for _, path := range []string{"/", "/?live=1"} {
		body := getBody(t, s, path)
		assertInOrder(t, path, body, `<section id="docket" data-live>`, "alpha/fix-it", "alpha/my-idea", `<section id="active"`, "beta/other", `<section id="backlog"`)
		sec := htmlSection(t, body, `<section id="docket" data-live>`, "</section>")
		for _, want := range []string{
			"next: alpha/fix-it (ride)",
			`data-ref="alpha/fix-it"`, `href="/run/alpha/fix-it"`, `class="docket-state next"`,
			`class="docket-state held"`, "waits behind alpha/fix-it", ">to:design<", ">blocks<",
			`name="hash" value="h1"`, `id="docket-move"`, `class="docket-add"`,
			"ROW-DETAIL at build", `<span class="row-meta">`, `<span class="run-stage">build</span>`,
		} {
			if !strings.Contains(sec, want) {
				t.Errorf("%s docket section missing %q:\n%s", path, want, sec)
			}
		}
		rest := body[strings.Index(body, `<section id="active"`):]
		if strings.Contains(rest, "alpha/fix-it") || strings.Contains(rest, "alpha/my-idea") {
			t.Errorf("%s shows a docketed row outside the Docket section:\n%s", path, rest)
		}
	}
	if !strings.Contains(getBody(t, s, "/"), `src="/static/docket.js"`) {
		t.Error("board does not load the drag script")
	}
}

// Without a docket backend the board is what it was.
func TestBoardWithoutDocketBackendHasNoSection(t *testing.T) {
	s := newTestServer(t, Options{Addr: "127.0.0.1:0", Root: t.TempDir(),
		GatherDash: func(string) ([]dash.Row, int, int, []int, error) { return nil, 0, 0, nil, nil }})
	if body := getBody(t, s, "/"); strings.Contains(body, `id="docket"`) || strings.Contains(body, "docket.js") {
		t.Fatalf("board rendered a docket without a backend:\n%s", body)
	}
	if rr := postForm(t, s, "/docket", "action=rm&ref=alpha/x&hash=h"); rr.Code != http.StatusInternalServerError {
		t.Fatalf("POST /docket without a backend = %d", rr.Code)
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
		{url.Values{"action": {"add"}, "ref": {" alpha/my-idea "}, "to": {"design"}, "blocks": {"1"}}, DocketOp{Action: "add", Ref: "alpha/my-idea", To: "design", Blocks: true}, "/"},
		{url.Values{"action": {"rm"}, "ref": {"beta/other"}}, DocketOp{Action: "rm", Ref: "beta/other"}, "/"},
		{url.Values{"action": {"up"}, "ref": {"beta/other"}}, DocketOp{Action: "up", Ref: "beta/other"}, "/"},
		{url.Values{"action": {"down"}, "ref": {"alpha/fix-it"}}, DocketOp{Action: "down", Ref: "alpha/fix-it"}, "/"},
		{url.Values{"action": {"move"}, "ref": {"beta/other"}, "before": {"alpha/fix-it"}}, DocketOp{Action: "move", Ref: "beta/other", Before: "alpha/fix-it"}, "/"},
		{url.Values{"action": {"set"}, "ref": {"alpha/fix-it"}, "to": {"build"}}, DocketOp{Action: "set", Ref: "alpha/fix-it", To: "build"}, "/"},
		{url.Values{"action": {"add"}, "ref": {"alpha/my-idea"}, "back": {"/run/alpha/my-idea"}}, DocketOp{Action: "add", Ref: "alpha/my-idea"}, "/run/alpha/my-idea"},
		{url.Values{"action": {"rm"}, "ref": {"alpha/my-idea"}, "back": {"https://evil.example/"}}, DocketOp{Action: "rm", Ref: "alpha/my-idea"}, "/"},
		{url.Values{"action": {"rm"}, "ref": {"alpha/my-idea"}, "back": {"/run/../../x/y"}}, DocketOp{Action: "rm", Ref: "alpha/my-idea"}, "/"},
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

	f.fail = errors.New("docket: alpha/ghost names no run or idea")
	rr = postDocket(t, s, url.Values{"hash": {"h2"}, "action": {"add"}, "ref": {"alpha/ghost"}})
	if loc := rr.Header().Get("Location"); rr.Code != http.StatusSeeOther || !strings.HasPrefix(loc, "/?docket=") {
		t.Fatalf("refused post: %d → %q", rr.Code, loc)
	}
	sec = htmlSection(t, getBody(t, s, strings.TrimSuffix(rr.Header().Get("Location"), "#docket")), `<section id="docket" data-live>`, "</section>")
	if !strings.Contains(sec, "alpha/ghost names no run or idea") || writes != 0 {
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

// The run and idea pages carry one Docket action: add when off the docket,
// remove when on it, both posting the file's current hash.
func TestRunPageDocketSlot(t *testing.T) {
	f := &docketFake{view: DocketView{Hash: "unused", Entries: []DocketEntryView{{Ref: "alpha/fix-it"}}}}
	s, root := docketServer(t, f, nil)
	doc, err := docket.Read(root)
	if err != nil {
		t.Fatal(err)
	}
	on := htmlSection(t, getBody(t, s, "/run/alpha/fix-it"), `id="actions"`, "</div>")
	for _, want := range []string{`data-slot="docket"`, `action="/docket"`, `value="rm"`, `value="` + doc.Hash + `"`, `value="/run/alpha/fix-it"`, ">Undocket<"} {
		if !strings.Contains(on, want) {
			t.Errorf("docketed run bar missing %q:\n%s", want, on)
		}
	}
	off := htmlSection(t, getBody(t, s, "/run/alpha/my-idea"), `id="actions"`, "</div>")
	for _, want := range []string{`data-slot="docket"`, `value="add"`, `value="alpha/my-idea"`, ">Docket<"} {
		if !strings.Contains(off, want) {
			t.Errorf("idea bar missing %q:\n%s", want, off)
		}
	}
}

// A run whose spawner was a `_cabinet` pulse that no longer exists, and a
// closed pulse run, both render their pages; the absent spawner is not a
// link.
func TestRunPagesWithRetiredLineageRender(t *testing.T) {
	s, root := docketServer(t, &docketFake{}, nil)
	md := &run.Metadata{ID: "child", Project: "alpha", Status: run.StatusClosed, Workflow: "sdlc", Created: "2026-10-01",
		SpawnedBy: "_cabinet/pulse-1", Documents: map[string]*run.Document{}}
	writeRunJSON(t, root, md)
	writeRunJSON(t, root, &run.Metadata{ID: "pulse-old", Project: "alpha", Status: run.StatusClosed, Workflow: "pulse", Created: "2026-10-01", Documents: map[string]*run.Document{}})
	body := getBody(t, s, "/run/alpha/child")
	if strings.Contains(body, `href="/run/_cabinet`) {
		t.Fatal("the run page links an absent _cabinet spawner")
	}
	getBody(t, s, "/run/alpha/pulse-old")
}
