package dash

import (
	"strings"
	"testing"
	"time"

	"github.com/modulecollective/moe/internal/run"
)

// buildPromote runs BuildRows over the given runs with both lineage
// edge maps and returns the rows keyed by "<project>/<run>" plus the
// ordered row slice. Includes the PromotedTo index. All three maps are keyed (and
// PromotedTo/SpawnedBy valued) by qualified "<project>/<slug>".
func buildPromote(t *testing.T, runs []*run.Metadata, when map[string]time.Time, promotedTo, spawnedBy map[string]string) (map[string]Row, []Row) {
	t.Helper()
	next := make(map[string]NextDecision)
	for _, md := range runs {
		if md.Status == run.StatusInProgress && md.Workflow != IdeaWorkflow {
			next[md.Project+"/"+md.ID] = NextDecision{Stage: "code"}
		}
	}
	idx := &run.JournalIndex{LastActivity: when, PromotedTo: promotedTo, SpawnedBy: spawnedBy}
	rows, err := BuildRows(Inputs{Now: time.Now().UTC(), Runs: runs, Index: idx, NextByRun: next})
	if err != nil {
		t.Fatalf("BuildRows: %v", err)
	}
	byKey := make(map[string]Row, len(rows))
	for _, r := range rows {
		byKey[r.Project+"/"+r.Run] = r
	}
	return byKey, rows
}

func promotedIdea(project, id string) *run.Metadata {
	return &run.Metadata{ID: id, Project: project, Workflow: IdeaWorkflow, Status: run.StatusPromoted}
}

func mergedRun(project, id string) *run.Metadata {
	return &run.Metadata{ID: id, Project: project, Workflow: "sdlc", Status: run.StatusMerged}
}

func keysOf(rows []Row, bucket Bucket) []string {
	var out []string
	for _, r := range rows {
		if r.Bucket == bucket {
			out = append(out, r.Project+"/"+r.Run)
		}
	}
	return out
}

// A closed idea is history: a COMPLETED row.
func TestClosedIdeaStaysCompleted(t *testing.T) {
	runs := []*run.Metadata{{ID: "dropped", Project: "p", Workflow: IdeaWorkflow, Status: run.StatusClosed}}
	byKey, _ := buildPromote(t, runs, map[string]time.Time{"p/dropped": time.Now().UTC()}, nil, nil)
	if r := byKey["p/dropped"]; r.Bucket != BucketCompletedRuns || r.Note != "idea:closed" {
		t.Fatalf("closed idea row = %+v", r)
	}
}

func TestPromoteAndSpawnKeepOwnRecency(t *testing.T) {
	base := time.Now().UTC()
	runs := []*run.Metadata{promotedIdea("p", "idea"), mergedRun("p", "successor"), closedRun("p", "pulse", "pulse"), mergedRun("p", "unrelated")}
	when := map[string]time.Time{"p/idea": base.Add(-21 * 24 * time.Hour), "p/successor": base.Add(-2 * time.Hour), "p/pulse": base.Add(-time.Hour), "p/unrelated": base.Add(-24 * time.Hour)}
	byKey, rows := buildPromote(t, runs, when, map[string]string{"p/idea": "p/successor"}, map[string]string{"p/pulse": "p/successor"})
	if got, want := strings.Join(keysOf(rows, BucketCompletedRuns), ","), "p/pulse,p/successor,p/unrelated"; got != want {
		t.Fatalf("completed = %s, want %s", got, want)
	}
	// A promoted idea is an old record off the board: the run it became
	// is listed in its own right.
	if _, ok := byKey["p/idea"]; ok {
		t.Fatalf("promoted idea has a row: %+v", byKey["p/idea"])
	}
}

// An open idea from before ideas became runs waits in BACKLOG for
// `moe idea convert`; its closed successor stays completed.
func TestPromoteReopenedIdeaDoesNotFold(t *testing.T) {
	base := time.Now().UTC()
	runs := []*run.Metadata{
		{ID: "some-idea", Project: "p", Workflow: IdeaWorkflow, Status: run.StatusInProgress},
		closedRun("p", "the-run", "sdlc"),
	}
	when := map[string]time.Time{
		"p/some-idea": base.Add(-1 * time.Hour),
		"p/the-run":   base.Add(-3 * time.Hour),
	}
	byKey, rows := buildPromote(t, runs, when, map[string]string{"p/some-idea": "p/the-run"}, nil)

	if got := strings.Join(keysOf(rows, BucketBacklog), ","); got != "p/some-idea" {
		t.Fatalf("backlog rows = %s, want the open idea alone at top level", got)
	}
	if got := strings.Join(keysOf(rows, BucketCompletedRuns), ","); got != "p/the-run" {
		t.Fatalf("completed rows = %s, want the abandoned run left flat in COMPLETED", got)
	}
	if got, want := byKey["p/some-idea"].Note, "idea:unconverted · run moe idea convert"; got != want {
		t.Fatalf("open idea note = %q, want %q", got, want)
	}
}

// An open successor stays ACTIVE; its promoted idea is off the board.
func TestPromoteOpenSuccessorStaysFlat(t *testing.T) {
	base := time.Now().UTC()
	runs := []*run.Metadata{
		promotedIdea("p", "some-idea"),
		{ID: "the-run", Project: "p", Workflow: "sdlc", Status: run.StatusInProgress},
	}
	when := map[string]time.Time{
		"p/some-idea": base.Add(-21 * 24 * time.Hour),
		"p/the-run":   base.Add(-2 * time.Hour),
	}
	byKey, rows := buildPromote(t, runs, when, map[string]string{"p/some-idea": "p/the-run"}, nil)

	if got := strings.Join(keysOf(rows, BucketActiveRuns), ","); got != "p/the-run" {
		t.Fatalf("active rows = %s, want the open successor top-level", got)
	}
	if got := strings.Join(keysOf(rows, BucketCompletedRuns), ","); got != "" {
		t.Fatalf("completed rows = %s, want none", got)
	}
	if _, ok := byKey["p/some-idea"]; ok {
		t.Fatal("promoted idea has a row")
	}
}

// TestLegacyTaggedIdeaNoteIsPlain: a retired workflow tag left in an
// idea's run.json licenses nothing, so the board does not show it.
func TestLegacyTaggedIdeaNoteIsPlain(t *testing.T) {
	runs := []*run.Metadata{
		{ID: "legacy", Project: "p", Workflow: IdeaWorkflow, Status: run.StatusInProgress, PromoteTo: "sdlc", DesignOnly: true},
	}
	when := map[string]time.Time{"p/legacy": time.Now().UTC().Add(-2 * time.Hour)}
	byKey, _ := buildPromote(t, runs, when, nil, nil)
	if got, want := byKey["p/legacy"].Note, "idea:unconverted · run moe idea convert"; got != want {
		t.Fatalf("legacy tagged idea note = %q, want %q", got, want)
	}
}
