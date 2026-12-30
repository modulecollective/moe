package cli

import (
	"html"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/modulecollective/moe/internal/git/gittest"
	"github.com/modulecollective/moe/internal/run"
	"github.com/modulecollective/moe/internal/runopen"
)

// The brief's whole web life through the production serveOptions: New run,
// the run page, its Design canvas, Edit brief, and Save — with the real
// first-stage eligibility (firstStageCanvas) deciding where Edit brief
// shows.

func getPage(t *testing.T, h http.Handler, path string) (int, string) {
	t.Helper()
	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, httptest.NewRequest("GET", path, nil))
	return rr.Code, rr.Body.String()
}

func postPage(t *testing.T, h http.Handler, path string, form url.Values) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest("POST", path, strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, req)
	return rr
}

var editRevisionRE = regexp.MustCompile(`name="revision" value="([0-9a-f]+)"`)

func editRevision(t *testing.T, h http.Handler, ref string) string {
	t.Helper()
	code, body := getPage(t, h, "/run/"+ref+"/edit")
	m := editRevisionRE.FindStringSubmatch(body)
	if code != http.StatusOK || m == nil {
		t.Fatalf("edit form %s = %d:\n%s", ref, code, body)
	}
	return m[1]
}

func readDesign(t *testing.T, root, slug string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(root, run.ContentPath("tele", slug, "design")))
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// editBriefLink is the canvas page's Edit brief link for ref.
func editBriefLink(ref string) string {
	return `<div class="canvas-edit" id="canvas-edit" data-live><a class="btn small" href="/run/` + ref + `/edit"`
}

var editBriefTitleRE = regexp.MustCompile(`id="canvas-edit" data-live><a class="btn small" href="[^"]*" title="([^"]*)">Edit brief</a>`)

// editBriefTitle is the title attribute of body's Edit brief link.
func editBriefTitle(t *testing.T, body string) string {
	t.Helper()
	m := editBriefTitleRE.FindStringSubmatch(body)
	if m == nil {
		t.Fatalf("no titled Edit brief link:\n%s", body)
	}
	return m[1]
}

// assertNoWrite runs fn and fails if the journal moved or the tree changed.
func assertNoWrite(t *testing.T, root string, fn func()) {
	t.Helper()
	head := journalHead(t, root)
	fn()
	if journalHead(t, root) != head {
		t.Fatal("a GET committed")
	}
	if dirty := gittest.Output(t, root, "status", "--porcelain"); strings.TrimSpace(dirty) != "" {
		t.Fatalf("a GET left the tree dirty:\n%s", dirty)
	}
}

func TestServeBriefNewRunDesignEditSave(t *testing.T) {
	root := captureRoot(t)
	h := reopenServer(t, root)

	// New run refuses a blank or stub brief and a taken slug, keeping the
	// operator's text.
	for _, tc := range []struct{ id, body, keep string }{
		{"tele/new-one", "  \r\n", ""},
		{"tele/new-one", "# new-one\r\n", "# new-one"},
	} {
		rr := postPage(t, h, "/run/new", url.Values{"id": {tc.id}, "body": {tc.body}})
		if rr.Code != http.StatusUnprocessableEntity || !strings.Contains(rr.Body.String(), "brief: say what the run is for") || !strings.Contains(rr.Body.String(), tc.keep) {
			t.Fatalf("brief %q = %d:\n%s", tc.body, rr.Code, rr.Body.String())
		}
	}
	rr := postPage(t, h, "/run/new", url.Values{"id": {"tele/new-one"}, "body": {"# New one\r\n\r\nDo the thing.\r\n"}})
	if rr.Code != http.StatusSeeOther || rr.Header().Get("Location") != "/run/tele/new-one" {
		t.Fatalf("new run = %d %q %s", rr.Code, rr.Header().Get("Location"), rr.Body.String())
	}
	if got := readDesign(t, root, "new-one"); got != "# New one\n\nDo the thing.\n" {
		t.Fatalf("saved brief = %q", got)
	}
	if rr := postPage(t, h, "/run/new", url.Values{"id": {"tele/new-one"}, "body": {"# Again\n"}}); rr.Code != http.StatusUnprocessableEntity || !strings.Contains(rr.Body.String(), "# Again") {
		t.Fatalf("taken slug = %d", rr.Code)
	}

	// The run page links Design and carries no Edit; the canvas page has
	// Edit brief beside its heading, on the page and in its live render.
	assertNoWrite(t, root, func() {
		_, page := getPage(t, h, "/run/tele/new-one")
		header, _, _ := strings.Cut(page, "</header>")
		if !strings.Contains(page, `href="/run/tele/new-one/canvas/design"`) || strings.Contains(header, `/edit"`) {
			t.Fatalf("run page:\n%s", page)
		}
		_, canvas := getPage(t, h, "/run/tele/new-one/canvas/design")
		if !strings.Contains(canvas, editBriefLink("tele/new-one")) || !strings.Contains(canvas, ">Edit brief</a>") {
			t.Fatalf("design canvas lacks Edit brief:\n%s", canvas)
		}
		if h1, edit := strings.Index(canvas, "<h1>Design</h1>"), strings.Index(canvas, `id="canvas-edit"`); h1 < 0 || edit < h1 {
			t.Fatal("Edit brief is not beside the Design heading")
		}
		if _, live := getPage(t, h, "/run/tele/new-one/canvas/design?live=1"); !strings.Contains(live, editBriefLink("tele/new-one")) {
			t.Fatalf("live canvas lacks Edit brief:\n%s", live)
		}
	})

	// Save, then a stale save of the old revision is refused.
	revision := editRevision(t, h, "tele/new-one")
	if rr := postPage(t, h, "/run/tele/new-one/edit", url.Values{"body": {"# New one\r\n\r\nDo the narrower thing.\r\n"}, "revision": {revision}}); rr.Code != http.StatusSeeOther || rr.Header().Get("Location") != "/run/tele/new-one" {
		t.Fatalf("save = %d %q %s", rr.Code, rr.Header().Get("Location"), rr.Body.String())
	}
	if got := readDesign(t, root, "new-one"); got != "# New one\n\nDo the narrower thing.\n" {
		t.Fatalf("saved = %q", got)
	}
	head := journalHead(t, root)
	if rr := postPage(t, h, "/run/tele/new-one/edit", url.Values{"body": {"# Overwrite\n"}, "revision": {revision}}); rr.Code != http.StatusConflict || !strings.Contains(rr.Body.String(), "# Overwrite") {
		t.Fatalf("stale save = %d %s", rr.Code, rr.Body.String())
	}
	// An unchanged save is a no-op that still returns to the run.
	fresh := editRevision(t, h, "tele/new-one")
	if rr := postPage(t, h, "/run/tele/new-one/edit", url.Values{"body": {"# New one\n\nDo the narrower thing.\n"}, "revision": {fresh}}); rr.Code != http.StatusSeeOther {
		t.Fatalf("no-op save = %d", rr.Code)
	}
	if journalHead(t, root) != head || readDesign(t, root, "new-one") != "# New one\n\nDo the narrower thing.\n" {
		t.Fatal("a stale or unchanged save committed")
	}

	// Other stages have no Edit brief.
	if _, build := getPage(t, h, "/run/tele/new-one/canvas/build"); strings.Contains(build, "Edit brief") {
		t.Fatal("build canvas offers Edit brief")
	}

	// A blocked design turn keeps the brief editable, and the link's
	// tooltip says so on the page and in its live render: it names the
	// design-is-next rule rather than calling the run unstarted.
	commitDesignTurnFor(t, root, "new-one", "# New one\n\n## Gate\n\n```json\n{\"status\":\"blocked\"}\n```\n\nNeeds a decision.\n")
	for _, path := range []string{"/run/tele/new-one/canvas/design", "/run/tele/new-one/canvas/design?live=1"} {
		_, canvas := getPage(t, h, path)
		if !strings.Contains(canvas, editBriefLink("tele/new-one")) {
			t.Fatalf("a blocked design lost Edit brief at %s", path)
		}
		title := editBriefTitle(t, canvas)
		for _, want := range []string{"in progress", "design is still next", "no session holds the run"} {
			if !strings.Contains(title, want) {
				t.Errorf("%s Edit brief title %q lacks %q", path, title, want)
			}
		}
		if strings.Contains(title, "started") {
			t.Errorf("%s Edit brief title %q still ties editing to a start", path, title)
		}
	}
	if code, _ := getPage(t, h, "/run/tele/new-one/edit"); code != http.StatusOK {
		t.Fatalf("edit form after a blocked design = %d", code)
	}
	// A ready turn alone leaves design next until the run advances, so the
	// brief stays editable: the cutoff is advancement, not the gate.
	commitDesignTurnFor(t, root, "new-one", "# New one\n\n## Gate\n\n```json\n{\"status\":\"ready\"}\n```\n")
	if _, canvas := getPage(t, h, "/run/tele/new-one/canvas/design"); !strings.Contains(canvas, editBriefLink("tele/new-one")) {
		t.Fatal("a ready but unadvanced design lost Edit brief")
	}
	if code, _ := getPage(t, h, "/run/tele/new-one/edit"); code != http.StatusOK {
		t.Fatalf("edit form after a ready, unadvanced design = %d", code)
	}
	// Advanced past design: no Edit brief, and the form refuses.
	if err := runopen.MarkAdvanced(root, "tele", "new-one", "design"); err != nil {
		t.Fatal(err)
	}
	if _, canvas := getPage(t, h, "/run/tele/new-one/canvas/design"); strings.Contains(canvas, "Edit brief") || !strings.Contains(canvas, `id="canvas-edit"`) {
		t.Fatal("an advanced design should keep the empty region and drop Edit brief")
	}
	if code, _ := getPage(t, h, "/run/tele/new-one/edit"); code != http.StatusConflict {
		t.Fatalf("edit form past design = %d", code)
	}
}

// The parser consumes one LF after the opening tag. The response must
// contain that padding in addition to the complete escaped body.
var captureTextareaRE = regexp.MustCompile(`(?s)<textarea name="body"[^>]*>(.*?)</textarea>`)

func assertCaptureTextarea(t *testing.T, page, body string) {
	t.Helper()
	m := captureTextareaRE.FindStringSubmatch(page)
	if m == nil {
		t.Fatalf("missing capture textarea:\n%s", page)
	}
	if want := "\n" + html.EscapeString(body); m[1] != want {
		t.Fatalf("textarea content = %q, want %q", m[1], want)
	}
}

func TestServeCaptureTextareaPreservesLeadingBlankLines(t *testing.T) {
	root := captureRoot(t)
	h := reopenServer(t, root)
	const body = "\n\n# Capture\n\nKeep & and </textarea>.\n"
	wireBody := strings.ReplaceAll(body, "\n", "\r\n")

	for _, tc := range []struct{ kind, doc string }{{"run", "design"}, {"intent", "intent"}} {
		t.Run(tc.kind, func(t *testing.T) {
			newPath := "/" + tc.kind + "/new"
			slug := "capture-" + tc.kind
			runPath := "/run/tele/" + slug
			editPath := runPath + "/edit"
			form := url.Values{"id": {"unknown/" + slug}, "body": {wireBody}}

			rr := postPage(t, h, newPath, form)
			if rr.Code != http.StatusUnprocessableEntity {
				t.Fatalf("rejected create = %d, want 422", rr.Code)
			}
			assertCaptureTextarea(t, rr.Body.String(), body)

			form.Set("id", "tele/"+slug)
			rr = postPage(t, h, newPath, form)
			if rr.Code != http.StatusSeeOther || rr.Header().Get("Location") != runPath {
				t.Fatalf("corrected create = %d %q", rr.Code, rr.Header().Get("Location"))
			}

			code, page := getPage(t, h, editPath)
			if code != http.StatusOK {
				t.Fatalf("edit form = %d, want 200", code)
			}
			assertCaptureTextarea(t, page, body)
			revision := editRevisionRE.FindStringSubmatch(page)
			if revision == nil {
				t.Fatal("missing edit revision")
			}

			draft := body + "Another edit.\n"
			rr = postPage(t, h, editPath, url.Values{
				"body":     {strings.ReplaceAll(draft, "\n", "\r\n")},
				"revision": {revision[1]},
			})
			if rr.Code != http.StatusSeeOther {
				t.Fatalf("intervening save = %d, want 303", rr.Code)
			}
			head := journalHead(t, root)
			rr = postPage(t, h, editPath, url.Values{"body": {wireBody}, "revision": {revision[1]}})
			if rr.Code != http.StatusConflict {
				t.Fatalf("stale save = %d, want 409", rr.Code)
			}
			assertCaptureTextarea(t, rr.Body.String(), body)
			if got := editRevisionRE.FindStringSubmatch(rr.Body.String()); got == nil || got[1] != revision[1] {
				t.Fatal("stale edit form lost its revision")
			}

			got, err := os.ReadFile(filepath.Join(root, run.ContentPath("tele", slug, tc.doc)))
			if err != nil {
				t.Fatal(err)
			}
			if string(got) != draft || journalHead(t, root) != head {
				t.Fatalf("stale save changed the journal or saved canvas, got %q", got)
			}
		})
	}
}

// A run opened before every run had a brief has no Design canvas: its run
// page shows one Design card to the empty canvas page, where Edit brief
// writes the first brief. The GETs write nothing; a reserved or closed
// run offers neither.
func TestServeBriefLegacyRunWithoutDesign(t *testing.T) {
	root := captureRoot(t)
	if _, err := runopen.Open(root, "tele", run.Options{ID: "legacy", Workflow: sdlcWorkflow}); err != nil {
		t.Fatal(err)
	}
	h := reopenServer(t, root)
	assertNoWrite(t, root, func() {
		_, page := getPage(t, h, "/run/tele/legacy")
		if strings.Count(page, `class="stage" href="/run/tele/legacy/canvas/`) != 1 || !strings.Contains(page, `class="stage" href="/run/tele/legacy/canvas/design"`) ||
			!strings.Contains(page, "No brief yet.") {
			t.Fatalf("legacy run page should show one Design card:\n%s", page)
		}
		_, canvas := getPage(t, h, "/run/tele/legacy/canvas/design")
		if !strings.Contains(canvas, "No canvas yet") || !strings.Contains(canvas, editBriefLink("tele/legacy")) {
			t.Fatalf("empty design canvas lacks Edit brief:\n%s", canvas)
		}
	})
	revision := editRevision(t, h, "tele/legacy")
	if rr := postPage(t, h, "/run/tele/legacy/edit", url.Values{"body": {"# Legacy\n\nFinally a brief.\n"}, "revision": {revision}}); rr.Code != http.StatusSeeOther {
		t.Fatalf("first brief = %d %s", rr.Code, rr.Body.String())
	}
	if got := readDesign(t, root, "legacy"); got != "# Legacy\n\nFinally a brief.\n" {
		t.Fatalf("first brief = %q", got)
	}
	_, page := getPage(t, h, "/run/tele/legacy")
	if strings.Contains(page, "No brief yet.") || strings.Count(page, `class="stage" href="/run/tele/legacy/canvas/design"`) != 1 {
		t.Fatalf("a real Design card must replace the stand-in, once:\n%s", page)
	}

	// Reserved by a session, or closed: no stand-in card, no Edit brief.
	if _, err := runopen.Open(root, "tele", run.Options{ID: "held", Workflow: sdlcWorkflow}); err != nil {
		t.Fatal(err)
	}
	gittest.Run(t, root, "branch", "session/tele/held/design")
	if _, err := runopen.Open(root, "tele", run.Options{ID: "shut", Workflow: sdlcWorkflow}); err != nil {
		t.Fatal(err)
	}
	setRunStatus(t, root, "tele", "shut", run.StatusClosed)
	for _, slug := range []string{"held", "shut"} {
		_, page := getPage(t, h, "/run/tele/"+slug)
		_, canvas := getPage(t, h, "/run/tele/"+slug+"/canvas/design")
		if strings.Contains(page, "No brief yet.") || strings.Contains(canvas, "Edit brief") {
			t.Fatalf("%s offers the brief edit:\n%s\n%s", slug, page, canvas)
		}
	}
}

// commitDesignTurnFor lands a design work turn with body as its canvas.
func commitDesignTurnFor(t *testing.T, root, slug, body string) {
	t.Helper()
	gittest.WriteAndCommit(t, root, run.ContentPath("tele", slug, "design"), body,
		"Update design for tele/"+slug+"\n\nMoE-Run: "+slug+"\nMoE-Project: tele\nMoE-Workflow: sdlc\nMoE-Document: design\nMoE-Kind: turn")
}
