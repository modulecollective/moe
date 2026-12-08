package serve

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/modulecollective/moe/internal/dash"
)

// TestDashEscapesNotes drives a note through the real template: Note is
// template.HTML, so noteHTML's escape is all that keeps note text from
// rendering as live markup.
func TestDashEscapesNotes(t *testing.T) {
	now := time.Now().UTC()
	gather := func() ([]dash.Row, int, int, error) {
		return []dash.Row{
			{Project: "moe", Run: "plain", Note: "pull: <b>rebalance</b> now", Detail: "pull: <b>rebalance</b> now",
				Bucket: dash.BucketActiveRuns, When: now.Add(-2 * time.Hour)},
		}, 1, 1, nil
	}
	s := newTestServer(t, Options{Addr: "127.0.0.1:0", Root: t.TempDir(), GatherDash: gather})

	rr := httptest.NewRecorder()
	s.Handler().ServeHTTP(rr, httptest.NewRequest("GET", "/", nil))
	if rr.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", rr.Code, rr.Body.String())
	}
	body := rr.Body.String()
	if !strings.Contains(body, `pull: &lt;b&gt;rebalance&lt;/b&gt; now`) {
		t.Errorf("dash body missing the escaped note\n%s", body)
	}
	if strings.Contains(body, "<b>rebalance</b>") {
		t.Errorf("note metachars leaked as live HTML\n%s", body)
	}
}

// TestRunPageRendersRowNote drives the fillRunRow path: the per-run
// fragment renders its dash-row note, and the {{if .RowNote}} guard
// still hides the span when the note is empty (empty template.HTML is
// falsey).
func TestRunPageRendersRowNote(t *testing.T) {
	root := t.TempDir()
	seedRun(t, root, "alpha", "fix-it", "sdlc")
	now := time.Now().UTC()

	s := newTestServer(t, Options{
		Addr: "127.0.0.1:0",
		Root: root,
		GatherRunRow: func(p, slug string) (dash.Row, bool, error) {
			return dash.Row{Project: p, Run: slug, Note: "sdlc:merged · reopen?",
				Bucket: dash.BucketCompletedRuns, When: now}, true, nil
		},
	})
	rr := httptest.NewRecorder()
	s.Handler().ServeHTTP(rr, httptest.NewRequest("GET", "/run/alpha/fix-it", nil))
	if rr.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", rr.Code, rr.Body.String())
	}
	if want := `sdlc:merged · reopen?`; !strings.Contains(rr.Body.String(), want) {
		t.Errorf("run page missing row note %q\n%s", want, rr.Body.String())
	}

	// Empty note → the {{if .RowNote}} span is hidden, the meta line
	// falls back to the status render.
	s2 := newTestServer(t, Options{
		Addr: "127.0.0.1:0",
		Root: root,
		GatherRunRow: func(p, slug string) (dash.Row, bool, error) {
			return dash.Row{Project: p, Run: slug, Note: "", Bucket: dash.BucketActiveRuns, When: now}, true, nil
		},
	})
	rr2 := httptest.NewRecorder()
	s2.Handler().ServeHTTP(rr2, httptest.NewRequest("GET", "/run/alpha/fix-it", nil))
	if rr2.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", rr2.Code, rr2.Body.String())
	}
	if strings.Contains(rr2.Body.String(), `<span class="note">`) {
		t.Errorf("empty row note must hide the note span\n%s", rr2.Body.String())
	}
}
