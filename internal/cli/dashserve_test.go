package cli

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/modulecollective/moe/internal/git/gittest"
	"github.com/modulecollective/moe/internal/overrides"
	"github.com/modulecollective/moe/internal/project"
	"github.com/modulecollective/moe/internal/repolock"
	"github.com/modulecollective/moe/internal/serve"
)

// writeServeState plants a state file the way a running serve would.
func writeServeState(t *testing.T, root string, snap serve.ActivitySnapshot) {
	t.Helper()
	if err := os.MkdirAll(root+"/.moe", 0o755); err != nil {
		t.Fatal(err)
	}
	body, err := json.Marshal(snap)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(serve.ActivityPath(root), body, 0o644); err != nil {
		t.Fatal(err)
	}
}

// deadPid returns a pid that has certainly exited, so the stale-serve leg
// can be driven without guessing at an unused number.
func deadPid(t *testing.T) int {
	t.Helper()
	cmd := exec.Command("/bin/true")
	if err := cmd.Run(); err != nil {
		t.Fatal(err)
	}
	return cmd.Process.Pid
}

// serveCluster is what the banner's tail carries for this root.
func serveCluster(t *testing.T, root string, now time.Time) string {
	t.Helper()
	return readServeState(root).bannerCluster(now)
}

// serveIssues is what moe ui's Console logs for serve, one line each.
func serveIssues(t *testing.T, root string) string {
	t.Helper()
	return strings.Join(readServeState(root).issues(), "\n")
}

func TestQuotaDeferralDashRetainsFailureHistory(t *testing.T) {
	p := serve.ActivityProject{
		Project: "tele", SweptAt: time.Now(), SweepDeferred: true,
		Fails: 2, CoolTicks: 2, Decision: "deferred for quota until tomorrow",
	}
	if state, detail := serveProjectState(time.Now(), p); state != "deferred" || detail != p.Decision {
		t.Fatalf("state=%q detail=%q", state, detail)
	}
	st := serveState{ok: true, live: serveAlive, snap: serve.ActivitySnapshot{Projects: []serve.ActivityProject{p}}}
	if health := reportSlot(dashStatusReports(DashSnapshot{}, nil, st, DashFilter{}), "health"); health.State != "" {
		t.Fatalf("quota pacing reported as a failure: %+v", health)
	}
}

// TestDashSaysNothingWithoutAServe is the line budget's floor: an operator
// who doesn't run serve sees the dash they saw before this change —
// nothing below the banner and nothing in its tail.
func TestDashSaysNothingWithoutAServe(t *testing.T) {
	root, now := t.TempDir(), time.Now()
	if got := serveCluster(t, root, now); got != "" {
		t.Errorf("banner tail = %q with no serve running, want nothing at all", got)
	}
	if got := serveIssues(t, root); got != "" {
		t.Errorf("dash printed %q with no serve running, want nothing at all", got)
	}
}

// TestDashBannerCarriesAnArmedServe: the operator's three facts — may it
// pulse, how long has it been up, when does the next tick land — ride the
// banner's tail instead of a line of their own.
//
// The exact string is pinned because the web header renders the identical
// cluster (internal/serve's TestActivityPanelClusterMatchesTheCLIBanner
// holds the other half). Both sides route through dash.ServeCluster, and
// these two goldens are what say so.
func TestDashBannerCarriesAnArmedServe(t *testing.T) {
	root := t.TempDir()
	now := time.Now()
	writeServeState(t, root, serve.ActivitySnapshot{
		Pid: os.Getpid(), Armed: true,
		Started:  now.Add(-3*24*time.Hour - 2*time.Hour),
		NextTick: now.Add(3 * time.Minute),
	})

	if got, want := serveCluster(t, root, now), "serve armed · up 3d 2h · next 3m"; got != want {
		t.Errorf("banner tail = %q, want %q", got, want)
	}
	if got := serveIssues(t, root); got != "" {
		t.Errorf("a healthy quiet board spent %q below the banner, want nothing", got)
	}
}

// TestDashBannerOmitsAnUnscheduledSweep: an armed serve between ticks has
// no countdown to promise, so the fact is dropped rather than faked.
func TestDashBannerOmitsAnUnscheduledSweep(t *testing.T) {
	root := t.TempDir()
	now := time.Now()
	writeServeState(t, root, serve.ActivitySnapshot{
		Pid: os.Getpid(), Armed: true, Started: now.Add(-4 * time.Minute),
	})
	if got, want := serveCluster(t, root, now), "serve armed · up 4m"; got != want {
		t.Errorf("banner tail = %q, want %q", got, want)
	}
}

// TestDashBannerCarriesAnUnarmedServe: a serve that is up and will never
// pulse is the confusion this exists to fix, on this surface too.
func TestDashBannerCarriesAnUnarmedServe(t *testing.T) {
	root := t.TempDir()
	now := time.Now()
	writeServeState(t, root, serve.ActivitySnapshot{Pid: os.Getpid(), Started: now.Add(-time.Hour)})

	got := serveCluster(t, root, now)
	if want := "serve unarmed · up 1h 0m"; got != want {
		t.Errorf("banner tail = %q, want %q", got, want)
	}
	if strings.Contains(got, "next") {
		t.Errorf("banner tail = %q promised a sweep an unarmed serve never runs", got)
	}
}

// TestDashBannerCountsFailingProjects: the earned fourth fact. It
// summarises what the rows below detail, so a glance at the banner alone
// still says "something is wrong down there" — and stays silent when
// nothing is.
func TestDashBannerCountsFailingProjects(t *testing.T) {
	root := t.TempDir()
	now := time.Now()
	writeServeState(t, root, serve.ActivitySnapshot{
		Pid: os.Getpid(), Armed: true, Started: now.Add(-4 * time.Minute),
		NextTick: now.Add(15 * time.Minute),
		Projects: []serve.ActivityProject{
			// A live sweep is not a failure, even mid-cool-off: the row it
			// renders says "sweeping", and the count follows the rows.
			{Project: "sweeper", Sweep: true, CoolTicks: 1, SweepStarted: now.Add(-time.Minute)},
			{Project: "cooler", CoolTicks: 2, SweptAt: now.Add(-40 * time.Minute)},
			{Project: "faller", SweptAt: now.Add(-5 * time.Minute)},
			{Project: "quiet", Decision: "a sweep already surveyed the current tip"},
		},
	})
	if got, want := serveCluster(t, root, now), "serve armed · up 4m · next 15m · 2 failing"; got != want {
		t.Errorf("banner tail = %q, want %q", got, want)
	}
}

// TestDashShowsACrashedServe: clean shutdown removes the file, so a file
// naming a dead pid is a serve that died — which used to be indis-
// tinguishable from never having run one. It rides the same banner slot
// as every other state, and its stale project records stay unprinted.
func TestDashShowsACrashedServe(t *testing.T) {
	root := t.TempDir()
	now := time.Now()
	pid := deadPid(t)
	writeServeState(t, root, serve.ActivitySnapshot{
		Pid: pid, Armed: true, Started: now.Add(-time.Hour), WrittenAt: now.Add(-3 * time.Hour),
		Projects: []serve.ActivityProject{{Project: "faller", SweptAt: now.Add(-4 * time.Hour)}},
	})

	got := serveCluster(t, root, now)
	if want := fmt.Sprintf("serve dead (pid %d) · stale 3h 0m", pid); got != want {
		t.Errorf("banner tail = %q, want %q", got, want)
	}
	if strings.Contains(got, "armed") {
		t.Errorf("banner tail = %q, want a dead serve to stop claiming it will pulse", got)
	}
	if lines := serveIssues(t, root); lines != "" {
		t.Errorf("a dead serve printed %q from its stale records, want nothing", lines)
	}
}

// TestDashSpendsProjectLinesOnlyOnNoteworthyProjects is the rest of the
// budget: a quiet board stays quiet. A project earns a line when it is
// sweeping, cooling, or its last sweep died — and not otherwise.
func TestDashSpendsProjectLinesOnlyOnNoteworthyProjects(t *testing.T) {
	root := t.TempDir()
	now := time.Now()
	writeServeState(t, root, serve.ActivitySnapshot{
		Pid: os.Getpid(), Armed: true, Started: now.Add(-time.Hour), NextTick: now.Add(time.Minute),
		Projects: []serve.ActivityProject{
			{Project: "sweeper", Decision: "the journal moved", Sweep: true,
				SweepStarted: now.Add(-3 * time.Minute)},
			{Project: "cooler", Fails: 2, CoolTicks: 2, SweptAt: now.Add(-40 * time.Minute)},
			{Project: "faller", Decision: "the journal moved", SweptAt: now.Add(-5 * time.Minute)},
			{Project: "quiet", Decision: "a sweep already surveyed the current tip"},
			{Project: "cleanly", Decision: "the journal moved",
				SweptAt: now.Add(-time.Hour), SweepClean: true},
		},
	})

	got := serveIssues(t, root)
	for _, want := range []string{
		"serve: cooler sweep failed at " + now.Add(-40*time.Minute).Local().Format("15:04") + " (2 in a row)",
		"serve: faller sweep failed at ",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("serve issues are missing %q:\n%s", want, got)
		}
	}
	// A live sweep is routine, not an issue; nor is a quiet project.
	for _, unwanted := range []string{"sweeper", "quiet", "cleanly"} {
		if strings.Contains(got, unwanted) {
			t.Errorf("a project with nothing to report (%s) spent a line:\n%s", unwanted, got)
		}
	}
}

// TestDashSurvivesATruncatedStateFile: a dashboard that refused to draw
// because a monitor file was half-written would have the priorities
// backwards. The warning keeps its own line — it names a file, and that's
// a warning rather than status.
func TestDashSurvivesATruncatedStateFile(t *testing.T) {
	root := t.TempDir()
	now := time.Now()
	if err := os.MkdirAll(root+"/.moe", 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(serve.ActivityPath(root), []byte("{half"), 0o644); err != nil {
		t.Fatal(err)
	}
	got := serveIssues(t, root)
	if !strings.HasPrefix(got, "serve:") || strings.Count(got, "\n") != 0 {
		t.Errorf("serve lines = %q, want one warning line", got)
	}
	if tail := serveCluster(t, root, now); tail != "" {
		t.Errorf("banner tail = %q for an unreadable state file, want nothing", tail)
	}
}

// TestDashBannerCarriesTheModeCounts: modes are read off project.json
// rather than out of serve.json, so `moe project mode` shows up in `moe
// ui` on the next frame instead of the next tick — minutes of
// the dash disagreeing with the command just typed.
func TestDashBannerCarriesTheModeCounts(t *testing.T) {
	root := t.TempDir()
	now := time.Now()
	// The snapshot is deliberately the *pre-flip* one: serve only rewrites
	// it on its own events, so this is exactly the state a dash frame finds
	// seconds after the verb ran.
	writeServeState(t, root, serve.ActivitySnapshot{
		Pid: os.Getpid(), Armed: true,
		Started:  now.Add(-4 * time.Minute),
		NextTick: now.Add(12 * time.Minute),
	})
	writeProjectMetadata(t, root, &project.Metadata{
		ID: "alpha", Mode: "paused", Remote: "x", DefaultBranch: "main"})
	writeProjectMetadata(t, root, &project.Metadata{
		ID: "beta", Mode: "auto", Remote: "x", DefaultBranch: "main"})
	writeProjectMetadata(t, root, &project.Metadata{
		ID: "gamma", Remote: "x", DefaultBranch: "main"})

	want := "serve armed · up 4m · next 12m · 1 paused"
	if got := serveCluster(t, root, now); got != want {
		t.Errorf("banner tail = %q, want %q", got, want)
	}
}

// TestDashBannerSpendsNothingOnAnAllAutoBoard: the common case has to
// read exactly as it did before modes existed.
func TestDashBannerSpendsNothingOnAnAllAutoBoard(t *testing.T) {
	root := t.TempDir()
	now := time.Now()
	writeServeState(t, root, serve.ActivitySnapshot{
		Pid: os.Getpid(), Armed: true,
		Started:  now.Add(-4 * time.Minute),
		NextTick: now.Add(12 * time.Minute),
	})
	writeProjectMetadata(t, root, &project.Metadata{
		ID: "alpha", Remote: "x", DefaultBranch: "main"})

	if got, want := serveCluster(t, root, now), "serve armed · up 4m · next 12m"; got != want {
		t.Errorf("banner tail = %q, want %q", got, want)
	}
}

// TestDashWontCallAServeDeadItCannotSee is the incident this three-valued
// liveness exists for: an agent read the dash from a Bash sandbox, whose
// pid namespace does not contain the host serve's pid, and relayed
// "serve dead (pid 23970)" to an operator whose own terminal was showing
// "serve armed". The probe is unanswerable across the boundary, so the
// banner says so — and the rows stay, because they are the only view of
// serve that reader has.
func TestDashWontCallAServeDeadItCannotSee(t *testing.T) {
	root := t.TempDir()
	now := time.Now()
	writeServeState(t, root, serve.ActivitySnapshot{
		// A namespace that is certainly not ours, and a pid that is
		// certainly gone from ours — exactly what the sandbox sees.
		Pid: deadPid(t), PidNS: "pid:[1]", Armed: true,
		Started: now.Add(-2 * time.Hour), WrittenAt: now.Add(-3 * time.Minute),
		NextTick: now.Add(14 * time.Minute),
		Projects: []serve.ActivityProject{
			{Project: "sweeper", Decision: "the journal moved", Sweep: true,
				SweepStarted: now.Add(-time.Minute)},
			{Project: "deferrer", SweepDeferred: true, Decision: "deferred for quota"},
		},
	})

	got := serveCluster(t, root, now)
	if want := "serve unknown (sandbox) · written 3m ago"; got != want {
		t.Errorf("banner tail = %q, want %q", got, want)
	}
	// Neither claim is the reader's to make from here.
	for _, forbidden := range []string{"armed", "dead"} {
		if strings.Contains(got, forbidden) {
			t.Errorf("banner tail = %q, want no %q claim from a reader that can't see the pid", got, forbidden)
		}
	}
	if lines := serveIssues(t, root); !strings.Contains(lines, "serve: deferrer deferred — deferred for quota") {
		t.Errorf("serve issues = %q, want the rows an unknown serve still earns", lines)
	}
}

// TestDashStillCallsADeadServeDeadInItsOwnNamespace: the guard is a
// namespace comparison, not a blanket retreat from the probe. A reader
// looking at a serve that wrote from the same namespace it is reading
// in has real evidence, and a crashed serve must still read as crashed.
func TestDashStillCallsADeadServeDeadInItsOwnNamespace(t *testing.T) {
	self := repolock.PidNamespace()
	if self == "" {
		t.Skip("no pid namespace handle on this platform")
	}
	root := t.TempDir()
	now := time.Now()
	pid := deadPid(t)
	writeServeState(t, root, serve.ActivitySnapshot{
		Pid: pid, PidNS: self, Armed: true,
		Started: now.Add(-time.Hour), WrittenAt: now.Add(-3 * time.Hour),
	})

	got := serveCluster(t, root, now)
	if want := fmt.Sprintf("serve dead (pid %d) · stale 3h 0m", pid); got != want {
		t.Errorf("banner tail = %q, want %q", got, want)
	}
}

// aheadOfOriginRoot is a bureaucracy root whose main tracks a bare
// origin and holds n commits origin hasn't got — the shape the origin
// item reads. Every other test in this file uses a plain tempdir, where
// there is no upstream and the item is absent, which is what keeps them
// unchanged.
func aheadOfOriginRoot(t *testing.T, n int) string {
	t.Helper()
	root := t.TempDir()
	gittest.InitAt(t, root)
	gittest.Run(t, root, "checkout", "-b", "main")
	gittest.Commit(t, root, "seed")
	origin := gittest.InitBare(t)
	gittest.Run(t, root, "remote", "add", "origin", origin)
	gittest.Run(t, root, "push", "-u", "origin", "main")
	for i := range n {
		gittest.Commit(t, root, fmt.Sprintf("journal: %d", i))
	}
	return root
}

// TestDashCountsUnpushedWithoutAServe: the ahead-count is read from git,
// not from serve's record, so an operator who has never run serve still
// learns that their journal hasn't left the box. It is the only thing
// the tail carries in that state — there is no serve to describe.
func TestDashCountsUnpushedWithoutAServe(t *testing.T) {
	root, now := aheadOfOriginRoot(t, 1), time.Now()
	if got, want := serveCluster(t, root, now), "1 unpushed"; got != want {
		t.Errorf("banner tail = %q, want %q", got, want)
	}
	// It is a count, not an alarm: nothing is wrong yet, so nothing earns
	// a row.
	if got := serveIssues(t, root); got != "" {
		t.Errorf("dash printed %q below the banner for a plain backlog, want nothing", got)
	}
}

// Successful drains remain recorded, but no longer spend banner space.
func TestDashQuietAfterSync(t *testing.T) {
	root, now := aheadOfOriginRoot(t, 0), time.Now()
	writeServeState(t, root, serve.ActivitySnapshot{
		Pid: os.Getpid(), Armed: true,
		Started:  now.Add(-4 * time.Minute),
		LastPush: now.Add(-2 * time.Minute), LastPushCommits: 3,
	})
	if got, want := serveCluster(t, root, now), "serve armed · up 4m"; got != want {
		t.Errorf("banner tail = %q, want %q", got, want)
	}
}

// TestDashWontVouchForADeadServesPush: "pushed 2m ago" from a process
// that has since crashed is the one reading that sends the operator away
// happy while their journal sits on the box. A dead serve's record is as
// stale as its stamp, so the tail keeps its own "dead" headline and
// drops the claim.
func TestDashWontVouchForADeadServesPush(t *testing.T) {
	self := repolock.PidNamespace()
	if self == "" {
		t.Skip("no pid namespace handle on this platform")
	}
	root, now := aheadOfOriginRoot(t, 0), time.Now()
	pid := deadPid(t)
	writeServeState(t, root, serve.ActivitySnapshot{
		Pid: pid, PidNS: self, Armed: true,
		Started: now.Add(-time.Hour), WrittenAt: now.Add(-3 * time.Hour),
		LastPush: now.Add(-3 * time.Hour), LastPushCommits: 1,
	})
	got := serveCluster(t, root, now)
	if want := fmt.Sprintf("serve dead (pid %d) · stale 3h 0m", pid); got != want {
		t.Errorf("banner tail = %q, want %q", got, want)
	}
}

// TestDashSpendsARowOnARefusedPush: trouble earns a row, health doesn't
// — the same rule the project lines follow. The error text is the point:
// a rejected non-fast-forward and a dead network want different
// responses from the operator, and the banner's item can't say which.
func TestDashSpendsARowOnARefusedPush(t *testing.T) {
	root, now := aheadOfOriginRoot(t, 3), time.Now()
	writeServeState(t, root, serve.ActivitySnapshot{
		Pid: os.Getpid(), Armed: true,
		Started:          now.Add(-time.Hour),
		PushFailingSince: now.Add(-12 * time.Minute),
		PushError:        "git push: exit status 128 (fatal: could not read from remote)",
		PushRetryAt:      now.Add(4 * time.Minute),
	})

	if got, want := serveCluster(t, root, now),
		"serve armed · up 1h 0m · push failing 12m · 3 unpushed"; got != want {
		t.Errorf("banner tail = %q, want %q", got, want)
	}
	lines := serveIssues(t, root)
	for _, want := range []string{
		"serve: push failing since " + now.Add(-12*time.Minute).Local().Format("15:04"), "could not read from remote",
	} {
		if !strings.Contains(lines, want) {
			t.Errorf("serve lines = %q, want it to carry %q", lines, want)
		}
	}
}

// TestDashDropsAFailureOnceTheQueueIsEmpty: a landed push or a manual
// `moe sync` ends the outage as far as the operator is concerned, and a
// record serve hasn't rewritten yet must not keep crying about it. The
// ahead-count is what settles it, which is why it is read live.
func TestDashDropsAFailureOnceTheQueueIsEmpty(t *testing.T) {
	root, now := aheadOfOriginRoot(t, 0), time.Now()
	writeServeState(t, root, serve.ActivitySnapshot{
		Pid: os.Getpid(), Armed: true,
		Started:          now.Add(-time.Hour),
		PushFailingSince: now.Add(-12 * time.Minute),
		PushError:        "git push: exit status 128",
		LastPush:         now.Add(-20 * time.Minute),
	})
	if got := serveCluster(t, root, now); strings.Contains(got, "failing") {
		t.Errorf("banner tail = %q, want no failure with nothing left to push", got)
	}
	if got := serveIssues(t, root); got != "" {
		t.Errorf("dash printed %q for a failure with an empty queue, want nothing", got)
	}
}

// TestDashBannerNamesTheHost: where serve runs its jobs rides the banner
// after uptime, so an operator can tell serve found Rex before any sweep
// fires. An unusable one also earns the first row, with the reason —
// every project below it would otherwise only read "held".
func TestDashBannerNamesTheHost(t *testing.T) {
	root := t.TempDir()
	now := time.Now()
	writeServeState(t, root, serve.ActivitySnapshot{
		Pid: os.Getpid(), Armed: true, Host: "rex",
		Started:  now.Add(-4 * time.Minute),
		NextTick: now.Add(15 * time.Minute),
	})
	if got, want := serveCluster(t, root, now), "serve armed · up 4m · rex · next 15m"; got != want {
		t.Errorf("banner tail = %q, want %q", got, want)
	}
	if got := serveIssues(t, root); got != "" {
		t.Errorf("a usable host spent %q below the banner, want nothing", got)
	}

	writeServeState(t, root, serve.ActivitySnapshot{
		Pid: os.Getpid(), Armed: true, Host: "rex unusable",
		HostError: "rex API revision 7 is older than 8",
		Started:   now.Add(-4 * time.Minute),
		NextTick:  now.Add(15 * time.Minute),
		Projects:  []serve.ActivityProject{{Project: "alpha", SweptAt: now, SweepClean: false}},
	})
	if got, want := serveCluster(t, root, now), "serve armed · up 4m · rex unusable · next 15m · 1 failing"; got != want {
		t.Errorf("banner tail = %q, want %q", got, want)
	}
	lines := readServeState(root).issues()
	if len(lines) != 2 || lines[0] != "serve: host rex unusable — rex API revision 7 is older than 8" {
		t.Errorf("rows = %q, want the host row first, then the project", lines)
	}

	// A dead serve's line is its own sentence; the host is not on it.
	writeServeState(t, root, serve.ActivitySnapshot{Pid: deadPid(t), Armed: true, Host: "rex", WrittenAt: now})
	if got := serveCluster(t, root, now); strings.Contains(got, "rex") {
		t.Errorf("dead banner = %q, want no host on it", got)
	}
}

// TestDashShowsAPausedOperationWithoutAServe: a merge, pick, revert or
// rebase stopped in the root refuses every moe commit, so the board says so
// whether or not serve is running — no state file is planted here. The
// item rides beside the origin count rather than replacing it, because a
// paused merge still leaves real commits waiting; a rebase reads 0
// unpushed, so the pause is the only item. Aborting clears both.
func TestDashShowsAPausedOperationWithoutAServe(t *testing.T) {
	for _, tc := range []struct {
		op             []string
		cluster, issue string
	}{
		{[]string{"merge", "side"}, "merge paused · 2 unpushed",
			"git: merge paused in the bureaucracy; moe commits refuse until git merge --continue or --abort"},
		{[]string{"rebase", "main"}, "rebase paused",
			"git: rebase paused in the bureaucracy; moe commits refuse until git rebase --continue or --abort"},
	} {
		t.Run(tc.op[0], func(t *testing.T) {
			root, now := aheadOfOriginRoot(t, 1), time.Now()
			gittest.Pause(t, root, tc.op...)
			if got := serveCluster(t, root, now); got != tc.cluster {
				t.Errorf("banner tail = %q, want %q", got, tc.cluster)
			}
			if got := serveIssues(t, root); got != tc.issue {
				t.Errorf("console = %q, want %q", got, tc.issue)
			}
			gittest.Run(t, root, tc.op[0], "--abort")
			if got := serveCluster(t, root, now); strings.Contains(got, "paused") {
				t.Errorf("banner tail = %q after --abort, want no paused item", got)
			}
			if got := serveIssues(t, root); got != "" {
				t.Errorf("console = %q after --abort, want nothing", got)
			}
		})
	}
}

// TestDashBannerOrdersTheSweepPauseBeforeTheGitPause: with every item
// present the tail reads serve status · sweep pause · Git pause · origin.
// The web PULSE line is the same string (internal/serve's
// TestServePanelOrdersTheSweepPauseBeforeTheGitPause holds the other
// half), so the two goldens share a fixture shape and a suffix.
func TestDashBannerOrdersTheSweepPauseBeforeTheGitPause(t *testing.T) {
	root := aheadOfOriginRoot(t, 0)
	// Before the Git pause: Set commits, and moe commits refuse while a
	// merge is paused.
	state, err := overrides.SetSweepsPaused(root, true, nil)
	if err != nil {
		t.Fatal(err)
	}
	gittest.Pause(t, root, "merge", "side")
	now := time.Now()
	writeServeState(t, root, serve.ActivitySnapshot{Pid: os.Getpid(), Armed: true, Started: now.Add(-time.Hour)})

	if got, want := serveCluster(t, root, now), " · "+state.PauseSummary()+" · merge paused · 2 unpushed"; !strings.HasSuffix(got, want) {
		t.Errorf("banner tail = %q, want it to end with %q", got, want)
	}
}

// The pause is read from git, not from serve's record, so a dead serve's
// early return in issues() must not swallow it, and the serve pause and
// the Git pause keep their order on the tail.
func TestDashShowsAPausedOperationBesideADeadServe(t *testing.T) {
	root, now := gittest.InitSeeded(t), time.Now()
	gittest.Pause(t, root, "merge", "side")
	writeServeState(t, root, serve.ActivitySnapshot{Pid: deadPid(t), WrittenAt: now.Add(-time.Hour)})
	if got := serveCluster(t, root, now); !strings.HasSuffix(got, " · merge paused") || !strings.HasPrefix(got, "serve dead") {
		t.Errorf("banner tail = %q, want the dead serve then merge paused", got)
	}
	if got := serveIssues(t, root); !strings.Contains(got, "merge paused in the bureaucracy") {
		t.Errorf("console = %q, want the paused line despite the dead serve", got)
	}
}
