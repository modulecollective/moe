package serve

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/modulecollective/moe/internal/md"
	"github.com/modulecollective/moe/internal/project"
	"github.com/modulecollective/moe/internal/run"
)

// TestCanvasRouteRendersBody: the happy path — a baked canvas file
// on disk renders as HTML (markdown → headings/paragraphs) with an
// mtime line.
func TestCanvasRouteRendersBody(t *testing.T) {
	root := t.TempDir()
	seedRun(t, root, "alpha", "fix-it", "sdlc")
	body := "# Design body\n\nfirst paragraph.\n"
	writeCanvas(t, root, "alpha", "fix-it", "design", body)

	s := newTestServer(t, Options{
		Addr: "127.0.0.1:0",
		Root: root,
		CanvasCheckout: func(_, _, _ string) (string, error) {
			return root, nil
		},
	})

	rr := httptest.NewRecorder()
	s.Handler().ServeHTTP(rr, httptest.NewRequest("GET", "/run/alpha/fix-it/canvas/design", nil))

	if rr.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", rr.Code, rr.Body.String())
	}
	raw := rr.Body.String()
	for _, want := range []string{`<h1 data-lines="1-1" id="user-content-design-body">Design body</h1>`, `<p data-lines="3-3">first paragraph.</p>`} {
		if !strings.Contains(raw, want) {
			t.Errorf("body missing anchor %q\n%s", want, raw)
		}
	}
	out := stripLineAnchors(raw)
	for _, want := range []string{
		`<article class="prose canvas-body"`,
		"<h1>Design body</h1>",
		"<p>first paragraph.</p>",
		`href="/run/alpha/fix-it"`,
		"alpha/fix-it",
		"design",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("body missing %q\n%s", want, out)
		}
	}
}

func TestCanvasTableOnCanvasPage(t *testing.T) {
	root := t.TempDir()
	seedRun(t, root, "alpha", "fix-it", "sdlc")
	seedRun(t, root, "alpha", "target-run", "sdlc")
	setProjectRemote(t, root, "alpha", "https://github.com/owner/repo.git")
	writeCanvas(t, root, "alpha", "fix-it", "design",
		"| Reference | Detail |\n| --- | ---: |\n| `target-run` | abc1234 |\n")
	s := newTestServer(t, Options{
		Addr: "127.0.0.1:0",
		Root: root,
		CanvasCheckout: func(_, _, _ string) (string, error) {
			return root, nil
		},
		RunStages: func(_, _ string) ([]string, error) {
			return []string{"design"}, nil
		},
	})
	for _, route := range []string{"/run/alpha/fix-it/canvas/design"} {
		t.Run(route, func(t *testing.T) {
			rr := get(t, s, route)
			if rr.Code != http.StatusOK {
				t.Fatalf("status=%d body=%s", rr.Code, rr.Body.String())
			}
			body := stripLineAnchors(rr.Body.String())
			for _, want := range []string{
				`class="prose`,
				`<div class="table-scroll"><table>`,
				`<thead><tr><th scope="col" class="align-left">Reference</th><th scope="col" class="align-right">Detail</th></tr></thead>`,
				"<tbody>\n<tr><td class=\"align-left\"><code><a href=\"/run/alpha/target-run\">target-run</a></code></td>",
				`<td class="align-right"><a href="https://github.com/owner/repo/commit/abc1234"` + md.ExternalAttrs + `>abc1234</a></td></tr>`,
				"</tbody>\n</table></div>",
			} {
				if !strings.Contains(body, want) {
					t.Errorf("body missing %q\n%s", want, body)
				}
			}
			if strings.Contains(body, "| --- |") {
				t.Errorf("table delimiter leaked into page:\n%s", body)
			}
		})
	}
}

// Pin the document rules on the served stylesheet. This verifies delivery
// and selector scope; browser layout still needs a separate check.
func TestDocumentTableStylesServed(t *testing.T) {
	s := newTestServer(t, Options{Addr: "127.0.0.1:0", Root: t.TempDir()})
	css := getOK(t, s, "/static/style.css")
	for _, tc := range []struct {
		selector string
		want     []string
	}{
		// Documents read in one prose class: a sans family for the text,
		// the monospace one for code inside it.
		{".prose { ", []string{"var(--sans)"}},
		{".prose code { ", []string{"font-family: var(--mono);"}},
		{".prose pre { ", []string{"font-family: var(--mono);", "overflow-x: auto;"}},
		{".prose .table-scroll { ", []string{"overflow-x: auto;"}},
		{".prose table { ", []string{"border-collapse: collapse;"}},
		{".prose th, .prose td { ", []string{"border: 1px solid var(--hairline);", "vertical-align: top;"}},
		{".prose th { ", []string{"font-weight: 600;"}},
		{".prose .align-left { ", []string{"text-align: left;"}},
		{".prose .align-center { ", []string{"text-align: center;"}},
		{".prose .align-right { ", []string{"text-align: right;"}},
	} {
		start := strings.Index(css, tc.selector)
		if start < 0 {
			t.Fatalf("stylesheet missing %s", tc.selector)
		}
		start += len(tc.selector)
		end := strings.Index(css[start:], "}")
		if end < 0 {
			t.Fatalf("unterminated rule %s", tc.selector)
		}
		rule := css[start : start+end]
		if tc.selector == ".prose { " && strings.Contains(rule, "mono") {
			t.Errorf(".prose sets a monospace family: %q", rule)
		}
		for _, want := range tc.want {
			if !strings.Contains(rule, want) {
				t.Errorf("%s missing %q: %q", tc.selector, want, rule)
			}
		}
	}
}

func TestCanvasRouteLinksCommitAndRunReferences(t *testing.T) {
	cases := []struct {
		name       string
		remote     string
		corrupt    bool
		commitHref string
	}{
		{"github https", "https://github.com/owner/repo.git", false, "https://github.com/owner/repo/commit/abc1234"},
		{"github ssh", "git@github.com:owner/repo.git", false, "https://github.com/owner/repo/commit/abc1234"},
		{"unsupported remote", "https://gitlab.com/owner/repo.git", false, ""},
		{"malformed github remote", "https://github.com/owner/repo/extra", false, ""},
		{"unreadable project metadata", "", true, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			seedRun(t, root, "alpha", "fix-it", "sdlc")
			seedRun(t, root, "alpha", "target-run", "sdlc")
			seedRun(t, root, "beta", "foreign-run", "sdlc")
			if tc.corrupt {
				path := filepath.Join(root, "projects", "alpha", "project.json")
				if err := os.WriteFile(path, []byte("not json\n"), 0o644); err != nil {
					t.Fatal(err)
				}
			} else {
				setProjectRemote(t, root, "alpha", tc.remote)
			}
			body := "# abc1234\n\nalpha/target-run beta/foreign-run missing/no-run `target-run`\n"
			writeCanvas(t, root, "alpha", "fix-it", "design", body)
			s := newTestServer(t, Options{
				Addr: "127.0.0.1:0",
				Root: root,
				CanvasCheckout: func(_, _, _ string) (string, error) {
					return root, nil
				},
			})

			rr := httptest.NewRecorder()
			s.Handler().ServeHTTP(rr, httptest.NewRequest("GET", "/run/alpha/fix-it/canvas/design", nil))
			if rr.Code != http.StatusOK {
				t.Fatalf("status=%d body=%s", rr.Code, rr.Body.String())
			}
			out := rr.Body.String()
			for _, want := range []string{
				`href="/run/alpha/target-run"`,
				`href="/run/beta/foreign-run"`,
				`<code><a href="/run/alpha/target-run">target-run</a></code>`,
			} {
				if !strings.Contains(out, want) {
					t.Errorf("body missing %q\n%s", want, out)
				}
			}
			if strings.Contains(out, `href="/run/missing/no-run"`) {
				t.Errorf("missing run should remain inert:\n%s", out)
			}
			if tc.commitHref == "" {
				if strings.Contains(out, `href="https://github.com/`) {
					t.Errorf("unsupported project remote produced a commit link:\n%s", out)
				}
			} else if !strings.Contains(out, `href="`+tc.commitHref+`"`) {
				t.Errorf("body missing commit href %q\n%s", tc.commitHref, out)
			}
		})
	}
}

// TestCanvasRouteMissingFileEmptyState: a resolver that points at a
// non-existent file (stale bookmark to a stage that hasn't been
// written yet) renders 200 with an empty-state message — not 404 —
// so the operator sees where the file *would* live.
func TestCanvasRouteMissingFileEmptyState(t *testing.T) {
	root := t.TempDir()
	seedRun(t, root, "alpha", "fix-it", "sdlc")
	ghost := filepath.Join(root, "projects", "alpha", "runs", "fix-it",
		"documents", "design", "content.md")

	s := newTestServer(t, Options{
		Addr: "127.0.0.1:0",
		Root: root,
		CanvasCheckout: func(_, _, _ string) (string, error) {
			return root, nil
		},
	})

	rr := httptest.NewRecorder()
	s.Handler().ServeHTTP(rr, httptest.NewRequest("GET", "/run/alpha/fix-it/canvas/design", nil))

	if rr.Code != http.StatusOK {
		t.Fatalf("want 200, got %d body=%s", rr.Code, rr.Body.String())
	}
	out := rr.Body.String()
	if !strings.Contains(out, "No canvas yet at <code>"+ghost+"</code>") {
		t.Errorf("body should announce empty state at %s, got:\n%s", ghost, out)
	}
	if strings.Contains(out, `<pre class="canvas-body">`) {
		t.Errorf("body should not render an empty <pre>, got:\n%s", out)
	}
}

// TestCanvasRouteBogusStage404: when CanvasCheckout refuses (unknown
// project / run / stage / workflow-mismatch), the handler maps that
// to 404 with the resolver's message in the body.
func TestCanvasRouteBogusStage404(t *testing.T) {
	s := newTestServer(t, Options{
		Addr: "127.0.0.1:0",
		Root: t.TempDir(),
		CanvasCheckout: func(_, _, stage string) (string, error) {
			return "", fmt.Errorf("no such stage: %s", stage)
		},
	})

	rr := httptest.NewRecorder()
	s.Handler().ServeHTTP(rr, httptest.NewRequest("GET", "/run/alpha/fix-it/canvas/bogus", nil))
	if rr.Code != http.StatusNotFound {
		t.Fatalf("want 404, got %d body=%s", rr.Code, rr.Body.String())
	}
	if !strings.Contains(rr.Body.String(), "no such stage: bogus") {
		t.Errorf("body should surface resolver message, got:\n%s", rr.Body.String())
	}
}

// TestCanvasRouteWithoutResolver500: an unwired Options.CanvasCheckout
// is configuration drift — fail loud rather than serve nothing.
func TestCanvasRouteWithoutResolver500(t *testing.T) {
	s := newTestServer(t, Options{
		Addr: "127.0.0.1:0",
		Root: t.TempDir(),
	})
	rr := httptest.NewRecorder()
	s.Handler().ServeHTTP(rr, httptest.NewRequest("GET", "/run/alpha/fix-it/canvas/design", nil))
	if rr.Code != http.StatusInternalServerError {
		t.Fatalf("want 500, got %d body=%s", rr.Code, rr.Body.String())
	}
}

// TestCanvasRouteIOError500: CanvasCheckout returns a checkout, but
// reading the canvas errors with something other than not-exist (e.g. a
// directory in place of a file). The handler must surface this as
// 500, not as empty-state.
func TestCanvasRouteIOError500(t *testing.T) {
	root := t.TempDir()
	seedRun(t, root, "alpha", "fix-it", "sdlc")
	// content.md exists but is a directory: the layout resolver must
	// report it, not mistake it for a missing canvas.
	dirPath := filepath.Join(root, "projects", "alpha", "runs", "fix-it",
		"documents", "design", "content.md")
	if err := os.MkdirAll(dirPath, 0o755); err != nil {
		t.Fatal(err)
	}

	s := newTestServer(t, Options{
		Addr: "127.0.0.1:0",
		Root: root,
		CanvasCheckout: func(_, _, _ string) (string, error) {
			return root, nil
		},
	})
	rr := httptest.NewRecorder()
	s.Handler().ServeHTTP(rr, httptest.NewRequest("GET", "/run/alpha/fix-it/canvas/design", nil))
	if rr.Code != http.StatusInternalServerError {
		t.Fatalf("want 500 for non-not-exist read error, got %d body=%s",
			rr.Code, rr.Body.String())
	}
	// Sanity-check the empty-state branch *only* fires for
	// fs.ErrNotExist, not the broader "read failed" family.
	if _, err := os.ReadFile(dirPath); errors.Is(err, fs.ErrNotExist) {
		t.Fatal("test fixture: reading a directory should not return ErrNotExist")
	}
}

// seedRun writes a minimal project.json + run.json under root — no
// git, no commit. Sufficient for handler tests that only need
// run.Load to succeed.
func seedRun(t *testing.T, root, projectID, runID, workflow string) {
	t.Helper()
	seedProject(t, root, projectID)
	md := &run.Metadata{
		ID:        runID,
		Project:   projectID,
		Status:    run.StatusInProgress,
		Workflow:  workflow,
		Created:   "2026-04-01",
		Documents: map[string]*run.Document{},
	}
	writeRunJSON(t, root, md)
}

// writeRunJSON writes md's run.json the way run.Save does, without Save's
// guard: these fixture roots are plain directories, and the guard asks Git
// whether an operation is paused.
func writeRunJSON(t *testing.T, root string, md *run.Metadata) {
	t.Helper()
	b, err := json.MarshalIndent(md, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(root, run.Dir(md.Project, md.ID), "run.json")
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, append(b, '\n'), 0o644); err != nil {
		t.Fatal(err)
	}
}

// writeCanvas drops a content.md under the run's documents/<stage>/
// dir in the checkout root.
func writeCanvas(t *testing.T, root, projectID, runID, stage, body string) {
	t.Helper()
	dir := filepath.Join(root, "projects", projectID, "runs", runID, "documents", stage)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "content.md"), []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
}

func setProjectRemote(t *testing.T, root, projectID, remote string) {
	t.Helper()
	projectMD := project.Metadata{
		ID:            projectID,
		Remote:        remote,
		DefaultBranch: "main",
		Submodule:     "projects/" + projectID + "/src",
	}
	body, err := json.Marshal(projectMD)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(root, "projects", projectID, "project.json")
	if err := os.WriteFile(path, body, 0o644); err != nil {
		t.Fatal(err)
	}
}

// TestCanvasRouteRendersDirectoryFormAsViews: each content file of a
// directory-form stage (build) is its own view, tabbed by label with the
// declared files first in declaration order; the bare stage route
// redirects to the first; a declared file not written yet shows the
// missing state in its view. Harness files beside content/ are no view.
func TestCanvasRouteRendersDirectoryFormAsViews(t *testing.T) {
	root := t.TempDir()
	seedRun(t, root, "alpha", "fix-it", "sdlc")
	docDir := filepath.Join(root, "projects", "alpha", "runs", "fix-it", "documents", "build")
	for name, body := range map[string]string{
		filepath.Join("content", "code.md"):  "# Code body\n\nthe change\n",
		filepath.Join("content", "notes.md"): "# Notes body\n",
		"prompt-claude.md":                   "# Harness prompt\n",
	} {
		p := filepath.Join(docDir, name)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	s := newTestServer(t, Options{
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
	})
	rr := httptest.NewRecorder()
	s.Handler().ServeHTTP(rr, httptest.NewRequest("GET", "/run/alpha/fix-it/canvas/build?x=1", nil))
	if rr.Code != http.StatusFound || rr.Header().Get("Location") != "/run/alpha/fix-it/canvas/build/code.md?x=1" {
		t.Fatalf("bare stage = %d %q", rr.Code, rr.Header().Get("Location"))
	}
	tabs := []string{
		`href="/run/alpha/fix-it/canvas/build/code.md">Code<`,
		`href="/run/alpha/fix-it/canvas/build/test.md">Test<`,
		`href="/run/alpha/fix-it/canvas/build/notes.md">Notes<`,
	}
	for file, want := range map[string]string{
		"code.md":  "<h1>Code body</h1>",
		"test.md":  "No canvas yet at",
		"notes.md": "<h1>Notes body</h1>",
	} {
		out := stripLineAnchors(getOK(t, s, "/run/alpha/fix-it/canvas/build/"+file))
		if !strings.Contains(out, want) {
			t.Errorf("%s: missing %q\n%s", file, want, out)
		}
		if !strings.Contains(out, `class="stage-tab is-current" href="/run/alpha/fix-it/canvas/build/`+file+`"`) {
			t.Errorf("%s: its tab is not current", file)
		}
		last := -1
		for _, tab := range tabs {
			at := strings.Index(out, tab)
			if at < last {
				t.Fatalf("%s: tab %q missing or out of order\n%s", file, tab, out)
			}
			last = at
		}
		for other, body := range map[string]string{"code.md": "Code body", "notes.md": "Notes body"} {
			if other != file && strings.Contains(out, body) {
				t.Errorf("%s: shows %s too", file, other)
			}
		}
	}
	rr = httptest.NewRecorder()
	s.Handler().ServeHTTP(rr, httptest.NewRequest("GET", "/run/alpha/fix-it/canvas/build/prompt-claude.md", nil))
	if rr.Code != http.StatusNotFound {
		t.Fatalf("a harness file beside content/ is a view: %d", rr.Code)
	}
}

// stripLineAnchors drops the data-lines attributes the canvas page puts on
// each block for comments, and the ids it puts on headings for links, so
// assertions about markup read as before.
func stripLineAnchors(s string) string {
	return lineAnchorRE.ReplaceAllString(s, "")
}

var lineAnchorRE = regexp.MustCompile(` data-lines="[0-9]+-[0-9]+"| id="user-content-[^"]*"`)

// A longer valid gate names its JSON fence on the canvas body, full page
// and live, for canvas.js to fold to a preview; a gate of four payload
// lines or fewer, a malformed one or none leaves the body unmarked.
func TestCanvasBodyNamesALongerGateFence(t *testing.T) {
	root := t.TempDir()
	seedRun(t, root, "alpha", "fix-it", "sdlc")
	var gate CanvasGate
	s := newTestServer(t, Options{
		Addr: "127.0.0.1:0", Root: root,
		CanvasCheckout: func(_, _, _ string) (string, error) { return root, nil },
		CanvasGate:     func(_, _, _ string) CanvasGate { return gate },
	})
	writeCanvas(t, root, "alpha", "fix-it", "design", "# D\n\n## Gate\n\n```json\n{\n\"status\": \"ready\"\n}\n```\n")
	for _, tc := range []struct {
		gate CanvasGate
		want string
	}{
		{CanvasGate{Status: "ready", Start: 5, End: 11}, ` data-gate-lines="5-11"`},
		{CanvasGate{Status: "blocked", Start: 5, End: 11}, ` data-gate-lines="5-11"`},
		{CanvasGate{Status: "close", Start: 5, End: 11}, ` data-gate-lines="5-11"`},
		{CanvasGate{Status: "ready", Start: 5, End: 10}, ""},
		{CanvasGate{Status: "malformed", Start: 5, End: 11}, ""},
		{CanvasGate{}, ""},
	} {
		gate = tc.gate
		for _, path := range []string{"/run/alpha/fix-it/canvas/design", "/run/alpha/fix-it/canvas/design?live=1"} {
			body := getBody(t, s, path)
			if got := htmlSection(t, body, `<article class="prose canvas-body" id="canvas-body" data-live`, ">"); got != tc.want {
				t.Errorf("%s with %+v: body attributes %q, want %q", path, tc.gate, got, tc.want)
			}
		}
	}
}
