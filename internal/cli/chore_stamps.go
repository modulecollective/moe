package cli

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/modulecollective/moe/internal/chore"
	"github.com/modulecollective/moe/internal/git"
	"github.com/modulecollective/moe/internal/project"
	"github.com/modulecollective/moe/internal/sync"
)

func touchedChoresForBranch(root, projectID, clonePath, baseBranch, branch string) []string {
	paths := changedPathsBetween(clonePath, "origin/"+baseBranch+"..."+branch)
	return touchedChores(root, projectID, paths)
}

// reconcileFetchTimeout bounds the fetch of the PR's comparison commits.
// Tests shorten it to exercise timeout recovery.
var reconcileFetchTimeout = 30 * time.Second

func touchedChoresForPR(root, projectID, prURL string, state *sync.PRState) ([]string, error) {
	defs, err := chore.LoadProject(root, projectID)
	if err != nil {
		return nil, err
	}
	var paths []string
	if slices.ContainsFunc(defs, func(d chore.Definition) bool {
		return d.Trigger != "" && d.Trigger != "*"
	}) {
		paths, err = mergedPRPaths(root, projectID, prURL, state)
		if err != nil {
			return nil, err
		}
	}
	return chore.MatchChangedPaths(defs, projectID, paths), nil
}

func mergedPRPaths(root, projectID, prURL string, state *sync.PRState) ([]string, error) {
	prefix, count, err := sync.PRFilesOf(prURL)
	if err == nil && prefix != nil && count != nil && len(prefix) == *count {
		return prefix, nil
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return nil, err
	}

	dir := filepath.Join(root, project.SubmoduleDir(projectID))
	paths, diffErr := comparePRPaths(dir, state.BaseRefOID, state.HeadRefOID)
	if diffErr != nil {
		return nil, fmt.Errorf("verify PR changed paths: %w", errors.Join(err, diffErr))
	}
	if count != nil && len(paths) != *count {
		return nil, fmt.Errorf("PR comparison has %d changed paths, GitHub reported %d", len(paths), *count)
	}
	if len(prefix) != 0 {
		changed := make(map[string]bool, len(paths))
		for _, path := range paths {
			changed[path] = true
		}
		for _, path := range prefix {
			if !changed[path] {
				return nil, fmt.Errorf("PR comparison is missing path %q reported by GitHub", path)
			}
		}
	}
	return paths, nil
}

func comparePRPaths(dir, base, head string) ([]string, error) {
	for _, oid := range []string{base, head} {
		if _, err := hex.DecodeString(oid); (len(oid) != 40 && len(oid) != 64) || err != nil {
			return nil, fmt.Errorf("gh PR state did not report valid base and head commit OIDs")
		}
	}
	// Pin the submodule's gitdir so an uninitialized submodule cannot
	// fall through to the bureaucracy repository's Git configuration.
	diff := append([]string{"--git-dir=.git", "--no-replace-objects", "diff", "--find-renames"},
		changedPathDiffArgs(base+"..."+head)...)
	out, err := git.OutputLocal(dir, diff...)
	if err != nil {
		ctx, cancel := context.WithTimeout(context.Background(), reconcileFetchTimeout)
		fetchOut, fetchErr := git.CombinedContext(ctx, dir, "--git-dir=.git",
			"fetch", "--quiet", "--no-tags", "--no-recurse-submodules", "--no-write-fetch-head", "origin", base, head)
		cancel()
		if fetchErr != nil {
			return nil, fmt.Errorf("git fetch origin %s %s: %w (%s)", git.ShortSHA(base), git.ShortSHA(head), fetchErr, fetchOut)
		}
		out, err = git.OutputLocal(dir, diff...)
		if err != nil {
			return nil, err
		}
	}
	return splitChangedPaths(out), nil
}

func changedPathsBetween(dir, comparison string) []string {
	args := append([]string{"diff"}, changedPathDiffArgs(comparison)...)
	out, err := git.Output(dir, args...)
	if err != nil {
		return nil
	}
	return splitChangedPaths(out)
}

func changedPathDiffArgs(comparison string) []string {
	return []string{"--name-only", "-z", "--ignore-submodules=none", comparison, "--"}
}

func splitChangedPaths(out string) []string {
	if out == "" {
		return nil
	}
	return strings.Split(strings.TrimSuffix(out, "\x00"), "\x00")
}

func touchedChores(root, projectID string, paths []string) []string {
	defs, err := chore.LoadAll(root)
	if err != nil {
		return nil
	}
	return chore.MatchChangedPaths(defs, projectID, paths)
}
