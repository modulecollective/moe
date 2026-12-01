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
