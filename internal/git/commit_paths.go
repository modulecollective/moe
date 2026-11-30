package git

import (
	"errors"
	"fmt"
	"strings"
)

// ErrCommitOutcomeUnknown means the caller must preserve its files for
// reconciliation. Rolling back could reverse a commit that reached HEAD.
var ErrCommitOutcomeUnknown = errors.New("commit outcome requires reconciliation")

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
	after, err := HEAD(dir)
	if err == nil && before == after {
		return false, commitErr
	}
	if err == nil {
		var landed bool
		landed, err = scopedCommitLanded(dir, before, after, message, paths, staged, pathspecs)
		if landed {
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
