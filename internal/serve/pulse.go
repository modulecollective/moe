package serve

import (
	"time"

	"github.com/modulecollective/moe/internal/dash"
)

// pulseVM is the last sweep and current admission evidence.
type pulseVM struct{ LastRun, LastAgo, Quota string }

// pulseView assembles the section from the board's rows, the serve panel
// and the current quota admission evidence.
func (s *Server) pulseView(now time.Time, rows []dash.Row) pulseVM {
	var vm pulseVM
	if last := dash.LastPulse(rows); last != nil {
		vm.LastRun, vm.LastAgo = last.Project+"/"+last.Run, dash.HumanAgo(now, last.When)
	}
	if s.opts.SurveyAdmission != nil {
		vm.Quota = s.opts.SurveyAdmission(now).Summary(now)
	}
	for _, p := range s.activity.snapshot(now).Projects {
		if vm.Quota != "" && p.Sweeping() {
			vm.Quota = "survey running"
			break
		}
	}
	return vm
}
