package serve

import (
	"errors"
	"net/http"
	"strconv"
	"time"

	"github.com/modulecollective/moe/internal/servepause"
)

type pauseVM struct {
	Summary  string
	Revision int
	Active   bool
	Error    string
	// Until is the pause's expiry as helper text, while it holds.
	Until string
}

func pauseView(root string, now time.Time) pauseVM {
	state, err := servepause.Read(root)
	if err != nil {
		return pauseVM{Summary: "automatic sweep pause unavailable", Error: err.Error()}
	}
	vm := pauseVM{Summary: state.Summary(now), Revision: state.Revision, Active: state.Active(now)}
	if vm.Active {
		vm.Until = until(state.ExpiresAt)
	}
	return vm
}

// sweepSwitch is the serve page's automatic-sweeps switch: on while sweeps
// are allowed, off while the 24-hour pause holds.
func sweepSwitch(p pauseVM) switchVM {
	sw := switchVM{ID: "serve-pause", Name: "Automatic sweeps", On: !p.Active,
		Hidden: []hiddenField{{"revision", strconvItoa(p.Revision)}}}
	if p.Active {
		sw.Action, sw.Title = "/serve/unpause", "Start sweeping again now."
		sw.Help = "Paused until " + p.Until + ". A sweep that had already started still finishes."
	} else {
		sw.Action, sw.Title = "/serve/pause", "Stop starting new sweeps for 24 hours."
		sw.Help = "Serve starts a sweep when a project has new work. Turn off to pause for 24 hours."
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
	_, err = servepause.Set(s.opts.Root, r.URL.Path == "/serve/pause", &revision, time.Now)
	if errors.Is(err, servepause.ErrStale) {
		view := pauseView(s.opts.Root, time.Now())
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
