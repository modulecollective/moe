package serve

import (
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/modulecollective/moe/internal/dash"
	"github.com/modulecollective/moe/internal/git/gittest"
	"github.com/modulecollective/moe/internal/run"
)

// Every page where one Markdown file is the page gives its headings
// GitHub's anchors and points its in-page links at them.
func TestHeadingIDsOnEachMarkdownPage(t *testing.T) {
	const doc = "# Doc\n\nSee [the decision](#Decision).\n\n## Decision\n\nText.\n"
	cases := []struct {
		name string
		page string
		dir  string // root-relative directory the Markdown file sits in
		file string // the Markdown file's name in dir
	}{
		{"canvas file form", "/run/alpha/fix-it/canvas/design", run.DocDir("alpha", "fix-it", "design"), "content.md"},
		{"canvas directory form", "/run/alpha/fix-it/canvas/build/code.md", run.ContentDir("alpha", "fix-it", "build"), "code.md"},
		{"knowledge index", "/projects/alpha/knowledge", "projects/alpha/knowledge", "index.md"},
		{"knowledge topic", "/projects/alpha/knowledge/tides", "projects/alpha/knowledge/topics", "tides.md"},
		{"twin doc", "/projects/alpha/twin/patterns", "projects/alpha/digital-twin", "patterns.md"},
		{"lore entry", "/lore/anemone", "lore", "anemone.md"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			seedRun(t, root, "alpha", "fix-it", "sdlc")
			gittest.WriteFile(t, filepath.Join(root, filepath.Join(tc.dir, tc.file)), doc)
			s := checkoutServer(t, root)
			rr := get(t, s, tc.page)
			if rr.Code != http.StatusOK {
				t.Fatalf("page status=%d body=%s", rr.Code, rr.Body.String())
			}
			mustContain(t, rr, `id="user-content-decision"`, `href="#user-content-decision"`, `id="user-content-doc"`)
			if n := strings.Count(rr.Body.String(), `id="user-content-decision"`); n != 1 {
				t.Errorf("id written %d times, want 1", n)
			}
		})
	}
}

// Where many renders share a page — a chat message, an intent's status.md
// under its canvas — headings get no ids, so none can repeat.
func TestHeadingIDsOffWhereRendersSharePage(t *testing.T) {
	if got := chatHTML("## Decision\n\n[d](#decision)", ""); strings.Contains(got, `id="user-content-`) || !strings.Contains(got, `href="#decision"`) {
		t.Errorf("chat message got heading anchors: %q", got)
	}

	root := t.TempDir()
	seedRun(t, root, "alpha", "ship-faster", dash.IntentWorkflow)
	gittest.WriteFile(t, filepath.Join(root, run.ContentPath("alpha", "ship-faster", dash.IntentDocID)), "# Ship faster\n\n## Decision\n")
	if err := os.WriteFile(filepath.Join(root, run.StatusPath("alpha", "ship-faster")), []byte("## Decision\n\n- Landed.\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	s := newTestServer(t, Options{
		Addr:           "127.0.0.1:0",
		Root:           root,
		CanvasCheckout: func(_, _, _ string) (string, error) { return root, nil },
		RunStages:      func(_, _ string) ([]string, error) { return []string{dash.IntentDocID}, nil },
	})
	out := get(t, s, "/run/alpha/ship-faster/canvas/intent").Body.String()
	if n := strings.Count(out, `id="user-content-decision"`); n != 1 {
		t.Errorf("want the canvas's heading anchored and the status's not, got %d ids\n%s", n, out)
	}
	status := out[strings.Index(out, "status.md"):]
	if !strings.Contains(status, "<h2>Decision</h2>") {
		t.Errorf("status heading not rendered plain:\n%s", status)
	}
}
