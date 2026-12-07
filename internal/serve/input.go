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
	"fmt"
	"html/template"
	"net/http"
	"net/url"
	"strings"
	"time"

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
	Given   []inputEntryVM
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

// inputEntryVM is one entry in an input history, drawn by the shared
// "inputentry" row on the run page and /input. URL and RunID are set on
// /input, where rows from many runs mix. Question is set when the entry
// asked one, Text when input was given; both carry `backtick` spans as
// <code>. State is the badge word; Attention marks the ones still owed
// (Unread, Unanswered). When is the entry's latest write
// (input.EntryTimes).
type inputEntryVM struct {
	RunID     string
	URL       string
	Question  template.HTML
	Text      template.HTML
	Open      bool
	State     string
	Attention bool
	WhenText  string
	WhenTitle string
	// CommentAt and CommentURL are set on a canvas comment: its address
	// and the link to it beside its block on the canvas page. Reply is
	// the agent's answer to it.
	CommentAt  string
	CommentURL string
	Reply      string
}

func newInputEntry(e input.Entry, at time.Time) inputEntryVM {
	vm := inputEntryVM{
		Question:  codeSpansHTML(e.Question),
		Text:      codeSpansHTML(e.Text),
		Open:      e.Open(),
		State:     entryState(e),
		Attention: e.Open() || e.Pending() || e.Held,
		Reply:     e.Reply,
	}
	vm.WhenText, vm.WhenTitle = relTime(time.Now(), at)
	return vm
}

// withComment links a comment entry to its block on the canvas page, or
// a code comment to its row on the Diff page.
func (vm inputEntryVM) withComment(projectID, slug string, e input.Entry, diffURL func(projectID, slug string) string) inputEntryVM {
	if e.Anchor == nil {
		return vm
	}
	vm.CommentAt = e.Anchor.Address()
	if e.Anchor.IsCode() {
		if url := diffURL(projectID, slug); url != "" {
			vm.CommentURL = fmt.Sprintf("%s#comment-%d", url, e.ID)
		}
		return vm
	}
	// A directory-form stage's files are each their own page.
	stage := e.Anchor.Stage
	if e.Anchor.File != "" {
		stage += "/" + url.PathEscape(e.Anchor.File)
	}
	vm.CommentURL = fmt.Sprintf("/run/%s/%s/canvas/%s#comment-%d", projectID, slug, stage, e.ID)
	return vm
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
// given on the open runs, newest first, each unread or read, so one page
// answers "what needs me, and what have I said." Read-only in the GET
// sense, so it serves on an unarmed serve like the rest of the browse
// routes.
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
		row := newInputEntry(wt.Entry, wt.When).withComment(wt.Project, wt.Run, wt.Entry, s.diffURL)
		row.RunID, row.URL = wt.Project+"/"+wt.Run, "/run/"+wt.Project+"/"+wt.Run
		vm.Given = append(vm.Given, row)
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
	// Earlier is the history behind a disclosure; Entries is what shows:
	// the last few entries and any older question still open.
	Earlier []inputEntryVM
	Entries []inputEntryVM
	// Form is the input box, nil on a terminal run, which keeps its history
	// and loses the form: there is no next turn to deliver to.
	Form *inputFormVM
}

// Any reports whether the section has anything to render at all.
func (v runInputsVM) Any() bool { return len(v.Entries) > 0 || len(v.Earlier) > 0 || v.Form != nil }

// recentInputs is how many of the newest entries a run page shows before
// the rest fold away.
const recentInputs = 3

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
	var at map[string]time.Time
	if len(f.Notes) > 0 {
		if at, err = input.EntryTimes(s.opts.Root); err != nil {
			s.logf("run inputs %s/%s: %v", projectID, slug, err)
		}
	}
	for _, e := range f.Notes {
		vm.Entries = append(vm.Entries, newInputEntry(e, at[fmt.Sprintf("%s/%s#%d", projectID, slug, e.ID)]).withComment(projectID, slug, e, s.diffURL))
		if e.Open() && vm.Form != nil {
			vm.Form.Hint = e.AnswerHint()
		}
	}
	// A long conversation folds: the newest few stay, an open question
	// stays wherever it is, and the rest wait behind "Show earlier".
	if cut := len(vm.Entries) - recentInputs; cut > 0 {
		var shown []inputEntryVM
		for i, e := range vm.Entries {
			if i < cut && !e.Open {
				vm.Earlier = append(vm.Earlier, e)
			} else {
				shown = append(shown, e)
			}
		}
		vm.Entries = shown
	}
	return vm
}

func entryState(e input.Entry) string {
	switch {
	case e.Withdrawn:
		return "Withdrawn"
	case e.Held:
		return "Saved"
	case e.Open():
		return "Unanswered"
	case e.Delivered():
		return "Read at " + e.DeliveredTo
	default:
		return "Unread"
	}
}
