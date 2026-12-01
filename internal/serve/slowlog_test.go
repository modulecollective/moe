package serve

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// TestHandlerLogsSlowRequests drives the production Handler with a fake
// clock: a request over a second logs method, path, status and duration;
// one under it logs nothing.
func TestHandlerLogsSlowRequests(t *testing.T) {
	var buf bytes.Buffer
	s := newTestServer(t, Options{Root: t.TempDir(), Logger: &buf})
	clock := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	s.now = func() time.Time { return clock }

	// POST is the case the render line never logged, and it takes the
	// journalMu branch of Handler.
	s.router.HandleFunc("POST /slow-probe", func(w http.ResponseWriter, r *http.Request) {
		clock = clock.Add(2 * time.Second)
		http.Redirect(w, r, "/", http.StatusSeeOther)
	})
	s.router.HandleFunc("GET /fast-probe", func(w http.ResponseWriter, r *http.Request) {
		clock = clock.Add(999 * time.Millisecond)
		w.Write([]byte("ok"))
	})
	s.router.HandleFunc("GET /slow-body", func(w http.ResponseWriter, r *http.Request) {
		// ResponseController must still reach the real writer through
		// the status recorder.
		if err := http.NewResponseController(w).Flush(); err != nil {
			t.Errorf("Flush through recorder: %v", err)
		}
		clock = clock.Add(1500 * time.Millisecond)
		w.Write([]byte("ok"))
	})

	serve := func(method, path string) {
		t.Helper()
		buf.Reset()
		rr := httptest.NewRecorder()
		s.Handler().ServeHTTP(rr, httptest.NewRequest(method, path+"?q=1", nil))
	}

	serve(http.MethodPost, "/slow-probe")
	if got, want := buf.String(), "slow: POST /slow-probe 303 2s\n"; got != want {
		t.Errorf("slow POST log = %q, want %q", got, want)
	}

	serve(http.MethodGet, "/fast-probe")
	if strings.Contains(buf.String(), "slow:") {
		t.Errorf("fast GET logged as slow: %q", buf.String())
	}

	serve(http.MethodGet, "/slow-body")
	if got, want := buf.String(), "slow: GET /slow-body 200 1.5s\n"; got != want {
		t.Errorf("slow GET without WriteHeader log = %q, want %q", got, want)
	}
}
