package serve

import (
	"errors"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/modulecollective/moe/internal/backlog"
	"github.com/modulecollective/moe/internal/dash"
	"github.com/modulecollective/moe/internal/docket"
)

// BacklogLayout is the saved Backlog layout joined to the Board's rows by
// the gatherer (cli's arrangeBacklog): the groups over the Backlog
// rows the snapshot holds, the revision a post carries back, and the
// read or parse error that sends the Backlog back to recency order.
type BacklogLayout struct {
	Hash  string
	Error string
	View  backlog.View
}

// BacklogOp is one web post against the Backlog. Action is new-group,
// edit-heading, remove-heading, move-heading, move-run, docket-group (a
// group's visible runs onto the docket) or return (a docket entry
// undocketed into a chosen Backlog position).
type BacklogOp struct {
	Action string
	// Group names the group acted on.
	Group      string
	Name, Note string
	DropNote   bool
	// Ref is the run a move-run or return acts on.
	Ref string
	// ToGroup is a run move's destination list; Before is the run, or for
	// move-heading the group, it lands before, "" for the end.
	ToGroup, Before string
	// Ungrouped is the digest of the Ungrouped list as shown, carried by a
	// move landing between unlisted rows.
	Ungrouped string
	// Layout and Docket are the revisions the page was rendered with;
	// Members the digest of the exact runs a docket-group saw.
	Layout, Docket, Members string
}

// backlogSectionVM is the Board's Backlog: an Ungrouped list, then each
// group with its note. With no groups it is a flat list with a New group
// action.
type backlogSectionVM struct {
	// Hash is the layout revision posts carry; empty when the layout is
	// unwritable from here (unread, or no writer), which hides every
	// layout control.
	Hash string
	// Docket is the docket revision a group's admission carries; empty
	// hides the admissions.
	Docket    string
	Count     int
	Grouped   bool
	Ungrouped backlogListVM
	Groups    []backlogHeadingVM
	// Error is a layout that could not be read; Notice and Failed are a
	// redirected post's outcome.
	Error, Notice, Failed string
	// Dests are the run picker's destinations, one per list in order.
	Dests []backlogDestVM
}

// backlogListVM is one run list: its address and the rows it shows.
type backlogListVM struct {
	Group string
	Label string
	Rows  []dashRowVM
	// Digest is the Ungrouped list's identity, which a move landing
	// between its unlisted rows carries.
	Digest string
}

// backlogHeadingVM is one group: its name, note, count of visible runs
// and the digest of exactly those runs, which admitting it carries.
type backlogHeadingVM struct {
	// ID is the group's element id (headingID): stable across renders, so
	// a live swap keeps its fold and a committed edit returns focus.
	ID         string
	Group      string
	Name, Note string
	Count      int
	Members    string
	List       backlogListVM
	// Draft is an edit that could not be saved, returned with the stale
	// notice so the typed text survives.
	Draft *backlogDraftVM
}

// backlogDestVM is one picker option: a list and the run to land before
// ("" for its end).
type backlogDestVM struct {
	Label   string
	ToGroup string
	Before  string
}

type backlogDraftVM struct{ Name, Note string }

// backlogNotices are the fixed outcomes a post redirects back with.
var backlogNotices = map[string]string{
	"stale":  "The Backlog changed since this page loaded, so nothing was written. This is the current Backlog.",
	"nested": "Groups no longer nest, so that request from an older page was refused and nothing was written. This is the current Backlog.",
}

// newBacklogSectionVM lays rows (the Board's Backlog rows, in the
// snapshot's order) out by l. q is the page's query: a redirected post's
// outcome and any returned draft.
func newBacklogSectionVM(rows []dashRowVM, l *BacklogLayout, q url.Values) *backlogSectionVM {
	vm := &backlogSectionVM{Count: len(rows)}
	if text, ok := backlogNotices[q.Get("backlog")]; ok {
		vm.Notice = text
	} else if v := q.Get("backlog"); v != "" {
		vm.Failed = v
	}
	byKey := make(map[string]dashRowVM, len(rows))
	for _, r := range rows {
		byKey[r.Project+"/"+r.Run] = r
	}
	if l == nil || l.Error != "" {
		if l != nil {
			vm.Error = l.Error + " — showing the Backlog newest first; repair it with `moe backlog edit`."
		}
		vm.Ungrouped = backlogListVM{Label: backlog.Ungrouped, Rows: rows}
		return vm
	}
	vm.Hash = l.Hash
	placed := map[string]bool{}
	list := func(group string, keys []string) backlogListVM {
		out := backlogListVM{Group: group, Label: backlog.Place{Group: group}.String()}
		for _, k := range keys {
			if r, ok := byKey[k]; ok && !placed[k] {
				placed[k] = true
				out.Rows = append(out.Rows, r)
			}
		}
		return out
	}
	vm.Ungrouped = list("", l.View.Ungrouped())
	vm.Ungrouped.Digest = backlog.Digest(l.View.Ungrouped())
	for _, g := range l.View.Groups {
		h := backlogHeadingVM{ID: headingID(g.Name), Group: g.Name, Name: g.Name, Note: g.Note, Count: g.Count, Members: backlog.Digest(g.Runs), List: list(g.Name, g.Runs)}
		if eg := q.Get("edit_group"); eg != "" && eg == g.Name {
			h.Draft = &backlogDraftVM{Name: q.Get("draft_name"), Note: q.Get("draft_note")}
		}
		vm.Groups = append(vm.Groups, h)
	}
	// A row the layout did not account for still shows, at the end of
	// Ungrouped: every Backlog row appears exactly once.
	for _, r := range rows {
		if !placed[r.Project+"/"+r.Run] {
			vm.Ungrouped.Rows = append(vm.Ungrouped.Rows, r)
		}
	}
	vm.Grouped = len(vm.Groups) > 0
	vm.Dests = backlogDests(vm)
	return vm
}

// backlogDests are the run picker's destinations: one per list, in Board
// order (Ungrouped, then each group), each the end of that list. Empty and
// current lists are included, Ungrouped always; a flat Backlog has
// Ungrouped alone.
func backlogDests(vm *backlogSectionVM) []backlogDestVM {
	out := []backlogDestVM{{Label: vm.Ungrouped.Label}}
	for _, g := range vm.Groups {
		out = append(out, backlogDestVM{Label: g.List.Label, ToGroup: g.List.Group})
	}
	return out
}

// nestedRequest is whether a post addresses a subgroup, which an older
// page can still send. It is refused before anything is written, never
// reinterpreted as its parent group.
func nestedRequest(r *http.Request, dest url.Values) bool {
	if r.FormValue("action") == "new-subgroup" || r.FormValue("subgroup") != "" ||
		r.FormValue("to_subgroup") != "" || dest.Get("s") != "" {
		return true
	}
	return r.FormValue("action") == "move-heading" && r.FormValue("to_group") != ""
}

// handleBacklog applies one post. The form carries the revisions the page
// was rendered with; a stale one writes nothing and returns to the
// section with a notice, and an edited heading's typed text with it.
func (s *server) handleBacklog(w http.ResponseWriter, r *http.Request) {
	if s.opts.EditBacklog == nil {
		http.Error(w, "backlog not configured", http.StatusInternalServerError)
		return
	}
	f := func(name string) string { return strings.TrimSpace(r.FormValue(name)) }
	op := BacklogOp{
		Action: f("action"), Group: f("group"),
		Name: f("name"), Note: f("note"), DropNote: f("drop_note") != "",
		Ref: f("ref"), ToGroup: f("to_group"), Before: f("before"),
		Ungrouped: f("ungrouped"), Layout: f("layout"), Docket: f("docket"), Members: f("members"),
	}
	var dest url.Values
	if raw := r.FormValue("dest"); raw != "" {
		v, err := url.ParseQuery(raw)
		if err != nil {
			http.Error(w, "bad destination", http.StatusBadRequest)
			return
		}
		dest = v
		op.ToGroup, op.Before = v.Get("g"), v.Get("b")
	}
	frag := "#backlog"
	if op.Action == "docket-group" {
		frag = "#docket"
	}
	if nestedRequest(r, dest) {
		s.logf("backlog %s %s%s: refused a subgroup request", op.Action, op.Group, op.Ref)
		section := strings.TrimPrefix(frag, "#")
		http.Redirect(w, r, "/?"+url.Values{section: {"nested"}}.Encode()+frag, http.StatusSeeOther)
		return
	}
	err := s.opts.EditBacklog(op)
	if err == nil {
		s.logf("backlog %s %s%s", op.Action, op.Group, op.Ref)
		s.staleSnapshot()
		http.Redirect(w, r, (&url.URL{Path: "/", Fragment: backlogLanding(op)}).String(), http.StatusSeeOther)
		return
	}
	s.logf("backlog %s %s%s: %v", op.Action, op.Group, op.Ref, err)
	q := url.Values{}
	section := "backlog"
	if frag == "#docket" {
		section = "docket"
	}
	switch {
	case errors.Is(err, backlog.ErrStale) && section == "backlog", errors.Is(err, docket.ErrStale) && section == "docket":
		q.Set(section, "stale")
	default:
		q.Set(section, err.Error())
	}
	if op.Action == "edit-heading" {
		q.Set("edit_group", op.Group)
		q.Set("draft_name", r.FormValue("name"))
		q.Set("draft_note", r.FormValue("note"))
	}
	http.Redirect(w, r, "/?"+q.Encode()+frag, http.StatusSeeOther)
}

// headingID is a group's element id. Names may hold any text, so the id
// is a digest of the name. (The empty second part keeps ids, and the fold
// state a browser remembers by them, from before groups stopped nesting.)
func headingID(group string) string {
	return "blh-" + backlog.Digest([]string{group, ""})
}

// rowID is a Backlog row's element id.
func rowID(ref string) string { return "blr-" + ref }

// backlogLanding is the element a committed post returns to, which
// docket.js focuses on load: the run moved, or the group made, edited (under
// its new name) or moved. Removing a group returns to the section, and an
// admission to the Docket its runs joined.
func backlogLanding(op BacklogOp) string {
	switch op.Action {
	case "move-run", "return":
		return rowID(op.Ref)
	case "new-group", "edit-heading":
		return headingID(op.Name)
	case "move-heading":
		return headingID(op.Group)
	case "docket-group":
		return "docket"
	}
	return "backlog"
}

// backlogSection builds the Board's Backlog from the snapshot, wiring the
// docket revision for admissions.
func (s *server) backlogSection(now time.Time, snap *navSnapshot, rows []dashRowVM, docketHash string, q url.Values) *backlogSectionVM {
	vm := newBacklogSectionVM(rows, snap.backlog, q)
	if s.opts.EditBacklog == nil {
		vm.Hash = ""
	}
	if vm.Hash != "" {
		vm.Docket = docketHash
	}
	return vm
}

// headingBreaks marks, on a hub's Backlog rows, where a saved heading
// starts, so the hub shows which group its runs belong to.
func headingBreaks(rows []dash.Row, vms []dashRowVM) {
	prev := ""
	j := 0
	for _, r := range rows {
		if r.Bucket != dash.BucketBacklog {
			continue
		}
		label := ""
		if r.Group != "" {
			label = r.Group
		}
		if label != prev && label != "" && j < len(vms) {
			vms[j].HeadingBreak = label
		}
		prev = label
		j++
	}
}

// destQuery encodes a picker option as the dest form value handleBacklog
// reads.
func destQuery(d backlogDestVM) string {
	v := url.Values{}
	v.Set("g", d.ToGroup)
	v.Set("b", d.Before)
	return v.Encode()
}
