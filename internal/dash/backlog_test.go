package dash

import (
	"testing"
	"time"

	"github.com/modulecollective/moe/internal/run"
)

// placementInputs is one open sdlc run waiting at design, with mutate
// adjusting the run and the facts around it.
func placementInputs(mutate func(in *Inputs, key string)) Inputs {
	md := &run.Metadata{ID: "r", Project: "p", Workflow: "sdlc", Status: run.StatusInProgress}
	key := "p/r"
	in := Inputs{
		Now:            time.Now().UTC(),
		Runs:           []*run.Metadata{md},
		Index:          &run.JournalIndex{LastActivity: map[string]time.Time{key: time.Now().UTC()}, SpawnedBy: map[string]string{}},
		NextByRun:      map[string]NextDecision{key: {Stage: "design"}},
		Owned:          map[string]bool{},
		AwaitingAnswer: map[string]bool{},
		PendingInput:   map[string]bool{},
	}
	if mutate != nil {
		mutate(&in, key)
	}
	return in
}

// The one placement rule: on the docket is the top section at its rank,
// whatever else holds; off it, owned or asking is the top section with no
// rank; everything else open is the Backlog. Nothing else feeds it — not
// an open session branch, not a stage having run, not who opened the run.
func TestPlacementRule(t *testing.T) {
	docketed := func(in *Inputs, key string) { in.Docket = []string{"x/other", key} }
	for _, tc := range []struct {
		name     string
		mutate   func(in *Inputs, key string)
		bucket   Bucket
		rank     int
		awaiting bool
		pending  bool
	}{
		{"docketed unstarted", docketed, BucketActiveRuns, 2, false, false},
		{"docketed running", func(in *Inputs, key string) { docketed(in, key); in.Owned[key] = true }, BucketActiveRuns, 2, false, false},
		{"docketed waiting for an answer", func(in *Inputs, key string) { docketed(in, key); in.AwaitingAnswer[key] = true }, BucketActiveRuns, 2, true, false},
		{"docketed and stopped past design", func(in *Inputs, key string) {
			docketed(in, key)
			in.NextByRun[key] = NextDecision{Stage: "build"}
		}, BucketActiveRuns, 2, false, false},
		{"running off the docket", func(in *Inputs, key string) { in.Owned[key] = true }, BucketActiveRuns, 0, false, false},
		{"waiting for an answer off the docket", func(in *Inputs, key string) { in.AwaitingAnswer[key] = true }, BucketActiveRuns, 0, true, false},
		{"only unread input off the docket", func(in *Inputs, key string) { in.PendingInput[key] = true }, BucketBacklog, 0, false, true},
		{"stopped past design, session branch still open", func(in *Inputs, key string) {
			in.NextByRun[key] = NextDecision{Stage: "build"}
			in.SessionDocsByRun = map[string][]string{key: {"build"}}
		}, BucketBacklog, 0, false, false},
		{"chore-opened, never started", nil, BucketBacklog, 0, false, false},
		{"machine-spawned, unowned", func(in *Inputs, key string) { in.Index.SpawnedBy[key] = "p/parent" }, BucketBacklog, 0, false, false},
		{"pushed, unowned", func(in *Inputs, key string) { in.Runs[0].Status = run.StatusPushed }, BucketBacklog, 0, false, false},
		{"pushed, asking", func(in *Inputs, key string) {
			in.Runs[0].Status = run.StatusPushed
			in.AwaitingAnswer[key] = true
		}, BucketActiveRuns, 0, false, false},
		{"pushed, docketed", func(in *Inputs, key string) { in.Runs[0].Status = run.StatusPushed; docketed(in, key) }, BucketActiveRuns, 2, false, false},
		{"twin run off the docket", func(in *Inputs, key string) {
			in.Runs[0].Workflow = "twin"
		}, BucketBacklog, 0, false, false},
		{"closed and still on the docket", func(in *Inputs, key string) { in.Runs[0].Status = run.StatusClosed; docketed(in, key) }, BucketCompletedRuns, 0, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rows, err := BuildRows(placementInputs(tc.mutate))
			if err != nil {
				t.Fatal(err)
			}
			if len(rows) != 1 {
				t.Fatalf("rows = %+v, want one", rows)
			}
			r := rows[0]
			if r.Bucket != tc.bucket || r.DocketRank != tc.rank || r.AwaitingAnswer != tc.awaiting || r.PendingInput != tc.pending {
				t.Fatalf("row = bucket %v rank %d awaiting %v pending %v (%q), want %v %d %v %v",
					r.Bucket, r.DocketRank, r.AwaitingAnswer, r.PendingInput, r.Note, tc.bucket, tc.rank, tc.awaiting, tc.pending)
			}
		})
	}
}

// Place is the rule alone.
func TestPlace(t *testing.T) {
	for _, tc := range []struct {
		rank          int
		owned, asking bool
		want          Bucket
	}{
		{3, false, false, BucketActiveRuns},
		{1, true, true, BucketActiveRuns},
		{0, true, false, BucketActiveRuns},
		{0, false, true, BucketActiveRuns},
		{0, false, false, BucketBacklog},
	} {
		if got := Place(tc.rank, tc.owned, tc.asking); got != tc.want {
			t.Errorf("Place(%d, %v, %v) = %v, want %v", tc.rank, tc.owned, tc.asking, got, tc.want)
		}
	}
}

// A Backlog row keeps the composition every open row has: its marks and
// its detail (a workspace label here) wherever it is placed.
func TestBacklogRowKeepsMarksAndDetail(t *testing.T) {
	rows, err := BuildRows(placementInputs(func(in *Inputs, key string) {
		in.Runs[0].Workspace = "ws"
		in.PendingInput[key] = true
	}))
	if err != nil || len(rows) != 1 {
		t.Fatalf("rows = %+v, %v", rows, err)
	}
	if r := rows[0]; r.Bucket != BucketBacklog || r.Detail != "@ws" || !r.PendingInput || r.Note != "sdlc:design · input @ws" {
		t.Fatalf("backlog row = %+v", r)
	}
}

// Order is one row order for every surface: top rows off the docket
// (asking before running, then newest), then the docket by rank, then the
// Backlog newest first, then completed.
func TestPlacementOrder(t *testing.T) {
	now := time.Now().UTC()
	mk := func(id string, status string) *run.Metadata {
		return &run.Metadata{ID: id, Project: "p", Workflow: "sdlc", Status: status}
	}
	ids := []string{"done", "old-backlog", "new-backlog", "rank2", "rank1", "running-old", "running-new", "asking"}
	in := Inputs{
		Now:            now,
		Index:          &run.JournalIndex{LastActivity: map[string]time.Time{}},
		NextByRun:      map[string]NextDecision{},
		Docket:         []string{"p/rank1", "p/rank2"},
		Owned:          map[string]bool{"p/running-old": true, "p/running-new": true},
		AwaitingAnswer: map[string]bool{"p/asking": true},
	}
	for i, id := range ids {
		status := string(run.StatusInProgress)
		if id == "done" {
			status = run.StatusMerged
		}
		in.Runs = append(in.Runs, mk(id, status))
		in.Index.LastActivity["p/"+id] = now.Add(time.Duration(i) * time.Minute)
		in.NextByRun["p/"+id] = NextDecision{Stage: "design"}
	}
	// The newest of all, so recency alone would put it first.
	in.Index.LastActivity["p/rank2"] = now.Add(time.Hour)
	in.Index.LastActivity["p/new-backlog"] = now.Add(2 * time.Hour)
	in.Index.LastActivity["p/asking"] = now.Add(-time.Hour)
	rows, err := BuildRows(in)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, r := range rows {
		got = append(got, r.Run)
	}
	want := []string{"asking", "running-new", "running-old", "rank1", "rank2", "new-backlog", "old-backlog", "done"}
	if len(got) != len(want) {
		t.Fatalf("order = %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("order = %v, want %v", got, want)
		}
	}
}

// A Backlog row carries its brief's heading: as Title, after the stage in
// the note and ahead of the marks, and leading the detail every web
// surface draws.
func TestBacklogRowCarriesTitle(t *testing.T) {
	rows, err := BuildRows(placementInputs(func(in *Inputs, key string) {
		in.Runs[0].Workspace = "ws"
		in.PendingInput[key] = true
		in.TitleByRun = map[string]string{key: "T"}
	}))
	if err != nil || len(rows) != 1 {
		t.Fatalf("rows = %+v, %v", rows, err)
	}
	r := rows[0]
	if r.Bucket != BucketBacklog || r.Title != "T" || r.Note != "sdlc:design · T · input @ws" || r.Detail != "T @ws" {
		t.Fatalf("backlog row = %+v", r)
	}
}

// A pushed Backlog row keeps its PR number in the detail, after the title.
func TestPushedBacklogRowTitleLeadsDetail(t *testing.T) {
	rows, err := BuildRows(placementInputs(func(in *Inputs, key string) {
		in.Runs[0].Status = run.StatusPushed
		in.Index.PRURL = map[string]string{key: "https://github.com/o/r/pull/12"}
		in.TitleByRun = map[string]string{key: "T"}
	}))
	if err != nil || len(rows) != 1 {
		t.Fatalf("rows = %+v, %v", rows, err)
	}
	r := rows[0]
	if r.Bucket != BucketBacklog || r.Title != "T" || r.Detail != "T · #12" || r.Note != "sdlc:awaiting merge: #12 · T" {
		t.Fatalf("pushed backlog row = %+v", r)
	}
}

// Spawn lineage joins after the title in the detail.
func TestBacklogTitleBeforeLineage(t *testing.T) {
	in := placementInputs(func(in *Inputs, key string) {
		in.TitleByRun = map[string]string{key: "T"}
	})
	child := &run.Metadata{ID: "c", Project: "p", Workflow: "sdlc", Status: run.StatusInProgress}
	in.Runs = append(in.Runs, child)
	in.NextByRun["p/c"] = NextDecision{Stage: "design"}
	in.Index.SpawnedBy["p/c"] = "p/r"
	rows, err := BuildRows(in)
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range rows {
		if r.Run == "r" && r.Detail != "T · spawned → p/c" {
			t.Fatalf("spawner row = %+v", r)
		}
		if r.Run == "c" && (r.Title != "" || r.Detail != "") {
			t.Fatalf("untitled child row = %+v", r)
		}
	}
}

// Only the Backlog wears a title: the same run on the docket, owned, or
// asking keeps its note and detail exactly, even with a title supplied.
func TestTopRowsCarryNoTitle(t *testing.T) {
	for _, tc := range []struct {
		name   string
		mutate func(in *Inputs, key string)
		note   string
	}{
		{"docketed", func(in *Inputs, key string) { in.Docket = []string{key} }, "sdlc:design @ws"},
		{"owned", func(in *Inputs, key string) { in.Owned[key] = true }, "sdlc:design @ws"},
		{"asking", func(in *Inputs, key string) { in.AwaitingAnswer[key] = true }, "sdlc:design · ask? @ws"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rows, err := BuildRows(placementInputs(func(in *Inputs, key string) {
				in.Runs[0].Workspace = "ws"
				in.TitleByRun = map[string]string{key: "T"}
				tc.mutate(in, key)
			}))
			if err != nil || len(rows) != 1 {
				t.Fatalf("rows = %+v, %v", rows, err)
			}
			r := rows[0]
			if r.Bucket != BucketActiveRuns || r.Title != "" || r.Note != tc.note || r.Detail != "@ws" {
				t.Fatalf("top row = %+v", r)
			}
		})
	}
}
