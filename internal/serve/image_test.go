package serve

import (
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/modulecollective/moe/internal/git/gittest"
	"github.com/modulecollective/moe/internal/run"
)

// pngBytes is a 1x1 PNG, enough for a content check.
var pngBytes = []byte("\x89PNG\r\n\x1a\n\x00\x00\x00\rIHDR\x00\x00\x00\x01\x00\x00\x00\x01\x08\x06\x00\x00\x00\x1f\x15\xc4\x89\x00\x00\x00\rIDATx\x9cc\xf8\xff\xff?\x03\x00\x08\xfc\x02\xfe\xa7\x9a\xa0\xa0\x00\x00\x00\x00IEND\xaeB`\x82")

const svgDoc = `<svg xmlns="http://www.w3.org/2000/svg" width="10" height="10"><script>alert(1)</script></svg>`

var imgSrcRe = regexp.MustCompile(`<img src="([^"]+)" alt="([^"]*)"`)

// imgSrcs is every <img src> on a page, in order.
func imgSrcs(body string) []string {
	var out []string
	for _, m := range imgSrcRe.FindAllStringSubmatch(body, -1) {
		out = append(out, m[1])
	}
	return out
}

// checkImage fetches src and wants the file's bytes, its content type and
// the sandboxing headers.
func checkImage(t *testing.T, s *server, src, wantType string, want []byte) {
	t.Helper()
	rr := get(t, s, src)
	if rr.Code != http.StatusOK {
		t.Fatalf("GET %s: status=%d body=%s", src, rr.Code, rr.Body.String())
	}
	h := rr.Header()
	if got := h.Get("Content-Type"); got != wantType {
		t.Errorf("GET %s: Content-Type=%q, want %q", src, got, wantType)
	}
	if got := h.Get("Content-Security-Policy"); got != "default-src 'none'; sandbox" {
		t.Errorf("GET %s: CSP=%q", src, got)
	}
	if got := h.Get("X-Content-Type-Options"); got != "nosniff" {
		t.Errorf("GET %s: X-Content-Type-Options=%q", src, got)
	}
	if rr.Body.String() != string(want) {
		t.Errorf("GET %s: body %q, want %q", src, rr.Body.String(), want)
	}
}

// Every page that renders a Markdown file shows an image link as an <img>
// whose URL serves the file saved beside that Markdown file, with its
// content type and the sandbox header. One case per row of the design's
// directory table.
func TestImageBesideEachMarkdownFile(t *testing.T) {
	const doc = "# Doc\n\nBefore.\n\n![the picture](pic.png)\n\nAnd ![a drawing](draw.svg) inline.\n"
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
			gittest.WriteFile(t, filepath.Join(root, filepath.Join(tc.dir, "pic.png")), string(pngBytes))
			gittest.WriteFile(t, filepath.Join(root, filepath.Join(tc.dir, "draw.svg")), svgDoc)
			s := checkoutServer(t, root)

			rr := get(t, s, tc.page)
			if rr.Code != http.StatusOK {
				t.Fatalf("page status=%d body=%s", rr.Code, rr.Body.String())
			}
			srcs := imgSrcs(rr.Body.String())
			if len(srcs) != 2 {
				t.Fatalf("want 2 images on the page, got %v\n%s", srcs, rr.Body.String())
			}
			if !strings.Contains(rr.Body.String(), `alt="the picture"`) {
				t.Errorf("alt text lost:\n%s", rr.Body.String())
			}
			checkImage(t, s, srcs[0], "image/png", pngBytes)
			checkImage(t, s, srcs[1], "image/svg+xml", []byte(svgDoc))
		})
	}
}

// The canvas image route serves only an image file from the stage's
// canvas directory: no Markdown, no prompt or transcript, no traversal, no
// link, no other directory, and nothing for a stage the resolver refuses.
func TestCanvasImageRefusals(t *testing.T) {
	root := t.TempDir()
	seedRun(t, root, "alpha", "fix-it", "sdlc")
	design := run.DocDir("alpha", "fix-it", "design")
	gittest.WriteFile(t, filepath.Join(root, filepath.Join(design, "content.md")), "# D\n")
	gittest.WriteFile(t, filepath.Join(root, filepath.Join(design, "prompt-claude.md")), "prompt\n")
	gittest.WriteFile(t, filepath.Join(root, filepath.Join(design, "thread-claude.jsonl")), "{}\n")
	gittest.WriteFile(t, filepath.Join(root, filepath.Join(design, "ok.png")), string(pngBytes))
	gittest.WriteFile(t, filepath.Join(root, filepath.Join(run.Dir("alpha", "fix-it"), "secret.png")), string(pngBytes))
	outside := filepath.Join(t.TempDir(), "outside.png")
	if err := os.WriteFile(outside, pngBytes, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(root, design, "link.png")); err != nil {
		t.Fatal(err)
	}
	// Directory form: content/ is the directory; an image beside content/
	// is not beside any canvas.
	build := run.DocDir("alpha", "fix-it", "build")
	gittest.WriteFile(t, filepath.Join(root, filepath.Join(build, "content", "code.md")), "# C\n")
	gittest.WriteFile(t, filepath.Join(root, filepath.Join(build, "beside.png")), string(pngBytes))

	s := newTestServer(t, Options{
		Addr: "127.0.0.1:0",
		Root: root,
		CanvasCheckout: func(_, _, stage string) (string, error) {
			if stage != "design" && stage != "build" {
				return "", fmt.Errorf("no such stage: %s", stage)
			}
			return root, nil
		},
	})
	base := "/run/alpha/fix-it/canvas/"
	if rr := get(t, s, base+"design/image/ok.png"); rr.Code != http.StatusOK {
		t.Fatalf("control: ok.png status=%d", rr.Code)
	}
	for _, path := range []string{
		base + "design/image/content.md",
		base + "design/image/prompt-claude.md",
		base + "design/image/thread-claude.jsonl",
		base + "design/image/..%2Fsecret.png",
		base + "design/image/%2E%2E%2F%2E%2E%2Fsecret.png",
		base + "design/image/.png",
		base + "design/image/link.png",
		base + "design/image/missing.png",
		base + "build/image/beside.png",
		base + "bogus/image/ok.png",
	} {
		rr := getWithin(t, s, path)
		if rr.Code != http.StatusNotFound {
			t.Errorf("GET %s: status=%d, want 404; body=%q", path, rr.Code, rr.Body.String())
		}
		if strings.Contains(rr.Body.String(), "PNG") || strings.Contains(rr.Body.String(), "prompt") {
			t.Errorf("GET %s leaked bytes: %q", path, rr.Body.String())
		}
	}
}

// Text that is not a file has no directory, so image syntax there stays
// literal: a conversation message.
func TestConversationImageStaysText(t *testing.T) {
	got := chatHTML("look ![x](pic.png)", "")
	if strings.Contains(got, "<img") {
		t.Fatalf("chat rendered an image: %q", got)
	}
	if !strings.Contains(got, "!<a href=\"pic.png\">x</a>") {
		t.Fatalf("chat image syntax not today's text: %q", got)
	}
}

// Versioned third-party files are immutable; the board's own scripts keep
// revalidating. The script diagram.js loads is the one embedded, and
// live.js is what loads diagram.js.
func TestStaticCaching(t *testing.T) {
	s := newTestServer(t, Options{Addr: "127.0.0.1:0", Root: t.TempDir()})
	js, err := assets.ReadFile("static/diagram.js")
	if err != nil {
		t.Fatal(err)
	}
	m := regexp.MustCompile(`const SCRIPT = '(/static/third_party/[^']+)'`).FindSubmatch(js)
	if m == nil {
		t.Fatal("diagram.js names no third_party script")
	}
	for _, path := range []string{string(m[1]), "/static/third_party/highlight-11.12.0.min.js"} {
		rr := get(t, s, path)
		if rr.Code != http.StatusOK {
			t.Fatalf("GET %s: %d", path, rr.Code)
		}
		if got := rr.Header().Get("Cache-Control"); got != "public, max-age=31536000, immutable" {
			t.Errorf("GET %s: Cache-Control=%q", path, got)
		}
	}
	for _, path := range []string{"/static/diagram.js", "/static/style.css", "/static/live.js"} {
		rr := get(t, s, path)
		if rr.Code != http.StatusOK {
			t.Fatalf("GET %s: %d", path, rr.Code)
		}
		if got := rr.Header().Get("Cache-Control"); got != "" {
			t.Errorf("GET %s: Cache-Control=%q, want none", path, got)
		}
	}
	// The shell's live.js loads the diagram script when a marked block
	// appears, and the copy script when a code block or a copy marker does;
	// no page but chat names either up front, so a page without one pays
	// nothing.
	live := getBody(t, s, "/static/live.js")
	for _, want := range []string{"{ sel: 'pre[data-diagram]', src: '/static/diagram.js' }", "{ sel: '.prose pre, [data-copy]', src: '/static/copy.js' }"} {
		if !strings.Contains(live, want) {
			t.Errorf("live.js does not load on demand: %s", want)
		}
	}
	lore := get(t, s, "/lore").Body.String()
	for _, script := range []string{"diagram.js", "copy.js"} {
		if strings.Contains(lore, script) {
			t.Errorf("shell names %s up front", script)
		}
	}
}

// The run page puts a copy marker for project/slug beside its heading,
// outside the <h1> so the heading keeps its own text, and leaves loading
// copy.js to live.js.
func TestRunPageSlugCopyMarker(t *testing.T) {
	root := t.TempDir()
	seedRun(t, root, "alpha", "fix-it", "sdlc")
	s := checkoutServer(t, root)
	rr := get(t, s, "/run/alpha/fix-it")
	mustContain(t, rr, `<div class="title-copy">
        <h1 class="mono">alpha/fix-it</h1>
        <span data-copy="alpha/fix-it" data-copy-label="Copy run slug"></span>
      </div>`)
	if body := rr.Body.String(); strings.Contains(body, "copy.js") {
		t.Error("run page names copy.js up front; live.js loads it")
	}
}

// A mermaid fence on a canvas page carries the marker beside its anchor.
func TestCanvasMermaidMarked(t *testing.T) {
	root := t.TempDir()
	seedRun(t, root, "alpha", "fix-it", "sdlc")
	writeCanvas(t, root, "alpha", "fix-it", "design", "# D\n\n```mermaid\nflowchart LR\n  A --> B\n```\n")
	s := checkoutServer(t, root)
	mustContain(t, get(t, s, "/run/alpha/fix-it/canvas/design"),
		`<pre data-lines="3-6" data-diagram="mermaid"><code>flowchart LR`+"\n"+`  A --&gt; B</code></pre>`)
}
