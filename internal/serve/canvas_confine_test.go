package serve

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/modulecollective/moe/internal/dash"
	"github.com/modulecollective/moe/internal/run"
)

const outsideMarker = "OUTSIDE-THE-CHECKOUT"

// getWithin serves one GET and fails the test if it has not answered
// within the guard: a FIFO read without O_NONBLOCK never returns.
func getWithin(t *testing.T, s *Server, path string) *httptest.ResponseRecorder {
	t.Helper()
	done := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		rr := httptest.NewRecorder()
		s.Handler().ServeHTTP(rr, httptest.NewRequest("GET", path, nil))
		done <- rr
	}()
	select {
	case rr := <-done:
		return rr
	case <-time.After(2 * time.Second):
		t.Fatalf("GET %s blocked past the guard", path)
		return nil
	}
}

// plant replaces name with a symlink to an outside file carrying the
// marker, or with a FIFO.
func plant(t *testing.T, name, kind string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(name), 0o755); err != nil {
		t.Fatal(err)
	}
	switch kind {
	case "symlink":
		outside := filepath.Join(t.TempDir(), "outside.md")
		if err := os.WriteFile(outside, []byte("# "+outsideMarker+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(outside, name); err != nil {
			t.Fatal(err)
		}
	case "fifo":
		if err := syscall.Mkfifo(name, 0o644); err != nil {
			t.Fatal(err)
		}
	default:
		t.Fatalf("unknown plant %q", kind)
	}
}

func writeCanvasFile(t *testing.T, name, body string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(name), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(name, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
}

func checkoutServer(t *testing.T, root string) *Server {
	return newTestServer(t, Options{
		Addr: "127.0.0.1:0",
		Root: root,
		CanvasCheckout: func(_, _, _ string) (string, error) {
			return root, nil
		},
		CanvasFiles: func(_, _, stage string) []string {
			if stage == "build" {
				return []string{"code.md", "test.md"}
			}
			return nil
		},
		RunStages: func(_, slug string) ([]string, error) {
			if slug == "ship-faster" {
				return []string{dash.IntentDocID}, nil
			}
			return []string{"design", "build"}, nil
		},
	})
}

// TestCanvasRouteRefusesLinksAndSpecialFiles: a symlink or FIFO at any
// file the canvas route reads answers 500 promptly, and nothing outside
// the checkout reaches the page.
func TestCanvasRouteRefusesLinksAndSpecialFiles(t *testing.T) {
	cases := []struct {
		name  string
		route string
		setup func(t *testing.T, root, kind string)
	}{
		{"file form content.md", "/run/alpha/fix-it/canvas/design", func(t *testing.T, root, kind string) {
			seedRun(t, root, "alpha", "fix-it", "sdlc")
			plant(t, filepath.Join(root, run.ContentPath("alpha", "fix-it", "design")), kind)
		}},
		{"directory form content/code.md", "/run/alpha/fix-it/canvas/build/code.md", func(t *testing.T, root, kind string) {
			seedRun(t, root, "alpha", "fix-it", "sdlc")
			writeCanvasFile(t, filepath.Join(root, run.ContentFilePath("alpha", "fix-it", "build", "test.md")), "# Test\n")
			plant(t, filepath.Join(root, run.ContentFilePath("alpha", "fix-it", "build", "code.md")), kind)
		}},
		{"intent status.md", "/run/alpha/ship-faster/canvas/intent", func(t *testing.T, root, kind string) {
			seedRun(t, root, "alpha", "ship-faster", dash.IntentWorkflow)
			writeCanvasFile(t, filepath.Join(root, run.ContentPath("alpha", "ship-faster", dash.IntentDocID)), "# Ship faster\n")
			plant(t, filepath.Join(root, run.StatusPath("alpha", "ship-faster")), kind)
		}},
	}
	for _, tc := range cases {
		for _, kind := range []string{"symlink", "fifo"} {
			t.Run(tc.name+"/"+kind, func(t *testing.T) {
				root := t.TempDir()
				tc.setup(t, root, kind)
				rr := getWithin(t, checkoutServer(t, root), tc.route)
				if rr.Code != http.StatusInternalServerError {
					t.Fatalf("want 500, got %d body=%s", rr.Code, rr.Body.String())
				}
				if strings.Contains(rr.Body.String(), outsideMarker) {
					t.Fatalf("outside file reached the page:\n%s", rr.Body.String())
				}
			})
		}
	}
}

// TestCanvasRouteRefusesSymlinkedDocumentDir: the boundary is the
// checkout, not the document directory, so a linked documents/<stage>
// holding a well-formed canvas is refused too.
func TestCanvasRouteRefusesSymlinkedDocumentDir(t *testing.T) {
	root := t.TempDir()
	seedRun(t, root, "alpha", "fix-it", "sdlc")
	outside := t.TempDir()
	writeCanvasFile(t, filepath.Join(outside, "content.md"), "# "+outsideMarker+"\n")
	docDir := filepath.Join(root, run.DocDir("alpha", "fix-it", "design"))
	if err := os.MkdirAll(filepath.Dir(docDir), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, docDir); err != nil {
		t.Fatal(err)
	}
	rr := getWithin(t, checkoutServer(t, root), "/run/alpha/fix-it/canvas/design")
	if rr.Code != http.StatusInternalServerError {
		t.Fatalf("want 500, got %d body=%s", rr.Code, rr.Body.String())
	}
	if strings.Contains(rr.Body.String(), outsideMarker) {
		t.Fatalf("outside file reached the page:\n%s", rr.Body.String())
	}
}

// TestRunPageSkipsLinkedCanvasBody: the run page keeps the stage row
// for a refused canvas but renders none of the outside file.
func TestRunPageSkipsLinkedCanvasBody(t *testing.T) {
	root := t.TempDir()
	seedRun(t, root, "alpha", "fix-it", "sdlc")
	plant(t, filepath.Join(root, run.ContentPath("alpha", "fix-it", "design")), "symlink")
	rr := getWithin(t, checkoutServer(t, root), "/run/alpha/fix-it")
	if rr.Code != http.StatusOK {
		t.Fatalf("want 200, got %d body=%s", rr.Code, rr.Body.String())
	}
	body := rr.Body.String()
	if strings.Contains(body, outsideMarker) {
		t.Fatalf("outside file reached the run page:\n%s", body)
	}
	if !strings.Contains(body, `href="/run/alpha/fix-it/canvas/design"`) {
		t.Fatalf("run page dropped the stage link:\n%s", body)
	}
}

// TestCaptureEditFormRefusesLinksAndSpecialFiles: the edit form reads
// the bureaucracy root's capture canvas under the same refusal.
func TestCaptureEditFormRefusesLinksAndSpecialFiles(t *testing.T) {
	for _, kind := range []string{"symlink", "fifo"} {
		t.Run(kind, func(t *testing.T) {
			root := t.TempDir()
			seedRun(t, root, "alpha", "my-goal", dash.IntentWorkflow)
			plant(t, filepath.Join(root, run.ContentPath("alpha", "my-goal", dash.IntentDocID)), kind)
			s := newTestServer(t, Options{Addr: "127.0.0.1:0", Root: root})
			rr := getWithin(t, s, "/run/alpha/my-goal/edit")
			if rr.Code != http.StatusInternalServerError {
				t.Fatalf("want 500, got %d body=%s", rr.Code, rr.Body.String())
			}
			if strings.Contains(rr.Body.String(), outsideMarker) {
				t.Fatalf("outside file reached the form:\n%s", rr.Body.String())
			}
		})
	}
}

// TestCanvasRouteModTimeIsNewestFile: the page's age is the newest
// canvas file's — across directory-form files, and between an intent's
// canvas and its status.md.
func TestCanvasRouteModTimeIsNewestFile(t *testing.T) {
	now := time.Now()
	age := func(t *testing.T, name string, d time.Duration) {
		t.Helper()
		if err := os.Chtimes(name, now.Add(-d), now.Add(-d)); err != nil {
			t.Fatal(err)
		}
	}
	root := t.TempDir()
	seedRun(t, root, "alpha", "fix-it", "sdlc")
	code := filepath.Join(root, run.ContentFilePath("alpha", "fix-it", "build", "code.md"))
	test := filepath.Join(root, run.ContentFilePath("alpha", "fix-it", "build", "test.md"))
	writeCanvasFile(t, code, "# Code\n")
	writeCanvasFile(t, test, "# Test\n")
	age(t, code, 48*time.Hour)
	age(t, test, 3*time.Hour)

	seedRun(t, root, "alpha", "ship-faster", dash.IntentWorkflow)
	intent := filepath.Join(root, run.ContentPath("alpha", "ship-faster", dash.IntentDocID))
	status := filepath.Join(root, run.StatusPath("alpha", "ship-faster"))
	writeCanvasFile(t, intent, "# Ship faster\n")
	writeCanvasFile(t, status, "2026-12-01, pulse\n")
	age(t, intent, 48*time.Hour)
	age(t, status, 5*time.Hour)

	// Each file of a directory-form stage is its own view with its own
	// age; an intent's one view is its canvas and status.md together.
	s := checkoutServer(t, root)
	for route, age := range map[string]string{
		"/run/alpha/fix-it/canvas/build/code.md": ">" + now.Add(-48*time.Hour).Format("Mon") + "</time>",
		"/run/alpha/fix-it/canvas/build/test.md": ">3h</time>",
		"/run/alpha/ship-faster/canvas/intent":   ">5h</time>",
	} {
		body := getOK(t, s, route)
		if !strings.Contains(body, `Modified <time title="`) || !strings.Contains(body, age) {
			t.Errorf("%s: want age %q\n%s", route, age, body)
		}
	}
	if body := getOK(t, s, "/run/alpha/ship-faster/canvas/intent"); strings.Contains(body, ">"+now.Add(-48*time.Hour).Format("Mon")+"</time>") {
		t.Errorf("intent shows the older file's age\n%s", body)
	}
}
