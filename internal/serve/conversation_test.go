package serve

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/modulecollective/moe/internal/conversation"
	"github.com/modulecollective/moe/internal/git/gittest"
	"github.com/modulecollective/moe/internal/overrides"
	"github.com/modulecollective/moe/internal/runsock/runsocktest"
)

func conversationServer(t *testing.T, root string) (*server, <-chan conversation.Execution) {
	t.Helper()
	network := runsocktest.New()
	restore := conversation.SetLocalTransport(network.Listen, network.Dial)
	t.Cleanup(restore)
	entered := make(chan conversation.Execution, 8)
	s := newTestServer(t, Options{Root: root, ConversationWorker: func(ctx context.Context, x conversation.Execution, emit func(string, any) error) (conversation.WorkerResult, error) {
		if err := emit(conversation.Status, conversation.TurnStatus{State: "replying"}); err != nil {
			return conversation.WorkerResult{}, err
		}
		entered <- x
		<-ctx.Done()
		if err := emit(conversation.Assistant, conversation.Message{ID: "partial", Text: "retained during stop", Partial: true}); err != nil {
			return conversation.WorkerResult{}, err
		}
		return conversation.WorkerResult{}, ctx.Err()
	}})
	if err := s.prepareConversation(); err != nil {
		t.Fatal(err)
	}
	if err := s.startPreparedConversation(context.Background()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.stopConversation)
	return s, entered
}

func conversationJSON(s *server, path, body, origin string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodPost, "http://moe.test"+path, strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	if origin != "" {
		req.Header.Set("Origin", origin)
	}
	response := httptest.NewRecorder()
	s.Handler().ServeHTTP(response, req)
	return response
}

func TestConversationHTTPAndLocalShareUnarmedPausedCoordinator(t *testing.T) {
	root := newGitServeRoot(t)
	if _, err := overrides.SetRidesPaused(root, true, nil); err != nil {
		t.Fatal(err)
	}
	s, entered := conversationServer(t, root)
	first := conversationJSON(s, "/chat/api/messages", `{"request_id":"web","text":"original web message"}`, "http://moe.test")
	if first.Code != http.StatusAccepted {
		t.Fatalf("unarmed paused submit: %d %s", first.Code, first.Body.String())
	}
	var web conversation.Reference
	if err := json.Unmarshal(first.Body.Bytes(), &web); err != nil {
		t.Fatal(err)
	}
	select {
	case x := <-entered:
		if x.Turn.Reference.ID != web.ID {
			t.Fatal("wrong shared execution")
		}
	case <-time.After(10 * time.Second):
		t.Fatal("no explicit worker")
	}
	client := conversation.Client{Root: root}
	var terminal conversation.Reference
	if err := client.Call(context.Background(), "submit", conversation.SubmitRequest{RequestID: "terminal", Text: "terminal message"}, &terminal); err != nil {
		t.Fatal(err)
	}
	retry := conversationJSON(s, "/chat/api/messages", `{"request_id":"terminal","text":"terminal message"}`, "http://moe.test")
	var retried conversation.Reference
	if err := json.Unmarshal(retry.Body.Bytes(), &retried); err != nil || retry.Code != http.StatusAccepted || retried.ID != terminal.ID {
		t.Fatalf("cross-surface retry: %d %+v %v", retry.Code, retried, err)
	}
	request := httptest.NewRequest(http.MethodGet, "http://moe.test/chat/api/history?limit=20", nil)
	response := httptest.NewRecorder()
	s.Handler().ServeHTTP(response, request)
	var refs []conversation.Reference
	if err := json.Unmarshal(response.Body.Bytes(), &refs); err != nil || len(refs) != 2 || refs[0].ID != web.ID || refs[1].ID != terminal.ID {
		t.Fatalf("shared history: %+v %v", refs, err)
	}
	// Cancelling the queued message and then the active reply starts no competitor.
	if err := client.Call(context.Background(), "cancel", conversation.TurnRequest{TurnID: terminal.ID}, nil); err != nil {
		t.Fatal(err)
	}
	stop := conversationJSON(s, "/chat/api/stop", `{"turn_id":"`+web.ID+`"}`, "http://moe.test")
	if stop.Code != http.StatusNoContent {
		t.Fatalf("stop: %d %s", stop.Code, stop.Body.String())
	}
	s.stopConversation()
	owner, err := conversation.Acquire(root)
	if err != nil {
		t.Fatal("shutdown retained root ownership")
	}
	owner.Close()
	// The explicit work must not change the automatic pause or arm state.
	if s.opts.Dynamic {
		t.Fatal("explicit chat armed serve")
	}
	pause, err := overrides.Read(root)
	if err != nil || !pause.RidesPaused {
		t.Fatalf("explicit chat cleared pause: %+v %v", pause, err)
	}
	stopped := conversationJSON(s, "/chat/api/messages", `{"request_id":"offline","text":"draft"}`, "http://moe.test")
	if stopped.Code != http.StatusServiceUnavailable {
		t.Fatalf("stopped send: %d %s", stopped.Code, stopped.Body.String())
	}
	state, err := (&conversation.Store{Root: root}).Snapshot()
	if err != nil || len(state.Turns) != 2 {
		t.Fatal("stopped send was accepted")
	}
}

func TestConversationHTTPRejectsCrossOriginOversizedAndUnknownFields(t *testing.T) {
	root := newGitServeRoot(t)
	s, _ := conversationServer(t, root)
	head := gittest.HeadSHA(t, root)
	cases := []struct {
		body, origin string
		code         int
	}{
		{`{"request_id":"evil","text":"unrequested"}`, "https://foreign.test", http.StatusForbidden},
		{`{"request_id":"extra","text":"text","run_control":"resume"}`, "http://moe.test", http.StatusBadRequest},
		{`{"request_id":"big","text":"` + strings.Repeat("a", 65<<10) + `"}`, "http://moe.test", http.StatusBadRequest},
		{`{"request_id":"huge","text":"` + strings.Repeat("a", 513<<10) + `"}`, "http://moe.test", http.StatusRequestEntityTooLarge},
		{`{"request_id":"invalid-utf8","text":"` + string([]byte{0xff}) + `"}`, "http://moe.test", http.StatusBadRequest},
	}
	for _, tc := range cases {
		response := conversationJSON(s, "/chat/api/messages", tc.body, tc.origin)
		if response.Code != tc.code {
			t.Errorf("boundary: got %d want %d: %s", response.Code, tc.code, response.Body.String())
		}
	}
	req := httptest.NewRequest(http.MethodPost, "http://moe.test/chat/api/messages", bytes.NewBufferString(`{"request_id":"fetch","text":"text"}`))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Sec-Fetch-Site", "cross-site")
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("cross-site fetch accepted: %d", rec.Code)
	}
	if head != gittest.HeadSHA(t, root) {
		t.Fatal("refusal changed journal")
	}
}

func TestConversationEndpointFailureStartsNoWorker(t *testing.T) {
	root := newGitServeRoot(t)
	restore := conversation.SetLocalTransport(func(string) (net.Listener, error) { return nil, errors.New("bind refused") }, nil)
	defer restore()
	s := newTestServer(t, Options{Root: root, ConversationWorker: func(context.Context, conversation.Execution, func(string, any) error) (conversation.WorkerResult, error) {
		t.Error("worker ran without endpoint")
		return conversation.WorkerResult{}, nil
	}})
	if err := s.prepareConversation(); err == nil {
		t.Fatal("bind failure ignored")
	}
	owner, err := conversation.Acquire(root)
	if err != nil {
		t.Fatal("failed startup leaked ownership")
	}
	owner.Close()
}

func TestConversationHTTPAcceptsDuringWorkflowCloseCleanup(t *testing.T) {
	root := newGitServeRoot(t)
	gittest.WriteAndCommit(t, root, "projects/alpha/runs/example/run.json", `{"id":"example","project":"alpha","workflow":"sdlc","status":"in_progress"}`, "Open example")
	s, _ := conversationServer(t, root)
	cleaning, release := make(chan struct{}), make(chan struct{})
	s.opts.CloseRun = func(project, run string, journalWrite func(func() error) error) error {
		if err := journalWrite(func() error { return nil }); err != nil {
			return err
		}
		close(cleaning)
		<-release
		return nil
	}
	closed := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		r := httptest.NewRecorder()
		s.Handler().ServeHTTP(r, httptest.NewRequest(http.MethodPost, "/run/alpha/example/close", nil))
		closed <- r
	}()
	defer func() {
		close(release)
		select {
		case response := <-closed:
			if response.Code != http.StatusSeeOther {
				t.Errorf("close: %d %s", response.Code, response.Body.String())
			}
		case <-time.After(10 * time.Second):
			t.Error("close request outlived test")
		}
	}()
	select {
	case <-cleaning:
	case <-time.After(3 * time.Second):
		t.Fatal("close did not reach cleanup")
	}
	accepted := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		accepted <- conversationJSON(s, "/chat/api/messages", `{"request_id":"while-cleaning","text":"Read the board."}`, "http://moe.test")
	}()
	select {
	case response := <-accepted:
		if response.Code != http.StatusAccepted {
			t.Fatalf("submit: %d %s", response.Code, response.Body.String())
		}
	case <-time.After(3 * time.Second):
		t.Fatal("cleanup blocked conversation acceptance")
	}
}
