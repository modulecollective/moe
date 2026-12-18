package cli

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/modulecollective/moe/internal/git"
	"github.com/modulecollective/moe/internal/project"
	"github.com/modulecollective/moe/internal/push"
	"github.com/modulecollective/moe/internal/repolock"
	"github.com/modulecollective/moe/internal/run"
	"github.com/modulecollective/moe/internal/sync"
	"github.com/modulecollective/moe/internal/trailers"
)

// pushCommand builds the `push` facade for a workflow. Same shape as
// reflectCommand — the factory closes over the workflow
// name so the Usage closure can render a runnable banner instead of a
// `<wf>` placeholder. runPushTyped itself stays workflow-agnostic: it
// loads the run, reads md.Workflow, and threads it into the per-call
// messages that need it. The wrapper reports terminal cleanup errors and
// returns the exit code. Cascades consume the typed outcome themselves.
func pushCommand(workflow string) *command {
	return &command{CLIOnly: true,
		Name:    "push",
		Summary: "ship the run's code branch by the project's ship route (--pr / --merge to override)",
		Run: func(args []string, stdout, stderr io.Writer) int {
			code, err := runPushTyped(workflow, args, stdout, stderr)
			if cleanup, ok := errors.AsType[*terminalCleanupError](err); ok {
				moePrintf(stderr, "run %s/%s is %s; %s\n", cleanup.Project, cleanup.Run, cleanup.Status, terminalCleanupReport(cleanup))
			}
			return code
		},
		argKind: argProjectRun,
	}
}

const branchPrefix = "moe/"

var headlessPushGitTimeout = 60 * time.Second

type pushRunOptions struct {
	Headless bool
	// A cascade shares this context across its ship attempts.
	shipContext context.Context
	// CI repair supplies its observed PR. A cascade starts with an empty
	// pin and keeps the observation across its retry after hook recovery.
	prPin *pushPRPin
}

type pushPRPin struct {
	url  string
	head string
}

func pushInterrupted(ctx context.Context, stderr io.Writer) bool {
	if ctx.Err() == nil {
		return false
	}
	moePrintln(stderr, "push: interrupted")
	return true
}

func pushErrorCode(err error) int {
	if errors.Is(err, context.Canceled) {
		return exitInterrupted
	}
	return 1
}

func transferOutcomeUnknown(err error) bool {
	return errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded)
}

// pushDeferredError is the typed value runPushTyped returns when the
// pre-push gate hit a conflict or hook failure and pushed control to
// a fresh build session instead of shipping. The recovery session's
// own exit is propagated as the int return — non-zero if the agent
// gave up, zero if it resolved cleanly — but the typed error rides
// alongside so the caller can tell "push handed off" apart from
// "push shipped." The cascade reads this to render
// `push deferred to recovery (rebase conflict) — stopped` instead of
// claiming a ship that never happened.
//
// Recovery is "rebase-conflict", "merge-replay" or "hook-failure". Project and Run
// echo the run the deferral fired on, so callers logging this don't
// have to plumb the metadata separately.
type pushDeferredError struct {
	Recovery string
	Project  string
	Run      string
	// recoveryPark carries a landed gate verdict alongside the recovery exit.
	recoveryPark string
}

func (e *pushDeferredError) Error() string {
	return fmt.Sprintf("push deferred to recovery (%s) for %s/%s", e.Recovery, e.Project, e.Run)
}

// pushCanvasSkeleton is the fixed structural shape every synthesized
// push canvas opens with. The `## PR body` section is what lands on an
// actual PR; fast-forward merge writes a deterministic note instead of
// running synthesis.
const pushCanvasSkeleton = `# Push

## PR body

(agent fills: the final PR body — what the reviewer reads on the PR)

## Ship readiness

(agent fills: two or three sentences — what was verified, what wasn't, why this is ready to ship; or what's blocking)

## Conflicts surfaced

(agent fills: disagreements among the build and review canvases; empty if they agree)
`

// runPushTyped ships the sandbox branch by one of two routes, chosen
// by `--pr` / `--merge` or, with neither, by the project's ship setting
// (`moe project ship`: merge for new registrations, pr if absent).
//
// The PR route pushes the branch, opens (or re-uses) a PR, marks the run
// `pushed` and keeps the sandbox; a pushed run later reconciles to
// merged/closed via `moe sync`. The merge route fast-forwards the target
// repo's default branch to include moe/<run>, deletes the remote branch,
// drops the sandbox clone, and marks the run `merged`.
//
// Idempotent on terminal runs: rerunning after a merged/closed run is
// a no-op that prints the terminal state and exits 0 — unless the
// merge's record commit was stranded, in which case the re-run
// finishes it (resumeMergeRecord) before settling into that no-op.
//
// Returns (exitCode, error). The exit code is what `moe sdlc push`
// hands back to the shell: 0 on a real ship; 0 on a recovery session
// that exited cleanly; non-zero on any other failure. The error is
// a *pushDeferredError when recovery took over, or a
// *terminalCleanupError when the terminal record committed and releasing
// the workspace failed. The caller reports the terminal cleanup error.
// The explicit push command also returns a synthesis agent's process exit
// status to the shell.
func runPushTyped(workflow string, args []string, stdout, stderr io.Writer) (int, error) {
	code, err := runPushTypedWithOptions(workflow, args, pushRunOptions{}, stdout, stderr)
	if agentExit, ok := errors.AsType[*pushSynthesisAgentError](err); ok {
		return agentExit.code, nil
	}
	return code, err
}

func runPushTypedWithOptions(workflow string, args []string, opts pushRunOptions, stdout, stderr io.Writer) (int, error) {
	fs := flag.NewFlagSet(workflow+" push", flag.ContinueOnError)
	fs.SetOutput(stderr)
	prFlag := fs.Bool("pr", false, "open a PR instead of fast-forward merging to the default branch")
	mergeFlag := fs.Bool("merge", false, "fast-forward merge to the default branch instead of opening a PR")
	forceReview := fs.Bool("force", false, "allow this shipment with a blocked review")
	fs.Usage = func() {
		moePrintf(stderr, "usage: moe %s push [--force] [--pr|--merge] <project>/<run>\n", workflow)
		moePrintln(stderr, "")
		moePrintln(stderr, "The route defaults to the project's ship setting (`moe project ship`),")
		moePrintln(stderr, "which is `pr` unless the project says otherwise.")
		moePrintln(stderr, "")
		moePrintln(stderr, "--pr:    push moe/<run> and open (or re-use) a PR; keep the working tree.")
		moePrintln(stderr, "--merge: push moe/<run>, fast-forward-merge it into the target repo's default")
		moePrintln(stderr, "         branch, delete the remote branch, and remove the private clone")
		moePrintln(stderr, "         or release the bound named workspace, retaining its directory.")
		moePrintln(stderr, "--force: allow this shipment with a blocked review. Run holds and pre-push checks still apply.")
	}
	if err := fs.Parse(reorderFlags(fs, args)); err != nil {
		return 2, nil
	}
	if *prFlag && *mergeFlag {
		moePrintf(stderr, "moe %s push: --pr and --merge pick opposite routes; give at most one\n", workflow)
		return 2, nil
	}
	if fs.NArg() != 1 {
		fs.Usage()
		return 2, nil
	}
	projectID, runID, err := splitProjectRun(fs.Arg(0))
	if err != nil {
		moePrintf(stderr, "moe %s push: %v\n", workflow, err)
		return 2, nil
	}

	ctx := context.Background()
	if opts.Headless {
		ctx = opts.shipContext
		if ctx == nil {
			var stop context.CancelFunc
			ctx, stop = watchTermination()
			defer stop()
		}
	}

	if workflow == "sdlc" {
		resolved, code := resolveSDLCRunSlug(workflow+" push", projectID, runID, stdout, stderr)
		if code != 0 {
			return code, nil
		}
		runID = resolved
	}

	root, err := findRoot(stderr)
	if err != nil {
		return 1, nil
	}

	// Own the run before any source, ref or remote mutation and keep it
	// through cleanup: a check at cleanup alone would come after the
	// remote ship. Borrowed when the push is the owning prompt's choice.
	releaseRun, ok := ownRunForVerb(root, projectID, runID, stderr)
	if !ok {
		return 1, nil
	}
	defer releaseRun()

	md, err := readOwnedRunState(heldRun(root, projectID, runID), true, nil)
	if err != nil {
		moePrintf(stderr, "%v\n", err)
		return 1, nil
	}

	if pin := opts.prPin; pin != nil && pin.url != "" {
		idx, err := run.BuildJournalIndex(root)
		if err != nil || md.Status != run.StatusPushed || idx.PRURL[projectID+"/"+runID] != pin.url || *mergeFlag {
			moePrintln(stderr, "push: run or its recorded PR changed; refusing ship")
			return 1, nil
		}
	}
	// A failed PR record happens after GitHub accepted the PR, either
	// before the push-pr window opened (run.json still in_progress, root
	// clean) or inside it (run.json pushed, uncommitted). Finish that
	// exact owed record before route selection or any sandbox / GitHub
	// work, preserving the consent trailer from the walk that actually
	// shipped it. Terminal statuses never resume a PR marker.
	if run.StatusAllowsPush(md.Status) {
		if pending, ok := loadPRRecordPending(root, md, stderr); ok {
			return resumePRRecord(root, md, pending, stdout, stderr), nil
		}
	}

	// Terminal statuses short-circuit before touching the sandbox — the
	// clone is expected to be gone for `merged`, and for `closed` the
	// run is archived. Mirror today's "existing PR" idempotency.
	switch md.Status {
	case run.StatusMerged:
		// A merge whose record commit failed lands here too: run.json
		// says merged, but nothing was committed, so `already merged`
		// would be a lie with no SHA to print. mergePath leaves the
		// built record behind for exactly this — finish it instead.
		if pending, ok := loadMergeRecordPending(root, md, stderr); ok {
			return resumeMergeRecord(ctx, root, md, pending, stdout, stderr)
		}
		if sha := push.MergedSHA(root, md.Project, md.ID); sha != "" {
			moePrintf(stdout, "already merged at %s\n", git.ShortSHA(sha))
		} else {
			moePrintln(stdout, "already merged")
		}
		return 0, nil
	case run.StatusClosed:
		moePrintln(stdout, "already closed")
		return 0, nil
	}

	// Ship admission: every route into a ship — the bare verb, a
	// cascade, a finish, a CI repair — passes here, so a hold stops it
	// before any sandbox, hook or remote work. The owed record
	// commits above are past this on purpose: their remote update has
	// already happened, and settling it is not further work.
	if pushInterrupted(ctx, stderr) {
		return exitInterrupted, nil
	}
	if code := controlCheckpoint(root, md, "push", stderr); code != 0 {
		return code, nil
	}
	if err := clearPendingPushSynthesis(root, md); err != nil {
		moePrintf(stderr, "%v\n", err)
		return 1, nil
	}

	var requiredPR pushPRPin
	if pin := opts.prPin; pin != nil {
		if pin.url == "" && md.Status == run.StatusPushed {
			observed, err := observeRecordedPushPR(root, md)
			if pushInterrupted(ctx, stderr) {
				return exitInterrupted, nil
			}
			if err != nil {
				moePrintf(stderr, "push: %v\n", err)
				return 1, nil
			}
			*pin = observed
		}
		requiredPR = *pin
	}

	pj, err := project.Load(root, md.Project)
	if err != nil {
		moePrintf(stderr, "%v\n", err)
		return 1, nil
	}

	// One route seam for every entry. A flag is an explicit override;
	// with neither, the project's standing ship setting decides — so a
	// bare `moe <wf> push`, a `!!` cascade and a heartbeat ride all land
	// the same way, and the operator sets that way once per project
	// instead of remembering a flag per ship.
	forcePR := *prFlag || requiredPR.url != ""
	openPR := project.ShipOf(pj) == project.ShipPR
	if forcePR {
		openPR = true
	}
	if *mergeFlag {
		openPR = false
	}

	if err := checkBuildContent(root, md); err != nil {
		moePrintf(stderr, "%v\n", err)
		return 1, nil
	}
	if err := checkProposedStylesheet(root, md); err != nil {
		moePrintf(stderr, "%v\n", err)
		return 1, nil
	}

	shipNone, err := testGateShipNone(root, md)
	if err != nil {
		moePrintf(stderr, "push: invalid test gate for %s/%s (build test.md): %v\n", md.Project, md.ID, err)
		return 1, nil
	}
	if !shipNone {
		reviewPath := filepath.Join(root, run.ContentPath(md.Project, md.ID, "review"))
		review, err := os.ReadFile(reviewPath)
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			moePrintf(stderr, "push: read review canvas: %v\n", err)
			return 1, nil
		}
		gate, gateErr := parseStageGate(string(review), "review", "")
		if gateErr != nil && !errors.Is(gateErr, errNoStageGate) {
			moePrintf(stderr, "push: invalid review gate for %s/%s: %v\n", md.Project, md.ID, gateErr)
			return 1, nil
		}
		if gate.Status == "blocked" && !*forceReview {
			route := ""
			if forcePR {
				route = " --pr"
			} else if *mergeFlag {
				route = " --merge"
			}
			moePrintf(stderr, "push: review is blocked for %s/%s. To ship with this verdict, run `moe %s push --force%s %s/%s`\n",
				md.Project, md.ID, md.Workflow, route, md.Project, md.ID)
			return 1, nil
		}
	}

	clonePath, err := sandboxClonePath(root, md)
	if err != nil {
		moePrintf(stderr, "%v\n", err)
		return 1, nil
	}
	branch := branchPrefix + md.ID
	// A clone left mid-rebase can only have come from a recovery turn
	// that resolved a conflict but couldn't finalize `git rebase
	// --continue` (codex-rebase-weirdness). EnsureRebasedOntoDefault is
	// about to re-run and would fail confusingly against that state, and
	// CheckCleanWorkTree would misread the staged resolution as an
	// uncommitted-edit lapse. Catch it first and hand the operator the
	// exact unblock — you can't stash out of a mid-rebase, so the only
	// moves are finish it or abort it. A probe that can't answer reads as
	// not mid-rebase and falls through to the clean-tree check.
	if paused, _ := git.RebaseInProgress(clonePath); paused {
		moePrintf(stderr, `push: sandbox clone is mid-rebase — a previous rebase stopped at a conflict and was never finished
       sandbox: %s
       finish it: GIT_EDITOR=true git -C %s rebase --continue   (resolve any remaining conflicts and `+"`git add`"+` them first)
       or abort:  git -C %s rebase --abort                       (discards the in-progress rebase; re-run `+"`moe %s push %s/%s`"+` to retry)
`, clonePath, clonePath, clonePath, md.Workflow, md.Project, md.ID)
		return 1, nil
	}
	if err := push.CheckCleanWorkTree(clonePath, pushRerunCommand(md)); err != nil {
		moePrintf(stderr, "%v\n", err)
		return 1, nil
	}
	if err := recordConversationLaunchAdmission(root, md, "push", ""); err != nil {
		moePrintf(stderr, "conversation launch admission: %v\n", err)
		return 1, nil
	}
	remoteGit := push.RemoteGit{}
	if opts.Headless {
		remoteGit = push.RemoteGit{Context: ctx, Timeout: headlessPushGitTimeout}
	}
	// A bureaucracy-only run can close once its branch is verified.
	// Both ship routes bypass origin setup, rebase, hooks and publication.
	if shipNone {
		if requiredPR.url != "" {
			moePrintln(stderr, "push: test declares no ship; keeping the existing PR")
			return 1, nil
		}
		if code := verifyNoShipBranch(md, pj, remoteGit, clonePath, branch, stderr); code != 0 {
			return code, nil
		}
		if pushInterrupted(ctx, stderr) {
			return exitInterrupted, nil
		}
		return closeNoShipRun(root, md, branch, stdout, stderr)
	}
	if err := push.CheckBranchHasCommits(clonePath, branch, pj.DefaultBranch, pushRerunCommand(md)); err != nil {
		moePrintf(stderr, "%v\n", err)
		return 1, nil
	}
	remote, err := pj.RegisteredRemote()
	if err != nil {
		moePrintf(stderr, "push: %v\n", err)
		return 1, nil
	}
	if err := push.EnsureOrigin(clonePath, remote); err != nil {
		moePrintf(stderr, "%v\n", err)
		return 1, nil
	}

	hooks := hookEnv{
		Project:      md.Project,
		Run:          md.ID,
		Document:     "push",
		Workflow:     md.Workflow,
		Sandbox:      clonePath,
		Bureaucracy:  root,
		TargetBranch: pj.DefaultBranch,
		remoteGit:    remoteGit,
	}

	// The pre-push hooks (rebase-onto-default builtin, then the project's
	// lint/build/test scripts) vet the exact tree about to be ff-pushed.
	// That vetting takes minutes, and origin's default can advance inside
	// the window — a concurrent cascade's merge — leaving the ff-push
	// rejected server-side. When that happens the fix is purely
	// mechanical: rebase onto the new origin, re-vet, push again. Re-enter
	// at the hooks (not the ff-push) so the rebase builtin re-fetches and
	// the scripts re-vet the newly rebased tree; a conflict on a retry's
	// rebase flows into the same chain-back recovery as the first pass.
	// Bounded so a persistent rejection the probe misjudges can't spin
	// forever; the DefaultAdvanced probe gates each retry to the one cause
	// a retry can fix.
	for attempt := 1; ; attempt++ {
		if pushInterrupted(ctx, stderr) {
			return exitInterrupted, nil
		}
		// A retry is another ship attempt: nothing reached the remote on
		// the rejected one, so a control that arrived meanwhile stops it.
		if attempt > 1 {
			if code := controlCheckpoint(root, md, "push retry", stderr); code != 0 {
				return code, nil
			}
		}
		if err := runHooks(root, hookEventPrePush, hooks, stdout, stderr); err != nil {
			if ctx.Err() != nil {
				moePrintf(stderr, "%v\n", err)
				return exitInterrupted, nil
			}
			if conflict, ok := errors.AsType[*push.RebaseConflictError](err); ok {
				moePrintf(stderr, "%v\n", conflict)
				code, derr := openCodeSessionForRebaseConflict(md, conflict, opts.Headless, stdout, stderr)
				return code, derr
			}
			if replay, ok := errors.AsType[*push.LinearReplayError](err); ok {
				moePrintf(stderr, "%v\n", replay)
				code, derr := openCodeSessionForLinearReplay(md, replay, opts.Headless, stdout, stderr)
				return code, derr
			}
			if fail, ok := errors.AsType[*hookFailure](err); ok {
				moePrintf(stderr, "%v\n", fail)
				code, derr := openCodeSessionForHookFailure(md, fail, opts.Headless, stdout, stderr)
				return code, derr
			}
			moePrintf(stderr, "%v\n", err)
			return 1, nil
		}

		// When origin already has moe/<run> (a prior `--pr` cycle, a
		// re-run after an agent-side rebase resolved a conflict, or an
		// earlier retry attempt in this same loop), the upcoming push may
		// not be a fast-forward — the local branch's history could differ
		// from origin's. Force-with-lease is harmless when the two match
		// and refuses to overwrite a concurrent update when they don't.
		// Skip when origin has no copy of the branch: the first push is a
		// plain push with -u to establish tracking.
		force, err := remoteGit.OriginHasBranch(clonePath, branch)
		if err != nil {
			moePrintf(stderr, "%v\n", err)
			return pushErrorCode(err), nil
		}

		if requiredPR.url != "" {
			p := gatherPRChecks(md.Project+"/"+md.ID, requiredPR.url)
			if p.Error != "" || p.State != "OPEN" || p.Head != requiredPR.head {
				moePrintf(stderr, "push: PR %s moved or is unavailable/closed; refusing ship (%s)\n", requiredPR.url, p.Error)
				return 1, nil
			}
		}
		if pushInterrupted(ctx, stderr) {
			return exitInterrupted, nil
		}
		if err := remoteGit.PushBranch(clonePath, branch, remote, force, stdout, stderr); err != nil {
			moePrintf(stderr, "%v\n", err)
			if transferOutcomeUnknown(err) {
				route := "merge"
				if openPR {
					route = "PR"
				}
				moePrintf(stderr, "       origin ref refs/heads/%s may have updated; inspect it before retrying the %s route\n", branch, route)
			}
			return pushErrorCode(err), nil
		}
		// Pin the run's review now that the branch is on the remote and
		// its base still reads as one. Both routes later move the clone's
		// origin/<default> to or past the tip — the merge route's
		// ff-push, or a stage-open freshen after a PR merged as a merge
		// commit — and from then on the branch has nothing past its base,
		// so the release keeps these pins instead of taking its own.
		pinRunReview(root, md, clonePath, stderr)

		if openPR {
			if pushInterrupted(ctx, stderr) {
				return exitInterrupted, nil
			}
			// What just reached the remote, read before synthesis so
			// nothing can move the branch in between. The heartbeat merges
			// only this recorded head.
			shipped, err := git.RevParse(clonePath, "refs/heads/"+branch)
			if err != nil {
				moePrintf(stderr, "push: read shipped head of %s: %v\n", branch, err)
				return 1, nil
			}
			// The PR route never ff-pushes, so there's no advance race
			// and no retry — this returns out of the loop on the first
			// pass.
			if code, err := synthesizePublishedPR(root, md, clonePath, shipped, stdout, stderr); code != 0 {
				return code, err
			}
			return openPRPath(ctx, root, md, pj, branch, shipped, requiredPR.url, stdout, stderr), nil
		}

		code, err := mergePath(ctx, root, md, pj, remoteGit, clonePath, branch, stdout, stderr)
		if errors.Is(err, errFFRetryable) {
			if attempt < maxPushAttempts {
				moePrintf(stdout, "origin/%s advanced during checks — rebasing and retrying (attempt %d/%d)\n",
					pj.DefaultBranch, attempt+1, maxPushAttempts)
				continue
			}
			moePrintf(stderr, "       origin/%s advanced during checks on all %d attempts — re-run `moe %s push %s/%s`\n",
				pj.DefaultBranch, maxPushAttempts, md.Workflow, md.Project, md.ID)
			return code, nil
		}
		return code, err
	}
}

// maxPushAttempts bounds the rebase→checks→ff-push retry loop. Origin's
// default advancing mid-push is a concurrent merge landing; three total
// attempts absorb the realistic contention while capping the work a
// misjudged persistent rejection could spin into.
const maxPushAttempts = 3

// errFFRetryable is the sentinel mergePath returns alongside a non-zero
// exit when an ff-push was rejected *because origin's default branch
// advanced* during the pre-push checks — the one ff failure a retry can
// fix. runPushTypedWithOptions's loop reads it to decide whether to loop
// back through the hooks. Other outcomes pass directly to the caller.
var errFFRetryable = errors.New("ff-push rejected: origin default advanced during checks")

// verifyNoShipBranch requires evidence that the run has no commits to ship.
// An unknown count holds the run because closing can reclaim its sandbox.
func verifyNoShipBranch(md *run.Metadata, pj *project.Metadata, remoteGit push.RemoteGit, clonePath, branch string, stderr io.Writer) int {
	reportError := func(err error) int {
		moePrintf(stderr, "push: test gate declares `ship: none`, but %q's commit count could not be computed: %v\n", branch, err)
		moePrintf(stderr, "       after resolving the error, retry `moe %s push %s/%s`\n", md.Workflow, md.Project, md.ID)
		return pushErrorCode(err)
	}
	runRef := "refs/heads/" + branch
	exists, err := git.RefExists(clonePath, runRef)
	if err != nil {
		return reportError(fmt.Errorf("look up run ref %s: %w", runRef, err))
	}
	if !exists {
		return 0
	}
	// rev-list can silently ignore a range endpoint that names a blob.
	if _, err := git.ResolveCommit(clonePath, runRef); err != nil {
		return reportError(fmt.Errorf("resolve run ref %s: %w", runRef, err))
	}
	remote, err := pj.RegisteredRemote()
	if err != nil {
		return reportError(err)
	}
	tip, err := remoteGit.FetchRegisteredDefault(clonePath, remote, pj.DefaultBranch)
	if err != nil {
		return reportError(err)
	}
	ahead, err := git.AheadOf(clonePath, tip, runRef)
	if err != nil {
		return reportError(err)
	}
	if ahead > 0 {
		moePrintf(stderr, "push: test gate declares `ship: none`, but %q has %d commit(s) ahead of registered default branch %q\n", branch, ahead, pj.DefaultBranch)
		moePrintf(stderr, "       in the sandbox at %s, `git log %s..%s` lists them\n"+
			"       to ship them, remove `\"ship\":\"none\"` from build's test.md gate and re-run push\n"+
			"       to verify a no-ship close, re-run `moe %s build %s/%s`\n",
			clonePath, tip, runRef, md.Workflow, md.Project, md.ID)
		return 1
	}
	return 0
}

func closeNoShipRun(root string, md *run.Metadata, branch string, stdout, stderr io.Writer) (int, error) {
	reg, ok := lookupCloseRegistration(md.Workflow)
	if !ok {
		moePrintf(stderr, "push: %s has no close command, so a `ship: none` run has no terminal action\n", md.Workflow)
		return 1, nil
	}
	// The workflow's own close subject, extended so the journal reads
	// honestly at a glance: this close ended a run that shipped nothing,
	// not one the operator abandoned.
	subject := reg.subject + " — no ship: no project change"
	prepare, restoreStylesheet := stylesheetClosePreparation()
	if err := closeRunPrepared(root, md.Workflow, subject, reg.cleanup, prepare, md.Project, md.ID,
		stdout, stderr); err != nil {
		if _, cleanupFailed := errors.AsType[*terminalCleanupError](err); cleanupFailed {
			return 1, err
		}
		if !errors.Is(err, git.ErrCommitOutcomeUnknown) {
			restoreStylesheet(root)
		}
		moePrintf(stderr, "%v\n", err)
		return 1, nil
	}
	moePrintf(stdout, "no project change to ship — closed %s (test gate: ship none)\n", branch)
	return 0, nil
}

// init registers the ordered pre-push built-ins: rebase first, then
// dev-env refresh. Project scripts therefore vet the tree about to be
// pushed, and run with the env the refresh returns, so this run's
// committed dev-env.d edits reach them. Vetting the pre-rebase tree is
// how a stale call site against a sibling branch's API change slips
// past local hooks and breaks CI.
func init() {
	registerBuiltinHook(hookEventPrePush, builtinHook{
		Name: "rebase-onto-default",
		Run: func(env hookEnv, stdout, stderr io.Writer) (map[string]string, error) {
			branch := branchPrefix + env.Run
			return nil, env.remoteGit.EnsureRebasedOntoDefault(env.Sandbox, branch, env.TargetBranch, stdout)
		},
	})
	registerBuiltinHook(hookEventPrePush, builtinHook{
		Name: "dev-env",
		Run: func(env hookEnv, stdout, stderr io.Writer) (map[string]string, error) {
			md, err := run.Load(env.Bureaucracy, env.Project, env.Run)
			if err != nil {
				return nil, err
			}
			devEnv, err := setupRunEnvironment(heldRun(env.Bureaucracy, md.Project, md.ID), env.Sandbox, md, stdout, stderr)
			return devEnv, err
		},
	})
}

// openCodeSessionForRebaseConflict builds the rebase-specific chain-back
// kickoff for a fresh build session against the same run. It names the
// conflicting paths and the target branch, then propagate that session's
// exit code so a clean resolve-and-commit lets the workflow's chain prompt
// offer push next — same shape `moe <wf> build` already produces. Headless
// cascades pass headless=true so recovery runs as a one-shot turn instead
// of waiting in an interactive REPL with no operator on stdin. The second
// return is a *pushDeferredError marking the deferral so the cascade renders
// "deferred to recovery" instead of mistaking the recovery's clean exit for
// a successful ship.
//
// Overridable in tests.
var openCodeSessionForRebaseConflict = func(md *run.Metadata, conflict *push.RebaseConflictError, headless bool, stdout, stderr io.Writer) (int, error) {
	kickoff := buildRebaseConflictKickoff(md.Workflow, conflict)
	return openCodeRecoverySession(md, "rebase-conflict", headless, kickoff, stdout, stderr)
}

// buildRebaseConflictKickoff carries the aborted rebase's evidence into build.
func buildRebaseConflictKickoff(workflow string, c *push.RebaseConflictError) string {
	var b strings.Builder
	fmt.Fprintf(&b, "`moe %s push` hit conflicts rebasing %s onto origin/%s. The rebase was aborted. The sandbox is clean at the pre-rebase tip.\n\n",
		workflow, c.Branch, c.DefaultBranch)
	if c.OriginalTip != "" {
		fmt.Fprintf(&b, "Pre-rebase tip: %s\nTarget (origin/%s): %s\n\n", c.OriginalTip, c.DefaultBranch, c.DefaultTip)
	}
	if len(c.Conflicts) > 0 {
		b.WriteString("Conflicting paths:\n")
		for _, p := range c.Conflicts {
			fmt.Fprintf(&b, "  - %s\n", p)
		}
		b.WriteString("\n")
	}
	b.WriteString("Leave the branch rebased onto that target with the resolution committed and verified against the design. After a ready recovery, the harness offers or retries push.\n")
	return b.String()
}

// openCodeSessionForLinearReplay opens build recovery for a merge-free
// replay that completed but failed its preservation check. The replay
// was never promoted, so the kickoff says the branch is back at its
// original tip rather than that a rebase was aborted.
//
// Overridable in tests.
var openCodeSessionForLinearReplay = func(md *run.Metadata, replay *push.LinearReplayError, headless bool, stdout, stderr io.Writer) (int, error) {
	kickoff := buildLinearReplayKickoff(md.Workflow, replay)
	return openCodeRecoverySession(md, "merge-replay", headless, kickoff, stdout, stderr)
}

// buildLinearReplayKickoff carries the failed replay check into build.
func buildLinearReplayKickoff(workflow string, e *push.LinearReplayError) string {
	var b strings.Builder
	fmt.Fprintf(&b, "`moe %s push` found merge commits on %s above origin/%s. It replayed the branch without them, and the replay completed but failed a check: %s. The replay was discarded. The sandbox is clean at the original tip.\n\n",
		workflow, e.Branch, e.DefaultBranch, e.Check)
	fmt.Fprintf(&b, "Original tip: %s\nTarget (origin/%s): %s\nDiscarded replay: %s\n\n", e.OriginalTip, e.DefaultBranch, e.DefaultTip, e.Candidate)
	b.WriteString("Leave the branch rebased onto that target with no merge commits of its own, keeping every edit the original tip carries, committed and verified against the design. After a ready recovery, the harness offers or retries push.\n")
	return b.String()
}

// observeRecordedPushPR pins a pushed cascade to its recorded PR. Later
// checks compare against this observation before publishing the branch.
func observeRecordedPushPR(root string, md *run.Metadata) (pushPRPin, error) {
	key := md.Project + "/" + md.ID
	idx, err := run.BuildJournalIndex(root)
	if err != nil {
		return pushPRPin{}, err
	}
	url := idx.PRURL[key]
	if url == "" {
		return pushPRPin{}, nil
	}
	p := gatherPRChecks(key, url)
	if p.Error != "" || p.State != "OPEN" {
		why := p.Error
		if why == "" {
			why = "PR is " + strings.ToLower(p.State)
		}
		return pushPRPin{}, fmt.Errorf("PR %s is unavailable or not open; refusing ship (%s)", url, why)
	}
	return pushPRPin{url: url, head: p.Head}, nil
}

// openPRPath is the PR route: open (or re-use) a PR for the
// already-pushed branch and record the first push's state. The
// sandbox is intentionally left in place — iteration via
// `moe <wf> build` stays a one-liner until the PR merges. Synthesis
// already ran in runPushTyped, so this path only consumes the push
// canvas when a new PR needs a body.
func openPRPath(ctx context.Context, root string, md *run.Metadata, pj *project.Metadata, branch, shipped, requiredPR string, stdout, stderr io.Writer) int {
	if pushInterrupted(ctx, stderr) {
		return exitInterrupted
	}
	ghRepo, err := push.GHRepoSpec(pj)
	if err != nil {
		moePrintf(stderr, "%v\n", err)
		return 1
	}

	var url string
	var existing bool
	if requiredPR != "" {
		p := gatherPRChecks(md.Project+"/"+md.ID, requiredPR)
		if p.Error != "" || p.State != "OPEN" {
			moePrintln(stderr, "push: existing PR closed or unavailable after push")
			return 1
		}
		url, existing = requiredPR, true
	} else {
		url, existing, err = push.FindOpenPR(ghRepo, branch)
	}
	if err != nil {
		moePrintf(stderr, "%v\n", err)
		return 1
	}
	if existing {
		moePrintf(stdout, "existing PR: %s\n", url)
	} else {
		// The PR route's synthesis turn wrote the canvas. The
		// `## PR body` section is what `gh pr create --body-file`
		// reads below.
		bodyPath, cleanup, err := writePRBodyFile(root, md)
		if err != nil {
			moePrintf(stderr, "%v\n", err)
			return 1
		}
		defer cleanup()
		if pushInterrupted(ctx, stderr) {
			return exitInterrupted
		}
		url, err = push.CreatePR(ctx, ghRepo, branch, pj.DefaultBranch, md.ID, bodyPath)
		if err != nil {
			moePrintf(stderr, "%v\n", err)
			if transferOutcomeUnknown(err) {
				// A retry looks up the branch's open PR before attempting another create.
				moePrintf(stderr, "       the PR may have been opened anyway — re-run "+
					"`moe %s push --pr %s/%s`; it re-uses an open PR\n",
					md.Workflow, md.Project, md.ID)
			}
			return pushErrorCode(err)
		}
		moePrintf(stdout, "opened PR: %s\n", url)
	}

	// Status is only a projection; the scoped MoE-PR trailer says whether
	// the first push is durable. A pushed run with no trailer is an older
	// stranded record and must roll forward instead of being mistaken for
	// an ordinary branch refresh. The firstPush arm keeps a flip from
	// ever being skipped; an unpushed run carrying the trailer is
	// unreachable, since the trailer lands in the commit that flips.
	firstPush := md.Status != run.StatusPushed
	if firstPush || push.TrailerValue(root, md.Project, md.ID, "MoE-PR") == "" {
		// walkConsent's ordinary rule, narrowed to the genuine first
		// push: this record is also the provenance claim "shipped under a
		// machine walk", and a markerless legacy repair cannot recover
		// the original walk. Absence stays the honest "unknown" rather
		// than attributing the later retry.
		consent := ""
		if firstPush {
			consent = walkConsent()
		}
		msg := run.PushSubject(md.Project, md.ID, "") + "\n\n" +
			trailers.Block{
				Run:      md.ID,
				Project:  md.Project,
				Workflow: md.Workflow,
				Document: "push",
				PR:       url,
				PRHead:   shipped,
				Consent:  consent,
			}.String()
		if err := commitPRRecord(root, md, msg); err != nil {
			moePrintf(stderr, "commit push record: %v\n", err)
			if werr := savePRRecordPending(root, md, &pendingPRRecord{Msg: msg, URL: url}); werr != nil {
				moePrintf(stderr, "warning: save %s: %v\n", prRecordPendingName, werr)
			}
			moePrintf(stderr, "       the PR exists; only the local push record is missing —\n"+
				"       re-run `moe %s push --pr %s/%s` to retry it\n",
				md.Workflow, md.Project, md.ID)
			return 1
		}
		if err := removePRRecordPending(root, md); err != nil {
			moePrintf(stderr, "warning: remove %s: %v\n", prRecordPendingName, err)
		}
		return 0
	}
	if err := commitPRHeadRecord(root, md, shipped); err != nil {
		moePrintf(stderr, "commit PR head record: %v\n", err)
		moePrintf(stderr, "       the branch is updated; only the record of its head is missing —\n"+
			"       re-run `moe %s push --pr %s/%s` to write it (nothing new ships)\n",
			md.Workflow, md.Project, md.ID)
		return 1
	}
	return 0
}

// commitPRHeadRecord journals a later push's head on an already-recorded
// PR, inside the same push-pr window as the first record. It carries no
// MoE-PR, so neither the first-push test nor the push-consent pin moves,
// and a re-push of the recorded head writes nothing. No pending marker:
// a re-run recomputes every input, and a missing record fails safe — the
// heartbeat holds the merge until the recorded head matches the PR.
func commitPRHeadRecord(root string, md *run.Metadata, shipped string) error {
	return repolock.With(root, repolock.Options{
		Purpose: "push-pr",
		Run:     md.Project + "/" + md.ID,
	}, func() error {
		if push.TrailerValue(root, md.Project, md.ID, "MoE-PR-Head") == shipped {
			return nil
		}
		msg := run.PushSubject(md.Project, md.ID, "PR head") + "\n\n" +
			trailers.Block{
				Run:      md.ID,
				Project:  md.Project,
				Workflow: md.Workflow,
				Document: "push",
				PRHead:   shipped,
				Consent:  walkConsent(),
			}.String()
		return git.Run(root, "commit", "--only", "--allow-empty", "-m", msg)
	})
}

// commitPRRecord is the PR record's whole tracked write: flip run.json
// to pushed, apply the proposed stylesheet (the PR route's last point
// moe controls is the PR opening — the merge happens on GitHub), and
// commit both, all inside push-pr. Writing any of it before the lock
// would leave the root dirty for the wait and fail every run.New that
// holds the lock meanwhile. The first attempt and the resume both come
// through here, so a resume recovers a window that never opened as well
// as a commit that failed inside it.
func commitPRRecord(root string, md *run.Metadata, msg string) error {
	return repolock.With(root, repolock.Options{
		Purpose: "push-pr",
		Run:     md.Project + "/" + md.ID,
	}, func() error {
		paths := []string{filepath.Join(run.Dir(md.Project, md.ID), "run.json")}
		if md.Status != run.StatusPushed {
			md.Status = run.StatusPushed
			if err := run.Save(root, md); err != nil {
				return err
			}
		}
		sheetRel, err := applyProposedStylesheet(root, md)
		if err != nil {
			return err
		}
		if sheetRel != "" {
			paths = append(paths, sheetRel)
		}
		return run.StageAndCommit(root, msg, paths...)
	})
}

// prRecordPendingName is the untracked marker openPRPath leaves when
// GitHub has the PR but the journal record did not land. Deliberately
// not gitignored: it shows up in `git status` as the honest marker of
// owed work. The marker alone doesn't wedge the dirty-tree gates —
// untracked files stopped counting as dirty. When the push-pr window
// never opened, run.json still reads in_progress and the root is clean;
// when a write inside the window failed, the flipped run.json (and any
// applied stylesheet) sit beside it uncommitted and wedge the gates
// until a retry finishes the record.
const prRecordPendingName = "pr-record.pending"

// pendingPRRecord preserves the inputs a later invocation cannot infer
// faithfully. In particular, Msg carries MoE-Consent from the shipping
// walk verbatim; URL is retained for the recovery success print.
type pendingPRRecord struct {
	Msg string `json:"msg"`
	URL string `json:"url"`
}

func prRecordPendingPath(root string, md *run.Metadata) string {
	return filepath.Join(root, run.Dir(md.Project, md.ID), prRecordPendingName)
}

func savePRRecordPending(root string, md *run.Metadata, p *pendingPRRecord) error {
	data, err := json.MarshalIndent(p, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(prRecordPendingPath(root, md), append(data, '\n'), 0o644)
}

// loadPRRecordPending reports a missing marker silently. An unreadable
// marker warns and lets an explicit --pr retry fall through to the
// trailer-based reconstruction in openPRPath; that may lose consent
// attribution, but it does not strand the run permanently.
func loadPRRecordPending(root string, md *run.Metadata, stderr io.Writer) (*pendingPRRecord, bool) {
	path := prRecordPendingPath(root, md)
	data, err := os.ReadFile(path)
	if err != nil {
		if !os.IsNotExist(err) {
			moePrintf(stderr, "warning: read %s: %v\n", prRecordPendingName, err)
		}
		return nil, false
	}
	var p pendingPRRecord
	if err := json.Unmarshal(data, &p); err != nil || p.Msg == "" || p.URL == "" {
		moePrintf(stderr, "warning: %s is unreadable — rebuilding the push record may lose its consent attribution\n",
			filepath.Join(run.Dir(md.Project, md.ID), prRecordPendingName))
		return nil, false
	}
	return &p, true
}

var removePRRecordPending = func(root string, md *run.Metadata) error {
	err := os.Remove(prRecordPendingPath(root, md))
	if os.IsNotExist(err) {
		return nil
	}
	return err
}

// resumePRRecord replays the exact record a prior PR ship left pending
// through the same window as the first attempt: flip if still unflipped,
// re-apply the stylesheet, commit. It intentionally runs before project
// loading, hooks, synthesis, branch push, and GitHub calls.
// ErrNothingToCommit means an operator already landed the record by
// hand, which is successful recovery.
func resumePRRecord(root string, md *run.Metadata, pending *pendingPRRecord, stdout, stderr io.Writer) int {
	if err := commitPRRecord(root, md, pending.Msg); err != nil && !errors.Is(err, run.ErrNothingToCommit) {
		moePrintf(stderr, "commit push record: %v\n", err)
		moePrintf(stderr, "       the PR exists; only the local push record is missing —\n"+
			"       re-run `moe %s push --pr %s/%s` to retry it\n",
			md.Workflow, md.Project, md.ID)
		return 1
	}
	if err := removePRRecordPending(root, md); err != nil {
		moePrintf(stderr, "remove %s: %v\n", prRecordPendingName, err)
		moePrintf(stderr, "       the PR record is committed; cleanup is still pending —\n"+
			"       re-run `moe %s push --pr %s/%s` to retry it\n",
			md.Workflow, md.Project, md.ID)
		return 1
	}
	moePrintf(stdout, "recorded PR: %s\n", pending.URL)
	return 0
}

// mergePath is the default path: fast-forward the target repo's
// default branch to include moe/<run>, delete the remote branch, drop
// the sandbox, and mark the run merged. Sandbox and branch deletion
// happen after the merge-push succeeds so a failure mid-flight leaves
// both intact for retry.
// It returns errFFRetryable if origin's default advanced during checks,
// and a terminalCleanupError if the recorded merge's cleanup failed.
func mergePath(ctx context.Context, root string, md *run.Metadata, pj *project.Metadata, remoteGit push.RemoteGit, clonePath, branch string, stdout, stderr io.Writer) (int, error) {
	tipSHA, err := git.RevParse(clonePath, "refs/heads/"+branch)
	if err != nil {
		moePrintf(stderr, "push: resolve %s: %v\n", branch, err)
		return 1, nil
	}
	touched := touchedChoresForBranch(root, md.Project, clonePath, pj.DefaultBranch, branch)

	// Every tracked root write lands inside the lock window that commits
	// it. A run.json flip left on disk across the ff-push dirties the
	// whole root for the length of a network call, and every run.New
	// that takes the lock meanwhile refuses on the repo-wide clean-tree
	// check — one project's ship failing another's ride. So the flip
	// waits for the push-merge window, past the point of no return. A
	// rejected ff-push then has nothing to revert, and a ship killed
	// mid-push leaves a clean tree and a run that a re-run pushes again.
	consent := walkConsent()

	if pushInterrupted(ctx, stderr) {
		return exitInterrupted, nil
	}
	moePrintf(stdout, "fast-forwarding %s to %s on %s...\n", pj.DefaultBranch, branch, pj.Remote)
	if err := remoteGit.FastForwardToDefault(clonePath, branch, pj.DefaultBranch, stdout, stderr); err != nil {
		moePrintf(stderr, "%v\n", err)
		if transferOutcomeUnknown(err) {
			moePrintf(stderr, "       origin ref refs/heads/%s may have updated to %s; inspect it before retrying the merge route\n", pj.DefaultBranch, tipSHA)
			return pushErrorCode(err), nil
		}
		// Probe why the ff-push was rejected. If origin's default
		// advanced past the branch, this is the mechanical race the
		// caller's loop retries — signal it and print nothing more; the
		// loop owns the retry / exhaustion message. Any other cause
		// (auth, protected branch, or a probe that itself failed) gets
		// today's re-run hint and stops here.
		advanced, probeErr := remoteGit.DefaultAdvanced(clonePath, branch, pj.DefaultBranch)
		if probeErr != nil {
			moePrintf(stderr, "       (could not determine whether origin/%s advanced: %v)\n", pj.DefaultBranch, probeErr)
			if transferOutcomeUnknown(probeErr) {
				return pushErrorCode(probeErr), nil
			}
		}
		if advanced {
			return 1, errFFRetryable
		}
		moePrintf(stderr, "       origin/%s may have advanced between the pre-push rebase and ff-push — re-run `moe %s push %s/%s`\n",
			pj.DefaultBranch, md.Workflow, md.Project, md.ID)
		return 1, nil
	}

	if err := remoteGit.DeleteRemoteBranch(clonePath, branch, stdout, stderr); err != nil {
		// Merge already landed; warn but don't fail the command.
		moePrintf(stderr, "warning: %v\n", err)
	}

	// This merge path is the one `!!`/`!!!` cascades ship through, so
	// the stamp doubles as the provenance claim the run page reads —
	// unlike openPRPath there is no retry to disambiguate, so the plain
	// rule stands.
	var msg string
	var paths []string
	flipped := false
	err = recordMergeAndBump(ctx, root, md, stdout, stderr, func() error {
		// The flip goes first, ahead of journal content preparation: the
		// pending-marker resume below is gated on run.json reading
		// merged, so a save that fails here must leave a run that a
		// plain re-run pushes again, clone and all. It also drops the
		// run's docket entry; if the record then fails, the drop is
		// restored from HEAD and leaves the pending record, so the
		// shared docket stays writable and the walk drops the entry.
		tr := trailers.Block{
			Run:          md.ID,
			Project:      md.Project,
			Workflow:     md.Workflow,
			Document:     "push",
			Merged:       tipSHA,
			ChoreTouched: touched,
			Consent:      consent,
		}
		flipPaths, err := markTerminal(root, md, run.StatusMerged, &tr)
		if err != nil {
			return err
		}
		flipped = true
		subject := run.PushSubject(md.Project, md.ID, "merged")
		msg = subject + "\n\n" + tr.String()
		paths = append(paths, flipPaths...)
		err = func() error {
			pushCanvasPath, err := writeMechanicalPushNote(root, md)
			if err != nil {
				return err
			}
			paths = append(paths, pushCanvasPath)
			// Riding paths means a failed record commit's pending marker
			// carries the root stylesheet into resumeMergeRecord too.
			sheetRel, err := applyProposedStylesheet(root, md)
			if err != nil {
				return err
			}
			if sheetRel != "" {
				paths = append(paths, sheetRel)
			}
			return run.StageAndCommit(root, msg, paths...)
		}()
		if err != nil && slices.ContainsFunc(paths, func(p string) bool { return slices.Contains(sharedLists, p) }) {
			// The pending record owes no docket or Backlog edit and no
			// docket trailer: the walk's drop commit is the entry's one
			// receipt, and the next layout write retires the position.
			// Restoring both from HEAD keeps them writable, and a retry
			// never replays this record's copy over a newer edit. The
			// block is fresh per push, so this run's key is the only one
			// on it.
			err = errors.Join(err, restoreListsFromHead(root, paths))
			paths = dropSharedLists(paths)
			tr.DocketRemoved = nil
			msg = subject + "\n\n" + tr.String()
		}
		return err
	})
	if err != nil && !flipped {
		// The window never opened or the flip never saved, so nothing was
		// written: run.json still reads its pre-merge status and the
		// sandbox is intact, so a re-run walks the push again and the
		// already-landed ff-push is a no-op.
		moePrintf(stderr, "push: record merge: %v\n", err)
		moePrintf(stderr, "       the merge landed on origin/%s; re-run `moe %s push %s/%s` to record it\n",
			pj.DefaultBranch, md.Workflow, md.Project, md.ID)
		return 1, nil
	}
	if err != nil {
		// The ff-push already landed, so the flip to merged is true and
		// must not be rolled back — what's missing is only the local
		// record. Persist it: the message can't be rebuilt on a later
		// run (the ff-push collapsed the chore diff), so a re-run reads it
		// back rather than re-derive it.
		moePrintf(stderr, "commit merge record: %v\n", err)
		pending := &pendingMergeRecord{Msg: msg, Paths: paths, Tip: tipSHA}
		if werr := saveMergeRecordPending(root, md, pending); werr != nil {
			// A disk that can't hold a small JSON file wasn't going to
			// hold the commit either — hand over the manual clean-up
			// rather than build a second detection mechanism for it.
			moePrintf(stderr, "warning: save %s: %v\n", mergeRecordPendingName, werr)
			moePrintf(stderr, "       the merge landed on origin/%s; only the local record commit is missing, and\n"+
				"       it could not be saved for retry — commit %s by hand to clear the tree\n",
				pj.DefaultBranch, run.Dir(md.Project, md.ID))
			return 1, nil
		}
		moePrintf(stderr, "       the merge landed on origin/%s; only the local record commit is missing —\n"+
			"       re-run `moe %s push %s/%s` to retry it\n",
			pj.DefaultBranch, md.Workflow, md.Project, md.ID)
		return 1, nil
	}
	return finishRecordedMerge(root, md, tipSHA, stdout, stderr)
}

// The two transfers share one budget. Keep it injectable for tests that
// stall the real Git transport.
var mergePointerBudget = 60 * time.Second

func recordMergeAndBump(shipCtx context.Context, root string, md *run.Metadata, stdout, stderr io.Writer, record func() error) error {
	var cleanup project.MaterializeCleanup
	err := repolock.With(root, repolock.Options{
		Purpose: "push-merge",
		Run:     md.Project + "/" + md.ID,
	}, func() error {
		if err := record(); err != nil {
			return err
		}

		ctx := shipCtx
		if shipCtx.Done() != nil {
			// Give the pointer transfers their own budget after the record
			// lands, while honoring any interrupt already received by the ship.
			var cancel context.CancelFunc
			ctx, cancel = context.WithTimeout(shipCtx, mergePointerBudget)
			defer cancel()
		}
		if err := sync.BumpOne(ctx, root, md.Project, walkConsent(), stdout, &cleanup); err != nil {
			moePrintf(stderr, "warning: auto-bump project pointer: %v\n", err)
			moePrintln(stderr, "       run `moe sync` once the underlying issue is resolved")
		}
		return nil
	})
	if cleanupErr := cleanup.Remove(); cleanupErr != nil {
		moePrintf(stderr, "warning: auto-bump project pointer: %v\n", cleanupErr)
	}
	return err
}

// mergeRecordPendingName is the untracked marker mergePath leaves in
// the run dir when the ff-merge landed on origin but the record commit
// failed. Deliberately not gitignored: it shows up in `git status` as
// the honest marker of owed work, and — with the staged-but-uncommitted
// record paths beside it — wedges the repo's dirty-tree gates until the
// resume runs. Those paths are all run-scoped: docket.md and backlog.md
// are restored from HEAD rather than left pending, so other runs' writes
// to either list go on.
const mergeRecordPendingName = "merge-record.pending"

// pendingMergeRecord is everything the resume needs to make the commit
// mergePath couldn't. Msg carries the trailers verbatim (MoE-Merged,
// MoE-Chore-Touched and MoE-Consent are all unrecoverable once the
// ff-push has moved origin's default), Paths the exact pathspecs, and
// Tip the SHA for the success print.
type pendingMergeRecord struct {
	Msg   string   `json:"msg"`
	Paths []string `json:"paths"`
	Tip   string   `json:"tip"`
}

func mergeRecordPendingPath(root string, md *run.Metadata) string {
	return filepath.Join(root, run.Dir(md.Project, md.ID), mergeRecordPendingName)
}

func saveMergeRecordPending(root string, md *run.Metadata, p *pendingMergeRecord) error {
	data, err := json.MarshalIndent(p, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(mergeRecordPendingPath(root, md), append(data, '\n'), 0o644)
}

// loadMergeRecordPending reads the marker back. An absent file is the
// overwhelmingly common case — a normally-merged run — so it reports
// no-pending silently; an unreadable or malformed one warns, because
// the marker is only ever written when the disk is already misbehaving
// and silently swallowing owed work is how a strand becomes permanent.
// Either way the caller falls through to the plain merged print.
func loadMergeRecordPending(root string, md *run.Metadata, stderr io.Writer) (*pendingMergeRecord, bool) {
	path := mergeRecordPendingPath(root, md)
	data, err := os.ReadFile(path)
	if err != nil {
		if !os.IsNotExist(err) {
			moePrintf(stderr, "warning: read %s: %v\n", mergeRecordPendingName, err)
		}
		return nil, false
	}
	var p pendingMergeRecord
	if err := json.Unmarshal(data, &p); err != nil || p.Msg == "" {
		moePrintf(stderr, "warning: %s is unreadable — commit %s by hand to clear the tree\n",
			filepath.Join(run.Dir(md.Project, md.ID), mergeRecordPendingName), run.Dir(md.Project, md.ID))
		return nil, false
	}
	return &p, true
}

// resumeMergeRecord finishes a merge whose record commit failed: it
// makes the commit from the persisted record and bumps the pointer the
// original closure never reached. Rolling forward is the only honest
// move here — the ff-push landed, so the run really is merged.
//
// Cleanup starts only after the record is committed and its pending receipt
// cleared. ErrNothingToCommit is success: it means the operator
// committed the staged record by hand.
func resumeMergeRecord(ctx context.Context, root string, md *run.Metadata, pending *pendingMergeRecord, stdout, stderr io.Writer) (int, error) {
	err := recordMergeAndBump(ctx, root, md, stdout, stderr, func() error {
		if err := run.StageAndCommit(root, pending.Msg, pending.Paths...); err != nil && !errors.Is(err, run.ErrNothingToCommit) {
			return err
		}
		return nil
	})
	if err != nil {
		// The marker stays put, so the next re-run is the next retry.
		moePrintf(stderr, "commit merge record: %v\n", err)
		moePrintf(stderr, "       the record is still pending — re-run `moe %s push %s/%s` once the commit can land\n",
			md.Workflow, md.Project, md.ID)
		return 1, nil
	}
	if err := os.Remove(mergeRecordPendingPath(root, md)); err != nil && !os.IsNotExist(err) {
		moePrintf(stderr, "warning: remove %s: %v\n", mergeRecordPendingName, err)
		return 1, nil
	}
	return finishRecordedMerge(root, md, pending.Tip, stdout, stderr)
}

func finishRecordedMerge(root string, md *run.Metadata, tip string, stdout, stderr io.Writer) (int, error) {
	moePrintf(stdout, "merged %s/%s at %s\n", md.Project, md.ID, git.ShortSHA(tip))
	if err := releaseRunWorkspace(heldRun(root, md.Project, md.ID), md, nil, stdout, stderr); err != nil {
		return 1, newTerminalCleanupError(root, md, err)
	}
	return 0, nil
}

// pushRerunCommand renders the command that reruns the stage whose
// agent writes — and so must commit — the run's code: the workflow's
// diff stage. Empty when the workflow names none (or is unknown), and
// the push guards then offer only the manual commit.
func pushRerunCommand(md *run.Metadata) string {
	wf, err := lookupWorkflow(md.Workflow)
	if err != nil || wf.DiffStage() == "" {
		return ""
	}
	return fmt.Sprintf("moe %s %s %s/%s", md.Workflow, wf.DiffStage(), md.Project, md.ID)
}

// writeMechanicalPushNote leaves an explicit push canvas for the
// fast-forward merge path without running synthesis. The note lists
// each stage record file and whether it was present.
func writeMechanicalPushNote(root string, md *run.Metadata) (string, error) {
	rel := run.ContentPath(md.Project, md.ID, "push")
	path := filepath.Join(root, rel)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return "", fmt.Errorf("push: create push canvas dir: %w", err)
	}

	wf, err := lookupWorkflow(md.Workflow)
	if err != nil {
		return "", fmt.Errorf("push: look up workflow %q: %w", md.Workflow, err)
	}

	var b strings.Builder
	b.WriteString("# Push\n\n")
	b.WriteString("Shipped by fast-forward merge. No push synthesis was run for this path.\n\n")
	b.WriteString("Authoritative records:\n")
	// Enumerate the workflow's own stages so this note tracks the ladder
	// automatically. Stat each record file to report missing canvases
	// explicitly.
	for _, stage := range wf.Stages() {
		if stage == "push" {
			continue
		}
		label := strings.ToUpper(stage[:1]) + stage[1:]
		// A directory-form stage has one record per declared file
		// (build: code.md, test.md); a file-form stage has content.md.
		rels := []string{run.ContentPath(md.Project, md.ID, stage)}
		if files := wf.StageFiles(stage); files != nil {
			rels = rels[:0]
			for _, f := range files {
				rels = append(rels, run.ContentFilePath(md.Project, md.ID, stage, f.Name))
			}
		}
		for _, rel := range rels {
			if _, err := os.Stat(filepath.Join(root, rel)); err == nil {
				fmt.Fprintf(&b, "- %s-stage record: `%s`.\n", label, rel)
			} else if errors.Is(err, os.ErrNotExist) {
				fmt.Fprintf(&b, "- No %s-stage canvas was present at `%s`.\n", stage, rel)
			} else {
				return "", fmt.Errorf("push: stat %s canvas: %w", stage, err)
			}
		}
	}
	b.WriteString("- Target git history and the terminal commit trailers on this push record.\n")

	if err := os.WriteFile(path, []byte(b.String()), 0o644); err != nil {
		return "", fmt.Errorf("push: write push canvas: %w", err)
	}
	return rel, nil
}

// writePRBodyFile reads the push canvas, slices out the `## PR body`
// section, and writes the trimmed content to a tempfile. Returns the
// tempfile path and a cleanup func the caller defers. Errors if the
// push canvas is missing, unreadable, has no `## PR body` section, or
// that section is still the seeded skeleton text — synthesis ran
// immediately before this call, so any of those is a real failure the
// operator needs to see, not a soft fallback to stale source.
//
// The seed check compares the whole trimmed section with the
// skeleton's, sliced by the same extractor: prose that quotes the seed
// passes, and only the bytes about to become a new PR's description
// are judged. An existing PR never reaches here.
func writePRBodyFile(root string, md *run.Metadata) (string, func(), error) {
	canvasPath := filepath.Join(root, run.ContentPath(md.Project, md.ID, "push"))
	canvas, err := os.ReadFile(canvasPath)
	if err != nil {
		return "", nil, fmt.Errorf("push: read push canvas: %w", err)
	}
	body := extractMarkdownSection(string(canvas), "PR body")
	if body == "" {
		return "", nil, fmt.Errorf("push: push canvas %s has no `## PR body` section (synthesis produced nothing usable)", canvasPath)
	}
	if body == extractMarkdownSection(pushCanvasSkeleton, "PR body") {
		return "", nil, fmt.Errorf("push: push canvas %s: `## PR body` still holds the seeded template (synthesis did not write it)\n"+
			"       the branch is already published and no PR was opened — re-run "+
			"`moe %s push --pr %s/%s` to rerun synthesis", canvasPath, md.Workflow, md.Project, md.ID)
	}
	f, err := os.CreateTemp("", "moe-pr-body-*.md")
	if err != nil {
		return "", nil, fmt.Errorf("push: create pr-body tempfile: %w", err)
	}
	if _, err := f.WriteString(body); err != nil {
		_ = f.Close()
		_ = os.Remove(f.Name())
		return "", nil, fmt.Errorf("push: write pr-body tempfile: %w", err)
	}
	if err := f.Close(); err != nil {
		_ = os.Remove(f.Name())
		return "", nil, fmt.Errorf("push: close pr-body tempfile: %w", err)
	}
	path := f.Name()
	cleanup := func() { _ = os.Remove(path) }
	return path, cleanup, nil
}

// extractMarkdownSection returns the body under a top-level `## <name>`
// heading: every line between that heading and the next `## ` heading
// (or EOF), trimmed. Returns "" if the heading is not present. Used to
// pull `## PR body` out of the push canvas without redoing markdown
// parsing — the canvas has a fixed skeleton so a line-by-line slice is
// enough.
func extractMarkdownSection(md, name string) string {
	want := "## " + name
	lines := strings.Split(md, "\n")
	start := -1
	for i, line := range lines {
		if strings.TrimSpace(line) == want {
			start = i + 1
			break
		}
	}
	if start < 0 {
		return ""
	}
	end := len(lines)
	for i := start; i < len(lines); i++ {
		if strings.HasPrefix(lines[i], "## ") {
			end = i
			break
		}
	}
	return strings.TrimSpace(strings.Join(lines[start:end], "\n"))
}

// checkBuildContent refuses push before the build stage has written its
// canvases: every declared build file must exist and be non-empty, read
// through the shared layout resolver so an ambiguous document refuses
// too. Whether they are stamped is the ladder's question (review's
// prereq), not this pre-flight's.
func checkBuildContent(root string, md *run.Metadata) error {
	if _, err := run.Canvases(root, md.Project, md.ID, "build"); err != nil {
		return fmt.Errorf("push: build canvases: %w", err)
	}
	for _, f := range stageCanvasFiles(md.Workflow, "build") {
		path := filepath.Join(root, run.ContentFilePath(md.Project, md.ID, "build", f.Name))
		info, err := os.Stat(path)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				return fmt.Errorf("push: build %s not written yet; run `moe %s build %s/%s` first", f.Name, md.Workflow, md.Project, md.ID)
			}
			return fmt.Errorf("push: stat %s: %w", path, err)
		}
		if info.Size() == 0 {
			return fmt.Errorf("push: build %s is empty; run `moe %s build %s/%s` first", f.Name, md.Workflow, md.Project, md.ID)
		}
	}
	return nil
}

func sandboxClonePath(root string, md *run.Metadata) (string, error) {
	wp, err := resolveRunWorkspacePath(root, md)
	if err != nil {
		return "", fmt.Errorf("push: %w", err)
	}
	return wp, nil
}
