package cli

import (
	"errors"
	"testing"

	"github.com/modulecollective/moe/internal/dash"
	"github.com/modulecollective/moe/internal/run"
	"github.com/modulecollective/moe/internal/runsock"
)

// Who runs a turn: serve only for a headless turn serve launched; an
// attended turn or one started outside serve is the operator's. A run
// with no owner is stopped; one whose owner probe failed is not known to
// be, and an open idea or intent has no stages to stop.
func TestObservationDriverStageAndStopped(t *testing.T) {
	live := func(interactive bool, serveLaunch string) *runsock.Status {
		return &runsock.Status{Stage: "build", Interactive: interactive, Origin: runsock.Origin{ServeLaunch: serveLaunch}}
	}
	for _, tc := range []struct {
		name    string
		o       RunObservation
		driver  string
		stage   string
		stopped bool
	}{
		{"serve headless", RunObservation{Status: run.StatusInProgress, Owned: true, Live: live(false, "s-1")}, "serve", "build", false},
		{"serve attended", RunObservation{Status: run.StatusInProgress, Owned: true, Live: live(true, "s-1")}, "operator", "build", false},
		{"terminal headless", RunObservation{Status: run.StatusInProgress, Owned: true, Live: live(false, "")}, "operator", "build", false},
		{"no owner", RunObservation{Status: run.StatusInProgress}, "", "", true},
		{"owner unknown", RunObservation{Status: run.StatusInProgress, OwnerErr: errors.New("probe")}, "", "", false},
		{"pushed", RunObservation{Status: run.StatusPushed}, "", "", false},
		{"open idea", RunObservation{Workflow: dash.IdeaWorkflow, Status: run.StatusInProgress}, "", "", false},
		{"open intent", RunObservation{Workflow: dash.IntentWorkflow, Status: run.StatusInProgress}, "", "", false},
	} {
		if d, s, st := tc.o.Driver(), tc.o.LiveStage(), tc.o.Stopped(); d != tc.driver || s != tc.stage || st != tc.stopped {
			t.Errorf("%s: driver %q stage %q stopped %v, want %q %q %v", tc.name, d, s, st, tc.driver, tc.stage, tc.stopped)
		}
	}
}
