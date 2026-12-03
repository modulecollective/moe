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
)

// Exercise HTTP consumers with a child dispatched by the real production
// caller. The docket ride owns its own job, not the run it rides: that
// run's page and another run's close are independent of it.
func TestHeartbeatKeepsRunPagesAndCloseIndependent(t *testing.T) {
	root := t.TempDir()
	seedRun(t, root, "alpha", "ridden", "sdlc")
	seedRun(t, root, "alpha", "fix-it", "sdlc")
	writeCanvas(t, root, "alpha", "ridden", "design", "# design findings\n")
	bin := filepath.Join(t.TempDir(), "fake-moe")
	// Honor heartbeatTick's actual emit-file argument. The release file
	// keeps the sweep live until all requests have completed.
	script := `#!/bin/sh
set -eu
emit=
while [ "$#" -gt 0 ]; do
  if [ "$1" = "--emit-run" ]; then emit="$2"; fi
  shift
done
test -n "$emit"
printf 'alpha/ridden\n' > "$emit"
while [ ! -f "$emit.release" ]; do sleep 0.01; done
`
	if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	gate := &fakeHeartbeat{due: []string{"alpha"}}
	row := dash.Row{Project: "alpha", Run: "ridden", Note: "sdlc:design",
		Bucket: dash.BucketActiveRuns, When: time.Now()}
	calls := 0
	s := newTestServer(t, Options{
		Root: root, Dynamic: true, Heartbeat: gate, MoeBin: bin,
		GatherDash: func(string) ([]dash.Row, int, int, []int, error) {
			return []dash.Row{row}, 1, 1, nil, nil
		},
		GatherRunRow: func(p, slug string) (dash.Row, bool, error) {
			return row, p == "alpha" && slug == "ridden", nil
		},
		CanvasCheckout: func(_, _, _ string) (string, error) {
			return root, nil
		},
		RunStages: func(_, slug string) ([]string, error) {
			return []string{"design", "code", "test", "review", "push"}, nil
		},
		CloseRun: func(p, slug string, _ func(func() error) error) error {
			calls++
			if p != "alpha" || slug != "fix-it" {
				t.Errorf("CloseRun(%q, %q), want alpha/fix-it", p, slug)
			}
			return nil
		},
	})
	release := func() {
		t.Helper()
		if err := os.WriteFile(sweepRunPath(root, DocketSubject)+".release", nil, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	t.Cleanup(func() {
		release()
		if c, ok := s.children.get(heartbeatChildPrefix + DocketSubject); ok {
			waitFor(t, "final child settlement", c.isSettled)
		}
	})

	s.heartbeatTick()
	c, ok := s.children.get(heartbeatChildPrefix + DocketSubject)
	if !ok {
		t.Fatal("heartbeatTick did not register heartbeat:docket")
	}
	waitFor(t, "the child to name the run it rides", func() bool {
		body, err := os.ReadFile(sweepRunPath(root, DocketSubject))
		return err == nil && string(body) == "alpha/ridden\n"
	})
	if exited, _ := c.snapshot(); exited || c.isSettled() {
		t.Fatal("sweep exited before the HTTP requests")
	}
	s.heartbeatTick()
	if current, _ := s.children.get(heartbeatChildPrefix + DocketSubject); current != c {
		t.Fatal("a second tick replaced the live sweep")
	}

	get := func(path string) string {
		t.Helper()
		rr := httptest.NewRecorder()
		s.Handler().ServeHTTP(rr, httptest.NewRequest("GET", path, nil))
		if rr.Code != http.StatusOK {
			t.Fatalf("GET %s: status=%d body=%s", path, rr.Code, rr.Body.String())
		}
		return rr.Body.String()
	}
	body := get("/")
	if nav := htmlSection(t, body, `<div id="nav-status" data-live>`, "</div>"); !strings.Contains(nav, `href="/serve"`) || !strings.Contains(nav, ">Armed<") {
		t.Errorf("nav lost the serve status: %s", nav)
	}
	start := strings.Index(body, `href="/run/alpha/ridden"`)
	if start < 0 {
		t.Fatal("dash lost the ridden run's row")
	}
	end := strings.Index(body[start:], "</li>")
	if end < 0 || strings.Contains(body[start:start+end], `class="badge live"`) {
		t.Error("dash row should render without a child live badge")
	}
	body = get("/serve")
	for _, want := range []string{`class="serve-state">riding`, `href="/run/alpha/ridden"`} {
		if !strings.Contains(body, want) {
			t.Errorf("activity panel missing %q", want)
		}
	}
	body = get("/run/alpha/ridden")
	for _, want := range []string{"<h1>design findings</h1>", `href="/run/alpha/ridden/canvas/design"`} {
		if !strings.Contains(body, want) {
			t.Errorf("ridden run page missing %q", want)
		}
	}
	if line := htmlSection(t, body, `id="run-statusline" data-live>`, "</p>"); strings.Contains(line, `class="badge live"`) {
		t.Error("run status line should render without a child live badge")
	}
	if line := htmlSection(t, get("/run/alpha/fix-it"), `id="run-statusline" data-live>`, "</p>"); !strings.Contains(line, `<span class="status-label">Active</span>`) {
		t.Errorf("run without a dash row should show its stored status: %s", line)
	}

	// Closing another run must not retire or refuse for the project's
	// host job. This does not establish active-session close safety.
	rr := httptest.NewRecorder()
	s.Handler().ServeHTTP(rr, httptest.NewRequest("POST", "/run/alpha/fix-it/close", nil))
	if rr.Code != http.StatusSeeOther || rr.Header().Get("Location") != "/run/alpha/fix-it" || calls != 1 {
		t.Fatalf("close: status=%d location=%q calls=%d body=%s", rr.Code, rr.Header().Get("Location"), calls, rr.Body.String())
	}
	if current, _ := s.children.get(heartbeatChildPrefix + DocketSubject); current != c {
		t.Fatal("close removed the heartbeat job")
	}
	if exited, _ := c.snapshot(); exited {
		t.Fatal("close interrupted the heartbeat job")
	}

	release()
	waitFor(t, "sweep settlement", c.isSettled)
	if got := gate.cleanList(); len(got) != 1 || !got[0] {
		t.Fatalf("completed sweep callbacks=%v, want one clean sweep", got)
	}
	body = get("/serve")
	if !strings.Contains(body, `<span class="kind">exit`) || !strings.Contains(body, `href="/run/alpha/ridden"`) {
		t.Error("settled ride lost its exit event or run link")
	}
	s.heartbeatTick()
	next, ok := s.children.get(heartbeatChildPrefix + DocketSubject)
	if !ok || next == c {
		t.Fatal("a settled sweep blocked the next dispatch")
	}
	waitFor(t, "replacement sweep settlement", next.isSettled)
	if got := gate.cleanList(); len(got) != 2 || !got[1] {
		t.Fatalf("replacement sweep callbacks=%v, want two clean sweeps", got)
	}
}
