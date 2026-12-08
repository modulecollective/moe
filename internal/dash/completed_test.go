package dash

import (
	"testing"

	"github.com/modulecollective/moe/internal/run"
)

func closedRun(project, id, workflow string) *run.Metadata {
	return &run.Metadata{ID: id, Project: project, Workflow: workflow, Status: run.StatusClosed}
}

func TestCompletedCutoffCountsRows(t *testing.T) {
	for _, tc := range []struct{ n, cap, want int }{{12, 5, 5}, {12, 0, 0}, {12, 100, 12}, {0, 5, 0}} {
		if got := CompletedCutoff(tc.n, tc.cap); got != tc.want {
			t.Errorf("CompletedCutoff(%d,%d) = %d, want %d", tc.n, tc.cap, got, tc.want)
		}
	}
}
