package serve

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/modulecollective/moe/internal/dash"
	"github.com/modulecollective/moe/internal/git/gittest"
	"github.com/modulecollective/moe/internal/project"
	"github.com/modulecollective/moe/internal/servepause"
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
		GatherDash: func(string) ([]dash.Row, int, int, []int, error) {
			return nil, 2, 0, nil, nil
		},
		// The fixture models a live heartbeat, so it is armed.
		Dynamic: true,
	})
	s.activity.recordTick(now.Add(-3*time.Minute), []HeartbeatDecision{
		{Project: "alpha", Sweep: true, Reason: "the journal moved"},
		{Project: "beta", Held: true, Reason: "somebody is already inside the project"},
		{Project: "gamma", Reason: "a sweep already surveyed the current tip"},
	})
	s.activity.recordSweepStart("alpha", now.Add(-3*time.Minute))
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

// TestTopLineIsTheClockAndTheClusterLivesInThePulseSection: every
// page's top line is the logo and the local date and time; the serve
// cluster moved to the dash's PULSE section, ahead of ACTIVE, and is
// gone from every other board's header. The trace stays on /serve.
func TestTopLineIsTheClockAndTheClusterLivesInThePulseSection(t *testing.T) {
	s := panelServer(t)
	panel := s.activity.panel(time.Now())
	for _, path := range []string{"/", "/projects/alpha", "/input"} {
		body := getBody(t, s, path)
		const clockMarkup = `<div class="banner-serve"><span data-clock>`
		sub := strings.Index(body, `<div class="banner-sub">`)
		clockPos := strings.Index(body, clockMarkup)
		menu := strings.Index(body, `class="menu"`)
		if sub < 0 || clockPos < 0 || menu < 0 || !(sub < clockPos && clockPos < menu) {
			t.Errorf("%s header order is banner, clock, menu", path)
		}
		header := body[:strings.Index(body, "</header>")]
		if strings.Contains(header, "data-serve-cluster") || strings.Contains(header, panel.Cluster) {
			t.Errorf("%s header still carries the serve cluster", path)
		}
		if strings.Contains(header, `id="serve-pause"`) {
			t.Errorf("%s menu still carries the pause control", path)
		}
		for _, unwanted := range []string{"serve-panel", "the journal moved", "credit limit reached"} {
			if strings.Contains(body, unwanted) {
				t.Errorf("%s still carries %q — the trace belongs on /serve", path, unwanted)
			}
		}
		if path != "/" && strings.Contains(body, "data-serve-cluster>") {
			t.Errorf("%s renders the serve cluster; only the dash and /serve do", path)
		}
	}
	body := getBody(t, s, "/")
	clusterMarkup := `<p class="pulse-status"><a href="/serve" data-serve-cluster>` + panel.Cluster + `</a>`
	pulse, cluster, active := strings.Index(body, `id="pulse"`), strings.Index(body, clusterMarkup),
		strings.Index(body, `<span>active`)
	if pulse < 0 || cluster < pulse || active < cluster || strings.Contains(body, `id="serve-pause"`) {
		t.Errorf("want the PULSE status before active and no pause form: %s", body)
	}
}

// TestServeClusterRendersUnarmed: "it's up but will never pulse" is
// exactly the confusion this exists to fix, so an unarmed serve says so
// in the header rather than going quiet.
func TestServeClusterRendersUnarmed(t *testing.T) {
	s := newTestServer(t, Options{
		Addr: "127.0.0.1:0",
		Root: t.TempDir(),
		GatherDash: func(string) ([]dash.Row, int, int, []int, error) {
			return nil, 0, 0, nil, nil
		},
	})
	body := getBody(t, s, "/")
	if !strings.Contains(body, "serve unarmed · up") {
		t.Error("an unarmed serve should say so in the dash header")
	}
	if strings.Contains(body, "· next ") {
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
		"armed",
		"next sweep in",
		"last tick 3m ago",
		"sweeping",
		"the journal moved",
		"held",
		"somebody is already inside the project",
		"<summary>output</summary>",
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
	if !strings.Contains(body, "last tick 4m ago") || !strings.Contains(body, "2 quiet") {
		t.Error("/serve should say the heartbeat is alive and how much of the board is idle")
	}
	if strings.Contains(body, "nothing yet — no tick has run") {
		t.Error("/serve read as never-ticked on a board that ticked and found nothing")
	}
}

// TestServePageEmptyState: a serve that has never ticked renders a page
// that says so rather than a blank one.
func TestServePageEmptyState(t *testing.T) {
	s := newTestServer(t, Options{Addr: "127.0.0.1:0", Root: t.TempDir()})
	if body := getBody(t, s, "/serve"); !strings.Contains(body, "nothing yet — no tick has run") {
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

// TestServePanelLinksSweepsToTheirRuns: the panel's job here is to stop
// the operator leaving /serve to hunt the dash for a `pulse-*` slug whose
// date roughly matches. Both halves render as links — the project row's
// sweep, and a ring event whose subject already names a run.
func TestServePanelLinksSweepsToTheirRuns(t *testing.T) {
	s := panelServer(t)
	s.activity.recordSweepRun("alpha", "pulse-2026-04-01")
	s.activity.recordChildSpawn("alpha/fix-it", time.Now().Add(-2*time.Minute), "started")

	body := getBody(t, s, "/serve")
	for _, want := range []string{
		`<a class="slug" href="/run/alpha/pulse-2026-04-01">pulse-2026-04-01</a>`,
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

// modeServer is panelServer over a git-backed root, so the mode route's
// commit lands. Separate because the panel's read-only tests have no use
// for a repo and the init costs a fork.
func modeServer(t *testing.T) *Server {
	t.Helper()
	gittest.SetupEnv(t)
	s := panelServer(t)
	gittest.InitAt(t, s.opts.Root)
	gittest.Commit(t, s.opts.Root, "seed")
	gittest.Run(t, s.opts.Root, "add", "-A")
	gittest.Commit(t, s.opts.Root, "seed projects")
	return s
}

// TestProjectModeRouteSetsAndBadgesTheProject: the hub's switch is the
// whole of the web-side brake, and what it writes is the same file the
// gate reads.
func TestProjectModeRouteSetsAndBadgesTheProject(t *testing.T) {
	s := modeServer(t)
	if rec := postForm(t, s, "/projects/alpha/mode", "mode=paused"); rec.Code != http.StatusSeeOther {
		t.Fatalf("POST /projects/alpha/mode = %d, want 303: %s", rec.Code, rec.Body.String())
	}
	mode, err := project.ReadMode(s.opts.Root, "alpha")
	if err != nil || mode != project.ModePaused {
		t.Fatalf("ReadMode after the click = %q, %v; want paused", mode, err)
	}
	// The hub renders the mode it now sits at as inert, and still offers
	// the other — the switch shows the state as much as it sets it.
	body := getBody(t, s, "/projects/alpha")
	assertTitled(t, body, "The survey leaves this project", "The next pick starts", "Finished runs push a branch", "Finished runs fast-forward")
	if !strings.Contains(body, `aria-disabled="true">paused<`) {
		t.Errorf("hub should render paused as the current, inert choice:\n%s", body)
	}
	if strings.Contains(body, `>safe<`) || strings.Contains(body, `value="safe"`) {
		t.Errorf("hub still offers the retired safe mode:\n%s", body)
	}
	for _, want := range []string{`value="auto"`} {
		if !strings.Contains(body, want) {
			t.Errorf("hub missing the %s submit:\n%s", want, body)
		}
	}
	// And back to auto, which is stored as absent rather than as a word.
	if rec := postForm(t, s, "/projects/alpha/mode", "mode=auto"); rec.Code != http.StatusSeeOther {
		t.Fatalf("POST mode=auto = %d, want 303: %s", rec.Code, rec.Body.String())
	}
	if mode, _ := project.ReadMode(s.opts.Root, "alpha"); mode != project.ModeAuto {
		t.Errorf("ReadMode after auto = %q, want auto", mode)
	}
}

// TestProjectModeRouteRejectsAnUnknownMode: a mode nobody recognises is
// exactly the case where guessing would arm the machine, so it 400s
// rather than normalizing.
func TestProjectModeRouteRejectsAnUnknownMode(t *testing.T) {
	s := modeServer(t)
	for _, form := range []string{"mode=", "mode=snooze", "mode=safe", "mode=SAFE", "mode=off"} {
		if rec := postForm(t, s, "/projects/alpha/mode", form); rec.Code != http.StatusBadRequest {
			t.Errorf("POST /projects/alpha/mode %q = %d, want 400", form, rec.Code)
		}
	}
	if mode, _ := project.ReadMode(s.opts.Root, "alpha"); mode != project.ModeAuto {
		t.Errorf("a rejected mode must not have been written: %q", mode)
	}
}

// TestProjectModeRouteWritesConfig: braking is not motion. The route
// writes config and spawns nothing, so it answers like any other
// journal-write route.
func TestProjectModeRouteWritesConfig(t *testing.T) {
	gittest.SetupEnv(t)
	root := t.TempDir()
	seedRun(t, root, "alpha", "fix-it", "sdlc")
	gittest.InitAt(t, root)
	gittest.Commit(t, root, "seed")
	gittest.Run(t, root, "add", "-A")
	gittest.Commit(t, root, "seed projects")
	s := newTestServer(t, Options{Addr: "127.0.0.1:0", Root: root,
		GatherDash: func(string) ([]dash.Row, int, int, []int, error) {
			return nil, 1, 0, nil, nil
		}})
	if rec := postForm(t, s, "/projects/alpha/mode", "mode=paused"); rec.Code != http.StatusSeeOther {
		t.Fatalf("POST mode = %d, want 303: %s", rec.Code, rec.Body.String())
	}
	if mode, _ := project.ReadMode(root, "alpha"); mode != project.ModePaused {
		t.Errorf("ReadMode = %q, want paused", mode)
	}
}

// TestModeCountsRideTheHeaderCluster: the boards' whole spend on the
// modes is a count in the serve cluster — the dash's PULSE line and
// /serve — and only when something deviates.
func TestModeCountsRideTheHeaderCluster(t *testing.T) {
	s := modeServer(t)
	for _, path := range []string{"/", "/projects/alpha", "/serve"} {
		if body := getBody(t, s, path); strings.Contains(body, " paused") {
			t.Errorf("an all-auto board must spend nothing on modes: %s\n%s", path, body)
		}
	}
	if rec := postForm(t, s, "/projects/alpha/mode", "mode=paused"); rec.Code != http.StatusSeeOther {
		t.Fatal(rec.Body.String())
	}
	if rec := postForm(t, s, "/projects/beta/mode", "mode=paused"); rec.Code != http.StatusSeeOther {
		t.Fatal(rec.Body.String())
	}
	for _, path := range []string{"/", "/serve"} {
		body := getBody(t, s, path)
		if !strings.Contains(body, "2 paused") {
			t.Errorf("%s header missing the mode counts:\n%s", path, body)
		}
	}
}

// TestServePanelBadgesADeviantProject: a project that earns a row says
// what mode it is in; an auto one says nothing, so an all-auto board
// reads exactly as it did before modes existed.
func TestServePanelBadgesADeviantProject(t *testing.T) {
	s := modeServer(t)
	if body := getBody(t, s, "/serve"); strings.Contains(body, `class="badge mode"`) {
		t.Errorf("an all-auto board should carry no mode badge:\n%s", body)
	}
	// beta is the panel's held row, so it earns a line to badge.
	if rec := postForm(t, s, "/projects/beta/mode", "mode=paused"); rec.Code != http.StatusSeeOther {
		t.Fatal(rec.Body.String())
	}
	if body := getBody(t, s, "/serve"); !strings.Contains(body, `<span class="badge mode">paused</span>`) {
		t.Errorf("/serve should badge beta as paused:\n%s", body)
	}
}

// A landed push is historical evidence, not routine dashboard chatter.
func TestServePanelQuietAfterPush(t *testing.T) {
	s := panelServer(t)
	before := s.activity.panel(time.Now()).Cluster
	s.activity.recordPush(time.Now(), 2)
	if got := s.activity.panel(time.Now()).Cluster; got != before {
		t.Errorf("push changed cluster: %q -> %q", before, got)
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

	if got := s.activity.panel(now).Cluster; !strings.HasSuffix(got, " · push failing 12m · 1 unpushed") {
		t.Errorf("cluster = %q, want it to end with the refused push", got)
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
		GatherDash: func(string) ([]dash.Row, int, int, []int, error) {
			return nil, 0, 0, nil, nil
		},
	})

	cluster := s.activity.panel(time.Now()).Cluster
	if !strings.HasSuffix(cluster, " · merge paused · 1 unpushed") {
		t.Errorf("cluster = %q, want it to end with the pause then the queue", cluster)
	}
	if body := getBody(t, s, "/"); !strings.Contains(body, "data-serve-cluster>"+cluster+"</a>") {
		t.Errorf("dash PULSE line did not carry %q:\n%s", cluster, body)
	}
	body := getBody(t, s, "/serve")
	row := `<span class="slug">bureaucracy</span>
        <span class="serve-state failed">merge paused</span>
        <span class="note">moe commits refuse; git merge --continue or --abort</span>`
	if !strings.Contains(body, row) {
		t.Errorf("/serve did not spend the bureaucracy row:\n%s", body)
	}
	if !strings.Contains(body, " · merge paused · 1 unpushed)</span>") {
		t.Errorf("/serve header did not carry the item before the queue:\n%s", body)
	}

	gittest.Run(t, root, "merge", "--abort")
	if got := s.activity.panel(time.Now()).Cluster; strings.Contains(got, "paused") {
		t.Errorf("cluster = %q after --abort", got)
	}
	for _, path := range []string{"/", "/serve"} {
		if strings.Contains(getBody(t, s, path), "merge paused") {
			t.Errorf("%s still shows the pause after --abort", path)
		}
	}
}

// TestServePanelOrdersTheSweepPauseBeforeTheGitPause: the PULSE line is
// the CLI banner's tail byte for byte, so with every item present it
// reads serve status · sweep pause · Git pause · origin — the order
// internal/cli's TestDashBannerOrdersTheSweepPauseBeforeTheGitPause pins
// on the terminal. An unreadable pause file keeps the same slot.
func TestServePanelOrdersTheSweepPauseBeforeTheGitPause(t *testing.T) {
	root, _ := pusherFixture(t)
	// Before the Git pause: Set commits, and moe commits refuse while a
	// merge is paused.
	state, err := servepause.Set(root, true, nil, time.Now)
	if err != nil {
		t.Fatal(err)
	}
	gittest.Pause(t, root, "merge", "side")
	s := newTestServer(t, Options{
		Addr: "127.0.0.1:0", Root: root, Dynamic: true,
		GatherDash: func(string) ([]dash.Row, int, int, []int, error) {
			return nil, 0, 0, nil, nil
		},
	})

	// Read off the rendered board: the page is the surface, and it is
	// where the two assembly steps used to meet.
	pulseCluster := func() string {
		t.Helper()
		return htmlSection(t, getBody(t, s, "/"), "data-serve-cluster>", "</a>")
	}
	if got, want := pulseCluster(), " · "+state.Summary(time.Now())+" · merge paused · 2 unpushed"; !strings.HasSuffix(got, want) {
		t.Errorf("PULSE line = %q, want it to end with %q", got, want)
	}

	if err := os.WriteFile(filepath.Join(root, servepause.FileName), []byte("bad"), 0o644); err != nil {
		t.Fatal(err)
	}
	const want = " · automatic sweep pause unavailable · merge paused · 2 unpushed"
	if got := pulseCluster(); !strings.HasSuffix(got, want) {
		t.Errorf("PULSE line = %q, want it to end with %q", got, want)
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
