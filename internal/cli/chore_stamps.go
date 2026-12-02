package cli

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"time"

	"github.com/modulecollective/moe/internal/chore"
	"github.com/modulecollective/moe/internal/git"
	"github.com/modulecollective/moe/internal/project"
)

func touchedChoresForBranch(root, projectID, clonePath, baseBranch, branch string) []string {
	paths := changedPathsBetween(clonePath, "origin/"+baseBranch+"..."+branch)
	return touchedChores(root, projectID, paths)
}

// reconcileFetchTimeout bounds the merge-commit fetch in
// touchedChoresForCommit. The fetch asks for one commit that sync or the
// session has usually fetched already, so it normally returns in a
// second or two; 30s leaves room for a slow link without letting one run
// hold serve's heartbeat tick for long. A var so tests can shorten it.
var reconcileFetchTimeout = 30 * time.Second

// touchedChoresForCommit lists the chores whose trigger paths sha
// touched. It returns an error only when the fetch of sha hit its
// deadline: the caller must not commit a transition without trailers
// it could not compute. Any other fetch failure is ignored, and the
// diff that follows decides what is known.
func touchedChoresForCommit(root, projectID, sha string) ([]string, error) {
	if sha == "" {
		return nil, nil
	}
	dir := filepath.Join(root, project.SubmoduleDir(projectID))
	ctx, cancel := context.WithTimeout(context.Background(), reconcileFetchTimeout)
	defer cancel()
	if _, err := git.CombinedContext(ctx, dir, "fetch", "--quiet", "origin", sha); errors.Is(err, context.DeadlineExceeded) {
		return nil, fmt.Errorf("git fetch origin %s: %w", git.ShortSHA(sha), err)
	}
	paths := changedPathsBetween(dir, sha+"^1", sha)
	return touchedChores(root, projectID, paths), nil
}

func changedPathsBetween(dir string, revs ...string) []string {
	args := append([]string{"diff", "--name-only"}, revs...)
	out, err := git.Output(dir, args...)
	if err != nil {
		return nil
	}
	var paths []string
	for line := range strings.SplitSeq(out, "\n") {
		line = strings.TrimSpace(line)
		if line != "" {
			paths = append(paths, line)
		}
	}
	return paths
}

func touchedChores(root, projectID string, paths []string) []string {
	defs, err := chore.LoadAll(root)
	if err != nil {
		return nil
	}
	return chore.MatchChangedPaths(defs, projectID, paths)
}
