package dash

import (
	"testing"
	"time"

	"github.com/modulecollective/moe/internal/run"
)

// backlogInputs is one in-progress sdlc run waiting at design, with
// mutate adjusting the derived state around it.
func backlogInputs(mutate func(in *Inputs, key string)) Inputs {
	md := &run.Metadata{ID: "parked", Project: "p", Workflow: "sdlc", Status: run.StatusInProgress}
	key := "p/parked"
	in := Inputs{
		Now:             time.Now().UTC(),
		Runs:            []*run.Metadata{md},
		Index:           &run.JournalIndex{LastActivity: map[string]time.Time{key: time.Now().UTC()}},
		NextByRun:       map[string]NextDecision{key: {Stage: "design"}},
		DesignUnsettled: map[string]bool{key: true},
		Owned:           map[string]bool{},
		AwaitingAnswer:  map[string]bool{},
	}
	if mutate != nil {
		mutate(&in, key)
	}
	return in
}

// Backlog is derived: an in-progress sdlc run whose design is unsettled,
// with no open session, no owning invocation and no question waiting, is
// a Backlog row. Any one of those signs of life makes it Active, and a
// settled design (past design, machine-minted, chore-rooted) is Active.
func TestUnstartedRunIsBacklog(t *testing.T) {
	for _, tc := range []struct {
		name   string
		mutate func(in *Inputs, key string)
		want   Bucket
	}{
		{"unstarted", nil, BucketBacklog},
		{"session open", func(in *Inputs, key string) { in.SessionDocsByRun = map[string][]string{key: {"design"}} }, BucketActiveRuns},
		{"owned", func(in *Inputs, key string) { in.Owned[key] = true }, BucketActiveRuns},
		{"awaiting an answer", func(in *Inputs, key string) { in.AwaitingAnswer[key] = true }, BucketActiveRuns},
		{"design settled", func(in *Inputs, key string) { delete(in.DesignUnsettled, key) }, BucketActiveRuns},
		{"closed", func(in *Inputs, key string) { in.Runs[0].Status = run.StatusClosed }, BucketCompletedRuns},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rows, err := BuildRows(backlogInputs(tc.mutate))
			if err != nil {
				t.Fatal(err)
			}
			if len(rows) != 1 || rows[0].Bucket != tc.want {
				t.Fatalf("rows = %+v, want one %v row", rows, tc.want)
			}
		})
	}
}

// A Backlog row carries no stage detail: nothing is running, so the note
// keeps its workflow and stage and drops the active tail.
func TestBacklogRowHasNoDetail(t *testing.T) {
	rows, err := BuildRows(backlogInputs(nil))
	if err != nil || len(rows) != 1 {
		t.Fatalf("rows = %+v, %v", rows, err)
	}
	if r := rows[0]; r.Bucket != BucketBacklog || r.Detail != "" || r.Run != "parked" {
		t.Fatalf("backlog row = %+v", r)
	}
}
