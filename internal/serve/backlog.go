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
// the gatherer (cli's arrangeBacklog): the heading tree over the Backlog
// rows the snapshot holds, the revision a post carries back, and the
// read or parse error that sends the Backlog back to recency order.
type BacklogLayout struct {
	Hash  string
	Error string
	View  backlog.View
}

// BacklogOp is one web post against the Backlog. Action is new-group,
// new-subgroup, edit-heading, remove-heading, move-heading, move-run,
// docket-group (a heading's visible runs onto the docket) or return (a
// docket entry undocketed into a chosen Backlog position).
type BacklogOp struct {
	Action string
	// Group and Subgroup name the heading acted on.
	Group, Subgroup string
	Name, Note      string
	DropNote        bool
	// Ref is the run a move-run or return acts on.
	Ref string
	// ToGroup and ToSubgroup are a move's destination list (ToGroup is a
	// subgroup's new parent for move-heading); Before is the run, or the
	// sibling heading, it lands before, "" for the end.
	ToGroup, ToSubgroup, Before string
	// Ungrouped is the digest of the Ungrouped list as shown, carried by a
	// move landing between unlisted rows.
	Ungrouped string
	// Layout and Docket are the revisions the page was rendered with;
	// Members the digest of the exact runs a docket-group saw.
	Layout, Docket, Members string
}

// backlogSectionVM is the Board's Backlog: an Ungrouped list, then each
// group with its note and subgroups. With no headings it is today's flat
// list with a New group action.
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
	// Dests are the Move… picker's destinations for a run, in order.
	Dests []backlogDestVM
}

// backlogListVM is one run list: its address and the rows it shows.
type backlogListVM struct {
	Group, Subgroup string
	Label           string
	Rows            []dashRowVM
	// Digest is the Ungrouped list's identity, which a move landing
	// between its unlisted rows carries.
	Digest string
}

// backlogHeadingVM is one heading: its name, note, count of visible runs
// (subgroups included) and the digest of exactly those runs, which
// admitting it carries.
type backlogHeadingVM struct {
	// ID is the heading's element id (headingID): stable across renders,
	// so a live swap reopens its menu and a committed edit returns focus.
	ID              string
	Group, Subgroup string
	Name, Note      string
	Count           int
	Members         string
	List            backlogListVM
	Subgroups       []backlogHeadingVM
	// Siblings are the headings this one may move before, for its Move…
	// picker: the other groups for a group; every subgroup slot for a
	// subgroup, as parent and before.
	Moves []backlogDestVM
	// Draft is an edit that could not be saved, returned with the stale
	// notice so the typed text survives.
	Draft *backlogDraftVM
}

// backlogDestVM is one picker option: a list and the run (or heading) to
// land before.
type backlogDestVM struct {
	Label               string
	ToGroup, ToSubgroup string
	Before              string
}

type backlogDraftVM struct{ Name, Note string }

// backlogNotices are the fixed outcomes a post redirects back with.
var backlogNotices = map[string]string{
	"stale": "The Backlog changed since this page loaded, so nothing was written. This is the current Backlog.",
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
	list := func(group, sub string, keys []string) backlogListVM {
		out := backlogListVM{Group: group, Subgroup: sub, Label: backlog.Place{Group: group, Subgroup: sub}.String()}
		for _, k := range keys {
			if r, ok := byKey[k]; ok && !placed[k] {
				placed[k] = true
				out.Rows = append(out.Rows, r)
			}
		}
		return out
	}
	vm.Ungrouped = list("", "", l.View.Ungrouped())
	vm.Ungrouped.Digest = backlog.Digest(l.View.Ungrouped())
	draftAt := backlog.Place{Group: q.Get("edit_group"), Subgroup: q.Get("edit_subgroup")}
	draft := func(h *backlogHeadingVM) {
		if q.Get("edit_group") != "" && draftAt == (backlog.Place{Group: h.Group, Subgroup: h.Subgroup}) {
			h.Draft = &backlogDraftVM{Name: q.Get("draft_name"), Note: q.Get("draft_note")}
		}
	}
	for _, g := range l.View.Groups {
		h := backlogHeadingVM{ID: headingID(g.Name, ""), Group: g.Name, Name: g.Name, Note: g.Note, Count: g.Count, Members: backlog.Digest(g.Keys()), List: list(g.Name, "", g.Runs)}
		draft(&h)
		for _, s := range g.Subgroups {
			sh := backlogHeadingVM{ID: headingID(g.Name, s.Name), Group: g.Name, Subgroup: s.Name, Name: s.Name, Note: s.Note, Count: s.Count, Members: backlog.Digest(s.Keys()), List: list(g.Name, s.Name, s.Runs)}
			draft(&sh)
			h.Subgroups = append(h.Subgroups, sh)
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
	for i := range vm.Groups {
		vm.Groups[i].Moves = groupMoves(vm, i)
		for j := range vm.Groups[i].Subgroups {
			vm.Groups[i].Subgroups[j].Moves = subgroupMoves(vm, i, j)
		}
	}
	return vm
}

// backlogDests is every position a run may take: before each shown run of
// each list, then the list's end.
func backlogDests(vm *backlogSectionVM) []backlogDestVM {
	var out []backlogDestVM
	add := func(l backlogListVM) {
		for _, r := range l.Rows {
			out = append(out, backlogDestVM{Label: l.Label + ": before " + r.Project + "/" + r.Run, ToGroup: l.Group, ToSubgroup: l.Subgroup, Before: r.Project + "/" + r.Run})
		}
		out = append(out, backlogDestVM{Label: l.Label + ": end", ToGroup: l.Group, ToSubgroup: l.Subgroup})
	}
	add(vm.Ungrouped)
	for _, g := range vm.Groups {
		add(g.List)
		for _, s := range g.Subgroups {
			add(s.List)
		}
	}
	return out
}

// groupMoves are a group's positions among the other groups.
func groupMoves(vm *backlogSectionVM, i int) []backlogDestVM {
	var out []backlogDestVM
	for j, g := range vm.Groups {
		if j == i || j == i+1 {
			continue
		}
		out = append(out, backlogDestVM{Label: "before " + g.Name, Before: g.Name})
	}
	if i != len(vm.Groups)-1 {
		out = append(out, backlogDestVM{Label: "end"})
	}
	return out
}

// subgroupMoves are a subgroup's positions under any group.
func subgroupMoves(vm *backlogSectionVM, gi, si int) []backlogDestVM {
	var out []backlogDestVM
	for i, g := range vm.Groups {
		for j, s := range g.Subgroups {
			if i == gi && (j == si || j == si+1) {
				continue
			}
			out = append(out, backlogDestVM{Label: g.Name + ": before " + s.Name, ToGroup: g.Name, Before: s.Name})
		}
		if i != gi || si != len(g.Subgroups)-1 {
			out = append(out, backlogDestVM{Label: g.Name + ": end", ToGroup: g.Name})
		}
	}
	return out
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
		Action: f("action"), Group: f("group"), Subgroup: f("subgroup"),
		Name: f("name"), Note: f("note"), DropNote: f("drop_note") != "",
		Ref: f("ref"), ToGroup: f("to_group"), ToSubgroup: f("to_subgroup"), Before: f("before"),
		Ungrouped: f("ungrouped"), Layout: f("layout"), Docket: f("docket"), Members: f("members"),
	}
	if dest := r.FormValue("dest"); dest != "" {
		v, err := url.ParseQuery(dest)
		if err != nil {
			http.Error(w, "bad destination", http.StatusBadRequest)
			return
		}
		op.ToGroup, op.ToSubgroup, op.Before = v.Get("g"), v.Get("s"), v.Get("b")
	}
	frag := "#backlog"
	if op.Action == "docket-group" {
		frag = "#docket"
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
		if op.Subgroup != "" {
			q.Set("edit_subgroup", op.Subgroup)
		}
		q.Set("draft_name", r.FormValue("name"))
		q.Set("draft_note", r.FormValue("note"))
	}
	http.Redirect(w, r, "/?"+q.Encode()+frag, http.StatusSeeOther)
}

// headingID is a heading's element id. Names may hold any text, so the id
// is a digest of the heading's address.
func headingID(group, sub string) string {
	return "blh-" + backlog.Digest([]string{group, sub})
}

// rowID is a Backlog row's element id.
func rowID(ref string) string { return "blr-" + ref }

// backlogLanding is the element a committed post returns to, which
// docket.js focuses on load: the run moved, or the heading made, edited or
// moved (under its new name or parent). Removing a subgroup returns to its
// parent, removing a group to the section, and an admission to the Docket
// its runs joined.
func backlogLanding(op BacklogOp) string {
	switch op.Action {
	case "move-run", "return":
		return rowID(op.Ref)
	case "new-group":
		return headingID(op.Name, "")
	case "new-subgroup":
		return headingID(op.Group, op.Name)
	case "edit-heading":
		if op.Subgroup == "" {
			return headingID(op.Name, "")
		}
		return headingID(op.Group, op.Name)
	case "move-heading":
		if op.Subgroup == "" {
			return headingID(op.Group, "")
		}
		if op.ToGroup == "" {
			return headingID(op.Group, op.Subgroup)
		}
		return headingID(op.ToGroup, op.Subgroup)
	case "remove-heading":
		if op.Subgroup != "" {
			return headingID(op.Group, "")
		}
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
			label = backlog.Place{Group: r.Group, Subgroup: r.Subgroup}.String()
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
	v.Set("s", d.ToSubgroup)
	v.Set("b", d.Before)
	return v.Encode()
}
