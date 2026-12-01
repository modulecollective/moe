package git

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
)

// PausedError reports a merge, cherry-pick, revert or rebase paused in the
// worktree. State names its state path (MERGE_HEAD, rebase-merge, …), Op the
// Git subcommand that paused (both rebase state dirs are "rebase"), and
// Reason says what a commit would do there and how to finish the operation.
type PausedError struct{ State, Op, Reason string }

func (e *PausedError) Error() string { return "git: " + e.State + ": " + e.Reason }

// Summary is the status-surface item: "rebase paused". Every board, chat and
// panel surface spells the pause through Summary and Recovery so they agree.
func (e *PausedError) Summary() string { return e.Op + " paused" }

// Recovery is the way out: "git rebase --continue or --abort".
func (e *PausedError) Recovery() string { return "git " + e.Op + " --continue or --abort" }

// pausedStates are the Git state paths under which porcelain git commit joins
// the paused operation instead of making an ordinary commit: it concludes a
// merge, pick or revert without its content, or lands on a rebase's detached
// HEAD, which the rebase's abort then discards. Bisect is absent because
// commit is ordinary there.
var pausedStates = []PausedError{
	{"MERGE_HEAD", "merge", "a paused merge would absorb this commit; finish or abort it (git merge --continue or --abort), then retry"},
	{"CHERRY_PICK_HEAD", "cherry-pick", "a paused cherry-pick would absorb this commit; finish or abort it (git cherry-pick --continue or --abort), then retry"},
	{"REVERT_HEAD", "revert", "a paused revert would absorb this commit; finish or abort it (git revert --continue or --abort), then retry"},
	{"rebase-merge", "rebase", "a paused rebase would carry this commit off the branch; finish or abort it (git rebase --continue or --abort), then retry"},
	{"rebase-apply", "rebase", "a paused rebase would carry this commit off the branch; finish or abort it (git rebase --continue or --abort), then retry"},
}

// PausedOperation reports the operation paused in dir's worktree, or nil when
// none is. State paths resolve per worktree, so a pause in a linked worktree
// and one in its main checkout are independent. A probe failure is returned
// as the error: neither a pause nor its absence.
func PausedOperation(dir string) (*PausedError, error) {
	names := make([]string, 0, len(pausedStates))
	for _, s := range pausedStates {
		names = append(names, s.State)
	}
	paths, err := operationPaths(dir, names...)
	if err != nil {
		return nil, err
	}
	for i, s := range pausedStates {
		_, err := os.Lstat(paths[i])
		if err == nil {
			p := s
			return &p, nil
		}
		if !errors.Is(err, fs.ErrNotExist) {
			return nil, err
		}
	}
	return nil, nil
}

// RebaseInProgress checks both rebase backends in dir's worktree. An
// inspection failure or unexpected state path cannot establish ownership.
func RebaseInProgress(dir string) (bool, error) {
	paths, err := operationPaths(dir, "rebase-merge", "rebase-apply")
	if err != nil {
		return false, err
	}
	var rebase bool
	for _, path := range paths {
		info, err := os.Lstat(path)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return false, err
		}
		if !info.IsDir() {
			return false, fmt.Errorf("git: expected a rebase state directory at %s", path)
		}
		rebase = true
	}
	return rebase, nil
}

func operationPaths(dir string, names ...string) ([]string, error) {
	args := []string{"rev-parse", "--path-format=absolute"}
	for _, name := range names {
		args = append(args, "--git-path", name)
	}
	out, err := Output(dir, args...)
	if err != nil {
		return nil, err
	}
	paths := strings.Split(strings.TrimSuffix(out, "\n"), "\n")
	if len(paths) != len(names) {
		return nil, fmt.Errorf("git: rev-parse returned %d paths for %d state names", len(paths), len(names))
	}
	for _, path := range paths {
		if !filepath.IsAbs(path) {
			return nil, fmt.Errorf("git: rev-parse returned a non-absolute state path %q", path)
		}
	}
	return paths, nil
}

// refuseCommitWhilePaused is the exec-point check: a git commit started
// during a paused operation is refused before Git runs. Other subcommands
// pass untouched. It bounds only the start of the commit; an operation
// begun between this probe and the commit is not seen.
func refuseCommitWhilePaused(dir string, args []string) error {
	if subcommand(args) != "commit" {
		return nil
	}
	p, err := PausedOperation(dir)
	if err != nil {
		return err
	}
	if p != nil {
		return p
	}
	return nil
}

// subcommand returns the first argument after any leading -c key=value
// pairs.
func subcommand(args []string) string {
	for len(args) >= 2 && args[0] == "-c" {
		args = args[2:]
	}
	if len(args) == 0 {
		return ""
	}
	return args[0]
}
