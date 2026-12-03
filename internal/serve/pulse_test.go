package serve

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/modulecollective/moe/internal/dash"
	"github.com/modulecollective/moe/internal/git/gittest"
	"github.com/modulecollective/moe/internal/overrides"
	"github.com/modulecollective/moe/internal/run"
)

// pulseServer is a git-backed board whose gather shows one closed pulse
// run, so the section has a last pulse to link.
func pulseServer(t *testing.T, armed bool) *Server {
	t.Helper()
	gittest.SetupEnv(t)
	root := t.TempDir()
	seedRun(t, root, "alpha", "fix-it", "sdlc")
	now := time.Now()
	s := newTestServer(t, Options{
		Addr: "127.0.0.1:0",
		Root: root,
		GatherDash: func(string) ([]dash.Row, int, int, []int, error) {
			return []dash.Row{{Project: "_cabinet", Run: "pulse-7", Workflow: dash.PulseWorkflow,
				Bucket: dash.BucketCompletedRuns, When: now.Add(-12 * time.Minute)}}, 1, 0, nil, nil
		},
		Dynamic: armed,
	})
	gittest.InitAt(t, root)
	gittest.Run(t, root, "add", "-A")
	gittest.Commit(t, root, "seed")
	return s
}

func pulseSection(t *testing.T, s *Server) string {
	t.Helper()
	return strings.ToLower(htmlSection(t, getBody(t, s, "/"), `id="board-status" data-live>`, "</p>"))
}

// The nav's status block carries the box clock on every render, live
// refreshes included.
func TestRunStatusCarriesTheClock(t *testing.T) {
	s := pulseServer(t, true)
	body := getBody(t, s, "/?live=1")
	if !strings.Contains(body, `<time title="`+dash.Clock(time.Now())+`">`) && !strings.Contains(body, `<time title="`+dash.Clock(time.Now().Add(-time.Minute))+`">`) {
		t.Fatalf("nav status lacks the clock: %s", body)
	}
}

func TestPulseQuotaRunningAndPrimaryBrakes(t *testing.T) {
	s := pulseServer(t, true)
	now := time.Now()
	s.opts.SurveyAdmission = func(time.Time) run.SurveyAdmission {
		return run.SurveyAdmission{Backend: "claude", Reason: "quota exhausted", NotBefore: now.Add(time.Hour)}
	}
	if sec := pulseSection(t, s); !strings.Contains(sec, "retry after") {
		t.Fatal(sec)
	}
	if _, err := overrides.SetSweepsPaused(s.opts.Root, true, nil); err != nil {
		t.Fatal(err)
	}
	if sec := pulseSection(t, s); strings.Contains(sec, "automatic sweeps paused") ||
		!strings.Contains(sec, `href="/run/_cabinet/pulse-7"`) || !strings.Contains(sec, "retry after") ||
		strings.Contains(sec, "<form") {
		t.Fatal(sec)
	}
	// The sweep pause is serve's state: /serve says it, the Board does not.
	if st := strings.ToLower(htmlSection(t, getBody(t, s, "/serve"), `id="serve-status" data-live>`, "</p>")); strings.Count(st, "new automatic sweeps paused") != 1 {
		t.Fatal(st)
	}
	s.activity.recordSweepStart("_cabinet", now)
	if sec := pulseSection(t, s); !strings.Contains(sec, "survey running") || strings.Contains(sec, "retry after") {
		t.Fatal(sec)
	}
}

func TestRetiredPulseInputHTTPIsInert(t *testing.T) {
	s := pulseServer(t, false)
	const path = "projects/_cabinet/pulse-notes.json"
	const original = "legacy pending original; keep inert\n"
	gittest.WriteAndCommit(t, s.opts.Root, path, original, "retain old pulse input")
	head := gittest.HeadSHA(t, s.opts.Root)
	for _, url := range []string{"/", "/input"} {
		body := getBody(t, s, url)
		if strings.Contains(body, "legacy pending") || strings.Contains(body, "pulse-note-form") || strings.Contains(body, "/pulse/note") {
			t.Fatal("legacy input still surfaced", url)
		}
	}
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/pulse/note", strings.NewReader("text=new+input"))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	s.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("retired writer status %d: %s", rec.Code, rec.Body.String())
	}
	body, err := os.ReadFile(filepath.Join(s.opts.Root, path))
	if err != nil || string(body) != original || gittest.HeadSHA(t, s.opts.Root) != head {
		t.Fatal("legacy input mutated", err)
	}
	if !strings.Contains(getBody(t, s, "/"), "/run/_cabinet/pulse-7") {
		t.Fatal("last-sweep history disappeared")
	}
}
