package cli

import (
	"fmt"
	"slices"
	"sort"
	"time"

	"github.com/modulecollective/moe/internal/run"
)

// Workflow is the stage DAG for a run-bearing verb. It owns three
// things: the ordered stage list, the prereq edges, and the
// satisfaction walk (Next). Dispatch lives separately in a paired
// CommandGroup — Workflow holds only stage *names*, never *Command
// pointers, so the DAG is decoupled from the dispatch table. The
// three-part test for whether a verb deserves a Workflow is:
//
//  1. owns canvas documents (one per stage)
//  2. has a stage ladder Next can walk
//  3. shows up on the board (`moe serve`, `moe run list`)
//
// Verbs that miss any leg of the test (project, session)
// live as plain CommandGroups; they have no Workflow at all.
type Workflow struct {
	Name         string
	stageOrder   []string
	prereqs      map[string][]string
	perpetual    bool
	machinePaced bool
	// successors is the inverse of prereqs, computed at RegisterStage
	// time. A stage's successor is any stage that names it as a prereq;
	// stageSatisfied uses this to walk forward (a stage stays "parked"
	// until something downstream commits a fresher turn). The chain
	// prompt asks Successor(stage) for the DAG-level "what's next?"
	// answer, decoupled from Next()'s git-derived satisfaction walk.
	successors map[string][]string
	// docsOnly holds canvas documents that are not stages — a run
	// document with no ladder position and nothing to satisfy. chain is
	// the only case: it registers no stages (so it is trivially done the
	// moment it exists), but its canvas still has to resolve for the
	// serve run page and `moe <wf> cat`. Kept out of stageOrder so
	// Next(), the cascade, and the stage-fragment coverage check never
	// see it.
	docsOnly []string
	// stageGates lets a stage layer an additional satisfiability check
	// on top of the default "has a work-turn newer than upstream" rule.
	// sdlc's review stage uses it: a committed canvas
	// that left the structural sections empty must not advance the
	// stage. The gate runs *after* the default work-turn check, only
	// when that check passed — so a stage with no work-turn stays
	// parked regardless of gate state.
	stageGates map[string]StageGate
	// stageFiles declares directory-form stages: their canvases are the
	// named files under content/ rather than one content.md. See
	// RegisterStageFiles.
	stageFiles map[string][]CanvasFile
	// retired maps a stage this workflow no longer runs to the stage
	// that replaced it. See RetireStage.
	retired map[string]string
}

// StageGate is the optional canvas-aware check a stage can register
// alongside its work-turn rule. Returning (false, nil) parks the stage;
// returning a non-nil error bubbles up. Receives the bureaucracy root
// and the run metadata so it can read the canvas from disk.
type StageGate func(root string, md *run.Metadata) (bool, error)

// NewWorkflow constructs an empty workflow. Callers add stages with
// RegisterStage and then hand the workflow to RegisterWorkflow.
func NewWorkflow(name string) *Workflow {
	return &Workflow{
		Name:       name,
		prereqs:    map[string][]string{},
		successors: map[string][]string{},
		stageGates: map[string]StageGate{},
		stageFiles: map[string][]CanvasFile{},
	}
}

// SetPerpetual marks this workflow as intentionally long-lived. For
// these workflows, satisfying every stage means the ladder has been
// walked once; it does not mean dash should nag the operator to close.
func (w *Workflow) SetPerpetual() {
	w.perpetual = true
}

// Perpetual reports whether this workflow is intentionally long-lived.
func (w *Workflow) Perpetual() bool {
	return w.perpetual
}

// SetMachinePaced marks this workflow as opened and driven by moe
// itself rather than paced by an operator (pulse is the sole case
// today: machine-minted, machine-driven). It is the sibling of
// SetPerpetual — a one-line declaration that keeps the workflow out of
// the operator-cascade vocabulary (stage-verb cascade flags, chain
// membership) via the operatorCascades predicate, instead of a
// per-surface allowlist.
func (w *Workflow) SetMachinePaced() {
	w.machinePaced = true
}

// MachinePaced reports whether this workflow is opened and driven by
// moe rather than an operator. See SetMachinePaced.
func (w *Workflow) MachinePaced() bool {
	return w.machinePaced
}

// RegisterStageGate attaches an additional satisfiability check to
// stage. Panics if stage isn't already registered or if a gate is
// already attached — same fail-loud contract as RegisterStage.
func (w *Workflow) RegisterStageGate(stage string, gate StageGate) {
	found := slices.Contains(w.stageOrder, stage)
	if !found {
		panic("cli: gate registered for unknown stage " + w.Name + " " + stage)
	}
	if _, dup := w.stageGates[stage]; dup {
		panic("cli: duplicate stage gate " + w.Name + " " + stage)
	}
	w.stageGates[stage] = gate
}

// RegisterStageFiles declares stage as directory-form: its canvases are
// the named files under documents/<stage>/content/, each seeded from its
// skeleton. Declaring files is the whole opt-in — the gate, the entry
// reset, the turn-output check and the readers follow from it. Panics
// on an unknown stage or a second declaration.
func (w *Workflow) RegisterStageFiles(stage string, files ...CanvasFile) {
	if !slices.Contains(w.stageOrder, stage) {
		panic("cli: canvas files registered for unknown stage " + w.Name + " " + stage)
	}
	if _, dup := w.stageFiles[stage]; dup {
		panic("cli: duplicate canvas files " + w.Name + " " + stage)
	}
	if len(files) == 0 {
		panic("cli: empty canvas file set " + w.Name + " " + stage)
	}
	w.stageFiles[stage] = append([]CanvasFile(nil), files...)
}

// StageFiles returns a directory-form stage's declared canvases in
// declaration order, or nil for a file-form stage.
func (w *Workflow) StageFiles(stage string) []CanvasFile {
	return w.stageFiles[stage]
}

// CheckStageGate reports whether stage may advance. A directory-form
// stage first has to have every content file stamped (see
// canvasFileProblems); a registered gate then runs on top.
func (w *Workflow) CheckStageGate(root string, md *run.Metadata, stage string) (bool, error) {
	problems, err := w.StageGateProblems(root, md, stage)
	if err != nil {
		return false, err
	}
	return len(problems) == 0, nil
}

// StageGateProblems is CheckStageGate with the reasons: one line per
// unstamped file for a directory-form stage, or a generic line when a
// registered gate refuses. Empty means the gate is satisfied.
func (w *Workflow) StageGateProblems(root string, md *run.Metadata, stage string) ([]string, error) {
	if files := w.stageFiles[stage]; files != nil {
		problems, err := canvasFileProblems(root, md, stage, files)
		if err != nil || len(problems) > 0 {
			return problems, err
		}
	}
	gate, ok := w.stageGates[stage]
	if !ok {
		return nil, nil
	}
	pass, err := gate(root, md)
	if err != nil {
		return nil, err
	}
	if !pass {
		return []string{"gate not satisfied"}, nil
	}
	return nil, nil
}

// HasStageGate reports whether stage carries any readiness check — a
// registered gate or a directory-form canvas set.
func (w *Workflow) HasStageGate(stage string) bool {
	_, ok := w.stageGates[stage]
	return ok || w.stageFiles[stage] != nil
}

// RegisterStage adds a stage name to this workflow's ladder. Panics on
// duplicate names — same contract the dispatcher uses. Optional prereq
// stage names record that this stage's satisfaction depends on those
// stages' latest work turns; the list is consumed by Next,
// upstreamChangeBanner (stage session), and checkStaleness (push).
//
// The stage name is the document id under projects/<p>/runs/<r>/documents/.
// Whether the name is also a typed verb on the workflow's paired
// CommandGroup is a separate question — the workflow doesn't know or
// care. (idea is the example: stage name "idea" lives in the DAG but
// no `moe idea idea` verb is registered.)
func (w *Workflow) RegisterStage(name string, prereqs ...string) {
	for _, s := range w.stageOrder {
		if s == name {
			panic("cli: duplicate stage " + w.Name + " " + name)
		}
	}
	w.stageOrder = append(w.stageOrder, name)
	if len(prereqs) > 0 {
		w.prereqs[name] = append([]string(nil), prereqs...)
		for _, p := range prereqs {
			w.successors[p] = append(w.successors[p], name)
		}
	}
}

// Stages returns the registered stage names in registration order.
func (w *Workflow) Stages() []string {
	out := make([]string, len(w.stageOrder))
	copy(out, w.stageOrder)
	return out
}

// RegisterDoc adds a canvas document that is deliberately not a stage.
// Panics on a name already registered as a stage or a doc — same
// fail-loud contract as RegisterStage.
//
// The distinction matters for exactly one thing: whether the run owes a
// turn. A stage is something Next() can find unsatisfied; a doc is a
// file the run carries. `chain` is the sole caller — its canvas is the
// pulse's log of what it chained, written by the harness, and the run is
// done the moment it exists.
func (w *Workflow) RegisterDoc(name string) {
	for _, d := range w.Docs() {
		if d == name {
			panic("cli: duplicate document " + w.Name + " " + name)
		}
	}
	w.docsOnly = append(w.docsOnly, name)
}

// Docs returns every canvas document this workflow's runs carry —
// stages first (ladder order), then the stageless documents. This is
// the right question for canvas resolution (`moe <wf> cat`, serve's run
// page and canvas route); Stages() stays the right question for
// anything that walks the ladder.
func (w *Workflow) Docs() []string {
	out := make([]string, 0, len(w.stageOrder)+len(w.docsOnly))
	out = append(out, w.stageOrder...)
	out = append(out, w.docsOnly...)
	return out
}

// Prereqs returns the prereq stage names for stage, or nil if stage has
// none (or isn't part of this workflow).
func (w *Workflow) Prereqs(stage string) []string {
	return w.prereqs[stage]
}

// Successor returns the stage name that has stage as a prereq, or ""
// for unknown stages and stages with no successor (the terminal stage
// in a linear ladder). Pure DAG lookup — no git involved. The chain
// prompt uses this to ask "what's next after the stage I just
// finished?" without going through Next()'s satisfaction walk: under
// the forward-walking rule Next() reports the just-finished stage as
// parked, which is the wrong answer.
//
// Today every workflow's DAG is linear (one successor per stage), so
// the first registered successor is the right answer; the
// implementation returns "" if none exist. If a future workflow adds a
// fan-out, callers will need to choose between successors — surface
// the design question then rather than inventing one here.
func (w *Workflow) Successor(stage string) string {
	succs := w.successors[stage]
	if len(succs) == 0 {
		return ""
	}
	return succs[0]
}

// NextKind enumerates what Workflow.Next decided about a run's next move.
type NextKind int

const (
	// NextKindStage means the returned name is the next incomplete stage.
	NextKindStage NextKind = iota
	// NextKindDone means every stage is satisfied (or the run is
	// already past its final stage). The returned name is "".
	NextKindDone
)

// Next reports what the run should do next. A stage is "satisfied"
// when it has a work-turn AND either has no successors or some
// successor has a turn newer than its own. The first unsatisfied
// stage is returned with NextKindStage. Once every stage is satisfied,
// Next returns NextKindDone. Terminal statuses (merged, closed)
// short-circuit to NextKindDone regardless of stage state.
// StatusPushed does too — there's no next stage for moe to run, even
// though the run is still "active" in the sense that a human owes the
// PR a click; dash surfaces that distinction separately.
//
// The satisfaction rule walks forward (successors) rather than
// backward (prereqs): a committed turn whose successor has not also
// committed stays "parked" at that stage. This matches the operator's
// intuition that declining the post-stage chain prompt should leave
// the run at the just-finished stage, instead of silently advancing
// to the next one. Re-opens (a fresh design turn after code) still
// flip the run back to the affected stage by the same rule, since
// the stale stage now has a successor whose turn is older.
//
// Returns the stage name, not a *Command — the caller looks up the
// command via LookupGroup(md.Workflow).Lookup(stage) when it needs to
// invoke one.
//
// Next is a shim over NextWithIndex(nil). Callers that already hold a
// *run.JournalIndex (dash builds one per render) thread it through to
// collapse per-stage forks into in-memory lookups; everything else
// keeps the per-call git log shape.
func (w *Workflow) Next(root string, md *run.Metadata) (string, NextKind, error) {
	return w.NextWithIndex(root, md, nil)
}

// NextWithIndex is Next with an optional precomputed journal index.
// A non-nil idx promotes the per-stage LatestWorkTurnSHA fork into a
// WorkTurnTime map lookup — dash with M runs and N stages drops from
// M×N git forks (plus one journal-wide BuildJournalIndex scan) to
// just the one scan. Passing nil restores the per-call fork shape,
// which is the right answer for one-off callers (the stage prompt)
// that don't keep an index in scope. Same satisfaction rule either
// way: see stageSatisfied.
func (w *Workflow) NextWithIndex(root string, md *run.Metadata, idx *run.JournalIndex) (string, NextKind, error) {
	p, err := w.ProgressWithIndex(root, md, idx)
	return p.Stage, p.Kind, err
}

// WorkflowProgress retains why the satisfaction walk stopped. GateProblems
// exists only after an authored work-turn; a fresh template is not blocked.
type WorkflowProgress struct {
	Stage        string
	Kind         NextKind
	GateProblems []string
}

// ProgressWithIndex resolves progression and gate diagnostics in one pass.
// A nil index uses the single-run journal path, as Next does.
func (w *Workflow) ProgressWithIndex(root string, md *run.Metadata, idx *run.JournalIndex) (WorkflowProgress, error) {
	switch md.Status {
	case run.StatusPushed, run.StatusMerged, run.StatusClosed, run.StatusPromoted:
		return WorkflowProgress{Kind: NextKindDone}, nil
	}
	for _, stage := range w.stageOrder {
		satisfied, problems, err := w.stageProgress(root, md, stage, idx)
		if err != nil {
			return WorkflowProgress{}, err
		}
		if !satisfied {
			return WorkflowProgress{Stage: stage, Kind: NextKindStage, GateProblems: problems}, nil
		}
	}
	return WorkflowProgress{Kind: NextKindDone}, nil
}

// AdvancedTo reports the stage md is waiting at *because the operator
// advanced it there* — the chain prompt's `a` key ("decline, advance to
// <next>"), which commits an `advance:` marker satisfying the stage the
// operator just finished. It returns the awaited stage, the marker's
// committer time, and whether the run is in that state at all.
//
// This is the pulse's pickup signal. Two conditions, both narrow on
// purpose:
//
//   - Next lands on a stage whose prereq was satisfied by a marker
//     rather than by a downstream turn. A stage whose canvas is merely
//     complete is not consent to proceed — the operator has to have
//     said so.
//   - That stage has no session recorded in run.json. This covers the
//     run whose session has already merged back to main. It does *not*
//     cover a session that is still open: commitSessionStart writes
//     run.json on the session branch, which reaches main only when the
//     turn commits, so a mid-session run reads here as having no
//     session at all. The live half of the double-run guard therefore
//     lives in advancedRunsBlock, which checks for the session branch.
//     Keep both: this one is free, and it still holds when a session
//     merged without producing a work-turn.
//
// Everything else is out by construction: terminal runs short-circuit
// in NextWithIndex, in-flight runs have no marker (no guessing), and a
// machine-paced workflow never reaches a chain prompt to mint one.
func (w *Workflow) AdvancedTo(root string, md *run.Metadata, idx *run.JournalIndex) (string, time.Time, error) {
	var zero time.Time
	stage, kind, err := w.NextWithIndex(root, md, idx)
	if err != nil || kind != NextKindStage {
		return "", zero, err
	}
	if doc := md.Documents[stage]; doc != nil && doc.HasSession() {
		return "", zero, nil
	}
	// The freshest qualifying marker across the awaited stage's prereqs.
	// Today's ladders are linear, so this is one prereq; taking the max
	// keeps a future fan-in reading as "advanced when the last gate was".
	var marked time.Time
	for _, prereq := range w.prereqs[stage] {
		advWhen, err := advanceTime(root, md.Project, md.ID, prereq, idx)
		if err != nil {
			return "", zero, err
		}
		prereqWhen, err := workTurnTime(root, md.Project, md.ID, prereq, idx)
		if err != nil {
			return "", zero, err
		}
		// Same rule stageSatisfied applies: a marker older than the
		// stage's own latest turn has been out-dated by a re-edit.
		if advWhen.IsZero() || prereqWhen.IsZero() || advWhen.Before(prereqWhen) {
			continue
		}
		if advWhen.After(marked) {
			marked = advWhen
		}
	}
	if marked.IsZero() {
		return "", zero, nil
	}
	return stage, marked, nil
}

func (w *Workflow) stageSatisfied(root string, md *run.Metadata, stage string, idx *run.JournalIndex) (bool, error) {
	satisfied, _, err := w.stageProgress(root, md, stage, idx)
	return satisfied, err
}

func (w *Workflow) stageProgress(root string, md *run.Metadata, stage string, idx *run.JournalIndex) (bool, []string, error) {
	stageWhen, err := workTurnTime(root, md.Project, md.ID, stage, idx)
	if err != nil {
		return false, nil, err
	}
	if stageWhen.IsZero() {
		return false, nil, nil
	}
	// Stage gates run as an AND with the work-turn rule, but only when
	// a turn has already landed — a gate that read an empty canvas
	// would just report "not filled" for the same reason the work-turn
	// check already would. Layering it on top of the time check keeps
	// the gate honest: it speaks to the *quality* of a committed turn,
	// not its existence.
	if w.HasStageGate(stage) {
		problems, err := w.StageGateProblems(root, md, stage)
		if err != nil {
			return false, nil, err
		}
		if len(problems) > 0 {
			return false, problems, nil
		}
	}
	// An advance marker at least as recent as the stage's own latest
	// work-turn means the operator clicked the run forward at this
	// stage's chain prompt (declined the next stage, recorded this one
	// as done). It satisfies the stage exactly as a fresher successor
	// turn would, so Next steps to the successor instead of re-opening
	// this stage. A later re-edit of this stage lands a newer work-turn
	// that out-dates the marker and the check stops firing — re-open
	// fidelity falls out of the same timestamp comparison the successor
	// rule uses below. Layered after the gate so a gated stage can't be
	// click-advanced past an unfilled canvas.
	advWhen, err := advanceTime(root, md.Project, md.ID, stage, idx)
	if err != nil {
		return false, nil, err
	}
	if !advWhen.IsZero() && !advWhen.Before(stageWhen) {
		return true, nil, nil
	}
	succs := w.successors[stage]
	if len(succs) == 0 {
		return true, nil, nil
	}
	for _, succ := range w.successorEvidence(succs) {
		succWhen, err := workTurnTime(root, md.Project, md.ID, succ, idx)
		if err != nil {
			return false, nil, err
		}
		// Forward progression counts when the successor's turn is at
		// least as recent as the stage's. Strict After would flake on
		// same-second commits — a design→code cascade chain lands
		// both turns inside one tick of git's second-resolution
		// committer time, and we want that case satisfied. The old
		// backward-walking rule had the same precision limit on the
		// re-open side (a same-second design re-commit didn't
		// invalidate code), so we're not regressing the re-open
		// detection — that path requires a strictly later timestamp
		// either way, which a human-driven re-open always produces.
		if !succWhen.IsZero() && !succWhen.Before(stageWhen) {
			return true, nil, nil
		}
	}
	return false, nil, nil
}

// workTurnTime returns the committer time of (project, run, doc)'s
// latest work-turn commit, reading from idx when supplied and falling
// back to a per-call LatestWorkTurnSHA fork otherwise. Returns the
// zero time when no work-turn commit exists yet — the same "first
// turn, nothing to diff against" signal LatestWorkTurnSHA produces.
func workTurnTime(root, projectID, runID, docID string, idx *run.JournalIndex) (time.Time, error) {
	if idx != nil {
		return idx.WorkTurnTime[run.WorkTurnKey{Project: projectID, Run: runID, Doc: docID}], nil
	}
	_, when, err := run.LatestWorkTurnSHA(root, projectID, runID, docID)
	return when, err
}

// advanceTime returns the committer time of (project, run, doc)'s latest
// `advance:` marker commit, reading from idx when supplied and falling
// back to a per-call LatestAdvanceSHA fork otherwise. Returns the zero
// time when no marker exists — the same "never click-advanced" signal
// LatestAdvanceSHA produces. Mirror of workTurnTime.
func advanceTime(root, projectID, runID, docID string, idx *run.JournalIndex) (time.Time, error) {
	if idx != nil {
		return idx.AdvanceTime[run.WorkTurnKey{Project: projectID, Run: runID, Doc: docID}], nil
	}
	_, when, err := run.LatestAdvanceSHA(root, projectID, runID, docID)
	return when, err
}

var workflows = map[string]*Workflow{}

// RegisterWorkflow adds w to the workflow registry. Panics on duplicates.
func RegisterWorkflow(w *Workflow) {
	if _, dup := workflows[w.Name]; dup {
		panic("cli: duplicate workflow " + w.Name)
	}
	workflows[w.Name] = w
}

// LookupWorkflow returns the registered workflow named name. An unknown
// or empty name returns a listing of what is registered so the operator
// can see the typo; Metadata.Workflow is required on disk, so an empty
// name reaching here is a bug upstream rather than a normal default.
func LookupWorkflow(name string) (*Workflow, error) {
	w, ok := workflows[name]
	if !ok {
		return nil, fmt.Errorf("workflow %q not registered (known: %v)", name, WorkflowNames())
	}
	return w, nil
}

// WorkflowNames returns the registered workflow names, sorted.
func WorkflowNames() []string {
	names := make([]string, 0, len(workflows))
	for n := range workflows {
		names = append(names, n)
	}
	sort.Strings(names)
	return names
}

// RetireStage records that a stage this workflow once ran has been
// replaced. A retired stage is not on the ladder and is never
// dispatched; its historical documents stay readable (register it with
// RegisterDoc for that), its typed verb points at the replacement, and
// a stylesheet selector naming it refuses with the replacement named.
func (w *Workflow) RetireStage(name, replacement string) {
	if slices.Contains(w.stageOrder, name) {
		panic("cli: retired stage still on the ladder " + w.Name + " " + name)
	}
	if !slices.Contains(w.stageOrder, replacement) {
		panic("cli: retired stage replaced by unknown stage " + w.Name + " " + replacement)
	}
	if w.retired == nil {
		w.retired = map[string]string{}
	}
	w.retired[name] = replacement
}

// successorEvidence widens a stage's successors with every retired
// stage they replaced. A run started under the old ladder recorded its
// progress past design as code/test turns; those still prove design was
// followed, so the run doesn't fall back to design. They never satisfy
// the replacement itself — build needs its own turn — because this only
// feeds the successor half of stageSatisfied.
func (w *Workflow) successorEvidence(succs []string) []string {
	if len(w.retired) == 0 {
		return succs
	}
	out := append([]string(nil), succs...)
	for old, repl := range w.retired {
		if slices.Contains(succs, repl) {
			out = append(out, old)
		}
	}
	sort.Strings(out[len(succs):])
	return out
}
