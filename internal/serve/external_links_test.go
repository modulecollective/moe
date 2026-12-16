package serve

import (
	"crypto/tls"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/modulecollective/moe/internal/conversation"
	"github.com/modulecollective/moe/internal/dash"
	"github.com/modulecollective/moe/internal/git/gittest"
	"github.com/modulecollective/moe/internal/md"
	"github.com/modulecollective/moe/internal/run"
)

// linkProbe is Markdown with one link of each kind the board's origin
// decides, as the page reaches it at http://moe.box:8080.
const linkProbe = "[ext](https://example.org/x) [cdn](//cdn.example.org/x) [port](http://moe.box:9090/) " +
	"[self](http://MOE.box:8080/run/alpha/x) [local](/run/alpha/x) [mail](mailto:a@b.com) [bad](javascript:alert(1))\n"

const probeHost = "http://moe.box:8080"

// assertProbe checks html holds linkProbe's anchors: the three off this
// origin open in a new tab, the same-origin, local and mail links open in
// place, and the unsafe one is no link. n is how many probes html holds.
func assertProbe(t *testing.T, where, html string, n int) {
	t.Helper()
	for _, want := range []string{
		`<a href="https://example.org/x"` + md.ExternalAttrs + `>ext</a>`,
		`<a href="//cdn.example.org/x"` + md.ExternalAttrs + `>cdn</a>`,
		`<a href="http://moe.box:9090/"` + md.ExternalAttrs + `>port</a>`,
		`<a href="http://MOE.box:8080/run/alpha/x">self</a>`,
		`<a href="/run/alpha/x">local</a>`,
		`<a href="mailto:a@b.com">mail</a>`,
	} {
		if strings.Count(html, want) != n {
			t.Errorf("%s: want %d of %s\n%s", where, n, want, html)
		}
	}
	if got := strings.Count(html, md.ExternalAttrs); got != 3*n {
		t.Errorf("%s: %d new-tab links, want %d\n%s", where, got, 3*n, html)
	}
	if strings.Contains(html, `href="javascript`) {
		t.Errorf("%s: unsafe link rendered\n%s", where, html)
	}
}

func getAt(t *testing.T, s *server, path string) string {
	t.Helper()
	rr := httptest.NewRecorder()
	s.Handler().ServeHTTP(rr, httptest.NewRequest(http.MethodGet, probeHost+path, nil))
	if rr.Code != http.StatusOK {
		t.Fatalf("GET %s: %d %s", path, rr.Code, rr.Body.String())
	}
	return rr.Body.String()
}

// Every web Markdown surface decides each link against the origin the
// request reached: knowledge index and topic, twin doc, lore entry, a
// canvas and the intent status under it, and a saved chat message.
func TestMarkdownSurfacesOpenExternalLinksInANewTab(t *testing.T) {
	root := newGitServeRoot(t)
	seedProject(t, root, "alpha")
	gittest.WriteFile(t, filepath.Join(root, "projects/alpha/knowledge/index.md"), "# kb\n\n"+linkProbe)
	gittest.WriteFile(t, filepath.Join(root, "projects/alpha/knowledge/topics/t.md"), "# T\n\n"+linkProbe)
	gittest.WriteFile(t, filepath.Join(root, "projects/alpha/digital-twin/patterns.md"), "# Patterns\n\n"+linkProbe)
	gittest.WriteFile(t, filepath.Join(root, "lore/beach.md"), "---\ntitle: Beach\n---\n\n# Beach\n\n"+linkProbe)
	seedRun(t, root, "alpha", "ship-faster", dash.IntentWorkflow)
	gittest.WriteFile(t, filepath.Join(root, run.ContentPath("alpha", "ship-faster", dash.IntentDocID)), "# Ship faster\n\n"+linkProbe)
	if err := os.WriteFile(filepath.Join(root, run.StatusPath("alpha", "ship-faster")), []byte("2026-12-16, pulse\n\n"+linkProbe), 0o644); err != nil {
		t.Fatal(err)
	}
	gittest.Run(t, root, "add", "-A")
	gittest.Run(t, root, "commit", "-q", "-m", "seed")

	store := &conversation.Store{Root: root}
	turn, err := store.Accept("links", "Show me links.", time.Now().UTC())
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range []struct {
		kind    string
		payload any
	}{
		{conversation.Assistant, conversation.Message{ID: "reply", Text: linkProbe}},
		{conversation.Terminal, conversation.TurnStatus{State: "completed"}},
	} {
		ev, err := conversation.NewEvent(turn.Reference.ID, uint64(len(turn.Events)+1), time.Now().UTC(), e.kind, e.payload)
		if err != nil {
			t.Fatal(err)
		}
		turn.Events = append(turn.Events, ev)
	}
	if err := store.Checkpoint(turn.Reference.ID, turn.Events, nil); err != nil {
		t.Fatal(err)
	}

	s := newTestServer(t, Options{
		Addr:           "127.0.0.1:0",
		Root:           root,
		CanvasCheckout: func(_, _, _ string) (string, error) { return root, nil },
		RunStages:      func(_, _ string) ([]string, error) { return []string{dash.IntentDocID}, nil },
	})
	for _, path := range []string{"/projects/alpha/knowledge", "/projects/alpha/knowledge/t", "/projects/alpha/twin/patterns", "/lore/beach"} {
		assertProbe(t, path, htmlSection(t, getAt(t, s, path), `<article class="prose">`, "</article>"), 1)
	}
	// The intent's canvas and its status.md, two renders on one page.
	assertProbe(t, "intent canvas", getAt(t, s, "/run/alpha/ship-faster/canvas/intent"), 2)

	var page struct {
		HTML map[uint64]string `json:"html"`
	}
	if err := json.Unmarshal([]byte(getAt(t, s, "/chat/api/view?turn="+turn.Reference.ID+"&after=0&limit=24")), &page); err != nil {
		t.Fatal(err)
	}
	reply := ""
	for _, h := range page.HTML {
		if strings.Contains(h, ">ext<") {
			reply = h
		}
	}
	assertProbe(t, "saved chat reply", reply, 1)
}

// A streaming reply renders through chatHTML, the function the view API
// calls for each open stream, so each prefix decides its links the same
// way as the finished message.
func TestChatStreamPrefixesOpenExternalLinksInANewTab(t *testing.T) {
	for i := 1; i <= len(linkProbe); i++ {
		html := chatHTML(linkProbe[:i], probeHost)
		if strings.Contains(html, `href="https://example.org/x">`) || strings.Contains(html, `href="//cdn.example.org/x">`) {
			t.Fatalf("prefix %d: external link without the new-tab pair: %s", i, html)
		}
		if strings.Contains(html, `href="http://MOE.box:8080/run/alpha/x"`+md.ExternalAttrs) {
			t.Fatalf("prefix %d: same-origin link opens a new tab: %s", i, html)
		}
	}
	assertProbe(t, "full stream", chatHTML(linkProbe, probeHost), 1)
}

// The origin is the one the request reached: its Host as sent, https
// when it came over TLS.
func TestRequestOrigin(t *testing.T) {
	r := httptest.NewRequest(http.MethodGet, "http://moe.box:8080/x", nil)
	if got := requestOrigin(r); got != "http://moe.box:8080" {
		t.Errorf("plain: %q", got)
	}
	r.TLS = &tls.ConnectionState{}
	r.Host = "moe.box"
	if got := requestOrigin(r); got != "https://moe.box" {
		t.Errorf("tls: %q", got)
	}
	if md.LinkAttrs("https://moe.box:443/run/a", requestOrigin(r)) != "" {
		t.Error("an https page's own link opens a new tab")
	}
}
