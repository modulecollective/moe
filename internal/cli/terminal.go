package cli

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"

	"github.com/modulecollective/moe/internal/atomicfile"
	"github.com/modulecollective/moe/internal/backlog"
	"github.com/modulecollective/moe/internal/docket"
	"github.com/modulecollective/moe/internal/git"
	"github.com/modulecollective/moe/internal/run"
	"github.com/modulecollective/moe/internal/trailers"
)

// enterTerminal advances md to newStatus (merged or closed). Returns
// the repo-relative paths the caller must include in its status-flip
// commit (run.json; docket.md when the run leaves the docket; backlog.md
// when its saved Backlog position retires). tr
// is the flip commit's trailer block; markTerminal stamps the docket
// change on it.
//
// Every site that flips a run to merged or closed flows through this
// helper or markTerminal — the lint test in terminal_lint_test.go pins
// that invariant.
func enterTerminal(root string, md *run.Metadata, newStatus string, tr *trailers.Block) ([]string, error) {
	return enterTerminalPrepared(root, md, newStatus, nil, tr)
}

// enterTerminalPrepared runs prepare, which writes this run's own
// journal preparation (its stamp, its proposed stylesheet), before the
// flip.
func enterTerminalPrepared(root string, md *run.Metadata, newStatus string, prepare closePrepare, tr *trailers.Block) ([]string, error) {
	if err := checkTerminalStatus(newStatus); err != nil {
		return nil, err
	}
	if prepare != nil {
		if err := prepare(root, md); err != nil {
			return nil, err
		}
	}
	return markTerminal(root, md, newStatus, tr)
}

// markTerminal flips md to newStatus (merged or closed), saves
// run.json and returns the repo-relative paths the flip wrote: run.json;
// docket.md when the run was on the docket; backlog.md when the run had a
// saved Backlog position. The entry and the position leave in the same
// commit as the status, and the entry's MoE-Docket-Removed trailer is
// stamped on tr; the position takes no trailer. When the commit carrying
// the flip is not confirmed, the caller restores both lists with
// restoreListsFromHead and leaves the entry to the walk.
//
// The Backlog edit is optional: a malformed or locally edited backlog.md
// is never overwritten, the position stays (placement hides a terminal
// run anyway) and the next layout write discards it.
//
// The caller holds the repository lock, as docket.Settle requires. On an
// error nothing is left changed on disk.
func markTerminal(root string, md *run.Metadata, newStatus string, tr *trailers.Block) ([]string, error) {
	if err := checkTerminalStatus(newStatus); err != nil {
		return nil, err
	}
	key := md.Project + "/" + md.ID
	body, docketed, err := docket.Settle(root, tr, key)
	if err != nil {
		return nil, err
	}
	layout, positioned := backlog.Settle(root, key)
	var written []listWrite
	undo := func() error {
		var errs []error
		for _, w := range written {
			errs = append(errs, atomicfile.Write(filepath.Join(root, w.path), w.prior, 0o644))
		}
		return errors.Join(errs...)
	}
	write := func(path string, body []byte) error {
		full := filepath.Join(root, path)
		prior, err := os.ReadFile(full)
		if err != nil {
			return err
		}
		if err := atomicfile.Write(full, body, 0o644); err != nil {
			return err
		}
		written = append(written, listWrite{path, prior})
		return nil
	}
	if docketed {
		if err := write(docket.FileName, body); err != nil {
			return nil, errors.Join(err, undo())
		}
	}
	if positioned {
		if err := write(backlog.FileName, layout); err != nil {
			return nil, errors.Join(err, undo())
		}
	}
	md.Status = newStatus
	if err := run.Save(root, md); err != nil {
		return nil, errors.Join(err, undo())
	}
	paths := []string{filepath.Join(run.Dir(md.Project, md.ID), "run.json")}
	for _, w := range written {
		paths = append(paths, w.path)
	}
	return paths, nil
}

// listWrite is one shared list markTerminal rewrote, with its prior bytes.
type listWrite struct {
	path  string
	prior []byte
}

// sharedLists are the operator's two lists a terminal flip may edit.
var sharedLists = []string{docket.FileName, backlog.FileName}

func checkTerminalStatus(status string) error {
	if status != run.StatusMerged && status != run.StatusClosed {
		return fmt.Errorf("enterTerminal: not a terminal status: %q", status)
	}
	return nil
}

// revertTerminal undoes the status flip a prior enterTerminal call
// wrote to disk: it restores md.Status to priorStatus and re-saves
// run.json, and restores docket.md and backlog.md from HEAD when the flip
// edited them. commitTerminal uses it when the flip's commit fails.
//
// Lives in terminal.go so the lint invariant ("only this file flips
// terminal status") still holds — the priorStatus rewrite here is
// the inverse of the enterTerminal write it pairs with.
func revertTerminal(root string, md *run.Metadata, priorStatus string, paths []string) error {
	md.Status = priorStatus
	return errors.Join(run.Save(root, md), restoreListsFromHead(root, paths))
}

// restoreListsFromHead puts docket.md and backlog.md back to HEAD, index
// and checkout, for each one paths says the flip wrote. It is the one undo
// that is safe whatever became of the flip's commit: a commit that did not
// land leaves HEAD still listing the run, and one that did makes the
// restore a no-op. A flip whose commit is not confirmed runs it so the
// shared lists stay writable; the run's entry, if HEAD still lists it,
// then leaves through the walk's drop of leaving entries, and its Backlog
// position through the next layout write. Each list is restored on its
// own, so a failure after writing just one still restores it.
func restoreListsFromHead(root string, paths []string) error {
	var errs []error
	for _, list := range sharedLists {
		if slices.Contains(paths, list) {
			errs = append(errs, git.Run(root, "checkout", "-q", "HEAD", "--", list))
		}
	}
	return errors.Join(errs...)
}

// dropSharedLists removes the shared lists from paths.
func dropSharedLists(paths []string) []string {
	return slices.DeleteFunc(paths, func(p string) bool { return slices.Contains(sharedLists, p) })
}

// commitTerminal commits the status flip enterTerminal wrote. Verify a lost
// Git reply against the staged tree and commit message before rolling back.
// A confirmed commit proceeds to cleanup. An uncertain outcome leaves the
// run's journal files intact for reconciliation, but restores docket.md
// and backlog.md from HEAD so the shared lists are not held hostage to it.
//
// A rejected commit restores the status and resets the affected index paths.
// The run directory also covers a stylesheet stamp staged during close
// preparation.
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
		return errors.Join(err, restoreListsFromHead(root, paths))
	}
	restoreErr := revertTerminal(root, md, priorStatus, paths)
	resetErr := git.Run(root, append([]string{"reset", "-q", "--"},
		append(append([]string{}, paths...), run.Dir(md.Project, md.ID))...)...)
	return errors.Join(err, restoreErr, resetErr)
}
