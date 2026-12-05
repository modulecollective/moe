package cli

import (
	"encoding/json"
	"io"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/modulecollective/moe/internal/dash"
	"github.com/modulecollective/moe/internal/docket"
	"github.com/modulecollective/moe/internal/git/gittest"
	"github.com/modulecollective/moe/internal/input"
	"github.com/modulecollective/moe/internal/run"
	"github.com/modulecollective/moe/internal/runcontrol"
	"github.com/modulecollective/moe/internal/session"
	"github.com/modulecollective/moe/internal/trailers"
)

// walkBoard is two projects with parked sdlc runs: moe/a, moe/b, beta/c
// and beta/d, each seeded with a brief.
func walkBoard(t *testing.T) string {
	t.Helper()
	root := spawnFixture(t)
	seedGitHubProject(t, root, "beta")
	groomFixture(t, root, "a", "b")
	for _, id := range []string{"c", "d"} {
		if _, err := run.New(root, "beta", run.Options{ID: id, Workflow: "sdlc", SeedDocs: map[string]string{"design": "# " + id + "\n"}}); err != nil {
			t.Fatal(err)
		}
	}
	return root
}

func holdByOperator(t *testing.T, root, projectID, id string) {
	t.Helper()
	if _, err := runcontrol.Submit(root, projectID, id, runcontrol.Request{ID: "h-" + id, Kind: runcontrol.KindHandoff}); err != nil {
		t.Fatal(err)
	}
}

func parseEntries(t *testing.T, body string) []docket.Entry {
	t.Helper()
	entries, err := docket.Parse([]byte(body))
	if err != nil {
		t.Fatal(err)
	}
	return entries
}

// The walk as a table over docket and board: only the head starts; a
// stuck head stops every entry below it, in any project; moving an entry
// above a stuck one makes it the pick; an empty docket picks nothing.
func TestDocketWalkTable(t *testing.T) {
	for _, tc := range []struct {
		name   string
		docket string
		held   []string
		pick   string
		states map[string]string
		reason map[string]string
	}{
		{name: "empty docket", docket: "", pick: ""},
		{name: "the head rides; every other entry is queued behind it",
			docket: "moe/a\nmoe/b\nbeta/c\n", pick: "moe/a",
			states: map[string]string{"moe/b": docketQueued, "beta/c": docketQueued},
			reason: map[string]string{"moe/b": "waits behind moe/a", "beta/c": "waits behind moe/a"}},
		{name: "a stuck head stops the docket, other projects too",
			docket: "moe/a\nmoe/b\nbeta/c\n", held: []string{"moe/a"}, pick: "",
			states: map[string]string{"moe/a": docketHeld, "moe/b": docketQueued, "beta/c": docketQueued},
			reason: map[string]string{"moe/a": "held by the operator", "beta/c": "waits behind moe/a"}},
		{name: "moved above a stuck entry it rides",
			docket: "beta/c\nmoe/a\nmoe/b\n", held: []string{"moe/a"}, pick: "beta/c",
			states: map[string]string{"moe/a": docketQueued, "moe/b": docketQueued},
			reason: map[string]string{"moe/a": "waits behind beta/c"}},
		{name: "entries that left do not count as the head",
			docket: "moe/gone\nbeta/c\n", pick: "beta/c",
			states: map[string]string{"moe/gone": docketLeaving}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := walkBoard(t)
			for _, key := range tc.held {
				p, id, _ := strings.Cut(key, "/")
				holdByOperator(t, root, p, id)
			}
			w := walkDocket(mustBoardScan(t, root), parseEntries(t, tc.docket), nil)
			got := ""
			if p := w.Picked(); p != nil {
				got = p.Entry.Key()
			}
			if got != tc.pick {
				t.Fatalf("pick = %q, want %q: %+v", got, tc.pick, w.Items)
			}
			for _, it := range w.Items {
				key := it.Entry.Key()
				if want, ok := tc.states[key]; ok && it.State != want {
					t.Errorf("%s state = %s (%s), want %s", key, it.State, it.Reason, want)
				}
				if want, ok := tc.reason[key]; ok && !strings.Contains(it.Reason, want) {
					t.Errorf("%s reason = %q, want %q", key, it.Reason, want)
				}
			}
			if tc.docket == "" && w.Summary() != "the docket is empty" {
				t.Errorf("summary = %q", w.Summary())
			}
		})
	}
}

// The summary speaks for the head: the pick, what rides, or why the docket
// is stopped. It never reads as a fault while a ride is in flight.
func TestDocketWalkSummary(t *testing.T) {
	item := func(key, state, reason string) docketItem {
		p, s, _ := strings.Cut(key, "/")
		return docketItem{Entry: docket.Entry{Project: p, Slug: s}, State: state, Reason: reason}
	}
	for _, tc := range []struct {
		name string
		w    docketWalk
		want string
	}{
		{"a pick", docketWalk{Items: []docketItem{item("p/a", docketNext, ""), item("q/b", docketQueued, "waits behind p/a")}, Pick: 0}, "next: p/a (ride)"},
		{"no entries", docketWalk{Pick: -1}, "the docket is empty"},
		{"only leaving entries", docketWalk{Items: []docketItem{item("p/a", docketLeaving, "its run is merged")}, Pick: -1}, "the docket is empty"},
		{"the head riding", docketWalk{Items: []docketItem{item("r/c", docketLeaving, "its run is merged"), item("p/a", docketRiding, "a stage is running"), item("q/d", docketQueued, "waits behind p/a")}, Pick: -1}, "riding: p/a"},
		{"the head stuck", docketWalk{Items: []docketItem{item("p/a", docketHeld, "is held — paused"), item("q/b", docketQueued, "waits behind p/a")}, Pick: -1}, "stopped at p/a: is held — paused"},
	} {
		if got := tc.w.Summary(); got != tc.want {
			t.Errorf("%s: summary %q, want %q", tc.name, got, tc.want)
		}
	}
}

// An operator-opened run at its first stage with only a seed is held off
// the docket; on it, it clears the floor.
func TestDocketIsTheAdmission(t *testing.T) {
	root := spawnFixture(t)
	seedParkedRun(t, root, "mine")
	if hold := kickFloorHold(root, "moe/mine", mustBoardScan(t, root)); !strings.Contains(hold, "the operator holds the trigger") {
		t.Fatalf("off the docket: hold %q", hold)
	}
	docketRuns(t, root, "moe/mine")
	sc := mustBoardScan(t, root)
	if hold := kickFloorHold(root, "moe/mine", sc); hold != "" {
		t.Fatalf("on the docket: hold %q", hold)
	}
	if w := walkDocket(sc, parseEntries(t, "moe/mine\n"), nil); w.Picked() == nil || w.Summary() != "next: moe/mine (ride)" {
		t.Fatalf("walk: %+v", w.Items)
	}
}

// Entries leave when their run merges or closes, when their idea closes or
// is promoted by hand, and when they name nothing. A pushed, unmerged run
// stays, and as the head it holds the docket until its PR merges.
func TestDocketEntriesLeave(t *testing.T) {
	root := walkBoard(t)
	setRunStatus(t, root, "moe", "a", run.StatusMerged)
	setRunStatus(t, root, "moe", "b", run.StatusClosed)
	setRunStatus(t, root, "beta", "c", run.StatusPushed)
	seedIdea(t, root, "beta", "closed-idea")
	setRunStatus(t, root, "beta", "closed-idea", run.StatusClosed)
	seedIdea(t, root, "beta", "open-idea")
	w := walkDocket(mustBoardScan(t, root), parseEntries(t, "moe/a\nmoe/b\nbeta/c\nbeta/d\nbeta/closed-idea\nbeta/open-idea\nmoe/gone\n"), nil)
	want := map[string]string{
		"moe/a":            "its run is merged",
		"moe/b":            "its run is closed",
		"beta/closed-idea": "its idea is closed",
		"moe/gone":         "names nothing on the board",
	}
	for _, it := range w.Items {
		key := it.Entry.Key()
		if why, ok := want[key]; ok {
			if it.State != docketLeaving || it.Reason != why {
				t.Errorf("%s = %s %q, want leaving %q", key, it.State, it.Reason, why)
			}
			continue
		}
		if it.State == docketLeaving {
			t.Errorf("%s left: %s", key, it.Reason)
		}
	}
	byKey := map[string]docketItem{}
	for _, it := range w.Items {
		byKey[it.Entry.Key()] = it
	}
	if it := byKey["beta/c"]; it.State != docketHeld || !strings.Contains(it.Reason, "awaits merge") {
		t.Errorf("pushed run: %+v", it)
	}
	if it := byKey["beta/d"]; it.State != docketQueued || it.Reason != "waits behind beta/c" {
		t.Errorf("the pushed head does not hold the docket: %+v", it)
	}

	// dropLeftEntries removes exactly the leaving ones, in one commit.
	docketRuns(t, root, "moe/a", "moe/b", "beta/c", "beta/d", "beta/closed-idea", "beta/open-idea", "moe/gone")
	head := gittest.HeadSHA(t, root)
	if err := dropLeftEntries(func(subject string, edit func([]docket.Entry) []docket.Entry) error {
		return walkerDocketWrite(root, subject, edit)
	}, w, io.Discard); err != nil {
		t.Fatal(err)
	}
	if n := gittest.Output(t, root, "rev-list", "--count", head+"..HEAD"); n != "1" {
		t.Fatalf("drop made %s commits", n)
	}
	doc, _ := docket.Read(root)
	if string(doc.Body) != "beta/c\nbeta/d\nbeta/open-idea\n" {
		t.Fatalf("after drop: %q", doc.Body)
	}
}

// A design that closed with a blocked gate is not picked again on the next
// walk, or after a restart (the walk re-derives it from the journal); an
// operator note on the run releases it. An unstamped build is the same.
func TestDocketGateParkHoldsUntilANote(t *testing.T) {
	for _, stage := range []string{"design", "build"} {
		t.Run(stage, func(t *testing.T) {
			root := spawnFixture(t)
			groomFixture(t, root, "parked")
			docketRuns(t, root, "moe/parked")
			m := mustLoad(t, root, "moe", "parked")
			at := time.Now().Add(-time.Hour)
			if stage == "build" {
				commitDesignTurn(t, root, "moe", "parked", readyDesign, "", at)
				if err := commitAdvance(root, m, "design"); err != nil {
					t.Fatal(err)
				}
				var paths []string
				for _, name := range []string{"code.md", "test.md"} {
					p := filepath.Join(root, run.ContentFilePath("moe", "parked", "build", name))
					writeFile(t, p, "# Build\n\n## Gate\n\n```json\n{\"status\":\"blocked\"}\n```\n\n## Notes\n\nStill failing.\n")
					paths = append(paths, p)
				}
				msg := "x\n\n" + trailers.Block{Run: "parked", Project: "moe", Workflow: "sdlc", Document: "build", Kind: trailers.KindTurn}.String()
				atTime(t, at.Add(time.Minute), func() {
					if err := run.StageAndCommit(root, msg, paths...); err != nil {
						t.Fatal(err)
					}
				})
			} else {
				commitDesignTurn(t, root, "moe", "parked", blockedDesignGate("Waiting."), "", at)
			}
			for range 2 { // a later tick, and a restart: both re-derive from the journal
				w := walkDocket(mustBoardScan(t, root), parseEntries(t, "moe/parked\n"), nil)
				if w.Picked() != nil || !strings.Contains(w.Items[0].Reason, "parked at its "+stage+" gate") {
					t.Fatalf("parked %s picked: %+v", stage, w.Items)
				}
			}
			addOn(t, root, "moe", "parked", "Try again with the narrower scope.")
			if w := walkDocket(mustBoardScan(t, root), parseEntries(t, "moe/parked\n"), nil); w.Picked() == nil {
				t.Fatalf("a note did not release the %s park: %+v", stage, w.Items)
			}
		})
	}
}

// A gate park is released by a note committed above the blocked turn in
// the journal, even in the turn's own second or stamped earlier by a clock
// that stepped back; a note committed below the turn does not release it,
// whatever its stamp. Covers a ride's consented turn and an operator-run
// one, whose own commit is operator-authored.
func TestDocketGateParkReleaseFollowsJournalOrder(t *testing.T) {
	for _, tc := range []struct {
		name, consent string
		noteBelow     bool
		noteOffset    time.Duration
		released      bool
	}{
		{"same second after a ride turn", "dynamic", false, 0, true},
		{"same second after an operator-run turn", "", false, 0, true},
		{"same second below a ride turn", "dynamic", true, 0, false},
		{"same second below an operator-run turn", "", true, 0, false},
		{"clock stepped back after a ride turn", "dynamic", false, -2 * time.Second, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := spawnFixture(t)
			at := time.Now().Add(-time.Hour).Truncate(time.Second)
			atTime(t, at.Add(-time.Minute), func() { groomFixture(t, root, "parked") })
			docketRuns(t, root, "moe/parked")
			note := func() {
				atTime(t, at.Add(tc.noteOffset), func() { addOn(t, root, "moe", "parked", "Narrow the scope.") })
			}
			if tc.noteBelow {
				note()
			}
			p := filepath.Join(root, run.ContentPath("moe", "parked", "design"))
			writeFile(t, p, blockedDesignGate("Waiting."))
			msg := "x\n\n" + trailers.Block{Run: "parked", Project: "moe", Workflow: "sdlc", Document: "design",
				Kind: trailers.KindTurn, Consent: tc.consent}.String()
			atTime(t, at, func() {
				if err := run.StageAndCommit(root, msg, p); err != nil {
					t.Fatal(err)
				}
			})
			if !tc.noteBelow {
				note()
			}
			w := walkDocket(mustBoardScan(t, root), parseEntries(t, "moe/parked\n"), nil)
			if got := w.Picked() != nil; got != tc.released {
				t.Fatalf("released = %v, want %v: %+v", got, tc.released, w.Items)
			}
			if !tc.released && !strings.Contains(w.Items[0].Reason, "parked at its design gate") {
				t.Fatalf("held for the wrong reason: %+v", w.Items)
			}
		})
	}
}

// The harvest and input delivery moe lands after an operator-run blocked
// turn are not the operator touching the run: the park holds through them,
// driven by the real writers, and a note still releases it.
func TestDocketGateParkHoldsThroughBookkeeping(t *testing.T) {
	root := spawnFixture(t)
	at := time.Now().Add(-time.Hour).Truncate(time.Second)
	atTime(t, at.Add(-time.Minute), func() {
		groomFixture(t, root, "parked")
		addOn(t, root, "moe", "parked", "Read this before the turn.")
	})
	docketRuns(t, root, "moe/parked")
	commitDesignTurn(t, root, "moe", "parked", blockedDesignGate("Waiting."),
		"- [ ] `side-quest` — A side quest\n  Worth doing later.\n", at)
	turn := gittest.HeadSHA(t, root)

	if err := harvestRunInProcess(root, "sdlc", "moe", "parked"); err != nil {
		t.Fatal(err)
	}
	if err := input.MarkDelivered(root, "moe", "parked", "design", []int{1}, ""); err != nil {
		t.Fatal(err)
	}
	subjects := gittest.Output(t, root, "log", "--format=%s", turn+"..HEAD", "--grep", "^MoE-Run: parked$")
	for _, want := range []string{"Harvest moe/parked", "Deliver moe/parked#1 to design"} {
		if !strings.Contains(subjects, want) {
			t.Fatalf("no %q above the turn:\n%s", want, subjects)
		}
	}

	w := walkDocket(mustBoardScan(t, root), parseEntries(t, "moe/parked\n"), nil)
	if w.Picked() != nil || !strings.Contains(w.Items[0].Reason, "parked at its design gate") {
		t.Fatalf("bookkeeping released the park: %+v", w.Items)
	}
	addOn(t, root, "moe", "parked", "Try again with the narrower scope.")
	if w := walkDocket(mustBoardScan(t, root), parseEntries(t, "moe/parked\n"), nil); w.Picked() == nil {
		t.Fatalf("a note did not release the park: %+v", w.Items)
	}
}

// The reap hold reads the same operator-touch rule: a harvest and an input
// delivery landing after the reap leave the hold in force; a note releases
// it.
func TestDocketReapHoldHoldsThroughBookkeeping(t *testing.T) {
	root := spawnFixture(t)
	at := time.Now().Add(-time.Hour).Truncate(time.Second)
	atTime(t, at.Add(-2*time.Minute), func() { groomFixture(t, root, "reaped") })
	// commitDesignTurn pins its own clock and unpins it on return, so the
	// commits after it pin theirs separately.
	commitDesignTurn(t, root, "moe", "reaped", readyDesign, "", at.Add(-time.Minute))
	atTime(t, at.Add(-time.Minute), func() {
		if err := commitAdvance(root, mustLoad(t, root, "moe", "reaped"), "design"); err != nil {
			t.Fatal(err)
		}
		addOn(t, root, "moe", "reaped", "Read this before the turn.")
	})
	docketRuns(t, root, "moe/reaped")
	tombstone(t, root, "moe", "reaped", "build", at)

	writeFollowups(t, root, "moe", "reaped", "- [ ] `side-quest` — A side quest\n  Worth doing later.\n")
	atTime(t, at.Add(time.Minute), func() {
		if err := harvestRunInProcess(root, "sdlc", "moe", "reaped"); err != nil {
			t.Fatal(err)
		}
		if err := input.MarkDelivered(root, "moe", "reaped", "build", []int{1}, ""); err != nil {
			t.Fatal(err)
		}
	})
	if got := gittest.Output(t, root, "log", "-2", "--format=%s"); !strings.Contains(got, "Harvest moe/reaped") || !strings.Contains(got, "Deliver moe/reaped#1 to build") {
		t.Fatalf("bookkeeping did not land after the reap:\n%s", got)
	}

	w := walkDocket(mustBoardScan(t, root), parseEntries(t, "moe/reaped\n"), nil)
	if w.Picked() != nil || !strings.Contains(w.Items[0].Reason, "was reaped") {
		t.Fatalf("bookkeeping released the reap hold: %+v", w.Items)
	}
	atTime(t, at.Add(2*time.Minute), func() { addOn(t, root, "moe", "reaped", "Try again.") })
	if w := walkDocket(mustBoardScan(t, root), parseEntries(t, "moe/reaped\n"), nil); w.Picked() == nil {
		t.Fatalf("a note did not release the reap hold: %+v", w.Items)
	}
}

// A quota-deferred head is held until its retry time, and the docket waits
// for it: a later entry in another project does not ride meanwhile.
func TestDocketQuotaWaitHoldsTheDocket(t *testing.T) {
	root := walkBoard(t)
	payload, err := json.Marshal(run.QuotaRetry{Project: "moe", Token: "moe/a", NotBefore: time.Now().Add(time.Hour).UTC(),
		Targets: []run.QuotaTarget{{Project: "moe", Run: "a", Stage: "design", Backend: "codex", Reason: "spent"}}})
	if err != nil {
		t.Fatal(err)
	}
	gittest.Run(t, root, "commit", "--allow-empty", "-m", "quota retry\n\n"+trailers.Block{Project: "moe", Consent: "dynamic", QuotaRetry: string(payload)}.String())
	w := walkDocket(mustBoardScan(t, root), parseEntries(t, "moe/a\nbeta/c\n"), nil)
	if w.Picked() != nil || w.Items[0].State != docketHeld || !strings.Contains(w.Items[0].Reason, "deferred for quota until") || w.Items[1].State != docketQueued {
		t.Fatalf("quota wait: %+v", w.Items)
	}
}

// A picked idea is promoted and its entry rewritten to the new run in the
// promote's own commit; removing an unpicked idea entry leaves the idea
// open.
func TestDocketPromotesAPickedIdea(t *testing.T) {
	root, stages, _ := kickFixture(t)
	seedIdea(t, root, "moe", "spark")
	seedIdea(t, root, "moe", "later")
	docketRuns(t, root, "moe/spark", "moe/later")
	if code := docketRide(root, io.Discard, io.Discard); code != 0 {
		t.Fatalf("ride exit %d", code)
	}
	idea := mustLoad(t, root, "moe", "spark")
	if idea.Status != run.StatusPromoted {
		t.Fatalf("idea status %s", idea.Status)
	}
	doc, _ := docket.Read(root)
	if len(doc.Entries) != 2 || doc.Entries[0].Project != "moe" || doc.Entries[0].Slug == "spark" {
		t.Fatalf("entry not rewritten to the run: %q", doc.Body)
	}
	promoted := mustLoad(t, root, "moe", doc.Entries[0].Slug)
	if promoted.Workflow != "sdlc" || promoted.PromoteTo != "" || promoted.DesignOnly {
		t.Fatalf("promoted run %+v", promoted)
	}
	if got := gittest.Output(t, root, "log", "-1", "--format=%s", "--", docket.FileName); !strings.Contains(strings.ToLower(got), "promote") {
		t.Fatalf("the rewrite is not the promote's commit: %q", got)
	}
	promotion := gittest.Output(t, root, "log", "-1", "--format=%H", "--", docket.FileName)
	assertDocketTrailers(t, root, promotion, "MoE-Docket-Added: moe/"+promoted.ID, "MoE-Docket-Removed: moe/spark")
	if got := kickStages(*stages); len(got) == 0 || got[0] != promoted.ID+":design" {
		t.Fatalf("rode %v", got)
	}

	if _, err := docketWrite(root, doc.Hash, "Docket: remove", trailers.Block{}, func(cur []docket.Entry) ([]docket.Entry, error) {
		return docketRemove(cur, "moe/later")
	}); err != nil {
		t.Fatal(err)
	}
	if later := mustLoad(t, root, "moe", "later"); later.Status != run.StatusInProgress || later.Workflow != dash.IdeaWorkflow {
		t.Fatalf("removed idea entry changed the idea: %+v", later)
	}
}

// A due mechanical chore's run is opened, appended to the docket and,
// with nothing ahead of it, ridden.
func TestDocketRideAppendsAndRidesADueChore(t *testing.T) {
	root, stages, _ := kickFixture(t)
	writeChoreDefinition(t, root, "moe", "readme-refresh")
	gittest.Run(t, root, "commit", "--allow-empty", "-m", "work: touch\n\nMoE-Chore-Touched: moe/readme-refresh\n")
	if code := docketRide(root, io.Discard, io.Discard); code != 0 {
		t.Fatalf("ride exit %d", code)
	}
	doc, _ := docket.Read(root)
	if len(doc.Entries) != 1 || doc.Entries[0].Project != "moe" {
		t.Fatalf("docket after a due chore: %q", doc.Body)
	}
	md := mustLoad(t, root, "moe", doc.Entries[0].Slug)
	if md.Workflow != "sdlc" {
		t.Fatalf("chore run %+v", md)
	}
	appendCommit := gittest.Output(t, root, "log", "-1", "--format=%H", "--", docket.FileName)
	assertDocketTrailers(t, root, appendCommit, "MoE-Docket-Added: moe/"+md.ID)
	if got := kickStages(*stages); len(got) == 0 || !strings.HasPrefix(got[0], md.ID+":") {
		t.Fatalf("the chore run was not ridden: %v", got)
	}
}

// With an empty docket nothing starts: not parked sdlc runs, open ideas,
// or legacy runs and ideas carrying promote_to and design_only.
func TestEmptyDocketStartsNothing(t *testing.T) {
	root, stages, _ := kickFixture(t)
	groomFixture(t, root, "parked")
	seedIdea(t, root, "moe", "open-idea")
	seedIdea(t, root, "moe", "legacy-idea")
	legacy := mustLoad(t, root, "moe", "legacy-idea")
	legacy.PromoteTo, legacy.DesignOnly = "sdlc", true
	if err := run.Save(root, legacy); err != nil {
		t.Fatal(err)
	}
	gittest.Run(t, root, "add", "-A")
	gittest.Run(t, root, "commit", "-m", "legacy tag")
	g := newHeartbeatGate(root)
	if ids := dueProjects(t, g); len(ids) != 0 {
		t.Fatalf("an empty docket offered %v", ids)
	}
	if code := docketRide(root, io.Discard, io.Discard); code != 0 || len(*stages) != 0 {
		t.Fatalf("ride on an empty docket: exit %d, stages %v", code, kickStages(*stages))
	}
	if md := mustLoad(t, root, "moe", "legacy-idea"); md.Status != run.StatusInProgress {
		t.Fatalf("legacy idea touched: %+v", md)
	}
	// One entry makes the same tick offer the ride. A docketed project's
	// default branch is read, so the gh behind that read is a fake.
	(&fakeBranchCI{}).install(t)
	docketRuns(t, root, "moe/parked")
	if ids := dueProjects(t, g); len(ids) != 1 || ids[0] != "docket" {
		t.Fatalf("a docket entry offered %v", ids)
	}
}

// A ride whose stage closes with its gate blocked is a park: exit 0, so
// the clock does not cool, and the entry stays on the docket. A stage
// that fails is a real failure the clock cools on.
func TestDocketRideParkIsNotAFailure(t *testing.T) {
	root, stages, _ := kickFixture(t)
	groomFixture(t, root, "brief")
	docketRuns(t, root, "moe/brief")
	prevGate := checkCascadeStageGate
	checkCascadeStageGate = func(*Workflow, *run.Metadata, string, io.Writer) (bool, int) { return false, 1 }
	t.Cleanup(func() { checkCascadeStageGate = prevGate })
	if code := docketRide(root, io.Discard, io.Discard); code != 0 {
		t.Fatalf("a park exited %d", code)
	}
	if got := kickStages(*stages); len(got) != 1 || got[0] != "brief:design" {
		t.Fatalf("rode %v", got)
	}
	if doc, _ := docket.Read(root); string(doc.Body) != "moe/brief\n" {
		t.Fatalf("a park moved the docket: %q", doc.Body)
	}
}

func TestDocketRideStageFailureCoolsTheClock(t *testing.T) {
	root, _, _ := kickFixture(t)
	groomFixture(t, root, "brief")
	docketRuns(t, root, "moe/brief")
	stubOpenSdlcStage(t, map[string]int{"design": 1})
	if code := docketRide(root, io.Discard, io.Discard); code == 0 {
		t.Fatal("a failed stage exited 0")
	}
}

// A board scan rooted in a session worktree probes the owner guard
// under sc.local, the canonical root.
func TestKickFloorOwnerHoldFromSessionWorktree(t *testing.T) {
	root, _ := nextFixture(t)
	a := groomFixture(t, root, "between-stages", "elsewhere")["between-stages"]
	key := "moe/" + a
	docketRuns(t, root, key)
	pulseSess, err := session.Open(root, "moe", "elsewhere", "design")
	if err != nil {
		t.Fatal(err)
	}
	owner := holdElsewhere(t, root, "moe", a)

	// Negative control: left at its default, local is the worktree, and
	// the guard reads as free.
	sc := mustBoardScan(t, pulseSess.WorktreePath)
	if hold := kickFloorHold(sc.root, key, sc); strings.Contains(hold, "owned") {
		t.Fatalf("worktree scan without a canonical local root saw the owner: %s", hold)
	}

	sc.local = root
	if hold := kickFloorHold(sc.root, key, sc); !strings.Contains(hold, "owned by an active moe invocation") {
		t.Fatalf("owner held under the canonical root shows no hold from the worktree scan: %q", hold)
	}
	if w := walkDocket(sc, []docket.Entry{{Project: "moe", Slug: a}}, nil); w.Items[0].State != docketRiding {
		t.Fatalf("the docket does not read the owned run as riding: %+v", w.Items)
	}

	if err := owner.Release(); err != nil {
		t.Fatal(err)
	}
	if hold := kickFloorHold(sc.root, key, sc); hold != "" {
		t.Fatalf("hold survived the owner's release: %q", hold)
	}
}
