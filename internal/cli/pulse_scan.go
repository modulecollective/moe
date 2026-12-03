package cli

import (
	"github.com/modulecollective/moe/internal/docket"
	"io"
	"time"

	"github.com/modulecollective/moe/internal/chore"
	"github.com/modulecollective/moe/internal/run"
)

// pulseScan is one coherent read of the board: the run scan and the
// journal index, plus the by-key map derived from them. The docket walk,
// the floor, the heartbeat tick and CI repair all read one, so every
// answer in a tick describes the same instant.
type pulseScan struct {
	root string
	// local is where machine-local state (.moe/clones, .moe/named,
	// .moe/run-owners) lives — the canonical root. It equals root except
	// for the survey, which scans its session worktree; a worktree has
	// no .moe/ of its own.
	local string
	mds   []*run.Metadata
	idx   *run.JournalIndex
	byKey map[string]*run.Metadata

	// chores memoizes the whole register's chore states, evaluated
	// against this scan's runs and index. Loaded on the first ask rather
	// than in newPulseScan: loading forks git once per definition, and
	// most scans never ask.
	chores       []chore.State
	choresLoaded bool
	ownedPRs     map[string][]ownedPRChecks
	// docketed is the docket's entries by key, set by walkDocket: the
	// floor's docket admission reads it.
	docketed map[string]bool
}

// choreStates evaluates every registered chore against this scan's runs
// and journal index — once per scan, shared by every caller. The
// heartbeat gate asks once per project per tick, so the memo is what
// keeps the chore legs inside the gate's cheap-read budget.
//
// Not safe for concurrent use, like the rest of pulseScan: a scan
// belongs to one sweep or one tick, and both walk their projects in
// sequence.
//
// A chore-load failure yields no states, which reads as "nothing is
// due". Same warn-by-silence posture the sweep's own chore blocks take
// — a broken definition must not decide a tick.
func (sc *pulseScan) choreStates(now time.Time) []chore.State {
	if sc.choresLoaded {
		return sc.chores
	}
	sc.choresLoaded = true
	defs, err := chore.LoadAll(sc.root)
	if err != nil {
		return nil
	}
	sc.chores = chore.EvaluateAll(defs, sc.mds, sc.idx, now)
	return sc.chores
}

// newPulseScan reads the runs and the journal. ok is false when either
// read fails; the caller drops its blocks rather than failing the sweep,
// which is what each block did on its own.
func newPulseScan(root string) (*pulseScan, bool) {
	mds, err := run.Scan(root)
	if err != nil {
		return nil, false
	}
	idx, err := run.BuildJournalIndex(root)
	if err != nil {
		return nil, false
	}
	byKey := make(map[string]*run.Metadata, len(mds))
	for _, md := range mds {
		byKey[md.Project+"/"+md.ID] = md
	}
	sc := &pulseScan{root: root, local: root, mds: mds, idx: idx, byKey: byKey, docketed: map[string]bool{}}
	// An unreadable docket admits nothing: the brake is the failure
	// direction.
	if doc, err := docket.Read(root); err == nil {
		for _, e := range doc.Entries {
			sc.docketed[e.Key()] = true
		}
	}
	return sc, true
}

func (sc *pulseScan) prChecks(projectID string, stderr io.Writer) []ownedPRChecks {
	if sc.ownedPRs == nil {
		sc.ownedPRs = make(map[string][]ownedPRChecks)
	}
	if prs, ok := sc.ownedPRs[projectID]; ok {
		return prs
	}
	prs := gatherOwnedPRChecks(sc, projectID, stderr)
	sc.ownedPRs[projectID] = prs
	return prs
}
