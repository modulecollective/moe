package serve

import (
	"errors"
	"net/http"
	"strconv"

	"github.com/modulecollective/moe/internal/overrides"
)

type pauseVM struct {
	Summary  string
	Revision int
	Active   bool
	Error    string
}

func pauseView(root string) pauseVM {
	state, err := overrides.Read(root)
	if err != nil {
		return pauseVM{Summary: "automatic sweep pause unavailable", Error: err.Error()}
	}
	return pauseVM{Summary: state.PauseSummary(), Revision: state.Revision, Active: state.SweepsPaused}
}

// sweepSwitch is the serve page's automatic-sweeps switch: on while sweeps
// are allowed, off while the operator holds them.
func sweepSwitch(p pauseVM) switchVM {
	sw := switchVM{ID: "serve-pause", Name: "Automatic sweeps", On: !p.Active,
		Hidden: []hiddenField{{"revision", strconvItoa(p.Revision)}}}
	if p.Active {
		sw.Action, sw.Title = "/serve/unpause", "Start sweeping again."
		sw.Help = "Paused. A sweep that had already started still finishes."
	} else {
		sw.Action, sw.Title = "/serve/pause", "Stop starting new sweeps."
		sw.Help = "Serve starts a sweep when a project has new work."
	}
	if p.Error != "" {
		sw.Disabled, sw.Help = true, p.Error
	}
	return sw
}

func (s *Server) handlePause(w http.ResponseWriter, r *http.Request) {
	revision, err := strconv.Atoi(r.FormValue("revision"))
	if err != nil || revision < 0 {
		http.Error(w, "serve pause: revision is required", http.StatusBadRequest)
		return
	}
	_, err = overrides.SetSweepsPaused(s.opts.Root, r.URL.Path == "/serve/pause", &revision)
	if errors.Is(err, overrides.ErrStale) {
		view := pauseView(s.opts.Root)
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.WriteHeader(http.StatusConflict)
		s.renderPage(w, r, "pause_conflict.html", pageMeta{Title: "Sweep pause changed", Crumbs: []crumb{{Label: "Serve", Href: "/serve"}}, Current: "serve"}, struct {
			Switch switchVM
			Error  string
		}{sweepSwitch(view), err.Error()})
		return
	}
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	http.Redirect(w, r, "/serve", http.StatusSeeOther)
}
