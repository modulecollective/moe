package serve

import (
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/modulecollective/moe/internal/dash"
	"github.com/modulecollective/moe/internal/git/gittest"
	"github.com/modulecollective/moe/internal/overrides"
)

// panelServer is an armed serve with projects registered on disk (so the
// hub route resolves) and an activity record staged the way a live
// heartbeat would leave it: one project mid-sweep, one held by the gate,
// one with nothing to do, and a failed sweep in the ring carrying its
// output tail.
func panelServer(t *testing.T) *Server {
	t.Helper()
	root := t.TempDir()
	seedRun(t, root, "alpha", "fix-it", "sdlc")
	seedRun(t, root, "beta", "other", "sdlc")
	now := time.Now()
	s := newTestServer(t, Options{
		Addr: "127.0.0.1:0",
		Root: root,
		GatherDash: func() ([]dash.Row, int, int, error) {
			return nil, 2, 0, nil
		},
		// The fixture models a live heartbeat, so it is armed.
		Dynamic: true,
	})
	s.activity.recordTick(now.Add(-3*time.Minute), []HeartbeatDecision{
		{Project: "alpha", Ride: true, Reason: "the journal moved"},
		{Project: "beta", Held: true, Reason: "somebody is already inside the project"},
		{Project: "gamma", Reason: "a sweep already surveyed the current tip"},
	})
	s.activity.recordRideStart("alpha", now.Add(-3*time.Minute))
	s.activity.recordChildExit(heartbeatChildPrefix+"beta", now.Add(-40*time.Minute),
		errors.New("exit status 1"), "credit limit reached", "" /*run*/)
	return s
}

func getBody(t *testing.T, s *Server, path string) string {
	t.Helper()
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET %s = %d, want 200", path, rec.Code)
	}
	return rec.Body.String()
}

// TestTopLineIsTheClockAndTheClusterLivesInThePulseSection: every page's
// nav foot carries serve's state and the box clock; the Board's status line
// carries the serve status ahead of its sections, with no pause control;
// the trace stays on /serve.
func TestTopLineIsTheClockAndTheClusterLivesInThePulseSection(t *testing.T) {
	s := panelServer(t)
	for _, path := range []string{"/", "/projects/alpha", "/projects"} {
		body := getBody(t, s, path)
		nav := htmlSection(t, body, `<div id="nav-status" data-live>`, "</div>")
		if !strings.Contains(nav, ">Armed<") || !strings.Contains(nav, "<time title=") {
			t.Errorf("%s nav status lacks state or clock: %s", path, nav)
		}
		if strings.Contains(body, `id="serve-pause"`) {
			t.Errorf("%s carries the pause control", path)
		}
		for _, unwanted := range []string{"serve-panel", "the journal moved", "credit limit reached"} {
			if strings.Contains(body, unwanted) {
				t.Errorf("%s still carries %q — the trace belongs on /serve", path, unwanted)
			}
		}
		if path != "/" && strings.Contains(body, `id="board-status"`) {
			t.Errorf("%s renders the board status; only the Board does", path)
		}
	}
	body := getBody(t, s, "/")
	status, active := strings.Index(body, `id="board-status"`), strings.Index(body, `<section id="active"`)
	if status < 0 || active < status {
		t.Errorf("want the board status before active: %s", body)
	}
}

// TestServeClusterRendersUnarmed: "it's up but will never pulse" is
// exactly the confusion this exists to fix, so an unarmed serve says so
// in its status line and the nav rather than going quiet.
func TestServeClusterRendersUnarmed(t *testing.T) {
	s := newTestServer(t, Options{
		Addr: "127.0.0.1:0",
		Root: t.TempDir(),
		GatherDash: func() ([]dash.Row, int, int, error) {
			return nil, 0, 0, nil
		},
	})
	body := getBody(t, s, "/")
	if nav := htmlSection(t, body, `id="nav-status" data-live>`, "</div>"); !strings.Contains(nav, ">Unarmed<") || strings.Contains(nav, "Next ride") {
		t.Errorf("an unarmed serve should say so in the nav: %s", nav)
	}
	status := htmlSection(t, getBody(t, s, "/serve"), `id="serve-status" data-live>`, "</p>")
	if !strings.Contains(status, ">Unarmed<") || !strings.Contains(status, "Up ") {
		t.Errorf("an unarmed serve should say so in the serve status: %s", status)
	}
	if strings.Contains(status, "Next ride") {
		t.Error("an unarmed serve promised a sweep it will never run")
	}
}

// TestServePageCarriesTheWholeTrace: /serve is where the former panel
// went — status, every project worth a verdict, the ring, and a failed
// child's output tail behind its details.
func TestServePageCarriesTheWholeTrace(t *testing.T) {
	body := getBody(t, panelServer(t), "/serve")
	for _, want := range []string{
		"serve-panel",
		">Armed<",
		"Next ride ",
		"Last tick 3m ago",
		"riding",
		"the journal moved",
		"held",
		"somebody is already inside the project",
		"<summary>Output</summary>",
		"credit limit reached",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("/serve is missing %q", want)
		}
	}
}

// TestServePageSummarisesTheTrivial: the page that owns the trace is
// also the page that has to stay readable. A project with nothing to do
// is a tally mark, not a row restating "nothing to do", and its reason
// doesn't reach the tick line either.
func TestServePageSummarisesTheTrivial(t *testing.T) {
	body := getBody(t, panelServer(t), "/serve")
	if !strings.Contains(body, "1 quiet") {
		t.Error("/serve should collapse the quiet projects to a count")
	}
	if strings.Contains(body, "a sweep already surveyed the current tip") {
		t.Error("/serve still spells out a quiet project's reason")
	}
	if strings.Contains(body, "gamma") {
		t.Error("/serve still names a project with nothing to report")
	}
}

// TestServePageIsBoardWide: the hub's scoped trace is gone, so a project
// that only shows up in another project's tick still has to be findable
// here.
func TestServePageIsBoardWide(t *testing.T) {
	body := getBody(t, panelServer(t), "/serve")
	for _, want := range []string{"alpha", "beta"} {
		if !strings.Contains(body, want) {
			t.Errorf("/serve is missing project %q", want)
		}
	}
}

// TestServePageRendersAnAllQuietBoard: the near-idle case the design
// signed up for — "last tick 4m ago · 12 quiet" and little else. It must
// not read as the empty state, which means something different: no tick
// has ever run.
func TestServePageRendersAnAllQuietBoard(t *testing.T) {
	// Armed: the board this renders is a heartbeat-alive one.
	s := newTestServer(t, Options{Addr: "127.0.0.1:0", Root: t.TempDir(), Dynamic: true})
	s.activity.recordTick(time.Now().Add(-4*time.Minute), []HeartbeatDecision{
		{Project: "alpha", Reason: "a sweep already surveyed the current tip"},
		{Project: "beta", Reason: "no journal history yet"},
	})

	body := getBody(t, s, "/serve")
	if !strings.Contains(body, "Last tick 4m ago") || !strings.Contains(body, "2 quiet") {
		t.Error("/serve should say the heartbeat is alive and how much of the board is idle")
	}
	if strings.Contains(body, "No rides yet") {
		t.Error("/serve read as never-ticked on a board that ticked and found nothing")
	}
}

// TestServePageEmptyState: a serve that has never ticked renders a page
// that says so rather than a blank one.
func TestServePageEmptyState(t *testing.T) {
	s := newTestServer(t, Options{Addr: "127.0.0.1:0", Root: t.TempDir()})
	if body := getBody(t, s, "/serve"); !strings.Contains(body, "No rides yet") {
		t.Error("/serve should name its empty state")
	}
}

// TestServePageDoesNotReadTheStateFile: serve holds the record, so a round
// trip through its own snapshot would add a beat of lag for nothing. Proven
// by rendering with no file on disk at all.
func TestServePageDoesNotReadTheStateFile(t *testing.T) {
	s := panelServer(t)
	if _, ok, _ := ReadActivitySnapshot(s.opts.Root); ok {
		t.Fatal("fixture wrote a state file; this test needs none")
	}
	if body := getBody(t, s, "/serve"); !strings.Contains(body, "the journal moved") {
		t.Error("the page rendered nothing without a state file — it should render from memory")
	}
}

// TestServePanelLinksRidesToTheirRuns: the panel's job here is to stop
// the operator leaving /serve to hunt the dash for the run a ride took. Both halves render as links — the project row's
// sweep, and a ring event whose subject already names a run.
func TestServePanelLinksRidesToTheirRuns(t *testing.T) {
	s := panelServer(t)
	s.activity.recordRideRun("alpha", "alpha/old-run")
	s.activity.recordChildSpawn("alpha/fix-it", time.Now().Add(-2*time.Minute), "started")

	body := getBody(t, s, "/serve")
	for _, want := range []string{
		`<a class="slug" href="/run/alpha/old-run">alpha/old-run</a>`,
		`<a class="slug" href="/run/alpha/fix-it">alpha/fix-it</a>`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("/serve is missing %s", want)
		}
	}
	// A heartbeat subject serve knows no run for stays plain text: the
	// ring is append-only and a spawn event is pushed before the run
	// exists, so there is nothing to backfill.
	if strings.Contains(body, `href="/run/beta/`) {
		t.Errorf("/serve linked a heartbeat subject with no run behind it")
	}
	if !strings.Contains(body, "heartbeat:beta exited") {
		t.Errorf("/serve lost the unlinked subject's own line")
	}
}

// postForm drives a POST route through the handler the way a browser
// would submit one of the page's own forms.
func postForm(t *testing.T, s *Server, path, form string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(form))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, req)
	return rec
}

// gitPanelServer is panelServer over a git-backed root, so a settings
// route's commit lands. Separate because the panel's read-only tests have
// no use for a repo and the init costs a fork.
func gitPanelServer(t *testing.T) *Server {
	t.Helper()
	gittest.SetupEnv(t)
	s := panelServer(t)
	gittest.InitAt(t, s.opts.Root)
	gittest.Commit(t, s.opts.Root, "seed")
	gittest.Run(t, s.opts.Root, "add", "-A")
	gittest.Commit(t, s.opts.Root, "seed projects")
	return s
}

// A landed push is historical evidence, not routine dashboard chatter.
func TestServePanelQuietAfterPush(t *testing.T) {
	s := panelServer(t)
	before := serveExceptions(s.activity.panel(time.Now()))
	s.activity.recordPush(time.Now(), 2)
	if got := serveExceptions(s.activity.panel(time.Now())); !slices.Equal(got, before) {
		t.Errorf("push changed the exceptions: %q -> %q", before, got)
	}
	for _, path := range []string{"/", "/serve"} {
		if strings.Contains(getBody(t, s, path), "pushed just now") {
			t.Errorf("%s reports routine success", path)
		}
	}
}

// TestServePanelSpendsARowOnARefusedPush: trouble earns a row on /serve
// exactly as it does on the CLI, with git's own words. The root here is
// git-backed and ahead of a bare origin, because the failure only shows
// while commits are actually waiting — the ahead-count is what settles
// that, and it is read from git at render.
func TestServePanelSpendsARowOnARefusedPush(t *testing.T) {
	root, _ := pusherFixture(t)
	gittest.Commit(t, root, "journal: stranded")
	s := newTestServer(t, Options{Addr: "127.0.0.1:0", Root: root, Dynamic: true})

	now := time.Now()
	s.activity.recordPushFail(now.Add(-12*time.Minute),
		errors.New("git push: exit status 128 [rejected] main -> main non-fast-forward"),
		// A second of headroom: the handler takes its own clock reading a
		// hair after this one, and HumanDuration truncates — a flat 4m
		// would render as "3m" often enough to flake.
		now.Add(4*time.Minute+time.Second))

	if got := strings.Join(serveExceptions(s.activity.panel(now)), " · "); !strings.HasSuffix(got, "push failing 12m · 1 unpushed") {
		t.Errorf("exceptions = %q, want them to end with the refused push", got)
	}
	body := getBody(t, s, "/serve")
	for _, want := range []string{
		"origin", "push failing", "12m · 1 commit · retry in 4m", "non-fast-forward",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("/serve did not carry %q", want)
		}
	}
	// Same styling as a project in trouble — one look for one kind of
	// news, no new CSS.
	if !strings.Contains(body, `<span class="serve-state failed">push failing`) {
		t.Error("/serve rendered the refused push without the failed styling")
	}
}

// TestServePanelShowsAPausedOperation: a merge, pick, revert or rebase
// stopped in the root refuses every moe commit, so the board's PULSE line
// and /serve say so, read from git at render. The item sits before the
// origin count, which a paused merge leaves real; /serve spends a
// bureaucracy row above origin's with the way out. Aborting clears all
// three.
func TestServePanelShowsAPausedOperation(t *testing.T) {
	root, _ := pusherFixture(t)
	gittest.Pause(t, root, "merge", "side")
	s := newTestServer(t, Options{
		Addr: "127.0.0.1:0", Root: root, Dynamic: true,
		GatherDash: func() ([]dash.Row, int, int, error) {
			return nil, 0, 0, nil
		},
	})

	if got := strings.Join(serveExceptions(s.activity.panel(time.Now())), " · "); !strings.HasSuffix(got, "merge paused · 1 unpushed") {
		t.Errorf("exceptions = %q, want them to end with the pause then the queue", got)
	}
	if nav := htmlSection(t, getBody(t, s, "/"), `id="nav-status" data-live>`, "</div>"); !strings.Contains(nav, "Merge paused · 1 unpushed") {
		t.Errorf("nav status did not carry the pause then the queue:\n%s", nav)
	}
	body := getBody(t, s, "/serve")
	row := `<span class="slug">bureaucracy</span><span class="serve-state failed">merge paused</span><span class="note">moe commits refuse; git merge --continue or --abort</span>`
	if !strings.Contains(body, row) {
		t.Errorf("/serve did not spend the bureaucracy row:\n%s", body)
	}
	if !strings.Contains(htmlSection(t, body, `id="serve-status" data-live>`, "</p>"), "Merge paused · 1 unpushed") {
		t.Errorf("/serve status did not carry the item before the queue:\n%s", body)
	}

	gittest.Run(t, root, "merge", "--abort")
	if got := serveExceptions(s.activity.panel(time.Now())); slices.ContainsFunc(got, func(e string) bool { return strings.Contains(e, "paused") }) {
		t.Errorf("exceptions = %q after --abort", got)
	}
	for _, path := range []string{"/", "/serve"} {
		if strings.Contains(getBody(t, s, path), "merge paused") {
			t.Errorf("%s still shows the pause after --abort", path)
		}
	}
}

// TestServePanelOrdersTheRidePauseBeforeTheGitPause: the PULSE line is
// the CLI banner's tail byte for byte, so with every item present it
// reads serve status · sweep pause · Git pause · origin — the order
// internal/cli's TestDashBannerOrdersTheRidePauseBeforeTheGitPause pins
// on the terminal. An unreadable pause file keeps the same slot.
func TestServePanelOrdersTheRidePauseBeforeTheGitPause(t *testing.T) {
	root, _ := pusherFixture(t)
	// Before the Git pause: Set commits, and moe commits refuse while a
	// merge is paused.
	state, err := overrides.SetRidesPaused(root, true, nil)
	if err != nil {
		t.Fatal(err)
	}
	gittest.Pause(t, root, "merge", "side")
	s := newTestServer(t, Options{
		Addr: "127.0.0.1:0", Root: root, Dynamic: true,
		GatherDash: func() ([]dash.Row, int, int, error) {
			return nil, 0, 0, nil
		},
	})

	// Read off the rendered /serve status line: the page is the surface.
	pulseCluster := func() string {
		t.Helper()
		status := htmlSection(t, getBody(t, s, "/serve"), `id="serve-status" data-live>`, "</p>")
		return htmlSection(t, status, `<span class="status-detail">`, "</span>")
	}
	if got, want := pulseCluster(), " · "+sentence(state.PauseSummary())+" · merge paused · 2 unpushed"; !strings.HasSuffix(got, want) {
		t.Errorf("serve status = %q, want it to end with %q", got, want)
	}

	if err := os.WriteFile(filepath.Join(root, overrides.FileName), []byte("bad"), 0o644); err != nil {
		t.Fatal(err)
	}
	const want = " · Docket ride pause unavailable · merge paused · 2 unpushed"
	if got := pulseCluster(); !strings.HasSuffix(got, want) {
		t.Errorf("serve status = %q, want it to end with %q", got, want)
	}
}

// TestServePanelNamesAnUnusableHost: the withheld state reads "held" on
// every project, so /serve says why under its heading — and says nothing
// when the host is fine.
func TestServePanelNamesAnUnusableHost(t *testing.T) {
	s := panelServer(t)
	if body := getBody(t, s, "/serve"); strings.Contains(body, "rex host unusable") {
		t.Error("/serve names an unusable host on a serve whose host is fine")
	}
	s.activity.setHost("rex unusable", "rex host unusable: rex API revision 7 is older than 8")
	if body := getBody(t, s, "/serve"); !strings.Contains(body, "rex host unusable: rex API revision 7 is older than 8") {
		t.Errorf("/serve body lacks the host error:\n%s", body)
	}
}

type panelHeartbeat func() []HeartbeatDecision

func (f panelHeartbeat) Due(io.Writer) []HeartbeatDecision { return f() }

func TestServePanelShowsExhaustedRepair(t *testing.T) {
	const reason = "fix-it held — is pushed; waiting for operator input — 3 of 3 automatic CI repair attempts used"
	state := PRState{Run: "alpha/fix-it", PR: "https://example.com/pull/98", CI: PRCIFailed, RepairExhausted: true}
	gate := panelHeartbeat(func() []HeartbeatDecision {
		return []HeartbeatDecision{{Project: "alpha", Held: true, Reason: reason, PRStates: []PRState{state}}}
	})
	s := newTestServer(t, Options{Root: t.TempDir(), Dynamic: true, Heartbeat: gate})
	s.heartbeatTick()
	if body := getBody(t, s, "/serve"); !strings.Contains(body, reason) {
		t.Fatal("GET /serve omitted the held repair reason")
	}
	snapshot, ok, err := ReadActivitySnapshot(s.opts.Root)
	if !ok || err != nil || snapshot.PRStates(time.Now())[state.Run] != state {
		t.Fatalf("heartbeat observation: %+v, %v", snapshot, err)
	}
	t.Logf("heartbeat tick persisted %s; GET /serve rendered %q", state.Run, reason)
}
