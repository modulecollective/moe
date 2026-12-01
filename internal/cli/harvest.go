package cli

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"

	"github.com/modulecollective/moe/internal/dash"
	"github.com/modulecollective/moe/internal/lore"
	"github.com/modulecollective/moe/internal/refusal"
	"github.com/modulecollective/moe/internal/repolock"
	"github.com/modulecollective/moe/internal/run"
	"github.com/modulecollective/moe/internal/trailers"
)

// harvestCommand builds the `harvest` subcommand for a workflow —
// sibling to `close`, but decoupled from the terminal transition.
// Harvest is welded to enterTerminal today: once a run is closed, a
// re-run of a stage rewrites followups.md with fresh entries that can
// never be picked up (close refuses an already-terminal run). This verb
// is the trigger that isn't the status flip — it re-runs the three
// harvest pipelines (followups, lore, twin observations) against the
// run's current scratch files and commits what they rewrote, leaving
// run.json untouched.
//
// Idempotent: the pipelines skip `- [x]` lines, so a clean run finds
// nothing new and a regenerated file harvests only the fresh entries.
// Registered for every workflow that can host an agent session — which,
// since `idea edit --chat` and `intent edit --chat`, includes the
// capture workflows. Their close still skips harvest (the run *is* the
// capture), so this verb plus HarvestOnExit is the only path their
// captures have. Every successful stage turn already harvests on exit;
// the verb is manual recovery for a turn whose harvest failed.
func harvestCommand(workflow string) *Command {
	return &Command{Shared: []sharedOperation{harvestRunOperation(workflow)},
		Name:    "harvest",
		Summary: "re-harvest a run's followups.md and feedback/*.md without closing it",
		Run: func(args []string, stdout, stderr io.Writer) int {
			return runHarvest(workflow, args, stdout, stderr)
		},
		argKind: harvestArgKind(workflow),
	}
}

// harvestArgKind picks the completion token kind for the verb's one
// argument. The capture workflows own their own kinds — argProjectRun
// deliberately excludes idea and intent runs — so a plain
// argProjectRun here would leave `moe idea harvest <tab>` completing
// nothing.
func harvestArgKind(workflow string) argKind {
	switch workflow {
	case dash.IdeaWorkflow:
		return argIdea
	case dash.IntentWorkflow:
		return argIntent
	default:
		return argProjectRun
	}
}

func runHarvest(workflow string, args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet(workflow+" harvest", flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.Usage = func() {
		moePrintf(stderr, "usage: moe %s harvest <project>/<run>\n", workflow)
	}
	if err := fs.Parse(reorderFlags(fs, args)); err != nil {
		return 2
	}
	if fs.NArg() != 1 {
		fs.Usage()
		return 2
	}
	projectID, runID, err := splitProjectRun(fs.Arg(0))
	if err != nil {
		moePrintf(stderr, "moe %s harvest: %v\n", workflow, err)
		return 2
	}

	// sdlc slugs walk the promoted/reopened lineage like close does, so a
	// typed parent slug resolves to its terminal descendant.
	if workflow == "sdlc" {
		resolved, code := resolveSDLCRunSlug(workflow+" harvest", projectID, runID, stdout, stderr)
		if code != 0 {
			return code
		}
		runID = resolved
	}

	root, err := findRoot(stderr)
	if err != nil {
		return 1
	}

	if err := harvestRunInProcess(root, workflow, projectID, runID); err != nil {
		moePrintf(stderr, "%v\n", err)
		return 1
	}
	moePrintf(stdout, "harvested %s %s/%s\n", workflow, projectID, runID)
	return 0
}

// harvestRunInProcess re-runs all three scratch harvests for an
// already-resolved run and commits what they rewrote — without flipping
// run status. Unlike closeRunInProcess it is status-agnostic: harvest is
// journal-local (it creates idea runs, promotes lore files, and rewrites
// the scratch files), touching neither the PR nor run.json, so it is
// safe on in_progress, closed, merged, or pushed runs. That
// status-blindness is the whole point — the reported gap is a closed run
// whose regenerated follow-ups can never reach ideas through the close
// path.
//
// All three scratch files, in enterTerminal's order and with its
// staging: the verb shipped followups-only with a note that a symmetric
// lore re-harvest could be a separate verb if the gap ever bit. It bit
// — a conversational session on an intent stranded a lore entry
// alongside its followups — and a "harvest" that silently skips part of
// the captures is the trap that produced that run, so the grouping
// lives in the one verb.
//
// No workflow is refused. The idea refusal this function shipped with
// ("the run *is* the capture") predates `idea edit --chat`: an agent
// session on a capture run files followups and lore like any other
// stage, and capture close deliberately skips harvest, so refusing here
// would leave those captures with no path at all.
func harvestRunInProcess(root, workflow, projectID, runID string, extra ...trailers.Block) error {
	followupsRel := run.FollowupsPath(projectID, runID)
	loreRel := run.FeedbackPath(projectID, runID, "lore")
	twinRel := run.FeedbackPath(projectID, runID, "twin")
	msg := fmt.Sprintf("Harvest %s/%s\n\n", projectID, runID) +
		trailers.Block{
			Run:      runID,
			Project:  projectID,
			Workflow: workflow,
			Consent:  walkConsent(),
		}.String()
	for _, bound := range extra {
		msg += bound.String()
	}
	return repolock.With(root, repolock.Options{
		Purpose: workflow + "-harvest",
		Run:     projectID + "/" + runID,
		// A harvest commits once per created idea and lore file, so a
		// long file can outlast StaleThreshold.
		Heartbeat: true,
	}, func() error {
		if err := requireProject(root, projectID); err != nil {
			return err
		}
		// Local scratch edits are the input to harvest. Other tracked edits
		// must stay out of its journal commits.
		dirty, err := dirtyOutsidePaths(root, followupsRel, loreRel, twinRel, lore.DirRel+"/")
		if err != nil {
			return err
		}
		if dirty {
			return refusal.Mark(run.ErrDirtyWorkingTree)
		}
		md, err := run.Load(root, projectID, runID)
		if errors.Is(err, run.ErrRunNotFound) {
			return refusal.Mark(fmt.Errorf("%s %s/%s does not exist", workflow, projectID, runID))
		}
		if err != nil {
			return fmt.Errorf("%s: %w", workflow, err)
		}
		if md.Workflow != workflow {
			return refusal.Mark(fmt.Errorf("run %s/%s is a %s run, not %s", projectID, runID, md.Workflow, workflow))
		}
		paths, err := harvestScratchFiles(root, projectID, runID, workflow)
		if err != nil {
			return err
		}
		if len(paths) == 0 {
			return nil
		}
		// A clean re-run (all `- [x]`) leaves every file byte-identical,
		// so there's nothing staged: swallow ErrNothingToCommit and report
		// the no-op as success. The harvested ideas' own open commits
		// (written by createIdea inside the pipeline) are already landed.
		if err := run.StageAndCommit(root, msg, paths...); err != nil && !errors.Is(err, run.ErrNothingToCommit) {
			return err
		}
		return nil
	})
}

// harvestScratchFiles extracts all three filings, carrying progress across
// them. It returns the paths the caller must include in its journal commit.
func harvestScratchFiles(root, projectID, runID, workflow string) ([]string, error) {
	var progressed bool
	if err := harvestFollowups(root, projectID, runID, workflow, &progressed); err != nil {
		return nil, err
	}
	if err := harvestLore(root, projectID, runID, workflow, &progressed); err != nil {
		return nil, err
	}
	if err := harvestTwinFeedback(root, projectID, runID, workflow, &progressed); err != nil {
		return nil, err
	}
	var paths []string
	for _, rel := range []string{
		run.FollowupsPath(projectID, runID),
		run.FeedbackPath(projectID, runID, "lore"),
		lore.DirRel,
		run.FeedbackPath(projectID, runID, "twin"),
	} {
		if _, err := os.Stat(filepath.Join(root, rel)); err == nil {
			paths = append(paths, rel)
		} else if !errors.Is(err, os.ErrNotExist) {
			return nil, fmt.Errorf("inspect %s: %w", rel, err)
		}
	}
	return paths, nil
}
