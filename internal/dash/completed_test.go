package dash

import (
	"testing"

	"github.com/modulecollective/moe/internal/run"
)

// Old idea records: a closed one is history, a COMPLETED row; a promoted
// one is off the board.
func TestOldIdeaRows(t *testing.T) {
	runs := []*run.Metadata{
		{ID: "dropped", Project: "p", Workflow: IdeaWorkflow, Status: run.StatusClosed},
		{ID: "handed-off", Project: "p", Workflow: IdeaWorkflow, Status: run.StatusPromoted},
	}
	rows := BuildRows(Inputs{Runs: runs, Index: &run.JournalIndex{}})
	if len(rows) != 1 || rows[0].Run != "dropped" || rows[0].Bucket != BucketCompletedRuns || rows[0].Note != "idea:closed" {
		t.Fatalf("rows = %+v, want only the closed idea, completed", rows)
	}
}

func TestCompletedCutoffCountsRows(t *testing.T) {
	for _, tc := range []struct{ n, cap, want int }{{12, 5, 5}, {12, 0, 0}, {12, 100, 12}, {0, 5, 0}} {
		if got := CompletedCutoff(tc.n, tc.cap); got != tc.want {
			t.Errorf("CompletedCutoff(%d,%d) = %d, want %d", tc.n, tc.cap, got, tc.want)
		}
	}
}
