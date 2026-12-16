// Package cli, stage.go: the runStageSession orchestration that
// wraps `moe sdlc design`, `moe sdlc build`, and the rest of the
// per-stage entry points around a worktree-on-branch session.
//
// The chain prompts (promptNextStage / promptStageNextStage /
// promptPushNextStage) live in stage_next.go. System-prompt
// assembly (buildSystemPrompt / operationalCore /
// upstreamChangeBanner) lives in stage_prompt.go. Per-turn commits
// (commitSessionStart / commitTurn / stageableFollowups) live in
// stage_commit.go. This file owns the session worktree dance —
// open under lock, hand to executor, commit turn,
// close under lock — that ties the others together.
package cli

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"time"

	moe "github.com/modulecollective/moe"
	"github.com/modulecollective/moe/internal/agent"
	_ "github.com/modulecollective/moe/internal/agent/claude"
	_ "github.com/modulecollective/moe/internal/agent/codex"
	"github.com/modulecollective/moe/internal/banner"
	"github.com/modulecollective/moe/internal/git"
	"github.com/modulecollective/moe/internal/input"
	"github.com/modulecollective/moe/internal/overrides"
	"github.com/modulecollective/moe/internal/project"
	"github.com/modulecollective/moe/internal/repolock"
	"github.com/modulecollective/moe/internal/run"
	"github.com/modulecollective/moe/internal/runsock"
	"github.com/modulecollective/moe/internal/session"
	"github.com/modulecollective/moe/internal/stylesheet"
	"github.com/modulecollective/moe/internal/sync"
	"github.com/modulecollective/moe/internal/transcript"
)

// oneShotPromptDelimiter separates the assembled stage system prompt
// from the appended one-shot addendum, matching the section delimiter
// buildSystemPrompt uses internally.
const oneShotPromptDelimiter = "\n---\n\n"

// headlessTurnTimeout hard-caps a headless stage turn's wall-clock.
// Headless turns have no operator on stdin to Ctrl-C a wedge, so without
// a cap an agent that backgrounds a long-lived subprocess (the dominant
// failure mode) hangs the turn indefinitely.
//
// The number errs long because the two failure modes it trades between
// are not symmetric. Killing a legitimate turn burns every token that
// turn spent, and the re-drive spends them again from scratch — one-shot
// carries no session resume. A wedge is idle by construction — no model
// calls, no tokens — so it costs only wall-clock and one held serve slot.
// The cap was 3h until 2026-12-15, when it cut a legitimate build turn
// (lightpool/stalled-io-fixture) that was streaming events throughout a
// long experiment campaign. The wall-clock cap itself was what was wrong
// there, so it is now 12h; a wedge holds its slot longer, which the
// asymmetry above accepts, and the operator can still stop a run by hand.
// If 12h wedges prove costly, cap idle time since the last stream event
// instead: that targets the wedge directly and has a natural size, where
// raising the wall-clock cap has no end.
const headlessTurnTimeout = 12 * time.Hour

// stageSessionOpts carries the per-stage knobs runStageSession needs
// beyond the run identifiers. Most stages just set NeedsSandbox and
// InitialPrompt.
type stageSessionOpts struct {
	// ValidateEntry rechecks workflow entry under the admission lock after pull.
	ValidateEntry func(*run.Metadata) error
	// NeedsSandbox switches the per-run sandbox clone on. Build and review
	// require it; document-only stages leave it false. Design stage
	// also opts in (read-only) so the agent can verify facts about the
	// code while drafting — see EnforceSandboxBoundary for the guard.
	NeedsSandbox bool
	// EnforceSandboxBoundary, when true, snapshots the sandbox HEAD at
	// stage open and refuses (with a non-zero exit) once the executor
	// returns if the sandbox HEAD has moved or any tracked file shows
	// a modification, addition, or deletion. The bureaucracy-side
	// canvas commit still lands — only the cascade to the next stage
	// is suppressed. Used by design to keep code changes from leaking
	// in as a spike-as-handoff artifact. Requires NeedsSandbox: true;
	// no-op otherwise. BoundaryAllowsCommits relaxes the HEAD leg for
	// stages that may legitimately commit (review's in-place fixes).
	EnforceSandboxBoundary bool
	// BoundaryAllowsCommits, paired with EnforceSandboxBoundary, drops
	// the entry-HEAD snapshot so the boundary check tolerates commits
	// the stage lands on the run branch while still refusing an
	// uncommitted (dirty tracked) tree. Review sets it: a trivial
	// finding may be fixed in place and committed, but a half-fix left
	// uncommitted still refuses the cascade — attributed to review, the
	// stage that made the mess. Only the HEAD-advanced leg relaxes; the
	// dirty-tracked leg keeps running (checkSandboxBoundary reads an
	// empty entryHEAD as "skip the HEAD comparison"). No-op without
	// EnforceSandboxBoundary.
	BoundaryAllowsCommits bool
	// PR synthesis inspects the published checkout without attaching or
	// freshening its branch. Child turns inherit the same publication pin.
	pushSynthesis *pushSynthesisPin
	// Optional subprocess status, separate from MoE's stage outcomes.
	agentExitCode *int
	// InitialPrompt is auto-sent as the session's first user message
	// — typically a "greet the operator and ask what they want"
	// kickoff. Empty drops the auto-send and lands the operator in a
	// blank prompt. In Headless mode it's the entire user turn for
	// `claude -p` — typically the run title.
	InitialPrompt string
	// InitialPromptBuilder, when non-nil, supersedes InitialPrompt:
	// runStageSession invokes it once the session worktree is open,
	// handing it the worktree root. Callers that bake absolute
	// bureaucracy paths into the kickoff must use this instead of
	// InitialPrompt so those paths resolve inside the worktree — a
	// kickoff assembled against the canonical root *before* the worktree
	// existed is what once walked a session into the operator's live
	// checkout.
	InitialPromptBuilder func(workRoot string) (string, error)
	// OnAgentStart, when non-nil, fires immediately before the executor
	// is dispatched. See stageTurnSpec.OnAgentStart.
	OnAgentStart func()
	// AfterAdmission runs once quota has admitted the reserved session,
	// before any stage writes. CI repair spends its claim at this boundary.
	AfterAdmission func(*session.Session) error
	// turnLanded reports that this invocation committed its turn to main.
	// It can be true alongside a nonzero exit from the turn or settlement.
	turnLanded *bool
	// Headless drives the stage as a one-turn `claude -p` call instead
	// of an interactive REPL. Output streams to the operator's
	// terminal (no stdin), the workflow's oneshot.md fragment is
	// appended to the system prompt, and transcript mirroring is
	// skipped (the canvas + per-turn commit are the durable
	// artifacts). Set by the chain prompt's cascade driver
	// (`!` / `!<stage>` / `!!` / `!!!`).
	//
	// Headless implies SkipNextStage: a headless turn has no stdin to
	// answer the post-turn chain prompt, so the post-turn guard
	// (runStageSession's tail) treats Headless as a skip on its own. A
	// caller may still set SkipNextStage explicitly — the two are kept
	// as independent fields because the non-cascade serve path skips the
	// prompt while running interactive (headless=false, skip=true) — but
	// it never needs to pair them by hand to keep a headless turn from
	// prompting.
	Headless bool
	// SkipNextStage suppresses the post-turn "next: …" prompt /
	// chained-stage call. Push synthesis sets it (the push action owns
	// its own routing), and so does capture (a single-stage workflow
	// with nothing to offer next). Headless turns
	// skip the prompt regardless of this field (see Headless above); the
	// field stays meaningful for the interactive-but-suppressed serve
	// path.
	SkipNextStage bool
	// NextStageOverride, when non-empty, replaces the stage the
	// post-turn prompt offers — without touching the back-targets,
	// which still key off the document that just finished. The
	// push-gate recovery session sets it to "push": the recovery is a
	// build turn, but the operator should be offered the push retry, not
	// build's ordinary successor (review). Empty leaves the successor
	// lookup unchanged — the case for every stage but recovery. Ignored
	// when SkipNextStage is set (no prompt fires at all).
	NextStageOverride string
	// Model, if non-empty, is the `--model` value for this turn's agent
	// invocation — both the interactive and headless paths. Empty defers
	// to the vendor CLI's configured default. runStageSession fills it
	// from the stylesheet's model-<agent> for the resolved backend when a
	// caller leaves it empty. A bounded curation caller (push synthesis)
	// that sets it explicitly keeps it.
	Model string
	// CanvasSkeleton, when non-empty, is written to the canvas file the
	// first time the document is opened (the EnsureDocument-mutated
	// branch). Lets stages with a fixed structural canvas — design's,
	// review's and push's required headings — seed the agent's first read
	// with the shape it has to fill, instead of relying on the prompt
	// fragment alone. Skipped on resume turns.
	CanvasSkeleton string
	// ExtraStagePaths, when non-nil, runs after the agent session
	// ends and before commitTurn. It receives the session worktree
	// root and the run metadata; it may write files inside the
	// worktree (e.g. publish a synthesized artifact) and returns
	// extra path specs (relative to workRoot) to stage in the same
	// per-turn commit. Used by sdlc to stage its allowed project trees
	// and its root stylesheet proposal alongside the canvas.
	ExtraStagePaths func(workRoot string, md *run.Metadata) ([]string, error)
	// projectDocFixTurn marks a turn the project-doc hygiene gate itself
	// dispatched to clear its findings. It suppresses the gate for that
	// turn — enforceProjectDocHygiene re-scans when the fix turn returns,
	// so the recovery stays bounded at one attempt instead of recursing.
	// Set only by enforceProjectDocHygiene; never by a stage caller.
	projectDocFixTurn bool
	// Agent names the backend (claude / codex) that should drive this
	// turn. Empty falls through resolveAgentName's precedence ladder:
	// the model stylesheet, then "claude". Stage
	// callers populate this from the run.json field when present, or
	// from a --agent flag override.
	Agent string
}

// stageAgentName resolves the agent backend for a stage turn. It is
// the contract layer between the per-stage call sites in
// runStageSession and the precedence ladder in resolveAgentName.
// sheetAgent is the model stylesheet's `agent:` value for this
// (workflow, stage), or "" when no rule sets one.
func stageAgentName(opts stageSessionOpts, md *run.Metadata, sheetAgent string) string {
	runDefault := ""
	if md != nil {
		runDefault = md.Agent
	}
	return resolveAgentName(opts.Agent, runDefault, sheetAgent)
}

// stylesheetVocab builds the vocabulary the stylesheet is validated
// against from the live registries this package owns: every registered
// workflow mapped to its stage names, plus the registered agent
// backends. Reading straight from the registries means new workflows,
// stages, or agents extend the accepted vocabulary automatically.
func stylesheetVocab() stylesheet.Vocab {
	wf := make(map[string][]string, len(workflows))
	retired := map[string]map[string]string{}
	for name, w := range workflows {
		wf[name] = w.Stages()
		if len(w.retired) > 0 {
			retired[name] = maps.Clone(w.retired)
		}
	}
	return stylesheet.Vocab{Workflows: wf, Agents: agent.Names(), Retired: retired, Turns: []string{"conversation.turn"}}
}

// resolveAgentName picks the backend for this turn. Precedence:
// $MOE_FORCE_AGENT (global override) → explicit per-call override
// (--agent flag on this verb) → run-level persisted default
// (run.json.Agent) → fallback supplied by selectStageAgent → "claude". Keep
// this helper as the single source for the operator-facing ladder;
// stage call sites should go through stageAgentName.
//
// selectStageAgent supplies the global default or stylesheet agent as
// fallback, below all explicit bindings.
//
// $MOE_FORCE_AGENT wins over everything, including an explicit --agent
// flag, so an operator can flip every stage of every run in the process
// onto one backend during an outage. It is read live (never persisted to
// run.json); unsetting it reverts each run to its own configured agent. A
// bad value flows through and fails legibly at dispatch via agent.Get,
// same as any other unknown backend name.
func resolveAgentName(explicit, runDefault, stylesheet string) string {
	if v := os.Getenv("MOE_FORCE_AGENT"); v != "" {
		return v
	}
	if explicit != "" {
		return explicit
	}
	if runDefault != "" {
		return runDefault
	}
	if stylesheet != "" {
		return stylesheet
	}
	return "claude"
}

// runStageSession is the core loop shared by `moe sdlc design` and `moe sdlc build`:
// resolve the run/document, hand the operator an interactive agent
// session keyed to that document's session-id, and commit whatever changed
// when the agent exits.
//
// The session runs inside a throwaway git worktree on a branch named
// session/<project>/<run>/<doc>. All per-turn commits (session-start,
// work turn) land on that branch; when Claude exits, the branch is
// rebased onto main, fast-forwarded in, pushed (best-effort) and
// cleaned up. The repo-wide lock is held only during open (short) and
// close (seconds), not across the Claude session itself.
//
// needsSandbox controls the per-run sandbox clone: document-only
// stages leave it false, build and review require a writable one (with a
// clear error if the project isn't registered as a submodule), and
// design opts in read-only (see stageSessionOpts.NeedsSandbox). The
// sandbox lives under the canonical bureaucracy root (not the session
// worktree) so it persists across turns.
//
// opts.InitialPrompt, if non-empty, is auto-sent as the first user
// message of the turn — it's how stages spare the operator from
// typing "go" every time they resume a session.
//
// Declared as a var so the chain-back closures (hooks.go,
// push.go) can be exercised end-to-end in tests without spinning a
// real session worktree. Production callers see no difference.
var runStageSession = func(projectID, runID, docID string, opts stageSessionOpts, stdout, stderr io.Writer) (exit int) {
	root, err := findRoot(stderr)
	if err != nil {
		return 1
	}

	// Own the run for this whole invocation: admission, the turn, session
	// settlement, the post-turn prompt and whatever the operator picks
	// there. Session teardown ends the session reservation but not this —
	// without it a docket ride could take the run while its prompt is
	// still waiting. Taken before admission so the repolock is never held
	// while this is contended; a same-run nested entry borrows it.
	freshOwner := heldRun(root, projectID, runID) == nil
	releaseRun, ok := ownRunForVerb(root, projectID, runID, stderr)
	if !ok {
		return 1
	}
	defer releaseRun()
	if err := repolock.With(root, repolock.Options{Purpose: "stage-ship-preflight", Run: projectID + "/" + runID}, func() error {
		md, err := run.Load(root, projectID, runID)
		if err != nil {
			return err
		}
		return requireRecordedShip(root, md)
	}); err != nil {
		moePrintf(stderr, "%v\n", err)
		return 1
	}

	// Materialize the project's submodule before anything else. Every
	// stage either reads source directly, drives
	// a sandbox clone (build/review), or kicks off an agent whose first
	// action is usually a project-side read. Cold projects hit one
	// `git submodule update --init --recursive`; warm projects pay one
	// os.ReadDir. Failures surface as *project.SubmoduleInitError with
	// the verbatim retry command — same shape sandbox used to emit.
	if err := project.EnsureMaterialized(root, projectID); err != nil {
		moePrintf(stderr, "%v\n", err)
		return 1
	}

	// Run-scoped state, shared by every phase through stageSession. md is
	// pre-loaded from the canonical root only to feed the pre-session,
	// pre-pull surface:
	// the entry banner (md.Workflow), stylesheet resolution, and the
	// agent ladder, all of which run before openStageSession takes the
	// repolock and pulls. This entry copy is deliberately not trusted
	// past that point — BuildSpec reloads run.json from the session
	// worktree (post-pull) into this same pointer, so every downstream
	// phase carries the fresh state. Loading from `root` here rather
	// than the worktree is safe for the banner's purposes — run.json
	// doesn't drift on `git worktree add`, and md.Workflow is immutable
	// per run.
	md, err := run.Load(root, projectID, runID)
	if err != nil {
		moePrintf(stderr, "%v\n", err)
		return 1
	}
	// A stage entered on its own is the whole walk: when it stops with a
	// failure, a finish the operator asked for meanwhile has that as its
	// outcome, and no outer cascade is left to record it. A borrowed
	// entry leaves that to the walk it runs inside.
	if freshOwner {
		defer func() {
			finishWalkStopped(root, md, cascadeResult{ran: []cascadeStepResult{{stage: docID}}}, exit, stderr)
		}()
	}

	s := &stageSession{
		root: root, projectID: projectID, runID: runID, docID: docID,
		stdout: stdout, stderr: stderr, opts: opts, md: md,
	}
	if code := s.enter(freshOwner); code != 0 {
		return code
	}
	code := s.settle(runStageTurn(root, s.turnInputs(), stdout, stderr))
	if code == 0 && !opts.projectDocFixTurn {
		code = reenterForInput(root, md, docID, opts, freshOwner, stdout, stderr)
	}
	if code != 0 {
		if !opts.projectDocFixTurn {
			banner.SetTitle(stdout, banner.StageTitle(md.Project, md.ID, md.Workflow, docID))
		}
		return code
	}
	if !opts.projectDocFixTurn {
		banner.StageExit(stdout, docID, md.Project, md.ID)
	}
	// The prompt may run another stage, which owns its own title.
	if skipPostTurnPrompt(s.opts) {
		return 0
	}
	return promptNextStageOverride(root, md, docID, s.opts.NextStageOverride, false, stdout, stderr)
}

// liveDelivery is an interactive turn's live input delivery: the waiter
// as a hook for a backend that arms one, and in-process for one that
// hands over by protocol. Headless turns take no input while they run.
func (s *stageSession) liveDelivery(workRoot string) *agent.Delivery {
	if s.opts.Headless || s.opts.projectDocFixTurn {
		return nil
	}
	s.waiter = &inputWaiter{root: s.root, workRoot: workRoot, md: s.md, docID: s.docID}
	return &agent.Delivery{
		HookCommand: waitHookCommand(s.root, workRoot, s.md, s.docID),
		Waiter:      s.waiter,
	}
}

// primeDelivery records the entries this turn's prompt carries, which
// the session receives at launch, so no waiter hands them over again: in
// the hook waiter's state and the in-process waiter's skip list. Neither
// waiter stamps them; settle does, on a zero exit only.
func (s *stageSession) primeDelivery() error {
	if s.waiter != nil {
		s.waiter.skip = append([]int(nil), s.deliveredInputIDs...)
	}
	return primeInputWait(inputWaitDir(s.root, s.projectID, s.runID, s.docID), s.deliveredInputIDs)
}

// reenterForInput is the stage-end check: a stage does not end past
// operator input no turn has received. While the run has any, held or
// sent, the stage is entered again — holds released first, since this
// is the last moment a comment can be acted on where it was made — and
// that turn's prompt carries it. It sits before every route out of a
// stage (the chain prompt, a cascade's next step, a ride), so it holds
// for interactive and headless turns on every backend.
//
// Re-entry is driven only by new input: a turn that delivers it stamps
// it, so the check then passes unless more arrived meanwhile. A re-entry
// that leaves the same entries undelivered stops with an error rather
// than spinning. The re-entered turn is an ordinary admitted entry: its
// gate resets and the agent stamps it again.
func reenterForInput(root string, md *run.Metadata, docID string, opts stageSessionOpts, freshOwner bool, stdout, stderr io.Writer) int {
	var last string
	for {
		f, err := input.Load(root, md.Project, md.ID)
		if err != nil {
			moePrintf(stderr, "input: %v\n", err)
			return 1
		}
		waiting := f.Undelivered()
		if len(waiting) == 0 {
			return 0
		}
		ids := make([]int, len(waiting))
		for i, e := range waiting {
			ids[i] = e.ID
		}
		key := joinInts(ids)
		if key == last {
			moePrintf(stderr, "%s: operator input %s/%s#%s is still undelivered after a re-entry; stopping\n", docID, md.Project, md.ID, key)
			return 1
		}
		last = key
		if _, err := input.ReleaseHeld(root, md.Project, md.ID, walkConsent()); err != nil {
			moePrintf(stderr, "input: release held comments: %v\n", err)
			return 1
		}
		moePrintf(stdout, "%s: operator input %s/%s#%s has not reached a turn — entering %s again\n", docID, md.Project, md.ID, key, docID)
		again := opts
		again.InitialPrompt = fmt.Sprintf("This %s turn was entered again because operator input arrived that no turn has received. It is in the Operator input section.", docID)
		s := &stageSession{
			root: root, projectID: md.Project, runID: md.ID, docID: docID,
			stdout: stdout, stderr: stderr, opts: again, md: md,
		}
		if code := s.enter(freshOwner); code != 0 {
			return code
		}
		if code := s.settle(runStageTurn(root, s.turnInputs(), stdout, stderr)); code != 0 {
			return code
		}
	}
}

// stageSession is one runStageSession invocation's state, shared across
// its phases: enter (before the session worktree opens), admit and
// buildSpec (inside runStageTurn, in that order), and settle (after it
// returns). Each field says which phase writes it. Phases read fields
// late on purpose — buildSpec sees the agent, model, dev-env and clone
// path as admission left them — so nothing here is copied into a phase
// argument ahead of time.
type stageSession struct {
	root, projectID, runID, docID string
	stdout, stderr                io.Writer

	// opts is the caller's options. enter and admit rewrite opts.Model
	// in place with the resolved model; settle hands opts to the
	// project-doc hygiene gate, whose fix turn copies it.
	opts stageSessionOpts
	// explicitModel is the caller's own opts.Model, written by enter, so
	// re-resolution keeps the explicit model separate from a stylesheet
	// pick.
	explicitModel string
	// md is shared with runStageSession's deferred finishWalkStopped.
	// resolveSelection and buildSpec reload it by overwriting through the
	// pointer (*md = *fresh); it is never reassigned.
	md *run.Metadata
	// agentName is resolved by enter and re-resolved by admit.
	agentName string

	// Written by enter, read by admit.
	entry       *stageEntry
	interactive bool

	// Directory-form stages declare their canvas files on the workflow;
	// nil for every file-form stage. Design also resets its single gate.
	// canvasBaseline is the content after seeding and the entry gate reset,
	// taken immediately before
	// dispatch — the turn-output check compares against it so harness
	// preparation never passes for agent work.
	//
	// canvasFiles and resetCanvases are written by enter, canvasBaseline
	// by buildSpec.
	canvasFiles    []canvasFile
	resetCanvases  bool
	canvasBaseline map[string]string

	// Written by prepareWorkspace.
	clonePath string
	devEnv    map[string]string

	// Sandbox-boundary snapshot, populated by prepareWorkspace when
	// opts.EnforceSandboxBoundary is set. checkSandboxBoundary
	// reads these after the executor returns to refuse the cascade
	// if the agent left a half-implementation behind. Empty when
	// the stage opts out (most stages).
	sandboxBoundaryClone, sandboxBoundaryEntryHEAD string

	// The operator-input entries this turn's prompt actually rendered,
	// captured by buildPrompt and stamped delivered by settle once the turn
	// succeeds. Nil for nearly every turn.
	deliveredInputIDs []int
	// The eligible question seen by this review, if any.
	spentReviewQuestionID int
	// The live delivery waiter for an interactive turn, set by buildSpec.
	waiter *inputWaiter

	// Set by commitStager to the watched trees this turn's commit
	// touched, plus strays when the run's strays/ holds a file
	// (projectDocScanners). The hygiene gate in settle reads it so turns
	// that wrote none of them pay nothing.
	projectDocsTouched []string
	// Set beside it to the run directories without a run.json that
	// commit changed: the filings scan's scope (unopenedRunDirs).
	filingScope   []runDirKey
	turnCommitted bool

	// Set by admit when the quota gate deferred the turn; settle records it.
	deferred *quotaDeferral
}

// enter admits the entry, resolves the stylesheet's agent and model for
// it, and prints the entry banner — everything that runs before
// openStageSession takes the repolock and pulls.
func (s *stageSession) enter(freshOwner bool) int {
	// Operator controls: a hold refuses every entry but an explicit
	// interactive one, which resumes the run once quota admits it.
	s.interactive = !s.opts.Headless && !serveAgentSuppress() && !rideWalkActive && stdinIsTerminal()
	entry, entryCode := admitStageEntry(s.root, s.md, "stage "+s.docID, freshOwner, s.interactive, s.stderr)
	if entryCode != 0 {
		return entryCode
	}
	s.entry = entry
	publishRun(s.root, s.projectID, s.runID, func(st *runsock.Status) {
		st.Phase, st.Stage, st.Waiting, st.Interactive = runsock.PhaseAdmission, s.docID, "", s.interactive
		if s.interactive && !rideWalkActive {
			st.Continuation = "prompt"
		}
	})
	// Read canonical policy before opening the session. Admission re-reads
	// both sheets from the reserved worktree after the pull or recovery.
	sheet, err := loadStageStylesheet(s.root, s.projectID)
	if err != nil {
		moePrintf(s.stderr, "%v\n", err)
		return 1
	}
	s.explicitModel = s.opts.Model
	s.agentName, s.opts.Model, err = selectStageAgent(s.root, sheet, s.opts, s.md, s.docID, s.explicitModel)
	if err != nil {
		moePrintf(s.stderr, "%v\n", err)
		return 1
	}
	// A project-doc fix turn runs *inside* an outer stage's banner pair, so
	// framing it as a stage of its own reads as two stages having run.
	// The gate already announces it on one line; that line is the whole
	// header the inner turn needs. The outer stage also owns the exit title.
	if !s.opts.projectDocFixTurn {
		banner.StageEntry(s.stdout, s.agentName, s.md.Workflow, s.docID, s.md.Project, s.md.ID)
	}

	s.canvasFiles = stageCanvasFiles(s.md.Workflow, s.docID)
	s.resetCanvases = s.canvasFiles != nil || (s.md.Workflow == sdlcWorkflow && s.docID == "design")
	return 0
}

func (s *stageSession) prepareWorkspace(fresh *run.Metadata) error {
	// Source workspace — still keyed off the canonical bureaucracy
	// root so per-run sandbox persistence works across turns.
	// NeedsSandbox opts source-reading stages into a clone, positioned
	// on the moe/<run-id> branch so permitted agent commits and any
	// later `moe sdlc push` land on a branch we own. attachRunWorkspace
	// routes per-run sandbox vs named workspace based on
	// md.Workspace; the callers here don't need to know which.
	s.clonePath = ""
	s.devEnv = nil
	if s.opts.NeedsSandbox {
		if _, err := os.Stat(filepath.Join(s.root, project.SubmoduleDir(s.md.Project))); err != nil {
			return fmt.Errorf("project %q has no submodule on disk; cannot run %q without code to edit", s.md.Project, s.docID)
		}
		md := s.md
		var clonePath string
		var err error
		if pin := s.opts.pushSynthesis; pin != nil {
			md = fresh
			clonePath, err = pin.prepareWorkspace(s.root, md)
		} else {
			clonePath, err = attachRunWorkspace(heldRun(s.root, md.Project, md.ID), md, branchPrefix+md.ID)
		}
		if err != nil {
			return err
		}
		s.clonePath = clonePath
		// Dev-env setup is checked on every source-stage open
		// against this working tree. First touch runs the
		// project's dev-env.d/* setup scripts and caches the
		// parsed KEY=VALUE output to <tree>/.moe/dev-env.env;
		// later turns re-source the cache while its allowlisted
		// directories remain valid, or tear it down and rebuild it
		// when one has vanished. Projects with no dev-env.d/
		// directory get an empty env (the single-driver default) —
		// no warning, no refusal.
		env, err := setupRunEnvironment(heldRun(s.root, md.Project, md.ID), s.clonePath, md, s.stdout, s.stderr)
		if err != nil {
			return fmt.Errorf("dev-env: %w", err)
		}
		s.devEnv = env
		if s.opts.EnforceSandboxBoundary && s.opts.pushSynthesis == nil {
			s.sandboxBoundaryClone = s.clonePath
			// Snapshot post-dev-env so the boundary check
			// tolerates dev-env hooks that may legitimately touch
			// the worktree (e.g. cache writes outside tracked
			// files). Hooks are contracted to leave tracked files
			// alone — see checkSandboxBoundary's hooks-side contract.
			//
			// BoundaryAllowsCommits skips the snapshot: a stage
			// that may commit (review) leaves entryHEAD empty, and
			// checkSandboxBoundary reads that as "don't compare
			// HEAD" — only the dirty-tracked leg runs.
			if !s.opts.BoundaryAllowsCommits {
				head, err := git.HEAD(s.clonePath)
				if err != nil {
					return fmt.Errorf("sandbox boundary: snapshot HEAD: %w", err)
				}
				s.sandboxBoundaryEntryHEAD = head
			}
		}
	}

	return nil
}

func loadStageStylesheet(root, projectID string) (*stylesheet.Sheet, error) {
	return stylesheet.Load(root, project.Dir(projectID), stylesheetVocab())
}

// Re-resolve against the reserved worktree: it carries post-pull main,
// or the recovered session state. Keep the explicit model separate.
func (s *stageSession) resolveSelection(workRoot string, fresh *run.Metadata) (string, string, error) {
	currentSheet, err := loadStageStylesheet(workRoot, s.projectID)
	if err != nil {
		return "", "", err
	}
	name, model, err := selectStageAgent(s.root, currentSheet, s.opts, fresh, s.docID, s.explicitModel)
	if err != nil {
		return "", "", err
	}
	*s.md = *fresh
	return name, model, nil
}

// selectStageAgent is shared by admission, occupied waits and retry
// comparisons. The global default always comes from the canonical root, even
// when model policy is read from an existing reserved session.
func selectStageAgent(root string, sheet *stylesheet.Sheet, opts stageSessionOpts, md *run.Metadata, stage, explicitModel string) (string, string, error) {
	state, err := overrides.Read(root)
	if err != nil {
		return "", "", err
	}
	defaultAgent := cmp.Or(state.Agent, sheet.Agent(md.Workflow, stage))
	name := stageAgentName(opts, md, defaultAgent)
	if _, err := agent.Get(name); err != nil {
		return "", "", err
	}
	return name, cmp.Or(explicitModel, sheet.ModelForAgent(md.Workflow, stage, name)), nil
}

func (s *stageSession) selectionFrom(workRoot string) (string, string, error) {
	fresh, err := run.Load(workRoot, s.projectID, s.runID)
	if err != nil {
		return "", "", err
	}
	sheet, err := loadStageStylesheet(workRoot, s.projectID)
	if err != nil {
		return "", "", err
	}
	return selectStageAgent(s.root, sheet, s.opts, fresh, s.docID, s.explicitModel)
}

// turnInputs is what runStageTurn drives: this session's identity, plus
// buildSpec and admit as its callbacks.
func (s *stageSession) turnInputs() stageTurnInputs {
	return stageTurnInputs{
		ValidateEntry: s.opts.ValidateEntry,
		Project:       s.projectID,
		RunSlug:       s.runID,
		DocID:         s.docID,
		Agent:         s.agentName,
		agentExitCode: s.opts.agentExitCode,
		LockPurpose:   "stage",
		Headless:      s.opts.Headless,
		BuildSpec:     s.buildSpec,
		Admit:         s.admit,
		onLanded: func() {
			if s.turnCommitted && s.opts.turnLanded != nil {
				*s.opts.turnLanded = true
			}
		},
	}
}

// buildSpec is the turn's BuildSpec.
//
// md is pre-loaded at runStageSession entry from the canonical
// root, *before* openStageSession pulled origin/main under the
// repolock. Reload it here from the session worktree — which
// session.Open created from post-pull main — so this turn's
// write-backs ride the pulled run state, not the stale entry
// copy. Overwrite in place (*md = *fresh): every downstream
// phase holds this pointer, so the reload routes all of
// them through fresh state with no signature changes. workRoot,
// not root: on a resumed crashed-turn branch the worktree's
// run.json can be ahead of main, and it's what this turn commits
// against. If the pull deleted the run on the other machine the
// load fails and the turn refuses, rather than resurrecting it.
func (s *stageSession) buildSpec(workRoot string) (stageTurnSpec, error) {
	md := s.md
	fresh, err := run.Load(workRoot, md.Project, md.ID)
	if err != nil {
		return stageTurnSpec{}, err
	}
	if pin := s.opts.pushSynthesis; pin != nil {
		if _, err := pin.check(s.root, fresh); err != nil {
			return stageTurnSpec{}, err
		}
	}
	*md = *fresh
	doc, mutated, err := run.EnsureDocument(workRoot, md, s.docID)
	if err != nil {
		return stageTurnSpec{}, err
	}
	// The eraser half of the reap's tombstone: a session opening
	// on this run is the answer to "the last machine turn was unfinished",
	// so the note is spent. Its own reason to commit — a resume
	// that mints no fresh session id still owes the erasure —
	// which is why it sets mutated rather than riding one.
	if md.Reaped != nil {
		md.Reaped = nil
		mutated = true
	}
	// Resolve sessionCwd early so the skill materialisers can
	// write under it: claude's cwd-walkup skill discovery starts
	// at sessionCwd post-fix, so a workRoot-only materialisation
	// wouldn't be found. See sessionDocCwd's doc for the
	// stable-cwd rationale.
	sessionCwd := sessionDocCwd(s.root, md.Project, md.ID, s.docID)
	if err := os.MkdirAll(sessionCwd, 0o755); err != nil {
		return stageTurnSpec{}, fmt.Errorf("session: mkdir %s: %w", sessionCwd, err)
	}

	if err := s.materializeSkills(workRoot, sessionCwd); err != nil {
		return stageTurnSpec{}, err
	}

	a, err := agent.Get(s.agentName)
	if err != nil {
		return stageTurnSpec{}, err
	}
	mirrorPath := filepath.Join(workRoot, run.ThreadPathFor(s.agentName, md.Project, md.ID, s.docID))
	sessionID, newSession, sessionChanged, err := selectBackendSession(a, doc, s.agentName, sessionCwd, mirrorPath, workRoot, s.stderr)
	if err != nil {
		return stageTurnSpec{}, err
	}
	if err := s.openCanvas(workRoot, sessionID, mutated || sessionChanged); err != nil {
		return stageTurnSpec{}, err
	}

	// Headless mode has no operator on stdin to type the seed
	// prompt, so default it to the run slug — the same shape
	// the cascade driver depends on.
	// Callers that pass an explicit InitialPrompt keep theirs.
	initialPrompt := s.opts.InitialPrompt
	if s.opts.Headless && initialPrompt == "" {
		initialPrompt = md.ID
		// A first stage resumed because the prerequisite its gate names
		// settled is told so, read from the canonical root's journal.
		if line := prerequisiteResumeKickoff(s.root, md, s.docID); line != "" {
			initialPrompt += "\n\n" + line
		}
	}

	return stageTurnSpec{
		Metadata:             md,
		DocID:                s.docID,
		ClonePath:            s.clonePath,
		SessionCwd:           sessionCwd,
		SessionUUID:          sessionID,
		NewSession:           newSession,
		InitialPrompt:        initialPrompt,
		InitialPromptBuilder: s.opts.InitialPromptBuilder,
		OnAgentStart:         s.opts.OnAgentStart,
		Headless:             s.opts.Headless,
		Model:                s.opts.Model,
		Title:                banner.StageTitle(md.Project, md.ID, md.Workflow, s.docID),
		Agent:                s.agentName,
		ExtraEnv:             mapToEnv(s.devEnv),
		AddDirs:              devEnvWritableDirs(s.devEnv),
		Delivery:             s.liveDelivery(workRoot),
		PrimeDelivery:        s.primeDelivery,
		BuildPrompt:          s.buildPrompt,
		CommitStager:         s.commitStager,
	}, nil
}

// materializeSkills writes the turn's skills under sessionCwd and
// workRoot.
func (s *stageSession) materializeSkills(workRoot, sessionCwd string) error {
	md := s.md
	// Materialise the moe-bureaucracy skill into the sessionCwd
	// .claude/skills/ (claude runs cwd=sessionCwd and finds it
	// there) and workRoot/.codex/skills/ (codex anchors there).
	// See skill_materialize.go. Refresh on every BuildSpec is
	// cheap; the paths are session-stable but rewriting is
	// faster than reasoning about staleness across resumes.
	if err := materializeMoeBureaucracySkill(workRoot, sessionCwd, md); err != nil {
		return err
	}

	// Materialise the moe-context skill once clonePath is final
	// — sibling to the bureaucracy materialiser above, but this
	// one needs the clone path threaded so the rendered body can
	// name both roots concretely (or render the document-only
	// branch when there's no clone). Same lifecycle: worktree-
	// only, refreshed every BuildSpec, never staged.
	if err := materializeMoeContextSkill(workRoot, sessionCwd, md, s.clonePath); err != nil {
		return err
	}

	if err := materializeMoeRexSkill(workRoot, sessionCwd); err != nil {
		return err
	}

	// SDLC can update the twin in its stage commit.
	if md.Workflow == sdlcWorkflow {
		if err := materializeMoeTwinSkill(workRoot, sessionCwd); err != nil {
			return err
		}
	}
	return nil
}

// openCanvas prepares the stage's canvas for the turn: seeds what is
// missing, commits the session start when run state changed (mutated),
// resets entry gates, and takes the baseline the turn-output check
// compares against.
func (s *stageSession) openCanvas(workRoot, sessionID string, mutated bool) error {
	md, docID := s.md, s.docID
	// Seed only missing canvases; promoted and reopened prose stays.
	if s.opts.CanvasSkeleton != "" && (mutated || s.resetCanvases) {
		canvasRel := run.ContentPath(md.Project, md.ID, docID)
		canvasAbs := filepath.Join(workRoot, canvasRel)
		if _, statErr := os.Stat(canvasAbs); errors.Is(statErr, fs.ErrNotExist) {
			if err := os.WriteFile(canvasAbs, []byte(s.opts.CanvasSkeleton), 0o644); err != nil {
				return fmt.Errorf("session: seed canvas skeleton: %w", err)
			}
		} else if statErr != nil {
			return fmt.Errorf("session: stat canvas: %w", statErr)
		}
	}
	if mutated {
		if err := run.Save(workRoot, md); err != nil {
			return err
		}
		// Commit on the session branch — no repo lock needed
		// because the branch has a single writer (this session).
		if err := commitSessionStart(workRoot, md, docID, sessionID); err != nil {
			return err
		}
		canvasShown := run.ContentPath(md.Project, md.ID, docID)
		if s.canvasFiles != nil {
			canvasShown = run.ContentDir(md.Project, md.ID, docID)
		}
		moePrintf(s.stderr, "opened %s canvas (session %s)\n  %s\n", docID, sessionID, filepath.Join(workRoot, canvasShown))
	}

	// Directory-form stages: seed any missing declared file
	// (from the run's legacy canvas when one is named, else its
	// skeleton). Design and directory-form gates reset to blocked
	// on every admitted entry, not just the first: a
	// resumed stage restamps against the current revision. The
	// baseline is taken after both so neither counts as output.
	if s.canvasFiles != nil {
		if err := seedCanvasFiles(workRoot, md, docID, s.canvasFiles); err != nil {
			return err
		}
	}
	if s.resetCanvases {
		if err := resetCanvasGates(workRoot, md, docID); err != nil {
			return fmt.Errorf("session: reset canvas gates: %w", err)
		}
		baseline, err := snapshotCanvases(workRoot, md, docID)
		if err != nil {
			return fmt.Errorf("session: snapshot canvases: %w", err)
		}
		s.canvasBaseline = baseline
	}
	return nil
}

// buildPrompt is the turn's BuildPrompt.
func (s *stageSession) buildPrompt(workRoot string) (string, error) {
	md := s.md
	// Read-only wording for the strict-boundary stages,
	// but not for review: it enforces the boundary *and*
	// commits its own fixes (BoundaryAllowsCommits), so
	// the writable paragraph is the true one there.
	readOnly := s.opts.EnforceSandboxBoundary && !s.opts.BoundaryAllowsCommits
	p, inputSnapshot, err := buildSystemPrompt(workRoot, md, s.docID, s.clonePath, readOnly, s.agentName)
	if err != nil {
		return "", err
	}
	if md.Workflow == sdlcWorkflow {
		var choreSection string
		switch s.docID {
		case "design", "build":
			choreSection = oneTimeChorePrompt(s.root, md)
		case "review":
			choreSection = reviewChoresSection(s.root, md)
		}
		if choreSection != "" {
			p += "\n\n" + choreSection
		}
	}
	s.deliveredInputIDs = inputSnapshot.deliveredIDs
	if md.Workflow == "sdlc" && s.docID == "review" && !s.opts.projectDocFixTurn &&
		inputSnapshot.openQuestion.OpenSpentReview(md.Project+"/"+md.ID) {
		s.spentReviewQuestionID = inputSnapshot.openQuestion.ID
	}
	if s.opts.Headless {
		if frag := moe.OneShot(md.Workflow); frag != "" {
			p += oneShotPromptDelimiter + frag
		}
	}
	// Persist the assembled prompt alongside the canvas
	// and thread JSONL so the operator can see what the
	// agent actually received. Overwrite each turn;
	// commitTurn stages docDir wholesale and picks the
	// file up automatically. Best-effort write — a
	// failure here surfaces to stderr and lets the turn
	// proceed (the prompt itself is the load-bearing
	// payload; the on-disk copy is a debug surface).
	if err := writePromptSnapshot(workRoot, s.agentName, md, s.docID, p); err != nil {
		moePrintf(s.stderr, "prompt snapshot: %v\n", err)
	}
	return p, nil
}

// commitStager is the turn's CommitStager.
func (s *stageSession) commitStager(workRoot string, runErr error) error {
	md := s.md
	// cwd-inversion shape: the agent writes the canvas,
	// new run canvases and lore at their natural absolute
	// bureaucracy paths under the session worktree. No
	// clone-to-bureaucracy shuttle to run here —
	// commitTurn reads the same paths the agent just
	// wrote.
	var extras []string
	if s.opts.ExtraStagePaths != nil {
		more, err := s.opts.ExtraStagePaths(workRoot, md)
		if err != nil {
			return err
		}
		extras = append(extras, more...)
	}
	// A headless deadline kill is the one turn ending
	// with no other durable trace: stderr scrolls away
	// and the interrupted transcript is overwritten by
	// the next drive of the stage. Stamp the cap on
	// this turn's own commit so sizing it later is a
	// `git log --grep='^MoE-Timed-Out:'`.
	var timedOut time.Duration
	if toErr, ok := errors.AsType[*agent.TimeoutError](runErr); ok {
		timedOut = toErr.Timeout
	}
	if s.resetCanvases {
		if err := checkCanvasOutput(workRoot, md, s.docID, s.canvasBaseline); err != nil {
			return err
		}
	}
	// Every turn that reaches its commit carries the agent's filings:
	// the prompt teaches filing to every stage session, and a failed,
	// timed-out or interrupted turn still commits and closes, taking an
	// untracked canvas with its worktree. The canvas refusal runs first,
	// as commitTurn would, so a refused turn opens no run and keeps its
	// dirt.
	if err := checkTurnCanvas(workRoot, md, s.docID); err != nil {
		return err
	}
	// The stage folder keeps its canvases, MoE's prompt and thread, and
	// the images a canvas shows; everything else in it is deleted here,
	// and the folder's `git add` carries the deletion of anything tracked.
	if err := pruneAndReport(workRoot, run.DocDir(md.Project, md.ID, s.docID), s.stderr); err != nil {
		return err
	}
	more, err := commitFilings(workRoot, md, s.stderr)
	if err != nil {
		return err
	}
	extras = append(extras, more...)
	// What the turn wrote outside everything staged so far moves to the
	// run's strays/, which rides this commit, and the hygiene gate
	// reports it.
	more, err = collectStrays(workRoot, md, turnPaths(workRoot, md, s.docID, extras))
	if err != nil {
		return err
	}
	extras = append(extras, more...)
	err = commitTurn(workRoot, md, s.docID, s.agentName, timedOut, extras...)
	if err != nil && !errors.Is(err, run.ErrNothingToCommit) {
		return err
	}
	s.turnCommitted = err == nil
	// Past a clean commit, any tracked edit left in the worktree is
	// outside what this turn may write, and it would refuse the close's
	// rebase. collectStrays kept its text; drop it here. A refused commit
	// returned above and keeps its dirt as evidence.
	if dropErr := dropStrayEdits(workRoot, s.stderr); dropErr != nil {
		return errors.Join(err, dropErr)
	}
	if err != nil {
		return err
	}
	// HEAD is this turn's commit and the worktree is still
	// open — the one moment the "which project doc trees did
	// this turn write?" question is cheap to answer exactly.
	s.projectDocsTouched, s.filingScope = commitTouchedProjectDocs(workRoot, md.Project, md.ID)
	// A turn that did not end cleanly exits non-zero before the hygiene
	// gate, so its findings (a canvas it could not open, a misshapen lore
	// entry) print here, while its commit is still HEAD.
	if runErr != nil {
		reportProjectDocFindings(workRoot, md, s.projectDocsTouched, s.filingScope, s.docID, s.stderr)
	}
	return nil
}

// admit is the turn's Admit: with the session claimed, re-resolve the
// agent and model against the reserved worktree, prepare the workspace,
// and wait out quota.
func (s *stageSession) admit(sess *session.Session) int {
	root, md, docID, stderr := s.root, s.md, s.docID, s.stderr
	// Capture canonical configuration before resolving the reservation, so a
	// recovered session's pre-existing policy difference is not itself a
	// reconciliation cue.
	observedName, observedModel, err := s.selectionFrom(root)
	if err != nil {
		moePrintf(stderr, "%v\n", err)
		return 1
	}
	fresh, err := run.Load(sess.WorktreePath, s.projectID, s.runID)
	if err == nil {
		s.agentName, s.opts.Model, err = s.resolveSelection(sess.WorktreePath, fresh)
	}
	if err == nil {
		err = s.prepareWorkspace(fresh)
	}
	if err != nil {
		// A setup failure, not a quota refusal: keep exit 1 so a
		// cascade doesn't summarise it as "not started: quota".
		moePrintf(stderr, "%v\n", err)
		return 1
	}
	if s.opts.projectDocFixTurn {
		return 0
	}
	g := newCooldownGate(fmt.Sprintf("moe %s %s %s/%s", md.Workflow, docID, s.projectID, s.runID), stderr)
	if s.opts.Headless || serveAgentSuppress() {
		g.openControls = func() (<-chan cooldownControl, func()) { return nil, func() {} }
	}
	if !s.entry.release {
		g.openHold = func() (<-chan struct{}, func()) { return watchControl(root, md, false) }
	}
	g.onWait = func(status string) error {
		publishPhase(root, md, runsock.PhaseQuotaWait, docID, status)
		return recordConversationLaunchAdmission(root, md, docID, status)
	}
	g.read = func(ctx context.Context, name, model string) (agent.Quota, error) {
		return readStageQuota(ctx, name, model, mapToEnv(s.devEnv))
	}
	g.selection = func() (string, string, error) {
		name, model, err := s.selectionFrom(root)
		if err != nil {
			return "", "", err
		}
		if name != observedName || model != observedModel {
			observedName, observedModel = name, model
			return name, model, nil
		}
		// Canonical policy can stay constant while a global default starts
		// or stops overriding a recovered session's different stylesheet.
		return s.selectionFrom(sess.WorktreePath)
	}
	code := stageCooldown(g, &s.agentName, &s.opts.Model,
		func(fresh *run.Metadata) (string, string, error) {
			oldEnv := s.devEnv
			name, model, err := s.resolveSelection(sess.WorktreePath, fresh)
			if err == nil {
				err = s.prepareWorkspace(fresh)
			}
			g.refreshChanged = !maps.Equal(oldEnv, s.devEnv)
			return name, model, err
		}, func() (*run.Metadata, error) {
			err := repolock.With(root, stageLockOptions(s.turnInputs(), "refresh"), func() error { return session.Reconcile(sess) })
			if err != nil {
				return nil, err
			}
			return run.Load(sess.WorktreePath, s.projectID, s.runID)
		}, stderr)
	// A control that arrived while quota was checked or waited for
	// is honoured before the agent launches; an explicit entry clears
	// the hold it was admitted past only now, so a refused admission
	// leaves the run held.
	if code == 0 || code == exitYielded {
		if c := s.entry.admitted("stage "+docID, stderr); c != 0 {
			return c
		}
		if code == 0 {
			publishRun(root, md.Project, md.ID, func(st *runsock.Status) {
				st.Phase, st.Waiting, st.Stage, st.Agent = runsock.PhaseRunning, "", docID, s.agentName
			})
		}
	}
	if code == exitQuotaDeferred {
		s.deferred = g.deferred
		s.deferred.target.Project, s.deferred.target.Run, s.deferred.target.Stage = s.projectID, s.runID, docID
	}
	if code == 0 && s.opts.AfterAdmission != nil {
		if err := s.opts.AfterAdmission(sess); err != nil {
			moePrintf(stderr, "after quota admission: %v\n", err)
			return 1
		}
	}
	if code == 0 {
		if err := recordConversationLaunchAdmission(root, md, docID, ""); err != nil {
			moePrintf(stderr, "conversation launch admission: %v\n", err)
			return 1
		}
	}
	return code
}

// settle returns this stage's result after runStageTurn and the post-turn
// gates, before the caller offers any continuation.
func (s *stageSession) settle(code int) int {
	root, md, docID, opts, stdout, stderr := s.root, s.md, s.docID, s.opts, s.stdout, s.stderr
	publishPhase(root, md, runsock.PhaseSettling, docID, "")
	if code == exitQuotaDeferred && s.deferred != nil && clockQuota != nil {
		if err := clockQuota.record(*s.deferred, stderr); err != nil {
			moePrintf(stderr, "docket: record quota retry: %v\n", err)
			return 1
		}
	}
	// A live session's waiter state ends with it; a waiter still blocked
	// on it sees it go and exits.
	if !s.opts.Headless {
		_ = os.RemoveAll(inputWaitDir(root, s.projectID, s.runID, docID))
	}
	if code != 0 {
		return code
	}
	// The turn consumed whatever operator input its prompt carried, so
	// stamp those entries delivered — its own journal commit, taken here
	// because runStageTurn has returned: the turn's commit is on main,
	// the session worktree is gone, and the repo lock is free.
	//
	// Only on a zero exit. A failed or interrupted turn marks nothing, so
	// the next attempt redelivers, which is the whole reason this isn't
	// folded into the turn's own commit. The later gates below can still
	// refuse the cascade — that's a gate on the *chain*, not a claim that
	// the agent never read the note.
	//
	// Best-effort: a failure here costs a re-delivery next turn, which is
	// noise, not damage, and is not worth failing a good turn over.
	if err := input.MarkDelivered(root, s.projectID, s.runID, docID, s.deliveredInputIDs, walkConsent()); err != nil {
		moePrintf(stderr, "input: mark delivered: %v\n", err)
	}
	// Boundary check runs AFTER the bureaucracy commit (canvas + run
	// state ride along regardless) but BEFORE the cascade prompt, so a
	// barfing design stage doesn't drag downstream stages forward
	// against a dirty sandbox. The check is best-effort wrt recovery:
	// the operator resets the sandbox clone and re-runs design.
	if pin := opts.pushSynthesis; pin != nil {
		if _, err := pin.check(root, md); err != nil {
			moePrintf(stderr, "%v\n", err)
			return 1
		}
	} else if opts.EnforceSandboxBoundary && s.sandboxBoundaryClone != "" {
		if err := checkSandboxBoundary(s.sandboxBoundaryClone, s.sandboxBoundaryEntryHEAD, docID); err != nil {
			moePrintf(stderr, "%s: %v\n", docID, err)
			return 1
		}
	}
	// Project-doc hygiene gate, same slot and same reasoning as the
	// boundary check above: after the bureaucracy commit (the agent's doc
	// edits ride it regardless), before the cascade prompt, so a turn
	// that broke the index or invented a cross-reference can't drag the
	// chain forward. Skipped on a fix turn — that's the gate's own
	// recovery attempt, and it re-scans on return instead of recursing.
	if len(s.projectDocsTouched) > 0 && !opts.projectDocFixTurn {
		if code := enforceProjectDocHygiene(root, md, s.projectDocsTouched, s.filingScope, docID, opts, stdout, stderr); code != 0 {
			return code
		}
	}
	// The agent's replies to operator comments ride the turn's commit in
	// feedback/replies.md; attach them to their entries now. A reply to an
	// address the run lacks refuses here, loudly, and nothing is dropped:
	// the line stays open for the next turn to fix.
	if !opts.projectDocFixTurn {
		if err := harvestReplies(root, md); err != nil {
			moePrintf(stderr, "replies: %v\n", err)
			return 1
		}
	}
	if !opts.projectDocFixTurn {
		if md.Workflow == sdlcWorkflow && docID == "review" {
			applyReviewChores(root, md, stderr)
		}
		if s.spentReviewQuestionID != 0 {
			withdrawClearedReview(root, md, s.spentReviewQuestionID, stderr)
		}
	}
	return 0
}

// skipPostTurnPrompt decides whether runStageSession's tail fires the
// post-turn chain prompt. Three suppressors: the caller asked
// (SkipNextStage — push synthesis, capture), the turn was headless (no
// stdin to answer), or the process was spawned by `moe serve` (the
// MOE_SERVE_AGENT handshake). Reading the handshake here — instead of
// each stage opener passing SkipNextStage: serveAgentSuppress() — makes
// every present and future workflow serve-safe by construction; the
// per-callsite pattern is exactly the kind of thing a new workflow's
// openers can miss.
func skipPostTurnPrompt(opts stageSessionOpts) bool {
	return opts.SkipNextStage || opts.Headless || serveAgentSuppress()
}

// serveAgentSuppress reports whether the current process was spawned
// by `moe serve` to host a single agent session. The serve↔CLI
// handshake is invisible to shell-side operators: setting
// MOE_SERVE_AGENT=1 in the spawn env tells runStageSession to skip the
// post-turn `next: …` chain prompt (which has no input source under
// serve — the child's stdin is a PTY nobody types into) so moe exits
// cleanly after the agent returns.
//
// Read once per stage exit; same shape MOE_SERVE_NOTIFY_URL takes
// (env-var handshake, not a documented operator flag).
func serveAgentSuppress() bool {
	return os.Getenv("MOE_SERVE_AGENT") == "1"
}

// stageTurnInputs is everything runStageTurn needs to drive a stage
// session through its full lifecycle: open the session worktree, run
// the executor, commit, and close. The BuildSpec callback defers the
// work that depends on the worktree path.
type stageTurnInputs struct {
	ValidateEntry func(*run.Metadata) error
	// Project / RunSlug / DocID identify the session worktree branch
	// (`session/<project>/<runslug>/<doc>`); RunSlug is the run's real
	// id.
	Project string
	RunSlug string
	DocID   string
	// Agent is the resolved backend name (claude / codex) the executor
	// will dispatch to. Populated by runStageSession before
	// runStageTurn runs so reportStageTurnExit can attribute the
	// "<agent> exited" line honestly. Empty falls back to "agent" in
	// the reporter.
	Agent string
	// Records a normal nonzero agent process exit for a caller that needs it.
	agentExitCode *int
	// LockPurpose is the repo-lock label prefix; the helper appends
	// "-open" / "-close" for the two short-held windows.
	LockPurpose string
	// Headless reports that nobody is waiting on this turn — a cascade
	// driver, a heartbeat ride's child. It sets the stage lock budget
	// and permits the opener to abort a rebase started by its own pull.
	Headless bool
	// BuildSpec resolves the per-turn parameters once the worktree is
	// open. Errors abort with a stderr report and exit code 1.
	BuildSpec func(workRoot string) (stageTurnSpec, error)
	// Admit runs with the session claimed, before any canvas/session writes.
	// A nonzero result cancels the reservation without the canvas gate.
	Admit    func(*session.Session) int
	onLanded func()
}

// stageTurnSpec is the data BuildSpec hands back to runStageTurn.
// Carries everything the executor and commit step need plus the
// pluggable callbacks for prompt assembly and per-turn staging that
// differ per stage.
type stageTurnSpec struct {
	// Delivery hands operator input sent during an interactive turn to
	// the live session; nil on headless turns. PrimeDelivery runs just
	// before launch, once the prompt has been built.
	Delivery      *agent.Delivery
	PrimeDelivery func() error
	// Metadata is the run state; nil is tolerated for test callers
	// that build the spec directly. Drives transcript mirroring in
	// the executor.
	Metadata *run.Metadata
	// DocID is which document this turn drives — for transcript
	// path. Ignored when Metadata is nil.
	DocID string
	// ClonePath is the sandbox clone working directory. Empty for
	// document-only sessions.
	ClonePath string
	// SessionCwd is the stable per-document cwd for claude turns — a
	// path under <root>/.moe/sessions/<p>/<r>/<d>. Code-bearing stages
	// reach the sandbox clone via --add-dir, not via cwd. Empty for
	// run-less sessions, which don't `--resume` and can keep
	// using the worktree root.
	SessionCwd string
	// SessionUUID is the selected backend session id — the per-document/backend
	// UUID stored in run.json.
	SessionUUID string
	// NewSession picks --session-id (true) over --resume (false).
	NewSession bool
	// InitialPrompt, if non-empty, is auto-sent as the first user
	// message of the turn. In Headless mode it is the entire `claude
	// -p` user prompt.
	InitialPrompt string
	// InitialPromptBuilder, when non-nil, is invoked once the session
	// worktree is open and supersedes InitialPrompt with its result.
	// Lets a caller defer kickoff assembly until the worktree root is
	// known, so any absolute bureaucracy paths it renders resolve inside
	// the worktree. See stageSessionOpts.InitialPromptBuilder for the why.
	InitialPromptBuilder func(workRoot string) (string, error)
	// OnAgentStart, when non-nil, is invoked immediately before the
	// executor is dispatched — after every bootstrap step that can
	// fail. It is the "the agent turn actually began" signal, which
	// tests read to tell a turn that started from one refused before
	// it, without inferring either from an exit code.
	OnAgentStart func()
	// Headless flips runStageTurn from the interactive REPL path
	// (executor.Execute) to the one-shot streaming path
	// (executor.ExecuteOneShot): no stdin, no transcript mirror, exits
	// after one turn. The rest of the lifecycle — open session
	// worktree, prompt assembly, commitTurn, close — is unchanged.
	Headless bool
	// Model, if non-empty, is passed to the executor as the `--model`
	// value on both the interactive (Execute) and headless
	// (ExecuteOneShot) paths. Routes stageSessionOpts.Model through to the
	// executor; see that field for usage notes.
	Model string
	// Title is the stage title the interactive agent is launched under
	// (banner.StageTitle); routed unchanged to agent.Request.Title.
	// Empty for test callers that build the spec directly.
	Title string
	// Agent names the backend the executor should dispatch to. Always
	// non-empty in production paths (runStageSession resolves it via
	// stageAgentName before populating this struct); test callers
	// that build stageTurnSpec directly leave it empty and runStageTurn
	// falls back to resolveAgentName("", "", "") at dispatch time.
	Agent string
	// BuildPrompt assembles the --append-system-prompt payload for the
	// worktree root.
	BuildPrompt func(workRoot string) (string, error)
	// CommitStager runs after the executor returns. It owns staging the
	// caller-specific paths and committing with an appropriate message.
	// Returning run.ErrNothingToCommit is treated as a soft empty turn —
	// reported but not fatal.
	//
	// runErr is how the executor's turn ended (nil on success). It is
	// passed because the commit is the turn's durable record and some
	// endings only exist there: a headless deadline kill leaves nothing
	// behind but an abrupt transcript the next drive overwrites, so the
	// stager classifies runErr and stamps the commit.
	CommitStager func(workRoot string, runErr error) error
	// ExtraEnv is the merged dev-env exports (parsed from the
	// project's `hooks/dev-env.d/*` setup scripts) that should ride
	// the claude subprocess as additional KEY=VALUE entries. Empty
	// for stages without a working tree (e.g. design) or for
	// projects that ship no dev-env hooks. Routed unchanged to
	// executor.Request.ExtraEnv / executor.OneShotRequest.ExtraEnv.
	ExtraEnv []string
	// AddDirs are the dev-env directories the agent should be allowed
	// to write to alongside the sandbox clone and bureaucracy root —
	// MOE_HOME and MOE_DEV_TMPDIR for the moe project's own hooks.
	// Empty for stages without a working tree and for projects that
	// emit no recognised directory env vars. Routed unchanged to
	// agent.Request.AddDirs / agent.OneShotRequest.AddDirs.
	AddDirs []string
}

// closeBootstrapFailedSession runs closeSess on an early-exit path
// (BuildSpec / InitialPromptBuilder / BuildPrompt failed before the executor
// ran) and surfaces any non-nil close error to stderr. The bootstrap
// failure has already been printed; this layer makes sure a subsequent
// canvas-unchanged refusal — the new "no-op session" gate's loud-fail
// behaviour — doesn't get swallowed alongside the session worktree it
// leaves intact.
func closeBootstrapFailedSession(closeSess func() error, stderr io.Writer) {
	if err := closeSess(); err != nil {
		// Bare %v — close errors self-describe. See closeWithAutoResolveUnlessInterrupted.
		moePrintf(stderr, "%v\n", err)
	}
}

// runStageTurn owns the full session lifecycle: open the session
// worktree under the repo lock, ask the caller for the per-turn spec,
// run the executor, commit the turn (via the caller's CommitStager),
// and close the session worktree. Run-scoped extras
// (run.json, EnsureDocument, sandbox, promptNextStage) layer on top
// in runStageSession, its only caller. Returns the exit code to
// bubble up.
func runStageTurn(root string, in stageTurnInputs, stdout, stderr io.Writer) (code int) {
	interrupt := watchStageInterrupt()
	defer func() {
		interrupt.stop()
		if interrupt.interrupted.Load() {
			code = exitInterrupted
		}
	}()
	sess, closeSess, cancelReservation, err := openStageSession(root, in, stdout, stderr)
	if err != nil {
		moePrintf(stderr, "%v\n", err)
		return 1
	}
	defer func() {
		sess.StopHeartbeat()
		if err := repolock.With(root, stageLockOptions(in, "release"), func() error {
			return session.ReleaseOwnership(sess)
		}); err != nil {
			moePrintf(stderr, "session ownership release failed: %v\n", err)
			code = 1
		}
	}()
	if interrupt.interrupted.Load() {
		if err := cancelReservation(); err != nil {
			moePrintf(stderr, "%v\n", err)
		}
		return exitInterrupted
	}
	if in.Admit != nil {
		if code := in.Admit(sess); code != 0 {
			if err := cancelReservation(); err != nil {
				moePrintf(stderr, "%v\n", err)
				return 1
			}
			return code
		}
	}
	workRoot := sess.WorktreePath

	// The agent's private TMPDIR for this one invocation. Removed at the
	// executor join below, before metadata, commit and diagnostics; the
	// defer covers every earlier return.
	scratchDir, err := allocateAgentScratch()
	if err != nil {
		moePrintf(stderr, "%v\n", err)
		if err := cancelReservation(); err != nil {
			moePrintf(stderr, "%v\n", err)
		}
		return 1
	}
	removeScratch := agentScratchCleanup(scratchDir, stderr)
	defer removeScratch()

	// Caller's setup: load run metadata, configure sandbox, etc.
	// Failures here mean we never reached the executor; close the
	// worktree before returning so we don't leave a dangling branch.
	spec, err := in.BuildSpec(workRoot)
	if err != nil {
		moePrintf(stderr, "%v\n", err)
		closeBootstrapFailedSession(closeSess, stderr)
		return 1
	}

	// Assemble the kickoff now that the worktree exists. Callers that
	// bake absolute bureaucracy paths into the first user message defer
	// to this builder so those paths land inside the worktree instead of
	// the canonical checkout — assembling the kickoff before the
	// worktree existed is what once walked a session into the operator's
	// live tree. Runs at the same point as BuildPrompt and supersedes
	// any static spec.InitialPrompt.
	if spec.InitialPromptBuilder != nil {
		ip, err := spec.InitialPromptBuilder(workRoot)
		if err != nil {
			moePrintf(stderr, "%v\n", err)
			closeBootstrapFailedSession(closeSess, stderr)
			return 1
		}
		spec.InitialPrompt = ip
	}

	// Prompt paths point at the session worktree, where Claude's
	// edits land. When the session closes, those edits rebase +
	// ff-merge into main at the canonical root.
	prompt, err := spec.BuildPrompt(workRoot)
	if err != nil {
		moePrintf(stderr, "%v\n", err)
		closeBootstrapFailedSession(closeSess, stderr)
		return 1
	}

	// spec.Agent is populated by runStageSession via stageAgentName;
	// test callers that build stageTurnSpec directly may leave it empty.
	// Fall back through the same ladder with no run default so the
	// dispatch never sees an empty key.
	//
	// Also reflect the resolved name back into `in` so
	// reportStageTurnExit attributes the "<agent> exited" line
	// honestly even when the caller (lint) didn't pre-populate
	// in.Agent.
	agentName := spec.Agent
	if agentName == "" {
		agentName = resolveAgentName("", "", "")
	}
	in.Agent = agentName
	a, err := agent.Get(agentName)
	if err != nil {
		moePrintf(stderr, "%v\n", err)
		closeBootstrapFailedSession(closeSess, stderr)
		return 1
	}
	spec.ExtraEnv = slices.Concat(spec.ExtraEnv, agentScratchEnv(agentName, scratchDir.Path))
	var runErr error
	var returnedSid string
	var capture agent.OneShotCapture
	retainCapture := false
	defer func() {
		if capture.Dir == "" {
			return
		}
		if !retainCapture {
			if err := os.RemoveAll(capture.Dir); err == nil {
				return
			} else {
				moePrintf(stderr, "remove raw execution capture: %v\n", err)
			}
		}
		moePrintf(stderr, "raw execution evidence remains in %s\n", capture.Dir)
	}()
	if interrupt.interrupted.Load() {
		closeBootstrapFailedSession(closeSess, stderr)
		return exitInterrupted
	}
	if spec.OnAgentStart != nil {
		spec.OnAgentStart()
	}
	if spec.Headless {
		// Hard-cap every headless turn's wall-clock. A headless stage has
		// no operator on stdin to Ctrl-C a wedged turn, and the dominant
		// wedge is an agent backgrounding a long-lived subprocess (e.g.
		// `moe serve`): a Claude Code turn won't end while a background
		// task is alive, so the turn hangs forever. The cap is
		// model-independent — a net under every future "agent wedged a
		// turn" variant, not just serve. See headlessTurnTimeout for how
		// it is sized against a legitimate long turn.
		// ThreadPath enables transcript mirroring on one-shot so the
		// post-Wait auto-tail has something to render. Empty for
		// run-less callers (e.g. the rebase-resolve fallback).
		var threadPath string
		if spec.Metadata != nil && spec.DocID != "" {
			threadPath = filepath.Join(workRoot, run.ThreadPathFor(in.Agent, spec.Metadata.Project, spec.Metadata.ID, spec.DocID))
		}
		returnedSid, runErr = a.ExecuteOneShot(agent.OneShotRequest{
			Capture:    &capture,
			Root:       workRoot,
			Prompt:     prompt,
			UserPrompt: spec.InitialPrompt,
			ClonePath:  spec.ClonePath,
			SessionCwd: spec.SessionCwd,
			Model:      spec.Model,
			Stdout:     stdout,
			Stderr:     stderr,
			ExtraEnv:   spec.ExtraEnv,
			AddDirs:    spec.AddDirs,
			ThreadPath: threadPath,
			Timeout:    headlessTurnTimeout,
		})
		// Auto-tail: render the last few normalised events to stderr
		// so the operator sees "what just happened" without having
		// to `moe <workflow> log` after every headless exit. Best-effort — a
		// missing or parse-broken transcript is reported softly and
		// doesn't override the executor's exit status.
		if threadPath != "" {
			// spec.Metadata and spec.DocID are non-nil here by the same
			// guard that set threadPath above, so the command is fully
			// concrete — no placeholder fallback.
			logCmd := fmt.Sprintf("moe %s log %s/%s %s", spec.Metadata.Workflow, spec.Metadata.Project, spec.Metadata.ID, spec.DocID)
			tailHeadlessTranscript(in.Agent, threadPath, logCmd, stderr)
		}
	} else {
		if spec.Delivery != nil && spec.PrimeDelivery != nil {
			if err := spec.PrimeDelivery(); err != nil {
				// Live delivery is a convenience over the prompt: without it
				// input waits for the stage-end re-entry, so launch anyway.
				moePrintf(stderr, "input: live delivery off for this session: %v\n", err)
				spec.Delivery = nil
			}
		}
		returnedSid, runErr = a.Execute(agent.Request{
			Delivery:      spec.Delivery,
			Root:          workRoot,
			Metadata:      spec.Metadata,
			DocID:         spec.DocID,
			SessionID:     spec.SessionUUID,
			NewSession:    spec.NewSession,
			Prompt:        prompt,
			ClonePath:     spec.ClonePath,
			SessionCwd:    spec.SessionCwd,
			InitialPrompt: spec.InitialPrompt,
			Model:         spec.Model,
			Title:         spec.Title,
			Stdin:         os.Stdin,
			Stdout:        os.Stdout,
			Stderr:        stderr,
			ExtraEnv:      spec.ExtraEnv,
			AddDirs:       spec.AddDirs,
		})
	}
	removeScratch()

	// Codex generates its session id itself and reads it back post-
	// launch (rollout filename suffix for interactive, `thread.started`
	// JSON event for one-shot). Claude one-shot is the same shape —
	// it doesn't accept `--session-id` so it mints a fresh id that we
	// pull off the first `system/init` stream event. Interactive
	// Claude echoes the id we minted, so the `returnedSid !=
	// spec.SessionUUID` guard keeps it a no-op there.
	//
	// Persisting the returned id lets the next turn's `--resume`
	// point at the right transcript. Both headless and interactive
	// claude turns now share the same SessionCwd, so a headless →
	// interactive transition resolves to the same encoded-cwd
	// bucket and `--resume` works without recovery on turn 2.
	// Run-less callers (lint) carry no document to mutate.
	if spec.Metadata != nil && returnedSid != "" && returnedSid != spec.SessionUUID {
		if doc, ok := spec.Metadata.Documents[spec.DocID]; ok {
			doc.SetSession(agentName, returnedSid)
			if err := run.Save(workRoot, spec.Metadata); err != nil {
				moePrintf(stderr, "session: persist returned id: %v\n", err)
			}
		}
	}

	// Commit any document changes even if Claude exited non-zero — the
	// operator may have chosen to bail mid-edit but kept the edits.
	var commitErr error
	if spec.CommitStager != nil {
		commitErr = spec.CommitStager(workRoot, runErr)
	}
	retainCapture = runErr != nil || commitErr != nil
	var refusal *canvasRefusalError
	if errors.As(commitErr, &refusal) && spec.Metadata != nil {
		rel, err := saveStageFailure(root, in, spec, a, agentName, returnedSid, prompt, runErr, refusal, &capture)
		if err != nil {
			moePrintf(stderr, "agent returned without the required canvas; diagnostics could not be saved: %v\n  evidence remains in %s\n", err, workRoot)
		} else {
			retainCapture = false
			moePrintf(stderr, "agent returned without the required canvas; diagnostics saved: %s\n", filepath.Join(root, rel))
		}
	}

	// Close the session: land it on local main and tear the
	// worktree down. The lock window and its budget are
	// openStageSession's; see the budget comment there.
	//
	// closeWithAutoResolveUnlessInterrupted wraps the close: on a *RebaseFailureError
	// it launches a one-shot agent in the session worktree to
	// resolve, then retries close once. Falls through to today's
	// "resolve by hand / moe session abandon" message if the agent
	// can't take.
	closeErr := closeWithAutoResolveUnlessInterrupted(closeSess, stdout, stderr, func() bool {
		return interrupt.interrupted.Load() || errors.Is(runErr, agent.ErrInterrupted)
	})
	if interrupt.interrupted.Load() {
		runErr = errors.Join(runErr, agent.ErrInterrupted)
	}

	if sess.Landed && in.onLanded != nil {
		in.onLanded()
	}
	return reportStageTurnExit(in, runErr, commitErr, closeErr, stdout, stderr)
}

// openStageSession opens the session worktree under the repo lock and
// returns a closeSess closure already bound to the matching `-close`
// lock options. Centralising both halves means each early-failure path
// in runStageTurn is one `_ = closeSess(...)` line, and adding a new
// path can't drift the lock purpose / Run key away from the open side.
//
// An auto-pull runs inside the open window, before session.Reserve, so the
// operator's first edit lands on current state. A paused rebase or an
// unusable index refuses admission. A network failure with a usable index
// and no paused rebase warns and continues. The close window has no network
// leg of its own. The turn commit lands on local main and serve's pusher
// drains it to origin within seconds. Heartbeat is on because the pull can sit for several
// seconds on a slow link and we don't want a contending invocation to
// declare the lock stale.
func openStageSession(root string, in stageTurnInputs, stdout, stderr io.Writer) (*session.Session, func() error, func() error, error) {
	// Open (or resume) the session worktree under the repo lock.
	// The local work is just `git worktree add` (or a lookup); the
	// auto-pull before it can sit on the network briefly.
	var sess *session.Session
	var release func()
	err := repolock.With(root, stageLockOptions(in, "open"), func() error {
		if err := sync.AutoPull(root, in.Headless, stdout, stderr); err != nil {
			return err
		}
		if in.ValidateEntry != nil {
			fresh, err := run.Load(root, in.Project, in.RunSlug)
			if err != nil {
				return err
			}
			if err := in.ValidateEntry(fresh); err != nil {
				return err
			}
		}
		s, stop, err := session.Reserve(root, in.Project, in.RunSlug, in.DocID, rideWalkActive)
		if err != nil {
			return err
		}
		sess, release = s, stop
		return nil
	})
	if err != nil {
		return nil, nil, nil, err
	}
	printSessionRecovery(sess, stderr)
	closeSess := func() error {
		release()
		err := repolock.With(root, stageLockOptions(in, "close"), func() error {
			return session.Close(sess)
		})
		printSessionRecovery(sess, stderr)
		return err
	}
	cancelReservation := func() error {
		release()
		return repolock.With(root, stageLockOptions(in, "cancel"), func() error {
			return session.CancelReservation(sess)
		})
	}
	return sess, closeSess, cancelReservation, nil
}

// stageLockOptions builds the repo-lock options for one of a stage
// session's two windows ("open" / "close"). One function for both so
// the pair can't drift — the purpose suffix is the only thing that
// differs, and a budget that applied to open but not close would be
// precisely the bug this exists to prevent.
//
// The budget is the whole reason it takes a parameter. DefaultBudget is
// documented as how long an *interactive* caller waits, and a headless
// turn has no such caller, so it takes the same CronBudget every other
// unattended entry point (`moe sync`, the tick's reconcile) already takes.
// The open window spans the network — AutoPull before Open — so a herd
// of rides starting on one tick can hold the lock well past thirty
// seconds. Close keeps the same budget rather than a tighter one: it
// contends with those same open windows even though it no longer adds a
// network leg of its own. A headless child that times out on
// *close* has already committed its turn: it exits non-zero leaving a
// session branch that nothing retries, and the next tick's reap gets
// it. Deferring costs a background process a few minutes; dying
// stranded a finished turn.
//
// Interactive callers keep the thirty seconds. A human staring at a
// wedged prompt wants to be told, not made to wait.
func stageLockOptions(in stageTurnInputs, half string) repolock.Options {
	budget := repolock.DefaultBudget
	if in.Headless {
		budget = repolock.CronBudget
	}
	return repolock.Options{
		Purpose: in.LockPurpose + "-" + half,
		Run:     in.Project + "/" + in.RunSlug,
		Budget:  budget,
	}
}

// exitInterrupted is the exit code reportStageTurnExit mints when the
// turn was cut short by an operator Ctrl-C (runErr is
// agent.ErrInterrupted) rather than a genuine stage failure. 130 is the
// conventional 128+SIGINT — distinct from the bare 1 a failed turn
// returns, so the cascade decision points (cascadeFromGate,
// maybeRideChain, dispatchCascade) can tell "operator interrupted a good
// turn" from "the stage failed" and hard-stop the chain instead of
// reacting as if a stage barfed.
const exitInterrupted = 130

// reportStageTurnExit prints the closing per-turn messages and
// returns the exit code for runStageTurn. It is the one place that
// decides how the possible failures (claude run, commit, close)
// compose into a single exit status. Every error it holds gets
// printed, and the exit code is decided once at the bottom — no branch
// returns early, because the failures travel together and each one
// carries recovery information the others don't. A run error forces a
// non-zero exit even when the per-turn commit landed cleanly.
//
// An operator Ctrl-C is the one runErr that exits 130 (exitInterrupted)
// rather than 1: the turn's commit is kept (the work is on disk), but
// the distinct code lets the cascade halt the whole chain instead of
// mistaking the interrupt for a failed stage.
func reportStageTurnExit(in stageTurnInputs, runErr, commitErr, closeErr error, stdout, stderr io.Writer) int {
	if runErr != nil {
		// in.Agent is populated by runStageTurn after agent resolution.
		// Empty falls back to "agent" — callers that bypass the resolver
		// (test stubs constructing stageTurnInputs by hand) still get
		// a readable line.
		agentLabel := in.Agent
		if agentLabel == "" {
			agentLabel = "agent"
		}
		moePrintf(stderr, "%s exited: %v\n", agentLabel, runErr)
		// Fall through to report commit result and exit non-zero.
	}
	commitFailed := false
	switch {
	case errors.Is(commitErr, run.ErrNothingToCommit):
		moePrintln(stdout, "no document changes; nothing committed")
	case commitErr != nil:
		moePrintf(stderr, "commit turn: %v\n", commitErr)
		// No early return: a failed commit usually travels with a failed
		// close (an uncommitted canvas either never existed or sits dirty
		// in the worktree), and the close error is the only report that
		// names the surviving branch and worktree. Returning here left the
		// operator with the commit line while a session branch survived
		// unannounced, to trip an occupancy gate later as a mystery.
		commitFailed = true
	default:
		moePrintf(stdout, "committed %s turn for %s/%s\n", in.DocID, in.Project, in.RunSlug)
	}
	if closeErr != nil {
		// Bare %v — close errors self-describe. See closeWithAutoResolveUnlessInterrupted.
		moePrintf(stderr, "%v\n", closeErr)
	}
	if runErr != nil || commitFailed || closeErr != nil {
		// An operator Ctrl-C during the turn is a stop, not a failure:
		// surface it as exitInterrupted so the cascade halts the chain
		// rather than reacting as if the stage barfed. Commit and close
		// collateral of an interrupted turn rides under the same code — the interrupt is the dominant intent, and a
		// Ctrl-C before the agent writes routinely produces exactly that
		// collateral (unwritten canvas → commit and close both refuse).
		if errors.Is(runErr, agent.ErrInterrupted) {
			return exitInterrupted
		}
		if in.agentExitCode != nil && runErr != nil {
			if code := executionResult(runErr).ExitCode; code != nil {
				*in.agentExitCode = *code
			}
		}
		return 1
	}
	return 0
}

// writePromptSnapshot persists the assembled `--append-system-prompt`
// payload to <workRoot>/<docDir>/prompt-<agent>.md so the operator can
// inspect what the agent actually received. Same dir as the canvas
// and per-agent thread JSONL; commitTurn stages docDir wholesale, so
// the snapshot rides along in the per-turn commit without extra
// wiring. Overwrites each turn — the git history is the per-turn
// record; the file on disk is the latest.
//
// Soft-failure design: callers swallow the error to a stderr line so a
// debug-surface write doesn't break the agent's turn. The prompt has
// already been handed to the executor by then; the on-disk copy is
// strictly for the operator.
func writePromptSnapshot(workRoot, agent string, md *run.Metadata, docID, prompt string) error {
	rel := run.PromptPathFor(agent, md.Project, md.ID, docID)
	path := filepath.Join(workRoot, rel)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return fmt.Errorf("mkdir %s: %w", filepath.Dir(path), err)
	}
	if err := os.WriteFile(path, []byte(prompt), 0o644); err != nil {
		return fmt.Errorf("write %s: %w", path, err)
	}
	return nil
}

// sessionDocCwd is the cwd every claude stage hands to claude — a
// stable per-document path under <root>/.moe/sessions/<project>/<run>/<doc>/.
// Stable across turns because the inputs are stable; that's the whole
// point: claude encodes cwd into its on-disk project dir, so a churning
// cwd (e.g. the per-turn worktree path) leaves `--resume <sid>` looking
// in a fresh dir on every turn and reporting the session missing. Code
// stages don't get a different cwd — they reach the sandbox clone and
// the bureaucracy worktree via `--add-dir`. The dir itself stays empty
// of source — `.claude/skills/` is the one tree materialized inside it
// so claude's cwd-walkup skill discovery finds the moe-bureaucracy /
// moe-context skills.
func sessionDocCwd(root, projectID, runID, docID string) string {
	return filepath.Join(root, ".moe", "sessions", projectID, runID, docID)
}

// headlessTailLines is the default count for the post-headless
// auto-tail. Tuned by eyeball — about what fits on a laptop terminal
// without scrolling, while still showing the conversational arc
// (operator's prompt, the agent's last message or two, the final tool
// call and its result). The design left the exact number open ("~20
// is a guess; tune once we see real output"); revisit once we have
// real-world feedback.
const headlessTailLines = 20

// tailHeadlessTranscript reads threadPath, parses it with the
// per-agent adapter, and renders the last few normalised events to w
// so the operator sees what just happened after a one-shot exit. All
// failure paths are soft: a missing transcript (one-shot agent died
// before writing anything), a parse error, a render write error each
// produce a short note rather than overriding the executor's exit
// status. The auto-tail is "extra context", not a gate.
func tailHeadlessTranscript(agentName, threadPath, logCmd string, w io.Writer) {
	f, err := os.Open(threadPath)
	if err != nil {
		if os.IsNotExist(err) {
			return
		}
		moePrintf(w, "auto-tail: %v\n", err)
		return
	}
	defer f.Close()
	events, err := transcript.Parse(agentName, f)
	if err != nil {
		moePrintf(w, "auto-tail parse: %v\n", err)
		return
	}
	if len(events) == 0 {
		return
	}
	moePrintln(w, "")
	moePrintf(w, "--- last %d transcript events (%s for full) ---\n", min(headlessTailLines, len(events)), logCmd)
	if err := transcript.Render(w, transcript.Tail(events, headlessTailLines)); err != nil {
		moePrintf(w, "auto-tail render: %v\n", err)
	}
}

// Entry callbacks are read-only and run inside the caller's admission lock.
func inProgressSessionEntry(workflow string) func(*run.Metadata) error {
	return func(md *run.Metadata) error {
		if md.Workflow == workflow && md.Status == run.StatusInProgress {
			return nil
		}
		return fmt.Errorf("run %s/%s is %s (%s); retry or reopen before entering %s", md.Project, md.ID, md.Status, md.Workflow, workflow)
	}
}
