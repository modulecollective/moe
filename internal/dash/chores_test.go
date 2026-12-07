package dash

import (
	"strings"
	"testing"
	"time"

	"github.com/modulecollective/moe/internal/run"
)

func TestChoresStandingSection(t *testing.T) {
	now := time.Now()
	in := Inputs{
		Now: now, Index: &run.JournalIndex{LastActivity: map[string]time.Time{}},
		Runs:            []*run.Metadata{{Project: "moe", ID: "parked", Workflow: "sdlc", Status: run.StatusInProgress}},
		NextByRun:       map[string]NextDecision{"moe/parked": {Stage: "design"}},
		DesignUnsettled: map[string]bool{"moe/parked": true},
		Intents:         []IntentInput{{Project: "moe", Slug: "north-star", Title: "Direction"}},
		Chores: []ChoreInput{
			{Project: "moe", Name: "a-judged", Status: "judged — review decides", Summary: "when docs change"},
			{Project: "moe", Name: "z-due", Status: "due — cadence", Summary: "every 30d", Due: true},
			{Project: "moe", Name: "b-idle", Status: "not due", Summary: "on *.go"},
			{Project: "other", Name: "a-due", Status: "due — cadence", Due: true},
		},
	}
	rows, err := BuildRows(in)
	if err != nil {
		t.Fatal(err)
	}
	var order []string
	for _, r := range rows {
		order = append(order, r.Project+"/"+r.Run)
	}
	if got, want := strings.Join(order, ","), "moe/north-star,moe/z-due,other/a-due,moe/a-judged,moe/b-idle,moe/parked"; got != want {
		t.Fatalf("order %s, want %s", got, want)
	}
	buckets := map[Bucket]int{}
	notes := map[string]string{}
	for _, r := range rows {
		buckets[r.Bucket]++
		notes[r.Project+"/"+r.Run] = r.Note
	}
	if buckets[BucketIntents] != 1 || buckets[BucketChores] != 4 || buckets[BucketBacklog] != 1 {
		t.Fatalf("buckets %v", buckets)
	}
	for key, want := range map[string]string{"moe/a-judged": "judged — review decides · when docs change", "moe/z-due": "due — cadence · every 30d"} {
		if notes[key] != want {
			t.Fatalf("%s note %q, want %q", key, notes[key], want)
		}
	}
	if Live(rows) {
		t.Fatal("chore rows read as live")
	}
	in.ProjectFilter = "moe"
	rows, err = BuildRows(in)
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range rows {
		if r.Project != "moe" {
			t.Fatal("project filter", r)
		}
	}
	in.WorkflowFilter = "sdlc"
	rows, err = BuildRows(in)
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range rows {
		if r.Bucket == BucketChores {
			t.Fatal("workflow filter", r)
		}
	}
}
