package serve

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/modulecollective/moe/internal/dash"
)

// streamWriter is a ResponseWriter a test can read while the handler still
// writes: the events handler holds its response open, which a
// ResponseRecorder cannot share across goroutines.
type streamWriter struct {
	mu     sync.Mutex
	header http.Header
	buf    strings.Builder
	code   int
	wrote  chan struct{}
}

func newStreamWriter() *streamWriter {
	return &streamWriter{header: http.Header{}, wrote: make(chan struct{}, 64)}
}

func (w *streamWriter) Header() http.Header { return w.header }
func (w *streamWriter) WriteHeader(code int) {
	w.mu.Lock()
	w.code = code
	w.mu.Unlock()
}
func (w *streamWriter) Write(b []byte) (int, error) {
	w.mu.Lock()
	n, err := w.buf.Write(b)
	w.mu.Unlock()
	select {
	case w.wrote <- struct{}{}:
	default:
	}
	return n, err
}
func (w *streamWriter) Flush() {}
func (w *streamWriter) String() string {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.buf.String()
}

// openStream runs GET /events through the real handler until cancel.
func openStream(t *testing.T, s *Server) (*streamWriter, context.CancelFunc, <-chan struct{}) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	w := newStreamWriter()
	done := make(chan struct{})
	go func() {
		defer close(done)
		s.Handler().ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/events", nil).WithContext(ctx))
	}()
	waitFor(t, "stream connected", func() bool { return strings.Contains(w.String(), ": connected") })
	t.Cleanup(func() { cancel(); <-done })
	return w, cancel, done
}

func TestEventsStreamCarriesTopicsAndReturnsOnCancel(t *testing.T) {
	s := newTestServer(t, Options{Root: t.TempDir()})
	s.hub.sample = nil // chat traffic only: no sampler
	w, cancel, done := openStream(t, s)
	if got := w.header.Get("Content-Type"); got != "text/event-stream" {
		t.Fatalf("content type %q", got)
	}
	if !strings.HasPrefix(w.String(), "retry: 3000\n") {
		t.Fatalf("stream opens without a retry hint: %q", w.String())
	}
	s.hub.publish(topicChat)
	waitFor(t, "chat event", func() bool { return strings.Contains(w.String(), "event: chat\ndata: \n\n") })
	s.hub.publish(topicBoard)
	waitFor(t, "board event", func() bool { return strings.Contains(w.String(), "event: board\ndata: \n\n") })
	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("a cancelled client's handler did not return")
	}
	if n := s.hub.subscribers(); n != 0 {
		t.Fatalf("%d subscribers after the client left", n)
	}
}

// Many publishes into a reader that has not drained coalesce into one
// pending topic each, in a fixed order.
func TestHubCoalescesIntoASlowReader(t *testing.T) {
	h := newHub()
	sub, ok := h.subscribe()
	if !ok {
		t.Fatal("subscribe refused")
	}
	for range 1000 {
		h.publish(topicChat)
		h.publish(topicBoard)
	}
	if len(sub.wake) != 1 {
		t.Fatalf("wake channel holds %d, want 1", len(sub.wake))
	}
	if got := sub.take(); strings.Join(got, ",") != "board,chat" {
		t.Fatalf("take = %v", got)
	}
	if got := sub.take(); len(got) != 0 {
		t.Fatalf("second take = %v", got)
	}
	h.unsubscribe(sub)
	h.close()
}

// Closing the hub returns every held stream before the server's graceful
// shutdown would wait on them, and refuses new ones.
func TestHubCloseReturnsEveryStream(t *testing.T) {
	s := newTestServer(t, Options{Root: t.TempDir()})
	s.hub.sample = nil
	var dones []<-chan struct{}
	for range 3 {
		_, _, done := openStream(t, s)
		dones = append(dones, done)
	}
	s.hub.close()
	for _, done := range dones {
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Fatal("a stream outlived hub close")
		}
	}
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/events", nil))
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("closed hub accepted a stream: %d", rec.Code)
	}
}

// The sampler runs only while someone listens, publishes once per observed
// change, and nothing when the board holds still.
func TestSamplerRunsOnlyWithSubscribersAndPublishesOncePerChange(t *testing.T) {
	saved := boardCadence
	boardCadence = 5 * time.Millisecond
	t.Cleanup(func() { boardCadence = saved })
	before := runtime.NumGoroutine()

	var state atomic.Int64
	var refreshed atomic.Int64
	h := newHub()
	h.sample = func() []byte { return []byte{byte(state.Load())} }
	h.onBoard = func() { refreshed.Add(1) }
	time.Sleep(20 * time.Millisecond)
	if h.sampleCount() != 0 {
		t.Fatal("sampler ran with no subscriber")
	}
	sub, _ := h.subscribe()
	waitFor(t, "baseline samples", func() bool { return h.sampleCount() >= 5 })
	if got := sub.take(); len(got) != 0 {
		t.Fatalf("a still board published %v", got)
	}
	state.Store(1)
	waitFor(t, "change published", func() bool { return len(sub.wake) == 1 })
	at := h.sampleCount()
	waitFor(t, "more samples", func() bool { return h.sampleCount() >= at+5 })
	if got := sub.take(); strings.Join(got, ",") != "board" || refreshed.Load() != 1 {
		t.Fatalf("one change published %v with %d refreshes", got, refreshed.Load())
	}
	if len(sub.wake) != 0 {
		<-sub.wake
	}
	h.unsubscribe(sub)
	stopped := h.sampleCount()
	time.Sleep(30 * time.Millisecond)
	if h.sampleCount() != stopped {
		t.Fatal("sampler outlived its last subscriber")
	}
	h.close()
	waitFor(t, "goroutines settle", func() bool { return runtime.NumGoroutine() <= before })
}

func TestBoardSampleIncludesControlRevision(t *testing.T) {
	row := RunRowStatus{Status: "in_progress", Summary: "held", ControlRevision: 1}
	s := newTestServer(t, Options{
		Root: newGitServeRoot(t),
		RunStatuses: func(string) (map[string]RunRowStatus, error) {
			return map[string]RunRowStatus{"alpha/fix-it": row}, nil
		},
	})
	statuses := func() json.RawMessage {
		t.Helper()
		// The rest of the sample includes a minute clock.
		var sample struct{ Statuses json.RawMessage }
		if err := json.Unmarshal(s.boardSample(), &sample); err != nil || len(sample.Statuses) == 0 {
			t.Fatalf("board statuses = %s, %v", sample.Statuses, err)
		}
		return sample.Statuses
	}
	before := statuses()
	row.ControlRevision = 3
	after := statuses()
	if bytes.Equal(before, after) {
		t.Fatalf("board statuses stayed %s after the control revision changed", before)
	}
	if again := statuses(); !bytes.Equal(after, again) {
		t.Fatalf("unchanged board statuses changed from %s to %s", after, again)
	}
	t.Logf("serialized board statuses changed from %s to %s, then held steady", before, after)
}

// The chat coordinator's change hook reaches the hub.
func TestConversationChangeHookPublishesChat(t *testing.T) {
	s, entered := conversationServer(t, newGitServeRoot(t))
	s.hub.sample = nil
	sub, _ := s.hub.subscribe()
	defer s.hub.unsubscribe(sub)
	if rec := conversationJSON(s, "/chat/api/messages", `{"request_id":"live-probe","text":"hello"}`, "http://moe.test"); rec.Code != http.StatusAccepted {
		t.Fatalf("submit: %d %s", rec.Code, rec.Body.String())
	}
	<-entered
	waitFor(t, "chat signal", func() bool { return len(sub.wake) == 1 })
	if got := sub.take(); !strings.Contains(strings.Join(got, ","), "chat") {
		t.Fatalf("submit signalled %v", got)
	}
}

// A page render with a fresh nav snapshot gathers the board once for every
// page that follows; a POST marks it stale so the redirect sees the write.
func TestShellRendersFromOneSnapshot(t *testing.T) {
	root := t.TempDir()
	seedRun(t, root, "alpha", "fix-it", "sdlc")
	var gathers atomic.Int64
	s := newTestServer(t, Options{Addr: "127.0.0.1:0", Root: root,
		GatherDash: func(string) ([]dash.Row, int, int, []int, error) {
			gathers.Add(1)
			return []dash.Row{{Project: "alpha", Run: "fix-it", Workflow: "sdlc", Bucket: dash.BucketActiveRuns, When: time.Now()}}, 1, 1, nil, nil
		},
	})
	getBody(t, s, "/")
	first := gathers.Load()
	if first == 0 {
		t.Fatal("the board never gathered")
	}
	for _, path := range []string{"/projects/alpha", "/serve", "/run/alpha/fix-it", "/search?q=fix", "/lore", "/projects", "/?live=1"} {
		getBody(t, s, path)
	}
	if got := gathers.Load(); got != first {
		t.Fatalf("pages with a fresh snapshot gathered %d more times", got-first)
	}
	s.staleSnapshot()
	getBody(t, s, "/projects")
	if gathers.Load() != first+1 {
		t.Fatal("a stale snapshot did not regather")
	}
}

// A ?live=1 response carries the regions and no shell.
func TestLiveResponsesCarryRegionsOnly(t *testing.T) {
	root := t.TempDir()
	seedRun(t, root, "alpha", "fix-it", "sdlc")
	s := newTestServer(t, Options{Addr: "127.0.0.1:0", Root: root, Dynamic: true,
		GatherDash: func(string) ([]dash.Row, int, int, []int, error) { return nil, 1, 0, nil, nil }})
	for _, path := range []string{"/?live=1", "/projects/alpha?live=1", "/serve?live=1", "/run/alpha/fix-it?live=1"} {
		body := getBody(t, s, path)
		for _, unwanted := range []string{"<!doctype", "<nav", "<main", "<script"} {
			if strings.Contains(strings.ToLower(body), unwanted) {
				t.Errorf("%s carries %s", path, unwanted)
			}
		}
		if !strings.Contains(body, `id="nav-status" data-live`) || !strings.Contains(body, `id="nav-board" data-live`) || strings.Count(body, "data-live") < 2 {
			t.Errorf("%s carries too few regions: %s", path, body)
		}
	}
}

var _ io.Writer = (*streamWriter)(nil)
