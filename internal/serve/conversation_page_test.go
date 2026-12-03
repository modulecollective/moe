package serve

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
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
	for _, want := range []string{`id="moe-message"`, `id="moe-earlier"`, `id="moe-primary"`, `href="/chat" aria-current="page"`, `id="moe-live"`, `id="moe-model"`, `href="/"`, `/static/moe.js`, `/static/moe.css`, `Message MoE`} {
		if !strings.Contains(body, want) {
			t.Fatalf("missing %q", want)
		}
	}
	if strings.Contains(body, "moe-navigation") || strings.Contains(body, "moe-board-link") || strings.Contains(body, "Enter to send") {
		t.Fatal("conversation rendered its old navigation")
	}
	if response.Header().Get("Cache-Control") != "no-store" {
		t.Fatal("conversation page can be cached")
	}
	for _, path := range []string{"/static/moe.js", "/static/moe.css"} {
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
