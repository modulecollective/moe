package cli

import (
	"fmt"
	"io"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/modulecollective/moe/internal/dash"
	"github.com/modulecollective/moe/internal/docket"
	"github.com/modulecollective/moe/internal/run"
)

// The walk is the docket's mechanical pick: no agent turn chooses what
// starts. It reads the entries in order and drops what has left. The first
// entry that stays is the head, and only the head starts: when the floor
// clears it, it is the pick; while a stage of it runs, it is riding;
// otherwise it is held and nothing starts until it moves. The docket is
// one queue, across projects; it stops rather than look past a stuck head.

// Docket entry states, as `moe docket`, the board and /serve print them.
const (
	docketNext    = "next"
	docketRiding  = "riding"
	docketHeld    = "held"
	docketQueued  = "queued"
	docketLeaving = "leaving"
)

// docketItem is one entry's place in a walk.
type docketItem struct {
	Entry docket.Entry
	// State is one of the docket* constants; Reason says why for every
	// state but next.
	State  string
	Reason string
	// Idea says the entry names an open idea, promoted when picked.
	Idea bool
	// Repair says the entry is a pushed run whose PR a CI repair would
	// follow up.
	Repair          bool
	RepairExhausted bool
}

// docketWalk is one walk's account: every entry and the pick, if any.
type docketWalk struct {
	Items []docketItem
	// Pick indexes Items; -1 when nothing starts.
	Pick int
}

// Picked returns the pick, or nil.
func (w docketWalk) Picked() *docketItem {
	if w.Pick < 0 {
		return nil
	}
	return &w.Items[w.Pick]
}

// Leaving lists the entries the walk found gone.
func (w docketWalk) Leaving() []docketItem {
	var out []docketItem
	for _, it := range w.Items {
		if it.State == docketLeaving {
			out = append(out, it)
		}
	}
	return out
}

// Summary is the walk's one-line verdict on its head: the pick, what is
// riding, or why the docket is stopped. With no head the docket is empty.
func (w docketWalk) Summary() string {
	for _, it := range w.Items {
		switch it.State {
		case docketNext:
			kind := "ride"
			switch {
			case it.Repair:
				kind = "CI repair"
			case it.Idea:
				kind = "promote and ride"
			}
			return fmt.Sprintf("next: %s (%s)", it.Entry.Key(), kind)
		case docketRiding:
			return "riding: " + it.Entry.Key()
		case docketHeld:
			return "stopped at " + it.Entry.Key() + ": " + it.Reason
		}
	}
	return "the docket is empty"
}

// walkDocket walks entries over the scan. prs is this walk's PR evidence
// for pushed runs; a pushed head without evidence is held. The scan learns
// which runs are docketed, which is the floor's docket admission.
func walkDocket(sc *boardScan, entries []docket.Entry, prs []ownedPRChecks) docketWalk {
	sc.docketed = map[string]bool{}
	for _, e := range entries {
		sc.docketed[e.Key()] = true
	}
	w := docketWalk{Pick: -1}
	head := ""
	for _, e := range entries {
		it := docketItem{Entry: e}
		if why := docketLeaves(sc, e); why != "" {
			it.State, it.Reason = docketLeaving, why
			w.Items = append(w.Items, it)
			continue
		}
		md := sc.byKey[e.Key()]
		it.Idea = md.Workflow == dash.IdeaWorkflow
		it.Repair = md.Status == run.StatusPushed
		if head != "" {
			it.State, it.Reason = docketQueued, "waits behind "+head
		} else {
			head = e.Key()
			it.State, it.Reason, it.RepairExhausted = docketEntryFloor(sc, md, prs)
			if it.State == docketNext {
				w.Pick = len(w.Items)
			}
		}
		w.Items = append(w.Items, it)
	}
	return w
}

// docketEntryFloor asks the floor about the head: next when it clears.
func docketEntryFloor(sc *boardScan, md *run.Metadata, prs []ownedPRChecks) (state, reason string, exhausted bool) {
	key := md.Project + "/" + md.ID
	switch {
	case md.Workflow == dash.IdeaWorkflow:
		if hold := ideaDocketHold(sc, md); hold != "" {
			return docketHeld, hold, false
		}
		return docketNext, "", false
	case md.Status == run.StatusPushed:
		p, ok := repairEvidence(prs, key)
		if !ok {
			return docketHeld, "is pushed; awaits merge", false
		}
		if decision := ciRepairEligibility(sc, p, ""); decision.hold != "" {
			if decision.noWork {
				if p.MergeHold != "" {
					return docketHeld, "is pushed; " + p.PR + " is not merged: " + p.MergeHold, false
				}
				return docketHeld, "is pushed; awaits merge of " + p.PR, false
			}
			return docketHeld, "is pushed; " + decision.hold, decision.exhausted
		}
		return docketNext, "", false
	}
	if openSessionStage(sc.root, md) != "" || runOwnerHold(sc.local, md) != "" {
		return docketRiding, "a stage is running", false
	}
	if hold := kickFloorHold(sc.root, key, sc); hold != "" {
		return docketHeld, hold, false
	}
	return docketNext, "", false
}

// ideaDocketHold is why a docketed idea cannot be promoted and ridden.
func ideaDocketHold(sc *boardScan, md *run.Metadata) string {
	if md.Status != run.StatusInProgress {
		return "is a " + md.Status + " idea — starting nothing"
	}
	if hold := openPRHold(sc, md); hold != "" {
		return hold
	}
	if hold := quotaWaitHold(sc, md); hold != "" {
		return hold
	}
	// promoteDocketIdea declines beside a live run of the same slug base;
	// the walk says so rather than pick the idea again every tick.
	if len(liveRunsMatching(sc.mds, md.Project, md.ID)) != 1 {
		return "has a live run beside the idea — promote or close it by hand"
	}
	return ""
}

// docketLeaves says why an entry has left the docket, or "" while it
// stays: its run merged or closed, or its idea was closed or promoted. An
// entry naming nothing on the board leaves too: the run was removed. The
// commit that ends a run or idea already takes its entry with it, so this
// is the backstop for an entry that commit missed.
func docketLeaves(sc *boardScan, e docket.Entry) string {
	md := sc.byKey[e.Key()]
	if md == nil {
		return "names nothing on the board"
	}
	if md.Workflow == dash.IdeaWorkflow {
		switch md.Status {
		case run.StatusInProgress:
			return ""
		default:
			return "its idea is " + md.Status
		}
	}
	switch md.Status {
	case run.StatusMerged, run.StatusClosed, run.StatusPromoted:
		return "its run is " + md.Status
	}
	return ""
}

// stageDone reports whether stage holds a closed turn whose gate passes:
// all a run parked there lacks is an advance. The docket's ride starts from
// the successor rather than running such a stage again.
func stageDone(root string, wf *Workflow, md *run.Metadata, stage string, idx *run.JournalIndex) bool {
	when, err := workTurnTime(root, md.Project, md.ID, stage, idx)
	if err != nil || when.IsZero() {
		return false
	}
	problems, err := wf.StageGateProblems(root, md, stage)
	return err == nil && len(problems) == 0
}

// gateParkHold holds a run whose latest stage turn closed with a gate that
// does not pass, whoever ran the turn. An operator commit above that turn in
// the journal releases it, as does a settled prerequisite its gate names.
// Journal order rather than committer time, so a note in the turn's own
// second still releases it.
// Without it a blocked design or an unstamped build would ride again every
// tick.
func gateParkHold(sc *boardScan, md *run.Metadata) string {
	wf, err := LookupWorkflow(md.Workflow)
	if err != nil {
		return ""
	}
	prog, err := wf.ProgressWithIndex(sc.root, md, sc.idx)
	if err != nil || prog.Kind != NextKindStage || len(prog.GateProblems) == 0 {
		return ""
	}
	turn, err := workTurnTime(sc.root, md.Project, md.ID, prog.Stage, sc.idx)
	if err != nil || turn.IsZero() {
		return ""
	}
	if sc.idx.OperatorSinceTurn[run.WorkTurnKey{Project: md.Project, Run: md.ID, Doc: prog.Stage}] {
		return ""
	}
	if dueFiling(sc, md, prog.Stage) != nil {
		return ""
	}
	return fmt.Sprintf("is parked at its %s gate (%s) — input or an edit on the run releases it",
		prog.Stage, strings.Join(prog.GateProblems, "; "))
}

// quotaWaitHold holds a run a quota deferral names until the deferral's
// retry time. Other entries are not held by it.
func quotaWaitHold(sc *boardScan, md *run.Metadata) string {
	r, ok := sc.idx.QuotaRetries[md.Project+"/"+md.ID]
	if !ok || !r.NotBefore.After(time.Now()) {
		return ""
	}
	return "is deferred for quota until " + r.NotBefore.Local().Format("2006-01-02 15:04:05 MST")
}

// docketPRChecks gathers PR evidence for the docket's pushed entries only.
func docketPRChecks(sc *boardScan, entries []docket.Entry, stderr io.Writer) []ownedPRChecks {
	projects := map[string]bool{}
	for _, e := range entries {
		if md := sc.byKey[e.Key()]; md != nil && md.Status == run.StatusPushed {
			projects[e.Project] = true
		}
	}
	var out []ownedPRChecks
	for _, p := range slices.Sorted(maps.Keys(projects)) {
		out = append(out, sc.prChecks(p, stderr)...)
	}
	return out
}
