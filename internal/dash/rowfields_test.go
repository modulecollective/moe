package dash

import (
	"testing"

	"github.com/modulecollective/moe/internal/run"
)

// TestBuildRowsCarriesActiveFactsAsFields: the facts the terminal glues
// into an ACTIVE row's note also arrive as fields, so the web composes
// the row without parsing Note. Note itself is the terminal's line and
// is pinned by the tests beside this one.
func TestBuildRowsCarriesActiveFactsAsFields(t *testing.T) {
	building := &run.Metadata{ID: "fix-it", Project: "alpha", Status: run.StatusInProgress, Workflow: "sdlc",
		Workspace: "main", Reaped: &run.ReapNote{Doc: "build", At: "2026-12-01T10:00:00Z", Tip: "abc"}}
	pushed := &run.Metadata{ID: "ship-it", Project: "alpha", Status: run.StatusPushed, Workflow: "sdlc"}
	child := &run.Metadata{ID: "child", Project: "alpha", Status: run.StatusInProgress, Workflow: "sdlc"}
	in := Inputs{
		Runs: []*run.Metadata{building, pushed, child},
		Index: &run.JournalIndex{
			PRURL:     map[string]string{"alpha/ship-it": "https://github.com/o/r/pull/42"},
			SpawnedBy: map[string]string{"alpha/child": "alpha/fix-it"},
		},
		NextByRun: map[string]NextDecision{
			"alpha/fix-it": {Stage: "build"},
			"alpha/child":  {Stage: "design"},
		},
		SessionDocsByRun: map[string][]string{"alpha/fix-it": {"build"}},
		AwaitingAnswer:   map[string]bool{"alpha/fix-it": true},
		PendingInput:     map[string]bool{"alpha/fix-it": true},
	}
	rows, err := BuildRows(in)
	if err != nil {
		t.Fatal(err)
	}
	by := map[string]Row{}
	for _, r := range rows {
		by[r.Run] = r
	}

	r := by["fix-it"]
	if r.Workflow != "sdlc" || r.Stage != "build" || r.RunningDoc != "build" {
		t.Errorf("fix-it stage facts = %q %q %q", r.Workflow, r.Stage, r.RunningDoc)
	}
	if !r.AwaitingAnswer || !r.PendingInput || !r.Unfinished {
		t.Errorf("fix-it marks = %v %v %v, want all three", r.AwaitingAnswer, r.PendingInput, r.Unfinished)
	}
	if want := "@main · spawned → alpha/child"; r.Detail != want {
		t.Errorf("fix-it detail = %q, want %q", r.Detail, want)
	}
	if want := "sdlc:build [running] · ask? · input · unfinished @main · spawned → alpha/child"; r.Note != want {
		t.Errorf("fix-it note = %q, want the terminal line unchanged: %q", r.Note, want)
	}

	if p := by["ship-it"]; p.Stage != "awaiting merge" || p.Detail != "#42" || p.AwaitingAnswer || p.PendingInput || p.Unfinished {
		t.Errorf("ship-it = %+v, want stage awaiting merge, detail #42, no marks", p)
	}
	if c := by["child"]; c.Detail != "" {
		t.Errorf("child detail = %q, want empty", c.Detail)
	}
}
