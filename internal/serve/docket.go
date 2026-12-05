package serve

import (
	"errors"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/modulecollective/moe/internal/dash"
	"github.com/modulecollective/moe/internal/docket"
	"github.com/modulecollective/moe/internal/project"
	"github.com/modulecollective/moe/internal/run"
)

// DocketView is the docket as the board shows it: every entry in order with
// its walk state, and the content hash a post must carry back.
type DocketView struct {
	Hash    string
	Entries []DocketEntryView
}

// DocketEntryView is one entry: its ref, modifiers, state and the walk's
// reason for that state (empty for next).
type DocketEntryView struct {
	Ref    string
	To     string
	Blocks bool
	State  string
	Reason string
}

// DocketOp is one web post against the docket. Action is add, rm, move or
// set. move places Ref before Before ("" for the end); set rewrites
// the modifiers in place; add appends, or rewrites the modifiers of an
// entry already there.
type DocketOp struct {
	Action string
	Ref    string
	To     string
	Blocks bool
	Before string
}

// docketSectionVM is the board's Docket section.
type docketSectionVM struct {
	Hash    string
	Entries []docketEntryVM
	// Others are the active runs not on the docket, listed above the
	// entries, so every active run shows once: here or at its entry.
	Others []dashRowVM
	// Notice is the outcome of the last post that came back here: a stale
	// hash, or a refusal.
	Notice string
	Error  string
}

type docketEntryVM struct {
	DocketEntryView
	Pos int
	URL string
	// Row is the board row the entry stands in for, so its status,
	// question and stage still show; nil when the board has none.
	Row *dashRowVM
}

// docketNotices are the fixed outcomes a post redirects back with.
var docketNotices = map[string]string{
	"stale": "The docket changed since this page loaded, so nothing was written. This is the current docket.",
}

// newDocketSectionVM builds the section from the cli's view. notice is the
// ?docket= query value of a redirect back from a post.
func newDocketSectionVM(v DocketView, notice string) *docketSectionVM {
	vm := &docketSectionVM{Hash: v.Hash}
	if text, ok := docketNotices[notice]; ok {
		vm.Notice = text
	} else if notice != "" {
		vm.Error = notice
	}
	for i, e := range v.Entries {
		vm.Entries = append(vm.Entries, docketEntryVM{
			DocketEntryView: e,
			Pos:             i + 1,
			URL:             "/run/" + e.Ref,
		})
	}
	return vm
}

// docketKeys is the set of refs on the docket, read from the file alone.
// A docket that cannot be read hides nothing.
func docketKeys(root string) map[string]bool {
	out := map[string]bool{}
	doc, err := docket.Read(root)
	if err != nil {
		return out
	}
	for _, e := range doc.Entries {
		out[e.Key()] = true
	}
	return out
}

// takeDocketed gives each Docket entry the meta its bucket row carries,
// moves every active run not on the docket into Others, and returns the
// rows left for the buckets. A run shows once on the Board: an active run
// at its entry or among Others, so Active is left empty; a docketed idea
// or pushed run on its entry, since its Backlog or Completed row says
// nothing the entry doesn't.
//
// An entry whose run has nothing more to say (no status word, Stopped, or
// an idea's Parked)
// then shows its docket state there instead: the queue is what says why
// the run is not moving. A run's own status (Running, Merge held, a
// control hold) is more specific than the walk's, so it stays, as it does
// on a riding entry.
func (vm *docketSectionVM) takeDocketed(now time.Time, rows []dash.Row, docketed map[string]bool) []dash.Row {
	defer vm.showStates()
	at := map[string]int{}
	for i, e := range vm.Entries {
		at[e.Ref] = i
	}
	out := rows[:0:0]
	for _, r := range rows {
		key := r.Project + "/" + r.Run
		switch {
		case r.Bucket == dash.BucketChores || r.Bucket == dash.BucketIntents:
			// A chore registration can share its run's slug; only a run
			// row stands in for an entry.
			out = append(out, r)
		case docketed[key]:
			if i, ok := at[key]; ok {
				row := newDashRowVM(now, r)
				vm.Entries[i].Row = &row
			}
		case r.Bucket == dash.BucketActiveRuns:
			vm.Others = append(vm.Others, newDashRowVM(now, r))
		default:
			out = append(out, r)
		}
	}
	return out
}

// showStates puts each entry's docket state in its row's status where the
// run has none of its own, giving an entry with no board row one of its own.
func (vm *docketSectionVM) showStates() {
	pos := map[string]int{}
	for _, e := range vm.Entries {
		pos[e.Ref] = e.Pos
	}
	for i := range vm.Entries {
		e := &vm.Entries[i]
		if e.State == "riding" {
			continue
		}
		if e.Row == nil {
			e.Row = &dashRowVM{}
		}
		if own := e.Row.Parts.Status.Label; own != "" && own != wordStopped && own != wordParked {
			continue
		}
		e.Row.Parts.Status = docketStatus(e.DocketEntryView, pos)
	}
}

// docketStatus is an entry's walk state in two words: Next for the entry
// the next ride starts, Queued for every other one. The only reason shown
// is the queue's own, "behind #N"; the walk's other reasons go on hover.
// A leaving entry shows a done dot and no word: it is gone next tick.
func docketStatus(e DocketEntryView, pos map[string]int) statusVM {
	switch e.State {
	case "next":
		return statusVM{Label: "Next", Dot: "dot-idle", Title: "starts on the next ride"}
	case "leaving":
		return statusVM{Dot: "dot-done", Title: "leaving: " + e.Reason}
	}
	st := statusVM{Label: "Queued", Dot: "dot-idle", Title: e.Reason}
	if ref, ok := strings.CutPrefix(e.Reason, "waits behind "); ok {
		ref, blocks := strings.CutSuffix(ref, " (blocks)")
		if n, ok := pos[ref]; ok {
			st.Detail = "behind #" + strconv.Itoa(n)
		} else {
			st.Detail = "behind " + ref
		}
		if blocks {
			st.Title = "waits behind " + ref + ", which blocks every entry below it"
		}
	}
	return st
}

// handleDocket applies one post. The form carries the hash the page was
// rendered with; a stale hash writes nothing and sends the browser back to
// the current docket with a notice. back is where to return: the board or
// a run page.
func (s *Server) handleDocket(w http.ResponseWriter, r *http.Request) {
	if s.opts.EditDocket == nil {
		http.Error(w, "docket not configured", http.StatusInternalServerError)
		return
	}
	op := DocketOp{
		Action: strings.TrimSpace(r.FormValue("action")),
		Ref:    strings.TrimSpace(r.FormValue("ref")),
		To:     strings.TrimSpace(r.FormValue("to")),
		Blocks: r.FormValue("blocks") != "",
		Before: strings.TrimSpace(r.FormValue("before")),
	}
	back := docketBack(r.FormValue("back"))
	err := s.opts.EditDocket(r.FormValue("hash"), op)
	switch {
	case err == nil:
		s.logf("docket %s %s", op.Action, op.Ref)
		http.Redirect(w, r, back, http.StatusSeeOther)
	case errors.Is(err, docket.ErrStale):
		http.Redirect(w, r, withDocketNotice(back, "stale"), http.StatusSeeOther)
	default:
		s.logf("docket %s %s: %v", op.Action, op.Ref, err)
		http.Redirect(w, r, withDocketNotice(back, err.Error()), http.StatusSeeOther)
	}
}

// docketBack keeps a post's return inside this server: the board, or a run
// page.
func docketBack(v string) string {
	rest, ok := strings.CutPrefix(v, "/run/")
	if !ok {
		return "/"
	}
	p, slug, ok := strings.Cut(rest, "/")
	if !ok || !project.ValidID(p) || !run.ValidID(slug) {
		return "/"
	}
	return v
}

// withDocketNotice adds the ?docket= outcome and lands on the section.
func withDocketNotice(back, notice string) string {
	frag := "#docket"
	if back != "/" {
		frag = "#actions"
	}
	return back + "?docket=" + url.QueryEscape(notice) + frag
}

// runDocketSlot is the run page's Docket action: add when the run or idea is
// off the docket, remove when it is on. Only an open idea or a run the
// machine may ride is offered; the write itself is the final check.
func (s *Server) runDocketSlot(projectID, slug string, md *run.Metadata) (slotVM, bool) {
	if s.opts.EditDocket == nil {
		return slotVM{}, false
	}
	ref := projectID + "/" + slug
	doc, err := docket.Read(s.opts.Root)
	if err != nil {
		return slotVM{}, false
	}
	back := "/run/" + ref
	if docket.IndexOf(doc.Entries, ref) >= 0 {
		return slotVM{ID: "docket", Label: "Undocket", Kind: "post", Href: "/docket", Title: undocketTip,
			Hidden: []hiddenField{{"hash", doc.Hash}, {"action", "rm"}, {"ref", ref}, {"back", back}}}, true
	}
	slot := slotVM{ID: "docket", Label: "Docket", Kind: "post", Href: "/docket", Title: docketTip,
		Hidden: []hiddenField{{"hash", doc.Hash}, {"action", "add"}, {"ref", ref}, {"back", back}}}
	switch {
	case md.Workflow == dash.IntentWorkflow:
		return slotVM{}, false
	case md.Status != run.StatusInProgress && md.Status != run.StatusPushed:
		slot.Reason = "Only an open idea or an open or pushed run goes on the docket."
	}
	return slot, true
}
