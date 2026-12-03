package cli

import (
	"fmt"
	"sort"
	"time"

	"github.com/modulecollective/moe/internal/git"
	"github.com/modulecollective/moe/internal/input"
	"github.com/modulecollective/moe/internal/run"
	"github.com/modulecollective/moe/internal/session"
)

// openPRHold holds the clock's other starts in a project while one of its
// owned PRs (a pushed sdlc run with a recorded MoE-PR) awaits merge: the
// operator wants that PR landed before new work builds on the main it was
// meant to fix. Journal-derived — reconcile flips a merged or closed PR's
// run off pushed — so it lifts on the sweep that sees the merge. The PR's
// own repair goes through ciRepairEligibility, not this floor.
func openPRHold(sc *pulseScan, md *run.Metadata) string {
	var held []string
	for _, other := range sc.mds {
		if other.Project != md.Project || other.ID == md.ID || other.Workflow != sdlcWorkflow || other.Status != run.StatusPushed {
			continue
		}
		if key := other.Project + "/" + other.ID; sc.idx.PRURL[key] != "" {
			held = append(held, key)
		}
	}
	if len(held) == 0 {
		return ""
	}
	sort.Strings(held)
	return fmt.Sprintf("is held — %s's PR %s awaits merge", held[0], sc.idx.PRURL[held[0]])
}

// kickFloorHold asks the floor about one run and returns why it is held,
// or "" if it clears. An open owned PR in the project comes first: it is
// the project's, whatever this run's state.
func kickFloorHold(root, key string, sc *pulseScan) string {
	md := sc.byKey[key]
	if md == nil || md.Status != run.StatusInProgress {
		return "has already settled — skipping"
	}
	if hold := openPRHold(sc, md); hold != "" {
		return hold
	}
	if settled, turnClosed := rootDesignSettled(root, md, sc.idx); !settled && !unsettledAdmission(sc, md) {
		return "is waiting at its first stage with " + designHeldReason(turnClosed) +
			" — the operator holds the trigger"
	}
	if hold := gateParkHold(sc, md); hold != "" {
		return hold
	}
	if hold := quotaWaitHold(sc, md); hold != "" {
		return hold
	}
	if why := reapHeldReason(md, sc.idx.LastOperatorActivity[key]); why != "" {
		return "is held — " + why
	}
	if stage := openSessionStage(root, md); stage != "" {
		return "has a live session at " + stage + " — skipping"
	}
	// A settled session has no branch, but its invocation may still be at
	// the prompt.
	if hold := runOwnerHold(sc.local, md); hold != "" {
		return hold
	}
	if hold := controlHoldPhrase(root, md); hold != "" {
		return hold
	}
	return reviewLoopHold(root, md)
}

// pendingInputOnRun reports whether the run carries operator prose no turn
// has picked up yet. Delivery consumes it: one note buys one push.
func pendingInputOnRun(root string, md *run.Metadata) bool {
	f, err := input.Load(root, md.Project, md.ID)
	return err == nil && len(f.Pending()) > 0
}

// rootDesignSettled reports whether md's design is settled — the one
// structural readiness fact the kick admits on. "Parked at code, human
// runs are good to go" passes; an operator-promoted sketch still
// waiting at design with only its seed does not. Three legs, any of:
//
//   - **Past its first stage.** Mechanically (stageSatisfied) that
//     needs a first-stage work-turn *and* either an advance marker at
//     least as recent as it, or a downstream stage's turn. So this leg
//     is exactly "the operator advanced it, or real downstream work
//     exists" — and a run whose design merely closed still reads as
//     waiting at design, which preserves AdvancedTo's "a canvas merely
//     complete is not consent to proceed" by mechanism rather than by a
//     kick-side special case. The staleness rule (a marker out-dated by
//     a re-edit) is inherited the same way.
//   - **Machine-minted** (SpawnedBy) — the seed is a design baked by
//     the spawning run. Except a design-only spawn, whose seed is a
//     brief the spawner explicitly declined to bake: that run settles
//     through the past-first leg above, exactly the way an operator's
//     own `--from-idea` run does. Narrowing this leg rather than
//     deleting it keeps the decided behaviour for ordinary spawns —
//     the alternative, "spawned *and* no design turn yet", would
//     start holding every spawn whose ride broke after design.
//   - **Chore-rooted** — the seed is the chore's operator-authored
//     prompt.md, so standing intent is a settled design by
//     construction. Its own leg because openChoreInProcess is the one
//     machine-open path that stamps no SpawnedBy, and it can't be made
//     to: autoOpenDueChores runs before the pulse run is minted, and a
//     nomination landing on an already-open chore run inherits the old
//     open commit.
//
// An empty ladder (the `chain` workflow's placeholder head) is never
// past-first. A root with nothing left to run is past-first by the same
// comparison and reports its own reason downstream — a terminal one has
// already fallen to the settled-thread guard above, and a live one owes
// its ride only its members, which is chainKickRun's nothing-pending
// branch to say.
//
// turnClosed is the caller's reporting bit and only means anything when
// settled is false: it says a first-stage work-turn has landed, so the
// hold is "worked, not advanced" rather than "never worked". It lives
// here because the first stage it asks about is the one the past-first
// comparison just resolved; deriving it at the call site would look the
// workflow up a second time to answer half a question.
func rootDesignSettled(root string, md *run.Metadata, idx *run.JournalIndex) (settled, turnClosed bool) {
	if md.SpawnedBy != "" {
		return true, false
	}
	if idx != nil && idx.ChoreByRun[md.Project+"/"+md.ID] != "" {
		return true, false
	}
	w, err := LookupWorkflow(md.Workflow)
	if err != nil {
		return false, false
	}
	stages := w.Stages()
	if len(stages) == 0 {
		return false, false
	}
	stage, _, err := w.NextWithIndex(root, md, idx)
	if err != nil {
		return false, false
	}
	if stage != stages[0] {
		return true, false
	}
	// Held at the first stage: a turn that landed and wasn't advanced
	// (no marker, a marker a re-edit out-dated, a failed gate) reads
	// differently to the operator than a stage nothing has run at. Same
	// workTurnTime stageSatisfied just consulted.
	when, err := workTurnTime(root, md.Project, md.ID, stages[0], idx)
	if err != nil {
		return false, false
	}
	return false, !when.IsZero()
}

// reapHeldReason names why a run whose last machine turn was reaped is
// still held, in the one vocabulary every surface that reports the hold
// uses: the kick's skip line on stderr, the `## Kick` section it
// renders, and the chain-state block's annotation. Returns "" when the
// thread's latest operator touch has released it, or when the run
// carries no tombstone at all.
//
// A headless stage that refuses because the work needs an operator
// exits with its canvas unwritten, the heartbeat's reap tombstones the
// dead session, and the run parks — and before this the next sweep
// kicked the same stage again, one full turn of burn per sweep until a
// human noticed. So the note is a brake, and `touched` is the release.
//
// The comparison is strictly After on purpose. Reaped.At has second
// precision, so a movement landing inside the reap's own second reads
// as held — the safe direction, and the next touch releases.
//
// An unparseable At holds. It is the operator's brake, and the
// fail-open direction the rest of the kick takes would spend a stage
// turn in exactly the wrong place; the parse problem rides in the
// phrase so the skip line says what is wrong with the note.
func reapHeldReason(md *run.Metadata, touched time.Time) string {
	if md == nil || md.Reaped == nil {
		return ""
	}
	when := "at " + md.Reaped.At
	if at, err := time.Parse(time.RFC3339, md.Reaped.At); err != nil {
		when = "at an unreadable time (" + md.Reaped.At + ")"
	} else if touched.After(at) {
		return ""
	}
	return "its " + md.Reaped.Doc + " turn was unfinished and was reaped " + when +
		" — an operator touch on the thread releases it"
}

// designHeldReason names why an unsettled root is held, in the one
// vocabulary every surface that reports the hold uses: the kick's skip
// line on stderr, and the held-head annotation the survey reads in the
// chain-state block. Two surfaces describing the same disk fact in two
// wordings is how an agent learns to read them as two different states.
// Takes rootDesignSettled's turnClosed bit, and means nothing without
// it — settled roots are not held at all.
func designHeldReason(turnClosed bool) string {
	if turnClosed {
		return "its turn closed but not advanced"
	}
	return "only a seed"
}

// openSessionStage returns the stage md has a live session branch at,
// or "" for none. This is the occupancy check: a settled design says
// the run is ready, and this says nobody is already inside it.
//
// Branches are the only signal that works. run.json's session id
// reaches main only when the turn commits (commitSessionStart writes it
// on the session branch), so a mid-session run reads as having no
// session at all — the exact window the check exists to close. Refs
// live in the common dir, so HasRef reads true from any worktree, and
// Close/Abandon both delete the branch.
//
// A run that died mid-stage keeps its branch, and this cannot tell that
// leftover from an operator's live session — so such a root is held,
// one skip line per sweep, until the session is resumed or abandoned.
// Conservative on purpose; the line is the recovery signpost.
func openSessionStage(root string, md *run.Metadata) string {
	return openSessionStageExcept(root, md, "")
}

func openSessionStageExcept(root string, md *run.Metadata, ownBranch string) string {
	w, err := LookupWorkflow(md.Workflow)
	if err != nil {
		return ""
	}
	for _, stage := range w.Stages() {
		branch := session.BranchName(md.Project, md.ID, stage)
		if branch != ownBranch && git.HasRef(root, "refs/heads/"+branch) {
			return stage
		}
	}
	return ""
}
