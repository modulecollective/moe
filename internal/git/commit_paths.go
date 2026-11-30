package git

import (
	"errors"
	"fmt"
	"strings"
)

// ErrCommitOutcomeUnknown means the caller must preserve its files for
// reconciliation. Rolling back could reverse a commit that reached HEAD.
var ErrCommitOutcomeUnknown = errors.New("commit outcome requires reconciliation")

// CommitStagedIndex commits the whole index under the caller's repository
// lock. A false result with no error means the index matches HEAD.
func CommitStagedIndex(dir, message string) (bool, error) {
	head, err := Output(dir, "show", "-s", "--format=%H%x00%T", "HEAD")
	if err != nil {
		return false, err
	}
	before, tree, _ := strings.Cut(strings.TrimSpace(head), "\x00")
	staged, err := Output(dir, "write-tree")
	staged = strings.TrimSpace(staged)
	if err != nil || staged == tree {
		return false, err
	}
	commitErr := Run(dir, "commit", "-m", message)
	if commitErr == nil {
		return true, nil
	}
	expected := before + "\x00" + staged + "\x00" + strings.TrimSpace(message)
	return checkCommitOutcome(dir, before, commitErr, func(after string) (bool, error) {
		result, err := Output(dir, "show", "-s", "--format=%P%x00%T%x00%B", after)
		return strings.TrimSpace(result) == expected, err
	})
}

// CommitStagedPaths commits only the staged regular files named by pathspecs.
// The caller owns the repository lock and must leave those working files as
// staged until commit returns. A false result with no error means HEAD already
// contains the staged content.
func CommitStagedPaths(dir, before, message string, pathspecs ...string) (bool, error) {
	paths, err := Output(dir, append([]string{"diff", "--cached", "--name-only", "--no-renames", "-z", before, "--"}, pathspecs...)...)
	if err != nil || paths == "" {
		return false, err
	}
	staged, err := Output(dir, append([]string{"ls-files", "-z", "--format=%(objectmode) blob %(objectname)%x09%(path)", "--"}, pathspecs...)...)
	if err != nil {
		return false, err
	}
	commitErr := Run(dir, append([]string{"commit", "--only", "-m", message, "--"}, pathspecs...)...)
	if commitErr == nil {
		return true, nil
	}
	return checkCommitOutcome(dir, before, commitErr, func(after string) (bool, error) {
		return scopedCommitLanded(dir, before, after, message, paths, staged, pathspecs)
	})
}

func checkCommitOutcome(dir, before string, commitErr error, landed func(string) (bool, error)) (bool, error) {
	after, err := HEAD(dir)
	if err == nil && before == after {
		return false, commitErr
	}
	if err == nil {
		var confirmed bool
		confirmed, err = landed(after)
		if confirmed && err == nil {
			return true, nil
		}
	}
	return false, fmt.Errorf("%w; files preserved: %w", ErrCommitOutcomeUnknown, errors.Join(commitErr, err))
}

func scopedCommitLanded(dir, before, after, message, paths, staged string, pathspecs []string) (bool, error) {
	commit, err := Output(dir, "show", "-s", "--format=%P%x00%B", after)
	if err != nil {
		return false, err
	}
	parent, body, _ := strings.Cut(commit, "\x00")
	if parent != before || strings.TrimSpace(body) != strings.TrimSpace(message) {
		return false, nil
	}
	actual, err := Output(dir, "diff-tree", "--no-commit-id", "--name-only", "--no-renames", "-r", "-z", before, after)
	if err != nil || actual != paths {
		return false, err
	}
	entries, err := Output(dir, append([]string{"ls-tree", "-r", "-z", after, "--"}, pathspecs...)...)
	return err == nil && entries == staged, err
}
