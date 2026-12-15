package serve

import (
	"errors"
	"fmt"
	"net/http"
	"net/url"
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

// DocketEntryView is one entry: its ref, state and the walk's reason for
// that state (empty for next).
type DocketEntryView struct {
	Ref    string
	State  string
	Reason string
	// Wait is what a waiting entry waits for: "CI", "merge", "CI repair"
	// or "quota".
	Wait string
	// ShowQuotaWait allows the row's recorded retry to describe a waiting
	// head.
	ShowQuotaWait bool
}

// DocketOp is one web post against the docket. Action is add, rm or move.
// add and move place Ref before Before ("" for the end); an add without
// Before leaves an entry already there in place.
type DocketOp struct {
	Action string
	Ref    string
	Before string
}

// docketSectionVM is the board's Docket section.
type docketSectionVM struct {
	Hash    string
	Entries []docketEntryVM
	// Others are the top-section runs not on the docket (running, or
	// waiting on the operator's answer), listed above the entries with a
	// dash for a rank, so every top run shows once: here or at its entry.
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
	Row         *dashRowVM
	QueueDetail string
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

// takeDocketed hangs each top-section row with a docket rank on its entry,
// moves every top-section row without one into Others, and returns the
// rows left for the buckets. Placement is the row's own (dash.Place), so a
// run shows once on the Board: a top run at its entry or among Others, so
// Active is left empty. A completed run still on the docket (leaving)
// shows on its entry too, since its Completed row says nothing the entry
// doesn't. The entries and the rows are two reads: a ranked row with no
// entry joins Others rather than vanish.
//
// An entry whose run has nothing more to say (no status word, Stopped, or
// a Backlog row's Parked) then shows its docket state there instead: the queue is what says why
// the run is not moving. A run's own status (Running, Merge held, a
// control hold) is more specific than the walk's, so it stays, as it does
// on a riding entry.
func (vm *docketSectionVM) takeDocketed(now time.Time, rows []dash.Row) []dash.Row {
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
		case r.Bucket == dash.BucketActiveRuns:
			if i, ok := at[key]; ok && r.DocketRank > 0 {
				e := &vm.Entries[i]
				if !e.ShowQuotaWait {
					r.QuotaWait = dash.QuotaWait{}
				}
				row := newDashRowVM(now, r)
				e.Row = &row
				continue
			}
			vm.Others = append(vm.Others, newDashRowVM(now, r))
		case r.Bucket == dash.BucketCompletedRuns && hasEntry(at, key):
			row := newDashRowVM(now, r)
			vm.Entries[at[key]].Row = &row
		default:
			out = append(out, r)
		}
	}
	return out
}

// showStates puts each entry's docket state in its row's status where the
// run has none of its own, giving an entry with no board row one of its own.
func (vm *docketSectionVM) showStates() {
	var head *docketEntryVM
	queued := 0
	for i := range vm.Entries {
		e := &vm.Entries[i]
		if e.State != "leaving" && head == nil {
			head = e
		}
		if e.State == "queued" {
			queued++
		}
		if e.State == "riding" {
			continue
		}
		if e.Row == nil {
			e.Row = &dashRowVM{}
		}
		if own := e.Row.Parts.Status.Label; own != "" && own != wordStopped && own != wordParked {
			continue
		}
		e.Row.Parts.Status = docketStatus(e.DocketEntryView)
	}
	if queued > 0 && head != nil && head.State == "waiting" {
		if queued == 1 {
			head.QueueDetail = "First on the docket · 1 run queued behind it"
		} else {
			head.QueueDetail = fmt.Sprintf("First on the docket · %d runs queued behind it", queued)
		}
	}
}

// docketStatus is an entry's walk state in a word. Only the first entry
// starts: Next when the next ride starts it, Waiting while a machine
// mechanism will move it, Needs you when only the operator can; either
// stops the docket. Every entry below it is Queued. The walk's reason goes
// on hover. A leaving entry shows a done dot and no word: it is gone next
// tick.
func docketStatus(e DocketEntryView) statusVM {
	switch e.State {
	case "next":
		return statusVM{Label: "Next", Dot: "dot-idle", Title: "starts on the next ride"}
	case "waiting":
		return statusVM{Label: wordWaiting, Dot: "dot-idle", Detail: "for " + e.Wait,
			Title: "nothing below it starts until it moves: it " + e.Reason}
	case "held":
		return statusVM{Label: wordNeedsYou, Dot: statusDot[wordNeedsYou], Detail: "stuck",
			Title: "nothing below it starts until it moves: it " + e.Reason}
	case "leaving":
		return statusVM{Dot: "dot-done", Title: "leaving: " + e.Reason}
	}
	return statusVM{Label: "Queued", Dot: "dot-idle", Title: e.Reason}
}

// handleDocket applies one post. The form carries the hash the page was
// rendered with; a stale hash writes nothing and sends the browser back to
// the current docket with a notice. back is where to return: the board or
// a run page.
func (s *server) handleDocket(w http.ResponseWriter, r *http.Request) {
	if s.opts.EditDocket == nil {
		http.Error(w, "docket not configured", http.StatusInternalServerError)
		return
	}
	op := DocketOp{
		Action: strings.TrimSpace(r.FormValue("action")),
		Ref:    strings.TrimSpace(r.FormValue("ref")),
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

// runDocketSlot is the run page's Docket action: add when the run is off
// the docket, remove when it is on. Only a run the machine may ride is
// offered; the write itself is the final check.
func (s *server) runDocketSlot(projectID, slug string, md *run.Metadata) (slotVM, bool) {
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
		slot.Reason = "Only an open or pushed run goes on the docket."
	}
	return slot, true
}

func hasEntry(at map[string]int, key string) bool {
	_, ok := at[key]
	return ok
}
