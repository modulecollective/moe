package serve

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/modulecollective/moe/internal/conversation"
)

func TestConversationPageAndNavigationAreAvailableWithoutExecution(t *testing.T) {
	root := newGitServeRoot(t)
	s := newTestServer(t, Options{Root: root})
	response := httptest.NewRecorder()
	s.Handler().ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/chat", nil))
	if response.Code != 200 {
		t.Fatalf("page: %d %s", response.Code, response.Body.String())
	}
	body := response.Body.String()
	for _, want := range []string{`id="moe-message"`, `id="moe-earlier"`, `id="moe-primary"`, `href="/chat" aria-current="page"`, `id="moe-live"`, `id="moe-model"`, `href="/"`, `/static/copy.js`, `/static/moe.js`, `/static/moe.css`, `Message MoE`} {
		if !strings.Contains(body, want) {
			t.Fatalf("missing %q", want)
		}
	}
	// moe.js builds its copy buttons with copy.js's moeCopy: it must run first.
	if strings.Index(body, `/static/copy.js`) > strings.Index(body, `/static/moe.js`) {
		t.Fatal("chat loads moe.js before copy.js")
	}
	if strings.Contains(body, "moe-navigation") || strings.Contains(body, "moe-board-link") || strings.Contains(body, "Enter to send") {
		t.Fatal("conversation rendered its old navigation")
	}
	if response.Header().Get("Cache-Control") != "no-store" {
		t.Fatal("conversation page can be cached")
	}
	for _, path := range []string{"/static/copy.js", "/static/moe.js", "/static/moe.css"} {
		response = httptest.NewRecorder()
		s.Handler().ServeHTTP(response, httptest.NewRequest(http.MethodGet, path, nil))
		if response.Code != 200 || response.Body.Len() == 0 {
			t.Fatalf("missing asset %s: %d", path, response.Code)
		}
	}
	response = httptest.NewRecorder()
	s.Handler().ServeHTTP(response, httptest.NewRequest(http.MethodPost, "/chat", nil))
	if response.Code != http.StatusMethodNotAllowed {
		t.Fatal("page POST mutated history")
	}
	for _, path := range []string{"/moe", "/moe?turn=old-turn", "/moe/api/status"} {
		if rr := get(t, s, path); rr.Code != http.StatusNotFound || rr.Body.String() != "404 page not found\n" {
			t.Errorf("retired URL %s: %d %s", path, rr.Code, rr.Body)
		}
	}
}

func TestConversationWebViewRendersSafeMarkdownAndOfflineOriginals(t *testing.T) {
	root := newGitServeRoot(t)
	store := &conversation.Store{Root: root}
	turn, err := store.Accept("original", "Keep <script>inert</script>.", time.Now().UTC())
	if err != nil {
		t.Fatal(err)
	}
	text := "# Original heading\n\n[unsafe](javascript:alert(1)) <img src=x onerror=alert(1)>\n\n```go\nfmt.Println(\"<original>\")\n```\n\n\x1b[2J"
	e, err := conversation.NewEvent(turn.Reference.ID, 2, time.Now().UTC(), conversation.Assistant, conversation.Message{ID: "reply", Text: text})
	if err != nil {
		t.Fatal(err)
	}
	turn.Events = append(turn.Events, e)
	e, err = conversation.NewEvent(turn.Reference.ID, 3, time.Now().UTC(), conversation.Terminal, conversation.TurnStatus{State: "completed"})
	if err != nil {
		t.Fatal(err)
	}
	turn.Events = append(turn.Events, e)
	if err := store.Checkpoint(turn.Reference.ID, turn.Events, nil); err != nil {
		t.Fatal(err)
	}
	s := newTestServer(t, Options{Root: root})
	if rr := get(t, s, "/chat?turn="+turn.Reference.ID); rr.Code != http.StatusOK || !strings.Contains(rr.Body.String(), `src="/static/moe.js"`) {
		t.Fatalf("permalink page: %d %s", rr.Code, rr.Body)
	}
	response := httptest.NewRecorder()
	s.Handler().ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/chat/api/view?turn="+turn.Reference.ID+"&after=0&limit=24", nil))
	if response.Code != 200 {
		t.Fatalf("offline view: %d %s", response.Code, response.Body.String())
	}
	var page struct {
		conversation.ViewPage
		HTML map[uint64]string `json:"html"`
	}
	if err := json.Unmarshal(response.Body.Bytes(), &page); err != nil {
		t.Fatal(err)
	}
	html := page.HTML[2]
	if !strings.Contains(html, "<h1>") || !strings.Contains(html, "<pre><code>") || strings.Contains(html, `href="javascript:`) || strings.Contains(html, "<img") || strings.ContainsRune(html, '\x1b') || !strings.Contains(html, "^[[2J") {
		t.Fatalf("unsafe/unreadable markup: %s", html)
	}
	if !strings.Contains(page.HTML[1], "&lt;script&gt;") {
		t.Fatal("operator markup executed")
	}
	response = httptest.NewRecorder()
	s.Handler().ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/chat/api/event?turn="+turn.Reference.ID+"&sequence=2&offset=0&limit=65536", nil))
	if response.Code != 200 {
		t.Fatalf("offline original inaccessible: %d %s", response.Code, response.Body.String())
	}
	var original conversation.EventPage
	if err := json.Unmarshal(response.Body.Bytes(), &original); err != nil {
		t.Fatal(err)
	}
	expected, _ := json.Marshal(turn.Events[1])
	if original.Data != string(expected) || !original.Done {
		t.Fatal("original event changed")
	}
	for _, query := range []string{"limit=0", "limit=101", "after=-1", "unknown=1"} {
		response = httptest.NewRecorder()
		s.Handler().ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/chat/api/view?turn="+turn.Reference.ID+"&"+query, nil))
		if response.Code != 400 {
			t.Fatalf("invalid %s: %d", query, response.Code)
		}
	}
}

func TestConversationWebViewProjectsPairedToolResults(t *testing.T) {
	root := newGitServeRoot(t)
	store := &conversation.Store{Root: root}
	now := time.Now().UTC()
	turn, err := store.Accept("tools", "Read the board.", now)
	if err != nil {
		t.Fatal(err)
	}
	for _, spec := range []struct {
		kind    string
		payload any
	}{
		{conversation.ToolCall, conversation.Call{ID: "failed", Name: "read_state", Arguments: json.RawMessage(`{}`)}},
		{conversation.ToolResult, conversation.Result{CallID: "failed", Content: json.RawMessage(`{"message":"board unavailable"}`), Error: true}},
		{conversation.ToolCall, conversation.Call{ID: "success", Name: "read_state", Arguments: json.RawMessage(`{}`)}},
		{conversation.ToolResult, conversation.Result{CallID: "success", Content: json.RawMessage(`{"message":"current board"}`)}},
		{conversation.Terminal, conversation.TurnStatus{State: "completed"}},
	} {
		event, err := conversation.NewEvent(turn.Reference.ID, uint64(len(turn.Events)+1), now, spec.kind, spec.payload)
		if err != nil {
			t.Fatal(err)
		}
		turn.Events = append(turn.Events, event)
	}
	if err := store.Checkpoint(turn.Reference.ID, turn.Events, nil); err != nil {
		t.Fatal(err)
	}
	s := newTestServer(t, Options{Root: root})
	response := httptest.NewRecorder()
	s.Handler().ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/chat/api/view?turn="+turn.Reference.ID+"&limit=24", nil))
	var page conversation.ViewPage
	if err := json.Unmarshal(response.Body.Bytes(), &page); err != nil || response.Code != http.StatusOK || len(page.Events) != len(turn.Events) {
		t.Fatalf("view response: %d %s (%v)", response.Code, response.Body, err)
	}
	failed, success := page.Events[2], page.Events[4]
	if failed.Kind != conversation.ToolResult || failed.MessageID != page.Events[1].MessageID || failed.State != "failed" || !strings.Contains(failed.Detail, "board unavailable") {
		t.Errorf("failed result: %+v", failed)
	}
	if success.Kind != conversation.ToolResult || success.MessageID != page.Events[3].MessageID || success.State != "" || !strings.Contains(success.Detail, "current board") {
		t.Errorf("successful result: %+v", success)
	}
}

// A bare .icon-btn rule in the later chat stylesheet can override
// .nav-close and show the drawer's close button at desktop width.
// The timeline selector scopes the resize to chat buttons.
func TestChatSheetLeavesShellIconButtonsAlone(t *testing.T) {
	chat := cssRules(t, "moe.css")
	for _, bare := range []string{".icon-btn", ".icon-btn:hover"} {
		if _, ok := hasSelector(chat, bare); ok {
			t.Errorf("moe.css redeclares the shared %s", bare)
		}
	}
	if r, ok := hasSelector(chat, ".moe-timeline .icon-btn"); !ok || !strings.Contains(r.Body, "1.9rem") {
		t.Errorf("moe.css lost the chat buttons' 1.9rem size: %+v", r)
	}
	shell := cssRules(t, "style.css")
	if r, ok := hasSelector(shell, ".nav-close"); !ok || !strings.Contains(r.Body, "display: none") {
		t.Errorf("style.css no longer hides .nav-close by default: %+v", r)
	}
}

// The copy button's look lives in the shared sheet: copy.js puts it on
// code blocks on every page, and chat's sheet loads only on chat.
func TestCopyButtonStylesAreShared(t *testing.T) {
	shell := cssRules(t, "style.css")
	for sel, want := range map[string]string{
		".icon-btn.done":   "var(--live)",
		".icon-btn.failed": "var(--warn)",
		".code-copy":       "position: absolute",
		".prose pre":       "position: relative",
		".title-copy":      "display: flex",
		".icon-btn":        "width: 2.25rem",
	} {
		if r, ok := hasSelector(shell, sel); !ok || !strings.Contains(r.Body, want) {
			t.Errorf("style.css %s lacks %q: %+v", sel, want, r)
		}
	}
	// Copy keeps the one shared size: no rule shrinks it beside a slug.
	if r, ok := hasSelector(shell, "[data-copy] .icon-btn"); ok {
		t.Errorf("style.css still sizes Copy on its own: %+v", r)
	}
	chat := cssRules(t, "moe.css")
	for _, sel := range []string{".code-copy", ".icon-btn.done"} {
		if _, ok := hasSelector(chat, sel); ok {
			t.Errorf("moe.css still declares %s; it belongs in style.css", sel)
		}
	}
}

// TestChatHTMLStreamsPrefixesSafely: each prefix of a document with an
// unterminated fence, emphasis, link, table and list renders without
// leaking raw markup, and the blocks before the last stay stable.
func TestChatHTMLStreamsPrefixesSafely(t *testing.T) {
	doc := "Intro with *emphasis* and a [link](https://example.com).\n\n| a | b |\n| - | - |\n| 1 | 2 |\n\n- one\n- two <script>x</script>\n\n```go\nfunc main() {}\n```\n\nTail paragraph.\n"
	var prev []string
	for i := 1; i <= len(doc); i++ {
		html := chatHTML(doc[:i], "")
		if strings.Contains(html, "<script>") {
			t.Fatalf("prefix %d leaked raw HTML: %s", i, html)
		}
		if strings.Count(html, "<pre")+strings.Count(html, "<table") != strings.Count(html, "</pre>")+strings.Count(html, "</table>") {
			t.Fatalf("prefix %d left a block open: %s", i, html)
		}
		blocks := topBlocks(html)
		if len(prev) > 1 && len(blocks) >= len(prev) {
			for j := 0; j < len(prev)-1; j++ {
				if prev[j] != blocks[j] {
					t.Fatalf("prefix %d rewrote finished block %d:\n%s\n%s", i, j, prev[j], blocks[j])
				}
			}
		}
		prev = blocks
	}
}

var anyTagRE = regexp.MustCompile(`<(/?)([a-zA-Z0-9]+)[^>]*?(/?)>`)

// topBlocks splits rendered HTML into its top-level elements by tag depth.
func topBlocks(html string) []string {
	void := map[string]bool{"br": true, "hr": true, "img": true, "input": true}
	var out []string
	depth, start := 0, 0
	for _, m := range anyTagRE.FindAllStringSubmatchIndex(html, -1) {
		name := strings.ToLower(html[m[4]:m[5]])
		closing, self := m[3] > m[2], m[7] > m[6]
		switch {
		case void[name] || self:
		case closing:
			depth--
			if depth == 0 {
				out = append(out, strings.TrimSpace(html[start:m[1]]))
				start = m[1]
			}
		default:
			if depth == 0 {
				start = m[0]
			}
			depth++
		}
	}
	return out
}
