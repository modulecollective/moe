package cli

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"

	"github.com/modulecollective/moe/internal/atomicfile"
	"github.com/modulecollective/moe/internal/docket"
	"github.com/modulecollective/moe/internal/git"
	"github.com/modulecollective/moe/internal/run"
	"github.com/modulecollective/moe/internal/trailers"
)

// enterTerminal advances md to newStatus (merged or closed), running
// follow-up harvest first when the workflow owns one. Returns the
// repo-relative paths the caller must include in its status-flip
// commit (run.json, docket.txt when the run leaves the docket, plus
// followups.md when it ends up on disk). tr is the flip commit's
// trailer block; markTerminal stamps the docket change on it.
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
func enterTerminal(root string, md *run.Metadata, newStatus string, tr *trailers.Block) ([]string, error) {
	return enterTerminalPrepared(root, md, newStatus, nil, tr)
}

// Harvest may commit child ideas. Stage this run's own journal preparation
// afterward so a child commit cannot accidentally carry the parent's stamp or
// proposed stylesheet before its terminal transaction succeeds.
func enterTerminalPrepared(root string, md *run.Metadata, newStatus string, prepare closeCleanup, tr *trailers.Block) ([]string, error) {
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
	flipped, err := markTerminal(root, md, newStatus, tr)
	if err != nil {
		return nil, err
	}
	return append(flipped, paths...), nil
}

// harvestTerminal runs the three scratch harvests a non-capture run
// owes on reaching a terminal status, and returns the repo-relative
// paths they left on disk for the caller to commit. It writes no
// status; markTerminal is its pair.
func harvestTerminal(root string, md *run.Metadata) ([]string, error) {
	if isCaptureWorkflow(md.Workflow) {
		return nil, nil
	}
	return harvestScratchFiles(root, md.Project, md.ID, md.Workflow)
}

// markTerminal flips md to newStatus (merged or closed), saves
// run.json and returns the repo-relative paths the flip wrote: run.json,
// and docket.txt when the run was on the docket. The entry leaves in the
// same commit as the status, and its MoE-Docket-Removed trailer is
// stamped on tr; a run off the docket writes and stamps nothing more.
// When the commit carrying the flip is not confirmed, the caller restores
// docket.txt with restoreDocketFromHead and leaves the entry to the walk.
// Outside enterTerminal it must follow a harvestTerminal for the same
// transition; the lint test pins push.go as the only such caller.
//
// The caller holds the repository lock, as docket.Settle requires. On an
// error nothing is left changed on disk.
func markTerminal(root string, md *run.Metadata, newStatus string, tr *trailers.Block) ([]string, error) {
	if err := checkTerminalStatus(newStatus); err != nil {
		return nil, err
	}
	body, docketed, err := docket.Settle(root, tr, md.Project+"/"+md.ID, "")
	if err != nil {
		return nil, err
	}
	docketPath := filepath.Join(root, docket.FileName)
	var prior []byte
	if docketed {
		if prior, err = os.ReadFile(docketPath); err != nil {
			return nil, err
		}
		if err := atomicfile.Write(docketPath, body, 0o644); err != nil {
			return nil, err
		}
	}
	md.Status = newStatus
	if err := run.Save(root, md); err != nil {
		if docketed {
			err = errors.Join(err, atomicfile.Write(docketPath, prior, 0o644))
		}
		return nil, err
	}
	paths := []string{filepath.Join(run.Dir(md.Project, md.ID), "run.json")}
	if docketed {
		paths = append(paths, docket.FileName)
	}
	return paths, nil
}

func checkTerminalStatus(status string) error {
	if status != run.StatusMerged && status != run.StatusClosed {
		return fmt.Errorf("enterTerminal: not a terminal status: %q", status)
	}
	return nil
}

// revertTerminal undoes the status flip a prior enterTerminal call
// wrote to disk: it restores md.Status to priorStatus and re-saves
// run.json, and restores docket.txt from HEAD when the flip dropped the
// run's entry. commitTerminal uses it when the flip's commit fails.
//
// Lives in terminal.go so the lint invariant ("only this file flips
// terminal status") still holds — the priorStatus rewrite here is
// the inverse of the enterTerminal write it pairs with.
func revertTerminal(root string, md *run.Metadata, priorStatus string, paths []string) error {
	md.Status = priorStatus
	return errors.Join(run.Save(root, md), restoreDocketFromHead(root, paths))
}

// restoreDocketFromHead puts docket.txt back to HEAD, index and
// checkout, when paths says the flip wrote it. It is the one undo that
// is safe whatever became of the flip's commit: a commit that did not
// land leaves HEAD still listing the entry, and one that did makes the
// restore a no-op. A flip whose commit is not confirmed runs it so the
// shared docket stays writable; the run's entry, if HEAD still lists
// it, then leaves through the walk's drop of leaving entries.
func restoreDocketFromHead(root string, paths []string) error {
	if !slices.Contains(paths, docket.FileName) {
		return nil
	}
	return git.Run(root, "checkout", "-q", "HEAD", "--", docket.FileName)
}

// commitTerminal commits the status flip enterTerminal wrote. Verify a lost
// Git reply against the staged tree and commit message before rolling back.
// A confirmed commit proceeds to cleanup. An uncertain outcome leaves the
// run's journal files intact for reconciliation, but restores docket.txt
// from HEAD so the shared docket is not held hostage to it.
//
// A rejected commit restores the status and resets the affected index paths.
// Harvest output stays on disk so a retry can pick up where it left off. The
// run directory also covers a stylesheet stamp staged during close preparation.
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
		return errors.Join(err, restoreDocketFromHead(root, paths))
	}
	restoreErr := revertTerminal(root, md, priorStatus, paths)
	resetErr := git.Run(root, append([]string{"reset", "-q", "--"},
		append(append([]string{}, paths...), run.Dir(md.Project, md.ID))...)...)
	return errors.Join(err, restoreErr, resetErr)
}
