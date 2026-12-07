package cli

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/modulecollective/moe/internal/bureaucracy"
	"github.com/modulecollective/moe/internal/dash"
	"github.com/modulecollective/moe/internal/git"
	"github.com/modulecollective/moe/internal/repolock"
	"github.com/modulecollective/moe/internal/run"
	"github.com/modulecollective/moe/internal/trailers"
)

// The SDLC workflow owns the design→build→review→push lifecycle. Stages are
// nested under `moe sdlc` so other workflows can pick their
// own short stage names without collision. `moe sdlc new` is the entry
// point that creates a run in this workflow.

// sdlcWorkflow is the workflow ID stamped on run.json for lifecycle
// runs.
const sdlcWorkflow = "sdlc"

// sdlcCloseSubject is the commit-subject template for closing an sdlc
// run (a fmt.Sprintf string taking projectID, runID). Shared by the
// `moe sdlc close` verb and `moe serve`'s in-process CloseRun callback
// so the two close paths land identically-shaped commits.
const sdlcCloseSubject = "Close sdlc run %s/%s"

func init() {
	g := NewCommandGroup("sdlc", "sdlc workflow")
	newRun := newRunCommand("sdlc")
	newRun.CLIOnly = false
	newRun.Shared = []sharedOperation{openRunOperation, startRunOperation}
	g.Register(newRun)
	g.Register(&Command{Shared: []sharedOperation{sdlcEditOperation},
		Name:    "edit",
		Summary: "edit an unstarted run's design canvas in $EDITOR",
		Run:     runSDLCEdit,
		argKind: argProjectRun,
	})
	g.Register(&Command{Shared: []sharedOperation{singleStageOperation("design")},
		Name:    "design",
		Summary: "open an agent session on the run's design document",
		Run:     runDesign,
		argKind: argProjectRun,
	})
	g.Register(&Command{Shared: []sharedOperation{singleStageOperation("build")},
		Name:    "build",
		Summary: "open an agent session on the run's build canvases — implement, verify and repair the change",
		Run:     runBuild,
		argKind: argProjectRun,
	})
	g.Register(&Command{Shared: []sharedOperation{singleStageOperation("review")},
		Name:    "review",
		Summary: "open an agent session on the run's review document — judge the built and verified work",
		Run:     runReview,
		argKind: argProjectRun,
	})
	push := pushCommand("sdlc")
	push.CLIOnly = false
	push.Shared = []sharedOperation{singleStageOperation("push")}
	g.Register(push)
	g.Register(&Command{CLIOnly: true,
		Name:    "shell",
		Summary: "open a shell in the run's working tree",
		Run:     runShell,
		argKind: argProjectRun,
	})
	g.Register(closeCommand("sdlc", sdlcCloseSubject, releaseWorkspaceCleanup))
	g.Register(&Command{Shared: []sharedOperation{canvasReadOperation("sdlc", "")},
		Name:    "cat",
		Summary: "dump a stage canvas to stdout (sdlc cat <project>/<run> <stage>)",
		Run:     runCat("sdlc", ""),
		argKind: argProjectRun,
	})
	g.Register(&Command{Shared: []sharedOperation{logReadOperation("sdlc", "")},
		Name:    "log",
		Summary: "render a stage's agent transcript (sdlc log <project>/<run> <stage>)",
		Run:     runLog("sdlc", ""),
		argKind: argProjectRun,
	})
	g.Register(&Command{Shared: []sharedOperation{reopenSDLCOperation},
		Name:    "reopen",
		Summary: "open a fresh sdlc run seeded with the design canvas of a terminal prior run",
		Run:     runSDLCReopen,
		argKind: argProjectRun,
	})
	RegisterGroup(g)

	w := NewWorkflow("sdlc")
	w.RegisterStage("design")
	w.RegisterStage("build", "design")
	w.RegisterStage("review", "build")
	w.RegisterStage("push", "review")
	// Build is directory-form: code.md and test.md each carry their own
	// gate, and the stage advances only when both are stamped. Declaring
	// the files is the stage's whole gate — no build-specific gate
	// function. Each seeds from the same run's retired code/test canvas
	// when one exists, so an active run started under the old ladder
	// carries its evidence into its first build turn.
	w.RegisterStageFiles("build",
		CanvasFile{Name: "code.md", Skeleton: buildCodeSkeleton, LegacyDoc: "code"},
		CanvasFile{Name: "test.md", Skeleton: buildTestSkeleton, LegacyDoc: "test"},
	)
	// Build writes the run's code, so its page carries the Diff tab; push
	// ships it, so a merged run's push page carries a Diff of what shipped.
	w.SetDiffStage("build")
	w.SetShippedStage("push")
	w.RegisterStageGate("design", designStageGate)
	w.RegisterStageGate("review", reviewStageGate)
	// The retired code and test documents stay readable (cat, the web
	// run page) on the runs that carry them; they are no longer stages.
	w.RegisterDoc("code")
	w.RegisterDoc("test")
	// A run converted from an idea keeps the transcripts of its earlier
	// chat under the idea document; they stay readable (log, the web).
	w.RegisterDoc(dash.IdeaDocID)
	w.RetireStage("code", "build")
	w.RetireStage("test", "build")
	RegisterWorkflow(w)

	// A web advance marker on push would complete the ladder without shipping.
	registerServeWorkflow("sdlc", serveWorkflowDecl{
		excludeStages: []string{"push"},
	})
}

// sdlcStageVerbCfg builds the shared stage-verb config for an sdlc
// stage: sdlc is the one workflow with a promoted/reopened slug lineage
// (resolveSDLCRunSlug), the one that guards interactive re-entry against
// a terminal run (resolveSDLCReentry — sdlc is where the reopen lineage
// lives), and the one that persists --agent to run.json.
func sdlcStageVerbCfg(stage string, usage []string, open func(projectID, runID string, headless bool, agentOverride string, stdout, stderr io.Writer) int) stageVerbCfg {
	return stageVerbCfg{
		workflow:      "sdlc",
		verb:          "sdlc " + stage,
		stage:         stage,
		usage:         usage,
		open:          open,
		resolveSlug:   resolveSDLCRunSlug,
		reentryGuard:  resolveSDLCReentry,
		persistAgent:  true,
		bindWorkspace: true,
	}
}

func runDesign(args []string, stdout, stderr io.Writer) int {
	return runStageVerb(sdlcStageVerbCfg("design", []string{
		"Opens an interactive agent session on the design canvas.",
		"First use on a run creates the document; re-runs resume the session.",
	}, openSdlcDesign), args, stdout, stderr)
}

func runBuild(args []string, stdout, stderr io.Writer) int {
	return runStageVerb(sdlcStageVerbCfg("build", []string{
		"Opens an agent session on the build canvases (content/code.md and",
		"content/test.md). The agent implements the change in the run's working",
		"tree — a private clone or a bound named workspace — exercises it",
		"end-to-end, repairs what it finds, and stamps both canvases ready.",
		"`moe sdlc push` ships via the project's route, unless overridden with",
		"--pr or --merge.",
	}, openSdlcBuild), args, stdout, stderr)
}

func runReview(args []string, stdout, stderr io.Writer) int {
	return runStageVerb(sdlcStageVerbCfg("review", []string{
		"Opens an interactive agent session on the review canvas. The agent",
		"performs a senior-engineer review of the committed diff and the build",
		"stage's evidence, ending in a ship verdict — blocking only for",
		"correctness, scope, maintainability, or reviewability issues that",
		"should send the run back to build.",
	}, openSdlcReview), args, stdout, stderr)
}

// Private seams for failures after a partial save and cooperating lock writers.
var saveSDLCRunField = run.Save
var withSDLCRunFieldLock = repolock.With

// persistSDLCStageAgent writes a stage verb's --agent to run.json.
func persistSDLCStageAgent(verb, stage, projectID, runID, agentName string, stdout, stderr io.Writer) (string, int) {
	resolvedRunID, changed, code := persistSDLCRunField(verb, stage, projectID, runID, "switch-agent", "commit agent switch", func(md *run.Metadata) (string, error) {
		if md.Agent == agentName {
			return "", nil
		}
		md.Agent = agentName
		return fmt.Sprintf("Switch agent for %s/%s to %s", md.Project, md.ID, agentName), nil
	}, stdout, stderr)
	if changed {
		moePrintf(stdout, "switched run agent to %s\n", agentName)
	}
	return resolvedRunID, code
}

// persistSDLCStageWorkspace binds the run to the named workspace a
// stage verb's --workspace names (already checked: bare name, claim
// free or this run's). Rebinding is refused while the run's current
// tree holds its work — commits on the run branch or modified tracked
// files live only there until push — and otherwise the old tree's hold
// is dropped once the binding commit lands. The claim on the new
// workspace is taken at attach, as for a run opened with the flag.
func persistSDLCStageWorkspace(verb, stage, projectID, runID, name string, stdout, stderr io.Writer) (string, int) {
	root, err := findRoot(stderr)
	if err != nil {
		return "", 1
	}
	resolved, code := resolveSDLCRunSlug(verb, projectID, runID, stdout, stderr)
	if code != 0 {
		return "", code
	}
	runID = resolved
	release, err := ownRunAdmission(root, projectID, runID, false, false)
	if err != nil {
		moePrintf(stderr, "%v\n", err)
		return "", 1
	}
	defer release()
	before, err := run.Load(root, projectID, runID)
	if err != nil {
		moePrintf(stderr, "%v\n", err)
		return "", 1
	}
	if before.Workspace != name && before.Workspace == "" {
		result := disposeClone(heldRun(root, projectID, runID), nil, true, false, "rebind", time.Now().UTC(), stdout, stderr)
		if result.Outcome != "removed" && result.Reason != "already_absent" {
			moePrintf(stderr, "rebind held: %s: %s; evidence: %s\n", result.Reason, result.Detail, result.Receipt)
			return "", 1
		}
	}
	var old *run.Metadata
	resolvedRunID, changed, code := persistSDLCRunField(verb, stage, projectID, runID, "bind-workspace", "bind workspace", func(md *run.Metadata) (string, error) {
		if md.Status != before.Status || md.Workspace != before.Workspace {
			return "", fmt.Errorf("run changed during rebind preflight")
		}
		if md.Workspace == name {
			return "", nil
		}
		path, commits, modified, held, err := runTreeWork(root, md)
		if err != nil {
			return "", fmt.Errorf("check %s/%s's working tree: %w", md.Project, md.ID, err)
		}
		if commits > 0 || modified > 0 {
			return "", fmt.Errorf("%s/%s has work in %s (%d commit(s) on %s%s, %d modified tracked file(s)); it lives only there until push, so the run can't move trees",
				md.Project, md.ID, path, commits, branchPrefix, md.ID, modified)
		}
		if held {
			prev := *md
			old = &prev
		}
		md.Workspace = name
		return fmt.Sprintf("Bind workspace for %s/%s to %s", md.Project, md.ID, name), nil
	}, stdout, stderr)
	if code != 0 || !changed {
		return resolvedRunID, code
	}
	moePrintf(stdout, "bound run to workspace %s/%s\n", projectID, name)
	// The binding is durable; a failed release leaves a stale hold that
	// `moe workspace release` (or removing the clone) clears.
	if old != nil {
		if err := releaseRunWorkspace(heldRun(root, projectID, runID), old, nil, stdout, stderr); err != nil {
			moePrintf(stderr, "warning: release previous working tree: %v\n", err)
		}
	}
	return resolvedRunID, 0
}

// persistSDLCRunField is the one writer behind the stage verbs' run.json
// flags: under the repo lock it loads the run, lets mutate change it,
// and commits run.json alone with the run's trailers, restoring the file
// and its index entry if any step after the save fails. mutate returns
// the commit subject, or "" when the value already matches (no write);
// an error from mutate refuses before anything is written. errLabel
// prefixes a failure on stderr.
func persistSDLCRunField(verb, stage, projectID, runID, purpose, errLabel string, mutate func(*run.Metadata) (string, error), stdout, stderr io.Writer) (string, bool, int) {
	resolvedRunID, code := resolveSDLCRunSlug(verb, projectID, runID, stdout, stderr)
	if code != 0 {
		return "", false, code
	}
	root, err := findRoot(stderr)
	if err != nil {
		return "", false, 1
	}
	release, ok := ownRunForMutation(root, projectID, resolvedRunID, stderr)
	if !ok {
		return "", false, 1
	}
	defer release()
	runJSON := filepath.Join(run.Dir(projectID, resolvedRunID), "run.json")
	changed := false
	err = withSDLCRunFieldLock(root, repolock.Options{
		Purpose: purpose,
		Run:     projectID + "/" + resolvedRunID,
	}, func() error {
		md, err := run.Load(root, projectID, resolvedRunID)
		if err != nil {
			return err
		}
		subject, err := mutate(md)
		if err != nil || subject == "" {
			return err
		}
		abs := filepath.Join(root, runJSON)
		prev, err := os.ReadFile(abs)
		if err != nil {
			return fmt.Errorf("read %s: %w", runJSON, err)
		}
		// Working bytes and staged content may both differ from HEAD.
		index, err := git.Output(root, "ls-files", "-s", "--", runJSON)
		if err != nil {
			return fmt.Errorf("read index entry for %s: %w", runJSON, err)
		}
		index = strings.TrimSpace(index)
		if index != "" && (strings.Contains(index, "\n") || strings.Fields(index)[2] != "0") {
			return fmt.Errorf("unmerged index entry for %s", runJSON)
		}
		rollback := func(cause error) error {
			return restoreSDLCRunField(root, runJSON, prev, index, cause)
		}
		if err := saveSDLCRunField(root, md); err != nil {
			return rollback(err)
		}
		if err := run.Stage(root, runJSON); err != nil {
			return rollback(err)
		}
		msg := subject + "\n\n" +
			trailers.Block{
				Run:      md.ID,
				Project:  md.Project,
				Workflow: md.Workflow,
				Document: stage,
			}.String()
		if err := git.Run(root, "commit", "--only", "-m", msg, "--", runJSON); err != nil {
			return rollback(err)
		}
		changed = true
		return nil
	})
	if err != nil {
		moePrintf(stderr, "%s: %v\n", errLabel, err)
		return "", false, 1
	}
	return resolvedRunID, changed, 0
}

// Restore only this writer's path, attempting both recoveries independently.
func restoreSDLCRunField(root, rel string, prev []byte, index string, cause error) error {
	var indexErr error
	if fields := strings.Fields(index); len(fields) >= 2 {
		indexErr = git.Run(root, "update-index", "--add", "--cacheinfo", fields[0]+","+fields[1]+","+rel)
	} else {
		indexErr = git.Run(root, "update-index", "--force-remove", "--", rel)
	}
	if indexErr != nil {
		indexErr = fmt.Errorf("restore index for %s: %w", rel, indexErr)
	}
	fileErr := os.WriteFile(filepath.Join(root, rel), prev, 0o644)
	if fileErr != nil {
		fileErr = fmt.Errorf("restore file %s: %w", rel, fileErr)
	}
	if err := errors.Join(indexErr, fileErr); err != nil {
		return fmt.Errorf("run.json write failed (%w); rollback incomplete: %w; inspect and repair %s before retrying", cause, err, rel)
	}
	return cause
}

// openSdlcDesign is the Go-level seam behind `moe sdlc design`. The
// typed `Command.Run` parses args and hands to this helper; the chain
// prompt's cascade driver reaches it directly via openSdlcStage. The
// contract is identical either way: resolveSDLCRunSlug guards the run
// (with the promoted/reopened descendant fallback baked in), then
// runStageSession opens an interactive (or headless) session against
// the design canvas. headless=true is the path that used to be
// `--one-shot`; the flag is gone, but the Go function still
// distinguishes the two so internal callers can ask for the bounded
// one-turn variant without re-entering the parser.
func openSdlcDesign(projectID, runID string, headless bool, agentOverride string, stdout, stderr io.Writer) int {
	resolved, code := resolveSDLCRunSlug("sdlc design", projectID, runID, stdout, stderr)
	if code != 0 {
		return code
	}
	runID = resolved
	return runStageSession(projectID, runID, "design",
		stageSessionOpts{
			ValidateEntry:          sdlcSessionEntry,
			NeedsSandbox:           true,
			EnforceSandboxBoundary: true,
			Headless:               headless,
			CanvasSkeleton:         designCanvasSkeleton,
			Agent:                  agentOverride,
			ExtraStagePaths:        stageCommitPathsPresent,
		}, stdout, stderr)
}

// openSdlcBuild is the Go-level seam behind `moe sdlc build`. See
// openSdlcDesign for the broader contract. requireDesignCanvas runs
// after run validation so a wrong-project typo surfaces as "run not
// found" rather than sending the operator to a design stage that would
// also fail.
//
// The stage's canvases (content/code.md, content/test.md) are declared
// on the workflow, so the seeding, the per-entry gate reset and the
// turn-output check all come from runStageSession's directory-form
// handling — nothing build-specific here.
func openSdlcBuild(projectID, runID string, headless bool, agentOverride string, stdout, stderr io.Writer) int {
	resolved, code := resolveSDLCRunSlug("sdlc build", projectID, runID, stdout, stderr)
	if code != 0 {
		return code
	}
	runID = resolved
	if err := requireDesignCanvas(projectID, runID); err != nil {
		moePrintf(stderr, "%v\n", err)
		return 1
	}
	return runStageSession(projectID, runID, "build",
		stageSessionOpts{
			ValidateEntry:   sdlcSessionEntry,
			NeedsSandbox:    true,
			Headless:        headless,
			Agent:           agentOverride,
			ExtraStagePaths: stageCommitPathsPresent,
		}, stdout, stderr)
}

// openSdlcReview is the Go-level seam behind `moe sdlc review`. Same
// shape as openSdlcBuild one stage downstream — requireBuildCanvases
// stands in for requireDesignCanvas, and the canvas skeleton wires in
// so the agent's first read sees the structural shape it has to fill.
func openSdlcReview(projectID, runID string, headless bool, agentOverride string, stdout, stderr io.Writer) int {
	return runSdlcReview(projectID, runID, headless, agentOverride, nil, stdout, stderr)
}

func runSdlcReview(projectID, runID string, headless bool, agentOverride string, turnLanded *bool, stdout, stderr io.Writer) int {
	resolved, code := resolveSDLCRunSlug("sdlc review", projectID, runID, stdout, stderr)
	if code != 0 {
		return code
	}
	runID = resolved
	if err := requireBuildCanvases(projectID, runID, "review"); err != nil {
		moePrintf(stderr, "%v\n", err)
		return 1
	}
	return runStageSession(projectID, runID, "review",
		stageSessionOpts{
			ValidateEntry:          sdlcSessionEntry,
			NeedsSandbox:           true,
			EnforceSandboxBoundary: true,
			BoundaryAllowsCommits:  true,
			Headless:               headless,
			CanvasSkeleton:         reviewCanvasSkeleton,
			Agent:                  agentOverride,
			ExtraStagePaths:        reviewStagePaths,
			turnLanded:             turnLanded,
		}, stdout, stderr)

}

// openSdlcStage routes the chain prompt's cascade driver
// (`!` / `!<stage>` / `!!` / `!!!`) and the cascade's pre-push iteration to
// the right per-stage helper, headless. Knowing the stage names
// statically (sdlc has three headlessable stages — push is not one
// of them) is what lets a
// switch beat a registry: the alternative is a typed-CLI re-entry
// via `cmd.Run` with a flag prepended, which is the pattern the run
// that removed `--one-shot` set out to retire.
//
// push deliberately has no case here. The cascade's yolo branch ships
// via pushCmd.Run with no flags, and runPushTyped owns the shared
// synthesis preflight before either ship path. An unexpected
// stage="push" call surfaces as the default branch's error rather
// than silently routing somewhere wrong.
//
// Declared as a var and assigned in init() so the static reference
// chain promptStageNextStage → openSdlcStage → openSdlcDesign →
// runStageSession (a var whose initializer reaches back through
// promptNextStage) stays clear of Go's package init-order cycle
// checker. Closing the loop with a direct func declaration tipped
// it into an init-cycle error; the var has no initializer
// expression for the checker to follow.
var openSdlcStage func(stage, projectID, runID string, headless bool, stdout, stderr io.Writer) int

func init() {
	openSdlcStage = func(stage, projectID, runID string, headless bool, stdout, stderr io.Writer) int {
		// Chain / cascade entry: no per-call --agent override. The run's
		// persisted agent (from run.json) takes over inside
		// runStageSession. Every cascade path is headless now — the
		// dispatcher always passes headless=true — so `!` / `!<stage>` /
		// `!!` / `!!!` all run `claude -p`.
		switch stage {
		case "design":
			return openSdlcDesign(projectID, runID, headless, "", stdout, stderr)
		case "build":
			return openSdlcBuild(projectID, runID, headless, "", stdout, stderr)
		case "review":
			return openSdlcReview(projectID, runID, headless, "", stdout, stderr)
		default:
			moePrintf(stderr, "sdlc: openSdlcStage: unknown stage %q\n", stage)
			return 1
		}
	}
	registerCascadeDispatcher("sdlc", func(stage, projectID, runID string, headless bool, stdout, stderr io.Writer) int {
		return openSdlcStage(stage, projectID, runID, headless, stdout, stderr)
	})
}

const designCanvasSkeleton = `# Design

## Gate

` + "```json" + `
{"status":"blocked"}
` + "```" + `

## Problem

(agent fills: the failure or unmet need)

## Decision

(agent fills: the approach and its tradeoffs)

## Scope

(agent fills: included and excluded work)

## Verification

(agent fills: concrete acceptance checks)

## Open questions

(agent fills: decisions, named probes or safely parked unknowns)
`

const reviewCanvasSkeleton = `# Review

## Gate

` + "```json" + `
{"status":"blocked"}
` + "```" + `

Allowed values: "ready" or "blocked". Use "blocked" only for a known correctness, scope, maintainability, or reviewability problem that should stop the cascade. When another build round won't clear it, use ` + "`" + `{"status":"blocked","escalate":true,"reason":"Retrying a timed-out publish can send the same invoice twice."}` + "`" + ` with a short plain-text reason naming this round's blocker or the operator decision. The cascade puts that reason in its question. Non-blocking observations that shape verification can be recorded under Findings while leaving status "ready". Out-of-scope work worth doing later is filed as a new run. A ready gate may also carry ` + "`" + `"serves":"<project>/<intent>"` + "`" + ` naming the one open intent this run serves (the harness links the run; you may update that intent's status.md in the same turn) and ` + "`" + `"chores":["<name>"]` + "`" + ` naming judged chores whose ` + "`" + `when` + "`" + ` this change satisfies (the harness opens them and appends them to the docket).

## Findings

(agent fills: blocking correctness, scope, maintainability, or reviewability issues; empty only when status is "ready".)

## Rounds

(agent fills: one line per completed review round, oldest first — round number, reviewed commit, blocking finding count, class names. Keep earlier rounds' lines; append this round's.)

## Evidence Reviewed

(agent fills: design and build canvases, diff ranges, commands or tests read/run)

## Fixes applied

(agent fills: one row per in-place fix, naming what/why plus the check re-run; empty if none)

## Followups filed

(agent fills: one row per run this run filed — ` + "`slug`" + ` — why it's deferred; or an explicit "None — every finding was fixed in place, blocks the gate, or wasn't worth deferring.")
`

// buildCodeSkeleton seeds content/code.md. Every `## ` section in a
// directory-form canvas must be filled before the file counts as
// stamped, so the skeleton seeds only the sections that must be filled;
// anything optional is the agent's to add.
const buildCodeSkeleton = `# Code

## Gate

` + "```json" + `
{"status":"blocked"}
` + "```" + `

Allowed values: "ready", "blocked" or "close". Stamp "ready" only when this file is complete for the current revision. Use "close" when the run should not proceed at all (the change already landed, the premise is falsified) — say why above the gate.

## What changed

(agent fills: the resulting behavior and the important implementation decisions; for a broad change, account for each design requirement and point at its evidence in test.md)

## PR draft

(agent fills: title, then a body whose first two paragraphs say what changed, why, and what to look at first)

## Test plan

(agent fills: the production paths that prove the change, including recovery — bullets, not a template)
`

// buildTestSkeleton seeds content/test.md: the verification evidence
// review reads. Its two sections are the anti-theater floor — a ready
// gate over an unfilled skeleton does not count as tested.
const buildTestSkeleton = `# Test

## Gate

` + "```json" + `
{"status":"blocked"}
` + "```" + `

Allowed values: "ready" or "blocked". Use "blocked" for known failures or unresolved issues that should halt the run; do not block merely because some surfaces are explicitly listed under "What wasn't verified".

When the run deliberately ships no project-repo change — bureaucracy-only work, so the sandbox is clean and moe/<run> has zero commits ahead of the default branch — write {"status":"ready","ship":"none"} instead; push then closes the run rather than refusing that there is nothing to push.

## What was verified

(agent fills: the tested source revision, commands run and their results, production paths exercised end-to-end - cite and quote)

## What wasn't verified

(agent fills: skipped surfaces + why - needs human eye, needs prod-shaped data, out of scope. "Nothing - automated tests cover the change" is acceptable for pure-backend work.)
`

// requireDesignCanvas refuses the build stage when the run's design
// canvas is missing or empty. The fail-loud invariant the design twin
// records on the commit side carries into the read side: build can't
// drive against a design that was never opened. Applies to both
// interactive and headless paths so an operator skipping straight to
// `sdlc build` on a fresh run gets the same error either way.
func requireDesignCanvas(projectID, runID string) error {
	return requirePriorCanvas(projectID, runID, "design", "build")
}

// requireBuildCanvases is the analogue for review: refuse to open a
// review when either declared build canvas is missing or empty. Review
// reads design, both build canvases and the diff; judging one without
// the other is the split ownership build exists to end. Whether the
// canvases are stamped is the gate's question, asked when the run
// advances — this only refuses a review with nothing to read.
func requireBuildCanvases(projectID, runID, currentStage string) error {
	cwd, err := os.Getwd()
	if err != nil {
		return err
	}
	root, err := bureaucracy.Find(cwd, os.Getenv)
	if err != nil {
		return err
	}
	if _, err := run.Canvases(root, projectID, runID, "build"); err != nil {
		return fmt.Errorf("build canvases: %w", err)
	}
	for _, f := range stageCanvasFiles(sdlcWorkflow, "build") {
		info, err := os.Stat(filepath.Join(root, run.ContentFilePath(projectID, runID, "build", f.Name)))
		if err != nil || info.Size() == 0 {
			return fmt.Errorf("build canvas %s missing — run `moe sdlc build %s/%s` before `moe sdlc %s`",
				f.Name, projectID, runID, currentStage)
		}
	}
	return nil
}

// requirePriorCanvas reads the prior stage's canvas and bails with a
// pointer at the verb the operator needs to run first.
//
// Two failure modes, both fatal at this gate:
//
//  1. The canvas is missing or empty on disk — the prior stage was
//     never opened. Same shape today's check covers; kept as a cheap
//     early-out before reaching for git.
//  2. The canvas at HEAD is byte-identical to the kickoff commit's
//     blob — the prior stage was opened but the agent never wrote
//     to the canvas (or someone reverted it back to the seed). This
//     is the cascade footgun the design twin records: a `!!` / `!!!` after
//     a no-op session would otherwise dispatch the next stage
//     against an unchanged stub.
//
// Defense in depth: session.Close has its own gate that refuses to
// fast-forward an unchanged canvas, but operators can also commit
// directly via `git commit` outside sessions, so the read-side gate
// has to stand on its own.
func requirePriorCanvas(projectID, runID, priorStage, currentStage string) error {
	cwd, err := os.Getwd()
	if err != nil {
		return err
	}
	root, err := bureaucracy.Find(cwd, os.Getenv)
	if err != nil {
		return err
	}
	canvasRel := run.ContentPath(projectID, runID, priorStage)
	canvas := filepath.Join(root, canvasRel)
	info, err := os.Stat(canvas)
	if err != nil || info.Size() == 0 {
		return fmt.Errorf("%s canvas missing — run `moe sdlc %s %s/%s` before `moe sdlc %s`",
			priorStage, priorStage, projectID, runID, currentStage)
	}
	// Compare the blob at HEAD to the blob at the canvas's kickoff
	// commit. The check only fires when the kickoff was a run open
	// (MoE-Kind: open) — i.e. run.New seeded the canvas via SeedDocs.
	// When the canvas's first commit is a work turn (no SeedDocs path),
	// the "first content was an agent edit" case isn't a meaningful
	// failure — there's no stub to be unchanged from.
	kickoffSHA, kickoffKind, err := canvasKickoffCommit(root, canvasRel)
	if err != nil || kickoffSHA == "" {
		return nil
	}
	if kickoffKind != trailers.KindOpen {
		return nil
	}
	headBlob, headErr := git.RevParse(root, "HEAD:"+canvasRel)
	kickoffBlob, kickoffBlobErr := git.RevParse(root, kickoffSHA+":"+canvasRel)
	if headErr != nil || kickoffBlobErr != nil {
		return nil
	}
	if headBlob == kickoffBlob {
		return fmt.Errorf("%s canvas unchanged from kickoff — run `moe sdlc %s %s/%s` and write to the canvas before `moe sdlc %s`",
			priorStage, priorStage, projectID, runID, currentStage)
	}
	return nil
}

// checkSandboxBoundary refuses to close a stage that sets
// EnforceSandboxBoundary (design, chat) when the project sandbox has
// moved past the snapshot taken
// at stage open. stageDoc is the stage's doc name (e.g. "design",
// "frame"), used to attribute the refusal. Two failure modes; either
// trips the gate:
//
//  1. HEAD has advanced — the agent committed to the project repo
//     during the stage. The spike-as-handoff path the design closed
//     off. Skipped when entryHEAD is empty: a commits-allowed stage
//     (review, via BoundaryAllowsCommits) leaves no snapshot, so the
//     agent may land in-place fixes on the run branch.
//  2. `git status` shows any modified, added, or deleted tracked
//     file — the agent left dirty work behind. Untracked files are
//     deliberately allowed; the agent is free to scribble outside
//     the tracked set. This leg runs in both modes — a commits-allowed
//     stage that half-fixes and leaves the tree dirty still refuses,
//     with commit-or-discard advice instead of the strict don't-touch
//     wording.
//
// Caller writes the canvas commit first and then runs this; a failure
// here returns a non-zero exit (suppressing the cascade) but the
// canvas changes are already preserved on the session branch.
//
// Hooks-side contract: project dev-env hooks (under
// `projects/<project>/hooks/dev-env.d/*`) must leave tracked files
// in the project repo alone — they should write to MOE_DEV_TMPDIR /
// MOE_HOME or other extern locations. A hook that mutates the work
// tree would false-positive this check.
func checkSandboxBoundary(clonePath, entryHEAD, stageDoc string) error {
	currentHEAD, err := git.HEAD(clonePath)
	if err != nil {
		return fmt.Errorf("sandbox boundary: read HEAD: %w", err)
	}
	if entryHEAD != "" && currentHEAD != entryHEAD {
		return fmt.Errorf(
			"sandbox HEAD advanced during %s (was %s, now %s); %s must not commit to the project repo — reset the sandbox and re-run",
			stageDoc, git.ShortSHA(entryHEAD), git.ShortSHA(currentHEAD), stageDoc)
	}
	entries, err := git.Status(clonePath)
	if err != nil {
		return fmt.Errorf("sandbox boundary: git status: %w", err)
	}
	var dirty []string
	for _, e := range entries {
		// Everything that isn't untracked is a tracked-file change
		// that the stage is contracted not to leave behind.
		if e.Untracked() {
			continue
		}
		dirty = append(dirty, e.XY+" "+e.Path)
	}
	if len(dirty) > 0 {
		if entryHEAD == "" {
			// Commits-allowed mode (review): the stage may land
			// in-place fixes, so the advice is commit-or-discard, not
			// don't-touch.
			return fmt.Errorf(
				"sandbox has uncommitted tracked-file changes (%s must commit each in-place fix or discard it before exit):\n  %s\ncommit or reset the sandbox and re-run",
				stageDoc, strings.Join(dirty, "\n  "))
		}
		return fmt.Errorf(
			"sandbox has uncommitted tracked-file changes (%s must not modify the project repo):\n  %s\nreset the sandbox and re-run",
			stageDoc, strings.Join(dirty, "\n  "))
	}
	return nil
}

// canvasKickoffCommit returns the SHA and MoE-Kind of the first commit
// that added canvasRel. `git log --diff-filter=A -- <path>` lists adds
// newest-first; the last line is the original add. Returns "", "" with
// nil error if the path has no add in history (an untracked canvas), so
// the caller can decide what to do without disambiguating "no history"
// from "git failed".
func canvasKickoffCommit(root, canvasRel string) (sha, kind string, err error) {
	out, err := git.Output(root, "log", "--diff-filter=A",
		"--format=%H %(trailers:key=MoE-Kind,valueonly,separator=%x2C)", "--", canvasRel)
	if err != nil {
		return "", "", err
	}
	lines := strings.Split(strings.TrimSpace(out), "\n")
	last := lines[len(lines)-1]
	if last == "" {
		return "", "", nil
	}
	sha, kind, _ = strings.Cut(last, " ")
	return sha, kind, nil
}

// Pushed runs remain editable for PR iteration and CI repair.
func sdlcSessionEntry(md *run.Metadata) error {
	if md.Workflow == sdlcWorkflow && run.StatusAllowsPush(md.Status) {
		return nil
	}
	return fmt.Errorf("run %s/%s is %s (%s); retry or reopen before entering sdlc", md.Project, md.ID, md.Status, md.Workflow)
}
