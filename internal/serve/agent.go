package serve

import (
	"errors"
	"fmt"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/modulecollective/moe/internal/agent"
	"github.com/modulecollective/moe/internal/agentdefault"
)

type agentVM struct {
	Summary  string
	Revision int
	Error    string
	// Current is the segment that is on: "reset" (the stylesheet) or a
	// backend name while a temporary default holds. Until is its expiry.
	Current string
	Until   string
	// Forced is MOE_FORCE_AGENT, which overrides any default in this process.
	Forced string
}

func defaultAgentView(root string, now time.Time) agentVM {
	s, err := agentdefault.Read(root)
	if err != nil {
		return agentVM{Summary: "Default: unavailable", Error: err.Error()}
	}
	vm := agentVM{Summary: s.Summary(now), Revision: s.Revision, Current: "reset", Forced: os.Getenv("MOE_FORCE_AGENT")}
	if name := s.Active(now); name != "" {
		vm.Current, vm.Until = name, until(s.ExpiresAt)
	}
	return vm
}

// agentSetting is the serve page's agent-default segmented control.
func agentSetting(v agentVM) segmentedVM {
	seg := segmentedVM{ID: "agent-default", Name: "Agent default", Action: "/agent", Field: "agent",
		Hidden: []hiddenField{{"revision", strconvItoa(v.Revision)}}}
	seg.add("reset", "Stylesheet", v.Current, "Use each stage's model stylesheet.")
	for _, name := range agent.Names() {
		seg.add(name, sentence(name), v.Current, "Use "+sentence(name)+" for every stage for 24 hours.")
	}
	switch {
	case v.Error != "":
		seg.Help = v.Error
	case v.Until != "":
		seg.Help = "Until " + v.Until + "."
	}
	if v.Forced != "" {
		seg.Help = strings.TrimSpace(seg.Help + " This process forces " + v.Forced + ".")
	}
	return seg
}

func (s *Server) handleAgent(w http.ResponseWriter, r *http.Request) {
	submitted := r.FormValue("agent")
	desired := ""
	if submitted != "reset" {
		names := agent.Names()
		found := false
		for _, name := range names {
			if name == submitted {
				desired, found = name, true
				break
			}
		}
		if !found {
			http.Error(w, fmt.Sprintf("agent: unknown backend %q (registered: %v)", submitted, names), http.StatusBadRequest)
			return
		}
	}
	revision, err := strconv.Atoi(r.FormValue("revision"))
	if err != nil || revision < 0 {
		http.Error(w, "agent: revision is required", http.StatusBadRequest)
		return
	}
	_, err = agentdefault.Set(s.opts.Root, desired, &revision, time.Now)
	if errors.Is(err, agentdefault.ErrStale) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.WriteHeader(http.StatusConflict)
		s.renderPage(w, r, "agent_conflict.html", pageMeta{Title: "Agent default changed", Crumbs: []crumb{{Label: "Serve", Href: "/serve"}}, Current: "serve"}, struct {
			Error string
			Agent segmentedVM
		}{err.Error(), agentSetting(defaultAgentView(s.opts.Root, time.Now()))})
		return
	}
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	http.Redirect(w, r, "/serve", http.StatusSeeOther)
}
