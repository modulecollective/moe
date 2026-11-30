package serve

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/modulecollective/moe/internal/dash"
	"github.com/modulecollective/moe/internal/git/gittest"
	"github.com/modulecollective/moe/internal/run"
	"github.com/modulecollective/moe/internal/servepause"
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
	body := getBody(t, s, "/")
	start := strings.Index(body, `id="pulse"`)
	end := strings.Index(body, `<span>active`)
	if start < 0 || end < start {
		t.Fatalf("no PULSE section above active:\n%s", body)
	}
	return body[start:end]
}

// The five-second refresh carries the header clock beside the cluster.
func TestRunStatusCarriesTheClock(t *testing.T) {
	s := pulseServer(t, true)
	var m map[string]any
	if err := json.Unmarshal([]byte(getBody(t, s, "/run-status")), &m); err != nil {
		t.Fatal(err)
	}
	if m["__clock"] != dash.Clock(time.Now()) && m["__clock"] != dash.Clock(time.Now().Add(-time.Minute)) {
		t.Fatalf("__clock = %v", m["__clock"])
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
	if _, err := servepause.Set(s.opts.Root, true, nil, time.Now); err != nil {
		t.Fatal(err)
	}
	if sec := pulseSection(t, s); strings.Count(sec, "new automatic sweeps paused") != 1 ||
		!strings.Contains(sec, `href="/run/_cabinet/pulse-7"`) || !strings.Contains(sec, "retry after") ||
		strings.Contains(sec, "<form") {
		t.Fatal(sec)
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
