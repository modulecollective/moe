package cli

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"github.com/modulecollective/moe/internal/git"
	"github.com/modulecollective/moe/internal/lore"
	"github.com/modulecollective/moe/internal/run"
)

// enterTerminal advances md to newStatus (merged or closed), running
// follow-up harvest first when the workflow owns one. Returns the
// repo-relative paths the caller must include in its status-flip
// commit (run.json, plus followups.md when it ends up on disk).
//
// No harvest opens an editor: the files are extracted as written.
//
// The whole rule "any non-capture run reaching a terminal status
// harvests its follow-ups" lives here, once. Every site that flips a
// run to merged or closed must flow through this helper — the lint
// test in terminal_lint_test.go pins that invariant.
//
// Idempotent on harvest: lines already marked `[x]` are skipped, and
// partial progress is committed by harvestFollowups itself, so a
// retry after partial failure picks up where it left off.
//
// enterTerminal is harvestTerminal then markTerminal. mergePath is the
// one caller that uses the halves apart: it commits the harvest before
// the ff-push and flips inside the lock window that commits the flip,
// so no tracked write sits on disk across the network call.
func enterTerminal(root string, md *run.Metadata, newStatus string) ([]string, error) {
	return enterTerminalPrepared(root, md, newStatus, nil)
}

// Harvest may commit child ideas. Stage this run's own journal preparation
// afterward so a child commit cannot accidentally carry the parent's stamp or
// proposed stylesheet before its terminal transaction succeeds.
func enterTerminalPrepared(root string, md *run.Metadata, newStatus string, prepare closeCleanup) ([]string, error) {
	if err := checkTerminalStatus(newStatus); err != nil {
		return nil, err
	}
	paths, err := harvestTerminal(root, md)
	if err != nil {
		return nil, err
	}
	if prepare != nil {
		if err := prepare(root, md); err != nil {
			return nil, err
		}
	}
	runJSON, err := markTerminal(root, md, newStatus)
	if err != nil {
		return nil, err
	}
	return append([]string{runJSON}, paths...), nil
}

// harvestTerminal runs the three scratch harvests a non-capture run
// owes on reaching a terminal status, and returns the repo-relative
// paths they left on disk for the caller to commit. It writes no
// status; markTerminal is its pair.
func harvestTerminal(root string, md *run.Metadata) ([]string, error) {
	if isCaptureWorkflow(md.Workflow) {
		return nil, nil
	}
	var paths []string
	if err := harvestFollowups(root, md.Project, md.ID, md.Workflow); err != nil {
		return nil, err
	}
	rel := run.FollowupsPath(md.Project, md.ID)
	if _, err := os.Stat(filepath.Join(root, rel)); err == nil {
		paths = append(paths, rel)
	}
	// Lore harvest is the parallel pop on feedback/lore.md: same
	// shape, same idempotency, different destination
	// (lore/<slug>.md at the bureaucracy root instead of an idea
	// run). The promoted files plus the rewritten feedback file
	// ride along on the close commit; stage lore/ as a dir so
	// every newly-written slug gets picked up without enumerating
	// them here.
	if err := harvestLore(root, md.Project, md.ID, md.Workflow); err != nil {
		return nil, err
	}
	loreRel := run.FeedbackPath(md.Project, md.ID, "lore")
	if _, err := os.Stat(filepath.Join(root, loreRel)); err == nil {
		paths = append(paths, loreRel)
	}
	if _, err := os.Stat(filepath.Join(root, lore.DirRel)); err == nil {
		paths = append(paths, lore.DirRel)
	}
	// Twin feedback is the third pop, and the third destination:
	// notes about the project's own twin fan out into ideas so a
	// spotted twin edit gets scheduled rather than waiting for a
	// pass that no longer exists.
	if err := harvestTwinFeedback(root, md.Project, md.ID, md.Workflow); err != nil {
		return nil, err
	}
	twinRel := run.FeedbackPath(md.Project, md.ID, "twin")
	if _, err := os.Stat(filepath.Join(root, twinRel)); err == nil {
		paths = append(paths, twinRel)
	}
	return paths, nil
}

// markTerminal flips md to newStatus (merged or closed), saves
// run.json and returns its repo-relative path. Outside enterTerminal
// it must follow a harvestTerminal for the same transition; the lint
// test pins push.go as the only such caller.
func markTerminal(root string, md *run.Metadata, newStatus string) (string, error) {
	if err := checkTerminalStatus(newStatus); err != nil {
		return "", err
	}
	md.Status = newStatus
	if err := run.Save(root, md); err != nil {
		return "", err
	}
	return filepath.Join(run.Dir(md.Project, md.ID), "run.json"), nil
}

func checkTerminalStatus(status string) error {
	if status != run.StatusMerged && status != run.StatusClosed {
		return fmt.Errorf("enterTerminal: not a terminal status: %q", status)
	}
	return nil
}

// revertTerminal undoes the status flip a prior enterTerminal call
// wrote to disk: it restores md.Status to priorStatus and re-saves
// run.json. commitTerminal uses it when the flip's commit fails.
//
// Lives in terminal.go so the lint invariant ("only this file flips
// terminal status") still holds — the priorStatus rewrite here is
// the inverse of the enterTerminal write it pairs with.
func revertTerminal(root string, md *run.Metadata, priorStatus string) error {
	md.Status = priorStatus
	return run.Save(root, md)
}

// commitTerminal commits the status flip enterTerminal wrote. Verify a lost
// Git reply against the staged tree and commit message before rolling back.
// A confirmed commit proceeds to cleanup. An uncertain outcome leaves the
// journal files intact for reconciliation.
//
// A rejected commit restores the status and resets the affected index paths.
// Harvest output stays on disk so a retry can pick up where it left off. The
// run directory also covers a pulse stamp staged during close preparation.
func commitTerminal(root string, md *run.Metadata, priorStatus, msg string, paths []string) error {
	err := run.Stage(root, paths...)
	if err == nil {
		var committed bool
		committed, err = git.CommitStagedIndex(root, msg)
		if committed {
			return nil
		}
		if err == nil {
			err = run.ErrNothingToCommit
		}
	}
	if errors.Is(err, git.ErrCommitOutcomeUnknown) {
		return err
	}
	restoreErr := revertTerminal(root, md, priorStatus)
	resetErr := git.Run(root, append([]string{"reset", "-q", "--"},
		append(append([]string{}, paths...), run.Dir(md.Project, md.ID))...)...)
	return errors.Join(err, restoreErr, resetErr)
}
