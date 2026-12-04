package cli

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/modulecollective/moe/internal/actionorigin"
	"github.com/modulecollective/moe/internal/conversation"
	"github.com/modulecollective/moe/internal/dash"
	"github.com/modulecollective/moe/internal/docket"
	"github.com/modulecollective/moe/internal/project"
	"github.com/modulecollective/moe/internal/refusal"
	"github.com/modulecollective/moe/internal/repolock"
	"github.com/modulecollective/moe/internal/run"
	"github.com/modulecollective/moe/internal/runopen"
	"github.com/modulecollective/moe/internal/trailers"
)

// The docket is what the machine may start: the operator's ordered list of
// runs and ideas (internal/docket). These verbs read and write it; `moe
// docket ride` is the clock's one start and the operator's way to run the
// clock's step by hand.

func init() {
	g := NewCommandGroup("docket", "the docket — what the machine may start, in order")
	g.Default = "list"
	g.Register(&Command{Shared: []sharedOperation{docketListOperation}, Name: "list", Summary: "list docket entries with each one's state", Run: runDocketList})
	g.Register(&Command{Shared: []sharedOperation{docketAddOperation}, Name: "add", Summary: "append or place an entry (add <project>/<slug> [--to <stage>] [--blocks] [--before <ref>])", Run: runDocketAdd})
	g.Register(&Command{Shared: []sharedOperation{docketRmOperation}, Name: "rm", Summary: "remove an entry (rm <project>/<slug>)", Run: runDocketRm})
	g.Register(&Command{CLIOnly: true, Name: "edit", Summary: "edit the docket in $EDITOR and apply it as one write", Run: runDocketEdit})
	g.Register(&Command{CLIOnly: true, Name: "ride", Summary: "walk the docket once and ride the pick", Run: runDocketRide})
	RegisterGroup(g)
}

// checkDocketEntry is the reference check every writer shares: the entry
// names an in-progress or pushed run of a workflow the machine can ride, or
// an open idea; its to: names a stage before the ladder's last.
func checkDocketEntry(root string) func(docket.Entry) error {
	return func(e docket.Entry) error {
		if err := requireProject(root, e.Project); err != nil {
			return docket.Refuse(e, "%v", err)
		}
		md, err := run.Load(root, e.Project, e.Slug)
		if err != nil {
			if errors.Is(err, run.ErrRunNotFound) {
				return docket.Refuse(e, "names no run or idea")
			}
			return err
		}
		return checkDocketRun(e, md)
	}
}

func checkDocketRun(e docket.Entry, md *run.Metadata) error {
	if e.Project != md.Project || e.Slug != md.ID {
		return docket.Refuse(e, "run identity does not match")
	}
	workflow := md.Workflow
	switch {
	case md.Workflow == dash.IdeaWorkflow:
		if md.Status != run.StatusInProgress {
			return docket.Refuse(e, "is a %s idea", md.Status)
		}
		workflow = sdlcWorkflow
	case !operatorCascades(md.Workflow):
		return docket.Refuse(e, "is a run of the %s workflow, which the machine does not ride", md.Workflow)
	case md.Status != run.StatusInProgress && md.Status != run.StatusPushed:
		return docket.Refuse(e, "is a %s run", md.Status)
	}
	if e.To != "" {
		wf, err := LookupWorkflow(workflow)
		if err != nil {
			return err
		}
		stages := wf.Stages()
		if i := slices.Index(stages, e.To); i < 0 || i == len(stages)-1 {
			return docket.Refuse(e, "to:%s is not a %s stage before %s", e.To, workflow, stages[len(stages)-1])
		}
	}
	return nil
}

// docketPlace returns entries with e upserted: an existing entry keeps its
// place unless before names another; a new one goes at the end or before
// the named entry.
func docketPlace(entries []docket.Entry, e docket.Entry, before string) ([]docket.Entry, error) {
	if before == e.Key() {
		return nil, refusal.Mark(fmt.Errorf("docket: %s cannot go before itself", before))
	}
	if i := docket.IndexOf(entries, e.Key()); i >= 0 {
		if before == "" {
			entries[i] = e
			return entries, nil
		}
		entries = slices.Delete(entries, i, i+1)
	}
	if before == "" {
		return append(entries, e), nil
	}
	j := docket.IndexOf(entries, before)
	if j < 0 {
		return nil, refusal.Mark(fmt.Errorf("docket: --before %s names no entry", before))
	}
	return slices.Insert(entries, j, e), nil
}

// docketWrite is the operator's write: CLI, web and conversation. bound is
// the conversation origin's trailers, empty for the CLI and web.
func docketWrite(root, expect, subject string, bound trailers.Block, edit func([]docket.Entry) ([]docket.Entry, error)) (docket.Result, error) {
	var res docket.Result
	err := repolock.With(root, repolock.Options{Purpose: "docket"}, func() error {
		if _, found, err := actionorigin.Find(root, bound); err != nil || found {
			return err
		}
		var err error
		res, err = docket.UpdateLocked(root, docket.Change{
			Expect: expect, Edit: edit, Check: checkDocketEntry(root),
			Subject: subject, Trailers: bound,
		})
		return err
	})
	return res, err
}

// walkerDocketWrite is the harness's own write: the walk dropping entries
// that left, a chore run appended, a red-branch fix placed. It carries the
// machine's consent and re-derives everything from the entries it is
// handed, so it needs no hash.
func walkerDocketWrite(root, subject string, edit func([]docket.Entry) []docket.Entry) error {
	_, err := docket.Update(root, docket.Change{
		Edit:     func(cur []docket.Entry) ([]docket.Entry, error) { return edit(cur), nil },
		Subject:  subject,
		Trailers: trailers.Block{Consent: walkConsent()},
	})
	return err
}

type docketEntryRequest struct {
	Project string `json:"project"`
	Run     string `json:"run"`
	To      string `json:"to,omitempty"`
	Blocks  bool   `json:"blocks,omitempty"`
	Before  string `json:"before,omitempty"`
}

type docketView struct {
	Hash    string           `json:"hash"`
	Summary string           `json:"summary"`
	Entries []docketItemView `json:"entries"`
}

type docketItemView struct {
	Ref    string `json:"ref"`
	To     string `json:"to,omitempty"`
	Blocks bool   `json:"blocks,omitempty"`
	State  string `json:"state"`
	Reason string `json:"reason,omitempty"`
}

var docketListOperation = sharedRead("", "List the docket: what the machine may start, in order, with each entry's state (next, riding, eligible, held with its reason, leaving).",
	properties{}, nil, func(_ context.Context, root string, _ struct{}) (docketView, error) {
		return readDocketView(root, io.Discard)
	})

var docketAddOperation = sharedMutation("", "Add an exact run or open idea to the docket on an explicit request, or change an existing entry's modifiers or place. to stops the ride after that stage; blocks holds every later entry until this one leaves; before places it ahead of the named entry.",
	properties{"project": textProperty, "run": textProperty, "to": textProperty, "blocks": {Type: "boolean"}, "before": textProperty}, []string{"project", "run"},
	func(q docketEntryRequest) (string, error) { return qualifiedTarget(q.Project, q.Run) },
	func(_ context.Context, root string, q docketEntryRequest, a conversation.Action, origin *actionorigin.Origin, recovering bool) (conversation.ActionResult, error) {
		return conversationDocketWrite(root, "add", q, a, origin, recovering)
	})

var docketRmOperation = sharedMutation("", "Remove an exact entry from the docket on an explicit request. A ride in flight keeps going; an idea stays in the backlog.",
	properties{"project": textProperty, "run": textProperty}, []string{"project", "run"},
	func(q docketEntryRequest) (string, error) { return qualifiedTarget(q.Project, q.Run) },
	func(_ context.Context, root string, q docketEntryRequest, a conversation.Action, origin *actionorigin.Origin, recovering bool) (conversation.ActionResult, error) {
		return conversationDocketWrite(root, "rm", q, a, origin, recovering)
	})

func conversationDocketWrite(root, verb string, q docketEntryRequest, a conversation.Action, origin *actionorigin.Origin, recovering bool) (conversation.ActionResult, error) {
	bound, err := origin.Bind(struct {
		Kind   string
		Target docketEntryRequest
	}{"docket-" + verb, q})
	if err != nil {
		return conversation.ActionResult{}, err
	}
	if origin != nil {
		bound.ConversationTarget = "docket-" + verb + "/" + a.Target
	}
	if recovering {
		var found bool
		err := repolock.With(root, repolock.Options{Purpose: "docket"}, func() error {
			var err error
			_, found, err = actionorigin.Find(root, bound)
			return err
		})
		if err != nil {
			return conversation.ActionResult{}, err
		}
		if !found {
			return interruptedJournalOperation, nil
		}
		return conversation.ActionResult{State: "recorded", Reference: a.Target}, nil
	}
	var edit func([]docket.Entry) ([]docket.Entry, error)
	subject := ""
	switch verb {
	case "add":
		e := docket.Entry{Project: q.Project, Slug: q.Run, To: q.To, Blocks: q.Blocks}
		subject = "Docket: add " + e.String()
		edit = func(cur []docket.Entry) ([]docket.Entry, error) { return docketPlace(cur, e, q.Before) }
	default:
		subject = "Docket: remove " + a.Target
		edit = func(cur []docket.Entry) ([]docket.Entry, error) { return docketRemove(cur, a.Target) }
	}
	if _, err := docketWrite(root, "", subject, bound, edit); err != nil {
		return conversation.ActionResult{}, err
	}
	return conversation.ActionResult{State: "recorded", Reference: a.Target, Detail: "Docket updated; nothing was started."}, nil
}

func docketRemove(cur []docket.Entry, key string) ([]docket.Entry, error) {
	i := docket.IndexOf(cur, key)
	if i < 0 {
		return nil, refusal.Mark(fmt.Errorf("docket: %s is not on the docket", key))
	}
	return slices.Delete(cur, i, i+1), nil
}

// readDocketView walks the docket against the board as it stands, with
// live PR evidence for docketed pushed runs.
func readDocketView(root string, stderr io.Writer) (docketView, error) {
	doc, err := docket.Read(root)
	if err != nil {
		return docketView{}, err
	}
	sc, ok := newBoardScan(root)
	if !ok {
		return docketView{}, errors.New("docket: could not read the board")
	}
	w := walkDocket(sc, doc.Entries, docketPRChecks(sc, doc.Entries, stderr))
	return docketViewOf(doc, w), nil
}

func docketViewOf(doc docket.Doc, w docketWalk) docketView {
	v := docketView{Hash: doc.Hash, Summary: w.Summary(), Entries: []docketItemView{}}
	for _, it := range w.Items {
		v.Entries = append(v.Entries, docketItemView{Ref: it.Entry.Key(), To: it.Entry.To, Blocks: it.Entry.Blocks, State: it.State, Reason: it.Reason})
	}
	return v
}

func runDocketList(args []string, stdout, stderr io.Writer) int {
	if len(args) != 0 {
		moePrintln(stderr, "usage: moe docket [list]")
		return 2
	}
	root, err := findRoot(stderr)
	if err != nil {
		return 1
	}
	v, err := readDocketView(root, stderr)
	if err != nil {
		moePrintf(stderr, "%v\n", err)
		return 1
	}
	moePrintf(stdout, "DOCKET (%d)\n", len(v.Entries))
	if len(v.Entries) == 0 {
		moePrintln(stdout, "  (empty — the machine starts nothing; add work with `moe docket add <project>/<slug>`)")
		return 0
	}
	for i, e := range v.Entries {
		ref := e.Ref
		if e.To != "" {
			ref += " to:" + e.To
		}
		if e.Blocks {
			ref += " blocks"
		}
		line := e.State
		if e.Reason != "" {
			line += " — " + e.Reason
		}
		moePrintf(stdout, "  %d  %s\t%s\n", i+1, ref, line)
	}
	moePrintln(stdout, v.Summary)
	return 0
}

func runDocketAdd(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("docket add", flag.ContinueOnError)
	fs.SetOutput(stderr)
	to := fs.String("to", "", "stop the ride after this stage")
	blocks := fs.Bool("blocks", false, "hold every later entry until this one leaves")
	before := fs.String("before", "", "place ahead of this entry")
	fs.Usage = func() {
		moePrintln(stderr, "usage: moe docket add <project>/<slug> [--to <stage>] [--blocks] [--before <project>/<slug>]")
		moePrintln(stderr, "")
		moePrintln(stderr, "Appends a run or an open idea to the docket, or places it before another")
		moePrintln(stderr, "entry. An entry already on the docket takes the given modifiers.")
		fs.PrintDefaults()
	}
	if err := fs.Parse(reorderFlags(fs, args)); err != nil {
		return 2
	}
	if fs.NArg() != 1 {
		fs.Usage()
		return 2
	}
	p, s, err := docket.SplitRef(fs.Arg(0))
	if err != nil {
		moePrintf(stderr, "docket add: %v\n", err)
		return 2
	}
	root, err := findRoot(stderr)
	if err != nil {
		return 1
	}
	e := docket.Entry{Project: p, Slug: s, To: *to, Blocks: *blocks}
	res, err := docketWrite(root, "", "Docket: add "+e.String(), trailers.Block{}, func(cur []docket.Entry) ([]docket.Entry, error) {
		return docketPlace(cur, e, strings.TrimSpace(*before))
	})
	if err != nil {
		moePrintf(stderr, "docket add: %v\n", err)
		return 1
	}
	moePrintf(stdout, "docket: %s at %d of %d\n", e.Key(), res.Doc.Index(e.Key())+1, len(res.Doc.Entries))
	return 0
}

func runDocketRm(args []string, stdout, stderr io.Writer) int {
	if len(args) != 1 {
		moePrintln(stderr, "usage: moe docket rm <project>/<slug>")
		return 2
	}
	p, s, err := docket.SplitRef(args[0])
	if err != nil {
		moePrintf(stderr, "docket rm: %v\n", err)
		return 2
	}
	root, err := findRoot(stderr)
	if err != nil {
		return 1
	}
	key := p + "/" + s
	if _, err := docketWrite(root, "", "Docket: remove "+key, trailers.Block{}, func(cur []docket.Entry) ([]docket.Entry, error) {
		return docketRemove(cur, key)
	}); err != nil {
		moePrintf(stderr, "docket rm: %v\n", err)
		return 1
	}
	moePrintf(stdout, "docket: removed %s\n", key)
	return 0
}

const docketEditStub = `# One entry per line: <project>/<slug> [to:<stage>] [blocks]
# Order is the machine's order within a project. Lines starting with #
# are dropped before the docket is written.
`

// docketEditBuffer is the text `moe docket edit` opens: the stub, the
// docket's entries, then every run and open idea not on it as commented-out
// lines, so moving work on is deleting a "# " and moving it off is
// commenting a line out.
func docketEditBuffer(root string, doc docket.Doc) string {
	var b strings.Builder
	b.WriteString(docketEditStub)
	b.WriteString("\n")
	b.Write(doc.Body)
	groups := docketCandidates(root, doc.Entries)
	for _, g := range groups {
		if len(g.refs) == 0 {
			continue
		}
		fmt.Fprintf(&b, "\n# --- %s, not on the docket ---\n", g.label)
		for _, ref := range g.refs {
			b.WriteString("# " + ref + "\n")
		}
	}
	return b.String()
}

type docketCandidateGroup struct {
	label string
	refs  []string
}

// docketCandidates lists what checkDocketEntry would accept and the docket
// does not hold, grouped: runs in progress, pushed runs, open ideas.
func docketCandidates(root string, entries []docket.Entry) []docketCandidateGroup {
	groups := []docketCandidateGroup{{label: "runs in progress"}, {label: "pushed runs"}, {label: "open ideas"}}
	mds, err := run.Scan(root)
	if err != nil {
		return nil
	}
	sortRunsByKey(mds)
	on := map[string]bool{}
	for _, e := range entries {
		on[e.Key()] = true
	}
	for _, md := range mds {
		key := md.Project + "/" + md.ID
		if on[key] || md.Status != run.StatusInProgress && md.Status != run.StatusPushed {
			continue
		}
		switch {
		case md.Workflow == dash.IdeaWorkflow:
			if md.Status == run.StatusInProgress {
				groups[2].refs = append(groups[2].refs, key)
			}
		case !operatorCascades(md.Workflow):
		case md.Status == run.StatusPushed:
			groups[1].refs = append(groups[1].refs, key)
		default:
			groups[0].refs = append(groups[0].refs, key)
		}
	}
	return groups
}

func runDocketEdit(args []string, stdout, stderr io.Writer) int {
	if len(args) != 0 {
		moePrintln(stderr, "usage: moe docket edit")
		return 2
	}
	if os.Getenv("VISUAL") == "" && os.Getenv("EDITOR") == "" {
		moePrintln(stderr, "docket edit: set $EDITOR or $VISUAL")
		return 1
	}
	root, err := findRoot(stderr)
	if err != nil {
		return 1
	}
	doc, err := docket.Read(root)
	if err != nil {
		moePrintf(stderr, "docket edit: %v\n", err)
		return 1
	}
	body, tmp, code := captureEditorBody("moe-docket-", docketEditBuffer(root, doc), stderr)
	if code != 0 {
		if tmp != "" {
			moePrintf(stderr, "docket edit: your edit is kept at %s\n", tmp)
		}
		return code
	}
	var kept []string
	for line := range strings.SplitSeq(body, "\n") {
		if strings.HasPrefix(strings.TrimSpace(line), "#") {
			line = ""
		}
		kept = append(kept, line)
	}
	next, err := docket.Parse([]byte(strings.Join(kept, "\n")))
	if err == nil {
		_, err = docketWrite(root, doc.Hash, "Docket: edit", trailers.Block{}, func([]docket.Entry) ([]docket.Entry, error) {
			return next, nil
		})
	}
	if err != nil {
		moePrintf(stderr, "docket edit: %v\n", err)
		moePrintf(stderr, "docket edit: nothing written; your edit is kept at %s\n", tmp)
		return 1
	}
	_ = os.RemoveAll(filepath.Dir(tmp))
	moePrintln(stdout, "docket: written")
	return 0
}

func runDocketRide(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("docket ride", flag.ContinueOnError)
	fs.SetOutput(stderr)
	emitRun := fs.String("emit-run", "", "write the ridden run's <project>/<slug> to this file (serve's plumbing)")
	fs.Usage = func() {
		moePrintln(stderr, "usage: moe docket ride")
		moePrintln(stderr, "")
		moePrintln(stderr, "Reconciles finished PRs, opens due mechanical chores onto the docket, drops")
		moePrintln(stderr, "entries that left, then walks the docket once and rides the one pick.")
	}
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if fs.NArg() != 0 {
		fs.Usage()
		return 2
	}
	root, err := findRoot(stderr)
	if err != nil {
		return 1
	}
	prior := docketEmitRun
	docketEmitRun = *emitRun
	defer func() { docketEmitRun = prior }()
	return docketRide(root, stdout, stderr)
}

// docketEmitRun is the --emit-run path of the ride in this process.
var docketEmitRun string

// emitDocketRun tells serve which run the ride is on. Warn-only: the file
// is a link on /serve, never a decision.
func emitDocketRun(key string, stderr io.Writer) {
	if docketEmitRun == "" {
		return
	}
	if err := os.WriteFile(docketEmitRun, []byte(key+"\n"), 0o644); err != nil {
		moePrintf(stderr, "docket: --emit-run: %v\n", err)
	}
}

// docketRide is the clock's one start: the bookkeeping the pulse used to do
// (reconcile finished PRs, open due mechanical chores), then one walk and
// the one pick. Exit codes are the heartbeat's: 0 for a clean ride, a park
// or nothing to start; exitQuotaDeferred for a quota deferral; anything else
// is a real failure that cools the clock.
func docketRide(root string, stdout, stderr io.Writer) int {
	defer withRideMode(rideDynamic)()
	defer withClockInvoked()()
	prior := clockQuota
	clockQuota = &docketQuota{root: root}
	defer func() { clockQuota = prior }()

	docketBookkeeping(root, stdout, stderr)
	sc, ok := newBoardScan(root)
	if !ok {
		moePrintln(stderr, "docket: could not read the board")
		return 1
	}
	doc, err := docket.Read(root)
	if err != nil {
		moePrintf(stderr, "docket: %v\n", err)
		return 1
	}
	prs := docketPRChecks(sc, doc.Entries, stderr)
	w := walkDocket(sc, doc.Entries, prs)
	if err := dropLeftEntries(func(subject string, edit func([]docket.Entry) []docket.Entry) error {
		return walkerDocketWrite(root, subject, edit)
	}, w, stderr); err != nil {
		moePrintf(stderr, "docket: drop entries that left: %v\n", err)
	}
	pick := w.Picked()
	if pick == nil {
		moePrintf(stderr, "docket: %s\n", w.Summary())
		for _, it := range w.Items {
			if it.State == docketHeld || it.State == docketRiding {
				moePrintf(stderr, "docket:   %s %s\n", it.Entry.Key(), it.Reason)
			}
		}
		return 0
	}
	key := pick.Entry.Key()
	if pick.Repair {
		emitDocketRun(key, stderr)
		moePrintf(stderr, "docket: following up %s's PR\n", key)
		return combineRideExit(0, kickCIRepair(root, key, prs, stdout, stderr))
	}
	if pick.Idea {
		id, code := promoteDocketIdea(root, pick.Entry, stdout, stderr)
		if id == "" {
			return code
		}
		key = pick.Entry.Project + "/" + id
	}
	return rideDocketEntry(root, key, pick.Entry.To, stdout, stderr)
}

// docketBookkeeping is the ride's first step: finished PRs reconciled for
// every project with a recorded pushed PR, and every due mechanical chore
// opened and appended to the docket.
func docketBookkeeping(root string, stdout, stderr io.Writer) {
	mds, _, err := project.List(root)
	if err != nil {
		moePrintf(stderr, "docket: list projects: %v\n", err)
		return
	}
	sc, ok := newBoardScan(root)
	var opened []docket.Entry
	for _, p := range mds {
		if ok && hasRecordedPushedPR(sc, p.ID) {
			if _, err := reconcilePushedRuns(root, p.ID, reconcileVia{consent: walkConsent()}, stdout, stderr); err != nil {
				moePrintf(stderr, "docket: reconcile pushed runs for %s: %v\n", p.ID, err)
			}
		}
		for _, id := range openDueMechanicalChores(root, p.ID, stderr) {
			opened = append(opened, docket.Entry{Project: p.ID, Slug: id})
		}
	}
	if len(opened) > 0 {
		appendDocketEntries(root, "Docket: append due chore runs", opened, stderr)
	}
}

// appendDocketEntries appends entries not already on the docket, as the
// harness's own write.
func appendDocketEntries(root, subject string, add []docket.Entry, stderr io.Writer) {
	err := walkerDocketWrite(root, subject, func(cur []docket.Entry) []docket.Entry {
		for _, e := range add {
			if docket.IndexOf(cur, e.Key()) < 0 {
				cur = append(cur, e)
			}
		}
		return cur
	})
	if err != nil {
		moePrintf(stderr, "docket: %s: %v\n", strings.ToLower(subject), err)
	}
}

// openDueMechanicalChores opens every due chore's run for the project and
// returns the opened run ids. A chore that already has an open run, or that
// cooled between the scan and the open, is skipped silently.
func openDueMechanicalChores(root, projectID string, stderr io.Writer) []string {
	states, err := gatherChoreStates(root, projectID)
	if err != nil {
		moePrintf(stderr, "docket: read chore states for %s: %v\n", projectID, err)
		return nil
	}
	var out []string
	for _, s := range states {
		if !s.Due {
			continue
		}
		res, err := openChoreInProcess(root, projectID, s.Definition.Name, choreOpenNormal)
		if err != nil {
			if _, ok := errors.AsType[*choreNotOpenableError](err); !ok {
				moePrintf(stderr, "docket: open chore %s: %v\n", s.Definition.Key(), err)
			}
			continue
		}
		moePrintf(stderr, "docket: opened due chore %s as %s/%s\n", s.Definition.Key(), projectID, res.Metadata.ID)
		out = append(out, res.Metadata.ID)
	}
	return out
}

// docketWriter is a harness write to the docket: the ride's own (consent
// from its ride mode) or the heartbeat's (gated, `dynamic`).
type docketWriter func(subject string, edit func([]docket.Entry) []docket.Entry) error

// dropLeftEntries removes, in one commit, every entry the walk found gone.
func dropLeftEntries(write docketWriter, w docketWalk, stderr io.Writer) error {
	left := w.Leaving()
	if len(left) == 0 {
		return nil
	}
	gone := map[string]bool{}
	var names []string
	for _, it := range left {
		gone[it.Entry.Key()] = true
		names = append(names, it.Entry.Key())
		moePrintf(stderr, "docket: %s leaves — %s\n", it.Entry.Key(), it.Reason)
	}
	return write("Docket: drop "+strings.Join(names, ", "), func(cur []docket.Entry) []docket.Entry {
		return slices.DeleteFunc(cur, func(e docket.Entry) bool { return gone[e.Key()] })
	})
}

// promoteDocketIdea promotes a picked idea through the ordinary promote path
// and rewrites its entry to the new run in the promote's own commit. It
// returns the new run id, or "" and the exit code when nothing was promoted.
func promoteDocketIdea(root string, e docket.Entry, stdout, stderr io.Writer) (string, int) {
	matches, err := matchingLiveRuns(root, e.Project, e.Slug)
	if err != nil {
		moePrintf(stderr, "docket: %s: %v\n", e.Key(), err)
		return "", 1
	}
	if len(matches) != 1 {
		moePrintf(stderr, "docket: %s has a live run beside the idea — promote or close it by hand\n", e.Key())
		return "", 0
	}
	wf, err := LookupWorkflow(sdlcWorkflow)
	if err != nil {
		moePrintf(stderr, "docket: %v\n", err)
		return "", 1
	}
	promoted, err := runopen.Promote(root, e.Project, e.Slug, runopen.PromoteOptions{
		Workflow:   sdlcWorkflow,
		FirstStage: wf.Stages()[0],
		Consent:    walkConsent(),
		MarkFiles: func(destination string, tr *trailers.Block) (map[string][]byte, error) {
			_, slug, _ := strings.Cut(destination, "/")
			body, changed, err := docket.Rewrite(root, tr, func(cur []docket.Entry) []docket.Entry {
				if i := docket.IndexOf(cur, e.Key()); i >= 0 {
					cur[i].Slug = slug
				}
				return cur
			})
			if err != nil || !changed {
				return nil, err
			}
			return map[string][]byte{docket.FileName: body}, nil
		},
	}, stdout, stderr)
	if err != nil {
		moePrintf(stderr, "docket: promote %s: %v\n", e.Key(), err)
		return "", 1
	}
	if promoted.MarkErr != nil {
		moePrintf(stderr, "docket: promoted %s to %s/%s but could not mark the idea: %v\n", e.Key(), e.Project, promoted.Run.ID, promoted.MarkErr)
		return "", 1
	}
	moePrintf(stderr, "docket: promoted %s to %s/%s\n", e.Key(), e.Project, promoted.Run.ID)
	return promoted.Run.ID, 0
}

// rideDocketEntry re-asks the floor against the board as it stands now and
// rides the run, bounded by the entry's to:.
func rideDocketEntry(root, key, to string, stdout, stderr io.Writer) int {
	projectID, runID, err := splitProjectRun(key)
	if err != nil {
		moePrintf(stderr, "docket: %v\n", err)
		return 1
	}
	sc, ok := newBoardScan(root)
	if !ok {
		moePrintf(stderr, "docket: could not read the board — not starting %s\n", key)
		return 1
	}
	if !sc.docketed[key] {
		moePrintf(stderr, "docket: %s left the docket — not starting it\n", key)
		return 0
	}
	if hold := kickFloorHold(root, key, sc); hold != "" {
		moePrintf(stderr, "docket: %s %s\n", key, hold)
		return 0
	}
	md := sc.byKey[key]
	wf, err := LookupWorkflow(md.Workflow)
	if err != nil {
		moePrintf(stderr, "docket: %v\n", err)
		return 1
	}
	// A stage whose turn closed with a passing gate lacks only its advance:
	// the operator ran it and put the run on the docket. Advance it rather
	// than run it again.
	if next, kind, err := wf.NextWithIndex(root, md, sc.idx); err == nil && kind == NextKindStage &&
		wf.Successor(next) != "" && stageDone(root, wf, md, next, sc.idx) {
		if err := commitAdvance(root, md, next); err != nil {
			moePrintf(stderr, "docket: advance %s past %s: %v\n", key, next, err)
			return 1
		}
		moePrintf(stderr, "docket: %s's %s is done — advanced\n", key, next)
	}
	destination := ""
	if to != "" {
		destination = wf.Successor(to)
	}
	emitDocketRun(key, stderr)
	moePrintf(stderr, "docket: riding %s\n", key)
	code := rideRunTo(root, projectID, runID, rideDynamic, false, destination, stdout, stderr)
	switch code {
	case 0, exitParked:
	case exitYielded:
		moePrintf(stderr, "docket: ride %s yielded to operator control\n", key)
	case exitQuotaDeferred:
		return code
	default:
		moePrintf(stderr, "docket: ride %s exited %d\n", key, code)
	}
	return combineRideExit(0, code)
}
