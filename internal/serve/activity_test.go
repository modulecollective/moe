package serve

import (
	"errors"
	"os"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"
)

func testActivity(t *testing.T, now time.Time, armed bool) *activity {
	return newActivity(t.TempDir(), 4242, "127.0.0.1:4242", armed, now)
}

// TestActivityRecordsEveryVerdictNotJustTheRides is the whole point of
// widening the Due seam: the gate's stand-down reasons used to go to
// stderr and die there, which is why four heartbeat bugs had to be
// diagnosed by inferring invisible cursor state.
func TestActivityRecordsEveryVerdictNotJustTheRides(t *testing.T) {
	now := time.Now()
	a := testActivity(t, now, true)
	a.recordTick(now, []HeartbeatDecision{
		{Project: "moe", Ride: true, Reason: "the journal moved"},
		{Project: "bureaucracy", Reason: "a sweep already surveyed the current tip"},
	})

	snap := a.snapshot(now)
	if len(snap.Projects) != 2 {
		t.Fatalf("snapshot has %d projects, want both the swept and the quiet one", len(snap.Projects))
	}
	// Sorted by id, so bureaucracy leads.
	if got := snap.Projects[0]; got.Project != "bureaucracy" || got.Ride ||
		got.Decision != "a sweep already surveyed the current tip" {
		t.Errorf("quiet project = %+v, want the stand-down reason recorded", got)
	}
	if got := snap.Projects[1]; got.Project != "moe" || !got.Ride || got.Decision != "the journal moved" {
		t.Errorf("swept project = %+v, want the sweep reason recorded", got)
	}
}

// A project the next tick no longer names has no verdict: on 2026-12-03 a
// telomere hold ("is pushed; PR is not open or could not be read") stayed
// on /serve after the PR merged and its entry left the docket. A project
// with a ride on record keeps that record; a tick that stood down with no
// decisions changes nothing.
func TestActivityDropsVerdictsATickNoLongerNames(t *testing.T) {
	now := time.Now()
	a := testActivity(t, now, true)
	a.recordTick(now, []HeartbeatDecision{
		{Project: DocketSubject, Reason: "riding: moe/a"},
		{Project: "telomere", Held: true, Reason: "fix held — is pushed; PR is not open or could not be read"},
		{Project: "moe", Reason: "a riding"},
	})
	a.recordRideStart("moe", now)
	a.recordTick(now, nil)
	if got := len(a.snapshot(now).Projects); got != 3 {
		t.Fatalf("a stand-down tick changed the verdicts: %d projects", got)
	}
	a.recordTick(now.Add(time.Minute), []HeartbeatDecision{{Project: DocketSubject, Reason: "the docket is empty"}})
	snap := a.snapshot(now)
	var ids []string
	for _, p := range snap.Projects {
		ids = append(ids, p.Project)
		if p.Project == "moe" && (p.Decision != "" || p.RideStarted.IsZero()) {
			t.Errorf("moe should keep its ride and lose its verdict: %+v", p)
		}
	}
	if !slices.Equal(ids, []string{DocketSubject, "moe"}) {
		t.Fatalf("projects after the tick = %v, want the docket and moe's ride record only", ids)
	}
	for _, line := range a.panel(now).Projects {
		if line.Project == "telomere" || strings.Contains(line.Reason, "PR is not open") {
			t.Errorf("the panel still shows the dropped hold: %+v", line)
		}
	}
}

// TestActivityCoolOffOverridesTheGatesReason: the gate wanted the project
// swept and the ticker's backoff held it. Leaving the gate's reason
// standing would render "riding — the journal moved" for a project
// doing nothing of the kind.
func TestActivityCoolOffOverridesTheGatesReason(t *testing.T) {
	now := time.Now()
	a := testActivity(t, now, true)
	a.recordTick(now, []HeartbeatDecision{{Project: "moe", Ride: true, Reason: "the journal moved"}})
	a.recordSkip("moe", "cooling off after 2 failure(s)", false, 2, 1)

	p := a.snapshot(now).Projects[0]
	if p.Ride {
		t.Error("a project held by the cool-off must not read as swept")
	}
	if !strings.Contains(p.Decision, "cooling off") {
		t.Errorf("decision = %q, want the cool-off named", p.Decision)
	}
	if p.Fails != 2 || p.CoolTicks != 1 {
		t.Errorf("fails/cool = %d/%d, want 2/1", p.Fails, p.CoolTicks)
	}
	if !p.Cooling() {
		t.Error("Cooling() should report the outstanding cool-off")
	}
}

// TestActivityRideLifecycle walks one sweep: start marks the project
// live, exit clears that and records the outcome.
func TestActivityRideLifecycle(t *testing.T) {
	now := time.Now()
	a := testActivity(t, now, true)
	a.recordRideStart("moe", now)
	if p := a.snapshot(now).Projects[0]; !p.Riding() {
		t.Fatalf("project = %+v, want a live sweep", p)
	}
	a.recordRideEnd("moe", now.Add(time.Minute), false /*failed*/, 1, 1)

	p := a.snapshot(now).Projects[0]
	if p.Riding() {
		t.Error("a finished sweep must stop reading as live")
	}
	if !p.Failed() {
		t.Error("Failed() should report the dead sweep")
	}
}

// TestActivityFailedNeedsAFinishedRide: RideClean is false on a
// zero-valued record, so a project that has never swept must not read as
// one whose sweep died.
func TestActivityFailedNeedsAFinishedRide(t *testing.T) {
	var p ActivityProject
	if p.Failed() {
		t.Error("a project with no finished sweep reads as failed")
	}
}

// TestActivityRingIsBounded: the record is a monitor, not a log. It has
// to survive a serve left running for weeks without growing.
func TestActivityRingIsBounded(t *testing.T) {
	now := time.Now()
	a := testActivity(t, now, true)
	for i := range activityRing * 3 {
		a.recordChildSpawn("alpha/run", now.Add(time.Duration(i)*time.Second), "started")
	}
	if got := len(a.events); got != activityRing {
		t.Errorf("ring holds %d events, want it capped at %d", got, activityRing)
	}
}

// TestActivityQuietTicksDoNotEvictAFailure: the ring's job is to reach
// past the last thing that went wrong. A sweep that dies at night must
// still be on the page the next morning, however many quiet ticks the
// heartbeat ran in between.
func TestActivityQuietTicksDoNotEvictAFailure(t *testing.T) {
	start := time.Now().Add(-25 * time.Hour)
	a := testActivity(t, start, true)
	a.recordChildExit(heartbeatChildPrefix+"moe", start, errors.New("exit status 1"), "credit limit reached", "" /*run*/)
	at := start
	for range int(24 * time.Hour / heartbeatInterval) {
		at = at.Add(heartbeatInterval)
		a.recordTick(at, []HeartbeatDecision{{Project: "moe", Reason: "a sweep already surveyed the current tip"}})
	}

	vm := a.panel(at)
	if len(vm.Events) != 1 || !vm.Events[0].Failed || vm.Events[0].Tail == "" {
		t.Errorf("panel events = %+v, want the failed exit and its tail a day of quiet ticks later", vm.Events)
	}
}

// TestActivityRepeatedHoldDoesNotEvictAFailure: a hold that outlasts
// fifty ticks used to fill the ring with the same line and push the
// failure out — the clock setting the ring's reach, which quiet ticks
// were already kept from doing. Repeats fold into one entry that dates
// itself by the last tick and counts back to the first.
func TestActivityRepeatedHoldDoesNotEvictAFailure(t *testing.T) {
	start := time.Now().Add(-25 * time.Hour)
	a := testActivity(t, start, true)
	a.recordChildExit(heartbeatChildPrefix+"moe", start, errors.New("exit status 1"), "credit limit reached", "" /*run*/)
	at := start
	for range int(24 * time.Hour / heartbeatInterval) {
		at = at.Add(heartbeatInterval)
		a.recordTick(at, []HeartbeatDecision{
			{Project: "moe", Held: true, Reason: "somebody is already inside the project"},
			{Project: "alpha", Reason: "a sweep already surveyed the current tip"},
		})
	}

	if len(a.events) != 2 {
		t.Fatalf("ring holds %d events, want the failed exit and one folded hold", len(a.events))
	}
	vm := a.panel(at.Add(10 * time.Minute))
	if len(vm.Events) != 2 {
		t.Fatalf("panel events = %+v, want two", vm.Events)
	}
	if ex := vm.Events[1]; !ex.Failed || ex.Tail != "credit limit reached" {
		t.Errorf("exit row = %+v, want the failed exit and its tail a day of holds later", ex)
	}
	tick := vm.Events[0]
	if tick.When != "10m ago" {
		t.Errorf("tick when = %q, want the last tick it folded", tick.When)
	}
	n := int(24 * time.Hour / heartbeatInterval)
	want := "moe held — somebody is already inside the project · 1 quiet · " +
		strconv.Itoa(n) + " ticks, first 1d ago"
	if tick.Text != want {
		t.Errorf("tick text = %q, want %q", tick.Text, want)
	}
}

// TestActivityDifferentNewsDoesNotFold: only a repeat folds. A changed
// reason, the same hold on another project, or a sweep landing between
// two holds is news, and each gets its own entry.
func TestActivityDifferentNewsDoesNotFold(t *testing.T) {
	now := time.Now()
	hold := HeartbeatDecision{Project: "moe", Held: true, Reason: "somebody is already inside the project"}
	for _, tc := range []struct {
		name   string
		replay func(a *activity, at time.Time)
		want   int
	}{
		{
			name: "a different reason",
			replay: func(a *activity, at time.Time) {
				a.recordTick(at, []HeartbeatDecision{{Project: "moe", Held: true, Reason: "rex is unreachable"}})
			},
			want: 2,
		},
		{
			name: "the same hold on another project",
			replay: func(a *activity, at time.Time) {
				a.recordTick(at, []HeartbeatDecision{{Project: "alpha", Held: true, Reason: hold.Reason}})
			},
			want: 2,
		},
		{
			name: "a spawn in between",
			replay: func(a *activity, at time.Time) {
				a.recordChildSpawn(heartbeatChildPrefix+"alpha", at, "started")
				a.recordTick(at.Add(time.Second), []HeartbeatDecision{hold})
			},
			want: 3,
		},
		{
			// The control: a plain repeat does fold, so the cases above
			// fail on the comparison rather than on the fixture.
			name:   "the same hold again",
			replay: func(a *activity, at time.Time) { a.recordTick(at, []HeartbeatDecision{hold}) },
			want:   1,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := testActivity(t, now, true)
			a.recordTick(now, []HeartbeatDecision{hold})
			tc.replay(a, now.Add(heartbeatInterval))
			if len(a.events) != tc.want {
				t.Errorf("ring holds %d events, want %d", len(a.events), tc.want)
			}
		})
	}
}

// TestActivityNextTickIsExactBeforeTheFirstTick: the ticker is
// fixed-cadence and starts with the listener, so "next sweep in 12m" is
// answerable from the moment serve is up — "armed, nothing swept yet" is
// a different answer from "no serve at all".
func TestActivityNextTickIsExactBeforeTheFirstTick(t *testing.T) {
	now := time.Now()
	a := testActivity(t, now, true)
	if got := a.snapshot(now).NextTick; !got.Equal(now.Add(heartbeatInterval)) {
		t.Errorf("next tick = %v, want the process start plus one interval", got)
	}

	tick := now.Add(5 * time.Minute)
	a.recordTick(tick, nil)
	if got := a.snapshot(tick).NextTick; !got.Equal(tick.Add(heartbeatInterval)) {
		t.Errorf("next tick = %v, want the last tick plus one interval", got)
	}
}

// TestActivityUnarmedServeHasNoNextTick: an unarmed serve never ticks, so
// promising a sweep would be a lie. The strip still renders — "it's up but
// will never pulse" is exactly the confusion being fixed.
func TestActivityUnarmedServeHasNoNextTick(t *testing.T) {
	now := time.Now()
	a := testActivity(t, now, false)
	if got := a.snapshot(now).NextTick; !got.IsZero() {
		t.Errorf("next tick = %v on an unarmed serve, want none", got)
	}
	if vm := a.panel(now); vm.Armed || vm.NextRide != "" {
		t.Errorf("panel = %+v, want unarmed with no countdown", vm)
	}
}

// TestActivityStateFileRoundTrips is the CLI transport: serve writes,
// the CLI reads, and a clean shutdown takes the file with it — which
// is what makes a file left behind mean "crashed".
func TestActivityStateFileRoundTrips(t *testing.T) {
	root := t.TempDir()
	now := time.Now()

	if _, ok, err := ReadActivitySnapshot(root); ok || err != nil {
		t.Fatalf("read with no file = (%v, %v), want (false, nil) — a dash with no serve must stay as it was", ok, err)
	}

	a := testActivity(t, now, true)
	a.recordTick(now, []HeartbeatDecision{{Project: "moe", Ride: true, Reason: "the journal moved"}})
	if err := writeSnapshot(root, a.snapshot(now)); err != nil {
		t.Fatalf("writeSnapshot: %v", err)
	}

	got, ok, err := ReadActivitySnapshot(root)
	if err != nil || !ok {
		t.Fatalf("read after write = (%v, %v), want a snapshot", ok, err)
	}
	if got.Pid != 4242 || !got.Armed || len(got.Projects) != 1 || got.Projects[0].Decision != "the journal moved" {
		t.Errorf("snapshot = %+v, want the record it was written from", got)
	}
	if got.NextTick.IsZero() || got.WrittenAt.IsZero() {
		t.Errorf("snapshot = %+v, want the tick clock and the write stamp to survive JSON", got)
	}

	if err := removeSnapshot(root); err != nil {
		t.Fatalf("removeSnapshot: %v", err)
	}
	if _, ok, _ := ReadActivitySnapshot(root); ok {
		t.Error("the state file survived a clean shutdown")
	}
	// Idempotent: shutdown can race a hand-removed file.
	if err := removeSnapshot(root); err != nil {
		t.Errorf("second removeSnapshot: %v", err)
	}
}

// TestActivityStateFileStaysOutOfGit: `.moe/` carries a `*` gitignore, and
// a running serve rewriting a file every few minutes must not dirty the
// operator's tree.
func TestActivityStateFileStaysOutOfGit(t *testing.T) {
	root := t.TempDir()
	if err := writeSnapshot(root, testActivity(t, time.Now(), true).snapshot(time.Now())); err != nil {
		t.Fatal(err)
	}
	body, err := os.ReadFile(root + "/.moe/.gitignore")
	if err != nil {
		t.Fatalf("no gitignore beside the state file: %v", err)
	}
	if strings.TrimSpace(string(body)) != "*" {
		t.Errorf(".moe/.gitignore = %q, want the catch-all", string(body))
	}
}

// TestActivityStateFileRejectsGarbage: a truncated write is worth a word
// on the dash rather than a silently missing panel.
func TestActivityStateFileRejectsGarbage(t *testing.T) {
	root := t.TempDir()
	if err := os.MkdirAll(root+"/.moe", 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(ActivityPath(root), []byte("{not json"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, _, err := ReadActivitySnapshot(root); err == nil {
		t.Error("an unparseable state file read clean")
	}
}

// TestActivityPanelPrecedence: what the operator needs first wins the
// line. A live sweep beats a cool-off beats a dead last sweep beats a
// hold; quiet earns no line at all.
func TestActivityPanelPrecedence(t *testing.T) {
	now := time.Now()
	for _, tc := range []struct {
		name  string
		setup func(a *activity)
		// held stages a gate hold ahead of setup, so the case proves the
		// state under test outranks it rather than merely coexisting.
		held bool
		want string
	}{
		{
			name: "sweeping wins over a cool-off",
			setup: func(a *activity) {
				a.recordRideEnd("moe", now.Add(-time.Hour), false, 1, 1)
				a.recordRideStart("moe", now.Add(-3*time.Minute))
			},
			want: "riding",
		},
		{
			name:  "cooling wins over a dead last sweep",
			setup: func(a *activity) { a.recordRideEnd("moe", now.Add(-time.Hour), false, 1, 2) },
			want:  "cooling",
		},
		{
			name:  "a dead sweep with no cool-off left",
			setup: func(a *activity) { a.recordRideEnd("moe", now.Add(-time.Hour), false, 1, 0) },
			want:  "failed",
		},
		{
			// A stand-down that names something outside the machine is the
			// one quiet worth a row: an operator can act on it.
			name: "a held sweep earns its row",
			setup: func(a *activity) {
				a.recordTick(now, []HeartbeatDecision{
					{Project: "moe", Held: true, Reason: "somebody is already inside the project"},
				})
			},
			want: "held",
		},
		{
			name:  "a dead sweep outranks a hold",
			setup: func(a *activity) { a.recordRideEnd("moe", now.Add(-time.Hour), false, 1, 0) },
			held:  true,
			want:  "failed",
		},
		{
			name:  "a clean sweep is quiet",
			setup: func(a *activity) { a.recordRideEnd("moe", now.Add(-time.Hour), true, 0, 0) },
			want:  "",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := testActivity(t, now.Add(-2*time.Hour), true)
			if tc.held {
				a.recordTick(now, []HeartbeatDecision{
					{Project: "moe", Held: true, Reason: "somebody is already inside the project"},
				})
			}
			tc.setup(a)
			vm := a.panel(now)
			// An empty want is the collapse: quiet spends no row, only a
			// tally mark.
			if tc.want == "" {
				if len(vm.Projects) != 0 || vm.QuietCount != 1 {
					t.Errorf("panel projects = %+v (quiet %d), want the quiet one collapsed",
						vm.Projects, vm.QuietCount)
				}
				return
			}
			if len(vm.Projects) != 1 || vm.Projects[0].State != tc.want {
				t.Errorf("panel projects = %+v, want state %q", vm.Projects, tc.want)
			}
		})
	}
}

// TestActivityPanelIsBoardWide: /serve is the whole heartbeat's page —
// every project it has a verdict worth reporting for, every child it
// spawned, and a tick's news on one line.
func TestActivityPanelIsBoardWide(t *testing.T) {
	now := time.Now()
	a := testActivity(t, now, true)
	a.recordTick(now, []HeartbeatDecision{
		{Project: "moe", Ride: true, Reason: "the journal moved"},
		{Project: "bureaucracy", Held: true, Reason: "somebody is already inside the project"},
	})
	a.recordRideStart("moe", now)
	a.recordChildSpawn(heartbeatChildPrefix+"moe", now, "started")
	a.recordChildSpawn("bureaucracy/other", now, "started")

	vm := a.panel(now)
	if len(vm.Projects) != 2 {
		t.Errorf("panel projects = %+v, want both", vm.Projects)
	}
	if len(vm.Events) != 3 {
		t.Errorf("panel events = %+v, want the tick and both spawns", vm.Events)
	}
	tick := vm.Events[len(vm.Events)-1].Text
	if !strings.Contains(tick, "moe riding — the journal moved") ||
		!strings.Contains(tick, "bureaucracy held — somebody is already inside the project") {
		t.Errorf("tick text = %q, want both verdicts that are news", tick)
	}
}

// TestRideStartKeepsTheRunItsChildAlreadyNamed: recordRideStart runs
// after the spawn, so a child that writes its emit file and exits in
// microseconds can land recordRideRun first. Clearing the row's run
// here would erase that link permanently — takeRideRun consumed the
// emit file, so the panel's mid-flight read finds nothing and the row
// stays Failed with no run. The clear lives before the spawn instead.
func TestRideStartKeepsTheRunItsChildAlreadyNamed(t *testing.T) {
	now := time.Now()
	a := testActivity(t, now, true)
	a.recordRideRun("moe", "pulse-2026-04-01")
	a.recordRideStart("moe", now)

	if got := a.panel(now).Projects[0].Run; got != "pulse-2026-04-01" {
		t.Errorf("row Run=%q, want the run its own child already named", got)
	}
}

// TestActivityPanelCollapsesTheQuiet is the wall this page exists to
// stop: fourteen projects with nothing to do produced fourteen rows all
// restating "nothing to do", and a tick paragraph joining all fourteen
// verdicts. One tally mark carries the same fact.
func TestActivityPanelCollapsesTheQuiet(t *testing.T) {
	now := time.Now()
	a := testActivity(t, now, true)
	a.recordTick(now, []HeartbeatDecision{
		{Project: "moe", Ride: true, Reason: "the journal moved"},
		{Project: "alpha", Reason: "a sweep already surveyed the current tip"},
		{Project: "beta", Reason: "the journal hasn't moved and nothing settled is parked"},
	})
	a.recordRideStart("moe", now)

	vm := a.panel(now)
	if len(vm.Projects) != 1 || vm.Projects[0].Project != "moe" {
		t.Errorf("panel projects = %+v, want only the sweeping one", vm.Projects)
	}
	if vm.QuietCount != 2 {
		t.Errorf("quiet count = %d, want both quiet projects tallied", vm.QuietCount)
	}
	if got, want := vm.Events[0].Text, "moe riding — the journal moved · 2 quiet"; got != want {
		t.Errorf("tick text = %q, want %q", got, want)
	}
	for _, gone := range []string{"a sweep already surveyed the current tip", "alpha", "beta"} {
		if strings.Contains(vm.Events[0].Text, gone) {
			t.Errorf("tick text = %q, still spells out %q", vm.Events[0].Text, gone)
		}
	}
}

// TestActivityPanelDropsAnAllQuietTick: a tick where nothing happened is
// not an event. The ring never records it; the page says "the heartbeat
// is alive" once, on the status line, instead of once per tick.
func TestActivityPanelDropsAnAllQuietTick(t *testing.T) {
	now := time.Now()
	a := testActivity(t, now.Add(-time.Hour), true)
	a.recordTick(now.Add(-24*time.Minute), []HeartbeatDecision{
		{Project: "moe", Reason: "a sweep already surveyed the current tip"},
	})
	a.recordTick(now.Add(-4*time.Minute), []HeartbeatDecision{
		{Project: "moe", Reason: "a sweep already surveyed the current tip"},
	})

	vm := a.panel(now)
	if len(vm.Events) != 0 {
		t.Errorf("panel events = %+v, want an empty ring — nothing happened", vm.Events)
	}
	if len(a.events) != 0 {
		t.Errorf("record holds %d events, want quiet ticks kept out of the ring", len(a.events))
	}
	if vm.LastTick != "4m ago" {
		t.Errorf("last tick = %q, want the liveness those entries were carrying", vm.LastTick)
	}
}

// TestActivityPanelHasNoLastTickBeforeTheFirstOne: a serve that just
// started has honestly never looked, and "last tick never" would be a
// worse answer than saying nothing.
func TestActivityPanelHasNoLastTickBeforeTheFirstOne(t *testing.T) {
	now := time.Now()
	if got := testActivity(t, now, true).panel(now).LastTick; got != "" {
		t.Errorf("last tick = %q on a serve that has never ticked, want nothing", got)
	}
}

// TestActivityPanelIsNewestFirst: the question the list answers is "what
// just happened".
func TestActivityPanelIsNewestFirst(t *testing.T) {
	now := time.Now()
	a := testActivity(t, now, true)
	a.recordChildSpawn("alpha/first", now, "started")
	a.recordChildSpawn("alpha/second", now.Add(time.Minute), "started")

	vm := a.panel(now)
	if len(vm.Events) != 2 || vm.Events[0].Subject != "alpha/second" {
		t.Errorf("events = %+v, want the newest first", vm.Events)
	}
}

// TestActivityExitCarriesItsTail is what turns "sweep failed, exit 1"
// into "sweep failed: credit limit reached" — the difference between a
// glance and an ssh session. Only on a failure: a clean exit's output is
// noise.
func TestActivityExitCarriesItsTail(t *testing.T) {
	now := time.Now()
	a := testActivity(t, now, true)
	a.recordChildExit(heartbeatChildPrefix+"moe", now, errors.New("exit status 1"), "credit limit reached", "" /*run*/)
	a.recordChildExit("alpha/fine", now, nil, "all good", "" /*run*/)

	vm := a.panel(now)
	var failed, clean serveEventVM
	for _, ev := range vm.Events {
		if ev.Failed {
			failed = ev
		} else {
			clean = ev
		}
	}
	if failed.Tail != "credit limit reached" {
		t.Errorf("failed exit tail = %q, want the output snippet", failed.Tail)
	}
	if !strings.Contains(failed.Text, "exit status 1") {
		t.Errorf("failed exit text = %q, want the exit error", failed.Text)
	}
	if clean.Tail != "" {
		t.Errorf("clean exit tail = %q, want nothing — only a death needs explaining", clean.Tail)
	}
}

// TestActivityTailIsNotInTheStateFile: the file is re-read on every 3s
// watch repaint, so 8KB of PTY bytes per child has no business in it.
func TestActivityTailIsNotInTheStateFile(t *testing.T) {
	now := time.Now()
	a := testActivity(t, now, true)
	a.recordChildExit(heartbeatChildPrefix+"moe", now, errors.New("boom"), "SECRET-TAIL-MARKER", "" /*run*/)

	root := t.TempDir()
	if err := writeSnapshot(root, a.snapshot(now)); err != nil {
		t.Fatal(err)
	}
	body, err := os.ReadFile(ActivityPath(root))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(body), "SECRET-TAIL-MARKER") {
		t.Error("the child output tail reached the state file")
	}
}

// TestCleanTailStripsTerminalControl: the tail is rendered as text on a
// web page. An agent's full-screen repaint is mostly cursor moves,
// colour, and padding, and none of it says what went wrong.
func TestCleanTailStripsTerminalControl(t *testing.T) {
	raw := "\x1b[2J\x1b[H\x1b[31mError:\x1b[0m credit limit reached\r\n" +
		"\n\n\x1b]0;title\x07  at moe pulse\r\n"
	got := cleanTail(raw)
	if got != "Error: credit limit reached\n  at moe pulse" {
		t.Errorf("cleanTail = %q", got)
	}
}

// TestCleanTailKeepsOnlyTheNewestLines: the last lines are the ones that
// say what it died of, and a page has to stay a page.
func TestCleanTailKeepsOnlyTheNewestLines(t *testing.T) {
	var b strings.Builder
	for i := range tailRenderLines * 2 {
		b.WriteString("line ")
		b.WriteString(string(rune('a' + i%26)))
		b.WriteByte('\n')
	}
	got := cleanTail(b.String())
	if n := len(strings.Split(got, "\n")); n != tailRenderLines {
		t.Errorf("cleanTail kept %d lines, want %d", n, tailRenderLines)
	}
}

// TestActivityPanelClusterMatchesTheCLIBanner is the cross-surface pin.
// The web header and the CLI banner are contractually the same line —
// both route through dash.ServeCluster, and this golden plus internal/
// cli's TestDashBannerCarriesAnArmedServe are what say so. Change one
// and the other fails.
func TestActivityPanelClusterMatchesTheCLIBanner(t *testing.T) {
	now := time.Now()
	a := testActivity(t, now.Add(-3*24*time.Hour-2*time.Hour), true)
	// A tick 2m back puts the next one 3m out on the 5m cadence.
	a.recordTick(now.Add(-2*time.Minute), nil)
	if got, want := a.panel(now).Cluster, "serve armed · up 3d 2h · next 3m"; got != want {
		t.Errorf("panel cluster = %q, want %q", got, want)
	}
}

// TestActivityPanelClusterCountsFailingProjects: the earned fourth fact.
// It is what keeps "a sweep is failing" on a board glance now that the
// panel itself lives on /serve.
func TestActivityPanelClusterCountsFailingProjects(t *testing.T) {
	now := time.Now()
	a := testActivity(t, now, true)
	a.recordTick(now, []HeartbeatDecision{
		{Project: "alpha", Ride: true, Reason: "the journal moved"},
		{Project: "beta", Ride: true, Reason: "the journal moved"},
		{Project: "gamma", Reason: "a sweep already surveyed the current tip"},
	})
	a.recordRideEnd("alpha", now, false /*failed*/, 1, 1)
	a.recordRideEnd("beta", now, true /*clean*/, 0, 0)

	if got := a.panel(now).Cluster; !strings.HasSuffix(got, " · 1 failing") {
		t.Errorf("panel cluster = %q, want a failing count of 1", got)
	}
	a.recordRideEnd("alpha", now, true /*clean*/, 0, 0)
	if got := a.panel(now).Cluster; strings.Contains(got, "failing") {
		t.Errorf("panel cluster = %q, want nothing spent on failures at zero", got)
	}
}

// TestSnapshotStampsThePidNamespace: the pid alone is not enough for a
// reader to probe. A board read from an agent's Bash sandbox sits in
// its own pid namespace, where serve's pid does not exist and the
// liveness probe answers "gone" for a process that is fine — so the
// snapshot has to say which namespace its pid is a number in.
func TestSnapshotStampsThePidNamespace(t *testing.T) {
	self, err := os.Readlink("/proc/self/ns/pid")
	if err != nil {
		t.Skipf("no pid namespace handle to compare against: %v", err)
	}
	if got := testActivity(t, time.Now(), true).snapshot(time.Now()).PidNS; got != self {
		t.Errorf("snapshot PidNS = %q, want this process's namespace %q", got, self)
	}
}

// TestActivityHostRidesTheCluster: the host token sits after uptime on
// the web header, the same slot the CLI banner gives it, and the reason
// an unusable Rex can't be driven survives the trip through the state
// file. A file written before the field reads back with none.
func TestActivityHostRidesTheCluster(t *testing.T) {
	root := t.TempDir()
	now := time.Now()
	a := testActivity(t, now.Add(-4*time.Minute), true)
	a.setHost("rex unusable", "rex API revision 7 is older than 8")
	if got := a.panel(now).Cluster; !strings.HasPrefix(got, "serve armed · up 4m · rex unusable · next ") {
		t.Errorf("panel cluster = %q, want the host after uptime", got)
	}
	if err := writeSnapshot(root, a.snapshot(now)); err != nil {
		t.Fatal(err)
	}
	got, _, err := ReadActivitySnapshot(root)
	if err != nil || got.Host != "rex unusable" || got.HostError != "rex API revision 7 is older than 8" {
		t.Errorf("snapshot = %+v, %v; want the host and its error back", got, err)
	}

	if err := os.WriteFile(ActivityPath(root), []byte(`{"pid":1,"armed":true,"host":"rex"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if got, _, err := ReadActivitySnapshot(root); err != nil || got.Host != "rex" || got.HostError != "" {
		t.Errorf("older snapshot = %+v, %v; want host rex and no error", got, err)
	}
}

// PR states are the last tick's, wholesale: a run the next tick does not
// report is gone, and a tick whose gate read failed clears them all.
func TestActivityPRStatesFollowTheLastTick(t *testing.T) {
	root := t.TempDir()
	now := time.Now()
	a := testActivity(t, now, true)
	a.recordTick(now, []HeartbeatDecision{
		{Project: "tele", Reason: "paused", PRStates: []PRState{{Run: "tele/b", PR: "u/2", CI: PRCIPending}}},
		{Project: "moe", Reason: "quiet", PRStates: []PRState{{Run: "moe/a", PR: "u/1", CI: PRCIFailed}}},
	})
	if err := writeSnapshot(root, a.snapshot(now)); err != nil {
		t.Fatal(err)
	}
	got, _, err := ReadActivitySnapshot(root)
	if err != nil {
		t.Fatal(err)
	}
	want := []PRState{{Run: "moe/a", PR: "u/1", CI: PRCIFailed}, {Run: "tele/b", PR: "u/2", CI: PRCIPending}}
	if !slices.Equal(got.PRs, want) {
		t.Fatalf("snapshot PRs = %+v, want sorted %+v", got.PRs, want)
	}
	if states := got.PRStates(now); len(states) != 2 || states["tele/b"].CI != PRCIPending {
		t.Fatalf("PRStates = %+v", states)
	}

	next := now.Add(heartbeatInterval)
	a.recordTick(next, []HeartbeatDecision{{Project: "moe", PRStates: []PRState{{Run: "moe/a", PR: "u/1", CI: PRCIPending}}}, {Project: "tele"}})
	if snap := a.snapshot(next); !slices.Equal(snap.PRs, []PRState{{Run: "moe/a", PR: "u/1", CI: PRCIPending}}) {
		t.Fatalf("second tick PRs = %+v", snap.PRs)
	}
	a.recordTick(next.Add(heartbeatInterval), nil)
	if snap := a.snapshot(next); len(snap.PRs) != 0 {
		t.Fatalf("a failed gate read kept PRs %+v", snap.PRs)
	}
}

// PRStates trusts the file for one missed tick and no longer: that one age
// rule covers a stopped, crashed or unarmed serve without a pid probe.
func TestActivityPRStatesAgeOut(t *testing.T) {
	last := time.Now()
	snap := ActivitySnapshot{LastTick: last, NextTick: last.Add(5 * time.Minute), PRs: []PRState{{Run: "moe/a", PR: "u", CI: PRCIFailed}}}
	for _, tc := range []struct {
		at   time.Time
		live bool
	}{
		{last, true},
		{last.Add(9 * time.Minute), true},
		{last.Add(10 * time.Minute), true},
		{last.Add(10*time.Minute + time.Second), false},
	} {
		if got := snap.PRStates(tc.at); (got != nil) != tc.live {
			t.Errorf("at +%s: PRStates = %v, want live %t", tc.at.Sub(last), got, tc.live)
		}
	}
	if got := (ActivitySnapshot{PRs: snap.PRs}).PRStates(last); got != nil {
		t.Errorf("no tick yet: PRStates = %v, want nil", got)
	}
}

// PR states never render on the ring, so a repeated hold still folds when
// only they differ.
func TestActivityHoldFoldsAcrossPRStateChanges(t *testing.T) {
	now := time.Now()
	a := testActivity(t, now, true)
	hold := func(ci string) []HeartbeatDecision {
		return []HeartbeatDecision{{Project: "moe", Held: true, Reason: "held", PRStates: []PRState{{Run: "moe/a", PR: "u", CI: ci}}}}
	}
	a.recordTick(now, hold(PRCIPending))
	a.recordTick(now.Add(time.Minute), hold(PRCIFailed))
	if len(a.events) != 1 || a.events[0].Ticks != 2 {
		t.Fatalf("events = %+v, want one folded tick", a.events)
	}
}
