// Package serve — the operator's input channel to a run.
//
// Two surfaces: /input, the board-wide queue of questions runs have
// asked and notes they are still carrying, and one POST per run that
// takes a note. The operator only ever writes notes: a note on a run with
// an open question is its answer (internal/input decides that).
// Both are journal-only. The write lands one commit and returns; the
// heartbeat is what turns that commit back into motion, exactly as it
// does for the advance mark.
//
// internal/input is imported directly rather than crossing the seam as
// an Options callback, the same way runopen is: neither package needs
// the workflow registry, and a callback would only be indirection.
package serve

import (
	"errors"
	"html/template"
	"net/http"
	"net/url"
	"strings"

	"github.com/modulecollective/moe/internal/input"
	"github.com/modulecollective/moe/internal/run"
)

// inputQueueVM is the /input page: the questions needing the operator,
// each with its own reply box, then what has already been given and is
// waiting on a turn.
type inputQueueVM struct {
	// Project scopes the page when the operator arrived from a project
	// hub; empty is the board-wide view.
	Project string
	Asked   []openPingVM
	Given   []pendingVM
}

// inputFormVM is a run's one input box, on its page and under each run
// waiting for input on /input.
type inputFormVM struct {
	Project string
	Slug    string
	URL     string
	// Hint is the open question's help text (input.Entry.AnswerHint),
	// rendered under the textarea and named by its aria-describedby;
	// empty with no question open, or one that carries none.
	Hint string
}

// openPingVM is one run waiting for input: its question, run link and
// input box.
type openPingVM struct {
	ID string
	inputFormVM
	// Question is the question with `backtick` spans as <code>.
	Question template.HTML
}

// pendingVM is one piece of input the operator has given, listed
// read-only. Question is set when it answered one, so the row reads like
// the run page's history: what was asked, then what was sent. Both carry
// `backtick` spans as <code>. State is the run page's badge word (Pending,
// or Read at <stage>); Read mutes it.
type pendingVM struct {
	ID       string
	URL      string
	Question template.HTML
	Text     template.HTML
	State    string
	Read     bool
}

func newOpenPing(projectID, slug string, e input.Entry) openPingVM {
	return openPingVM{
		ID:          projectID + "/" + slug,
		inputFormVM: inputFormVM{Project: projectID, Slug: slug, URL: "/run/" + projectID + "/" + slug, Hint: e.AnswerHint()},
		Question:    codeSpansHTML(e.Question),
	}
}

// handleInputQueue renders the board's input: runs waiting for input
// first, because those need the operator, then every piece of input
// given, newest first, each pending or read, so one page answers "what
// needs me, and what have I said." Read-only in the GET sense, so it serves on an
// unarmed serve like the rest of the browse routes.
//
// A malformed record degrades to a missing row and a log line rather
// than a 500: the operator came here to answer the other questions.
func (s *Server) handleInputQueue(w http.ResponseWriter, r *http.Request) {
	// ?project= scopes the page the way the hub's link means it: the
	// count on a project page has to name what that page's link opens.
	projectID := r.URL.Query().Get("project")
	waiting, errs := input.Scan(s.opts.Root, projectID)
	given, historyErrs := input.History(s.opts.Root, projectID)
	for _, err := range append(errs, historyErrs...) {
		s.logf("input: %v", err)
	}
	vm := inputQueueVM{Project: projectID}
	for _, wt := range waiting {
		if wt.Entry.Open() {
			vm.Asked = append(vm.Asked, newOpenPing(wt.Project, wt.Run, wt.Entry))
		}
	}
	for _, wt := range given {
		vm.Given = append(vm.Given, pendingVM{
			ID:       wt.Project + "/" + wt.Run,
			URL:      "/run/" + wt.Project + "/" + wt.Run,
			Question: codeSpansHTML(wt.Entry.Question),
			Text:     codeSpansHTML(wt.Entry.Text),
			State:    entryState(wt.Entry),
			Read:     wt.Entry.Delivered(),
		})
	}

	meta := pageMeta{Title: "Input", Current: "input"}
	if projectID != "" {
		meta.Crumbs = []crumb{{Label: "Projects", Href: "/projects"}, {Label: projectID, Href: "/projects/" + projectID}, {Label: "Input"}}
	}
	s.renderPage(w, r, "input.html", meta, vm)
}

// openPingCount is how many questions are waiting on the operator, for
// the dash and hub links that render only when there is something to
// link to. A count, not a permanent navigation landmark: the queue
// should be invisible on a board with nothing asking.
//
// Counts questions only, not pending notes. The link's job is "something
// needs you"; a note already given needs a turn, not a tap.
//
// Errors are logged and counted as zero — a link is not the place to
// surface a broken record.
func (s *Server) openPingCount(projectID string) int {
	waiting, errs := input.Scan(s.opts.Root, projectID)
	for _, err := range errs {
		s.logf("input count: %v", err)
	}
	n := 0
	for _, wt := range waiting {
		if wt.Entry.Open() {
			n++
		}
	}
	return n
}

// handleInput takes the operator's note for a run, which answers its open
// question when it has one. Journal-only — one commit, no agent, no
// child — which is why it carries no dynamic-mode gate, same as the
// advance mark.
func (s *Server) handleInput(w http.ResponseWriter, r *http.Request) {
	projectID := r.PathValue("project")
	slug := r.PathValue("slug")
	id := projectID + "/" + slug

	// Browsers send \r\n in textarea bodies; the record lives on disk as
	// LF, same normalisation every other prose form here does.
	text := strings.ReplaceAll(r.FormValue("text"), "\r\n", "\n")
	if strings.TrimSpace(text) == "" {
		http.Error(w, "input: nothing to write", http.StatusBadRequest)
		return
	}

	_, err := input.Add(s.opts.Root, projectID, slug, text)
	switch {
	case err == nil:
	case errors.Is(err, run.ErrRunNotFound):
		http.Error(w, "no such run: "+id, http.StatusNotFound)
		return
	case errors.Is(err, input.ErrNotLive):
		http.Error(w, "input: "+err.Error(), http.StatusConflict)
		return
	case errors.Is(err, input.ErrEmpty):
		http.Error(w, "input: "+err.Error(), http.StatusBadRequest)
		return
	default:
		s.logf("input %s: %v", id, err)
		http.Error(w, "input: "+err.Error(), http.StatusInternalServerError)
		return
	}
	// Back where the operator was. The queue is the phone surface, and
	// answering from it should leave them looking at what's left rather
	// than on a run page they never opened. Only the path is honoured, and
	// only when it is the queue — a Referer is attacker-controllable, so
	// it picks between two known destinations here rather than becoming
	// one.
	if u, err := url.Parse(r.Referer()); err == nil && u.Path == "/input" {
		http.Redirect(w, r, "/input?"+u.RawQuery, http.StatusSeeOther)
		return
	}
	http.Redirect(w, r, "/run/"+projectID+"/"+slug, http.StatusSeeOther)
}

// runInputsVM is a run page's input section: the full history with
// delivery markers, the open question's reply box, and — while the run
// is live — a box for an unprompted note.
type runInputsVM struct {
	Entries []runInputVM
	// Form is the input box, nil on a terminal run, which keeps its history
	// and loses the form: there is no next turn to deliver to.
	Form *inputFormVM
}

// Any reports whether the section has anything to render at all.
func (v runInputsVM) Any() bool { return len(v.Entries) > 0 || v.Form != nil }

type runInputVM struct {
	// Question is empty on an operator note.
	Question string
	// Open marks the question still awaiting the operator, which reads at
	// body weight; answered and withdrawn ones stay muted.
	Open bool
	Text string
	// State is the status displayed on the history badge.
	State string
}

// gatherRunInputs reads a run's input history for its page. A run with
// no record and no next turn — nearly all of them — renders no section.
// Terminal runs keep their history: what the operator said is part of
// how the run went, even though nothing more can be written.
func (s *Server) gatherRunInputs(projectID, slug string, md *run.Metadata) runInputsVM {
	var vm runInputsVM
	if md.Status == run.StatusInProgress || md.Status == run.StatusPushed {
		vm.Form = &inputFormVM{Project: projectID, Slug: slug, URL: "/run/" + projectID + "/" + slug}
	}
	f, err := input.Load(s.opts.Root, projectID, slug)
	if err != nil {
		s.logf("run inputs %s/%s: %v", projectID, slug, err)
		return vm
	}
	for _, e := range f.Notes {
		vm.Entries = append(vm.Entries, runInputVM{
			Question: e.Question,
			Open:     e.Open(),
			Text:     e.Text,
			State:    entryState(e),
		})
		if e.Open() && vm.Form != nil {
			vm.Form.Hint = e.AnswerHint()
		}
	}
	return vm
}

func entryState(e input.Entry) string {
	switch {
	case e.Withdrawn:
		return "Withdrawn"
	case e.Open():
		return "Unanswered"
	case e.Delivered():
		return "Read at " + e.DeliveredTo
	default:
		return "Pending"
	}
}
