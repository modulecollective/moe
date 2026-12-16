package sync

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os/exec"
	"strings"
	"time"

	"github.com/modulecollective/moe/internal/git"
)

// JournalTransportTimeout is the budget for unattended journal refresh and
// drain, including index reads on refresh and a retry over a rival local push.
const JournalTransportTimeout = time.Minute

// RefreshForDiscovery refreshes the checked-out journal before an unattended
// docket pass. The caller holds repolock from entry through any cleanup.
func RefreshForDiscovery(ctx context.Context, root string) error {
	return refreshForDiscovery(ctx, root, JournalTransportTimeout)
}

func refreshForDiscovery(ctx context.Context, root string, timeout time.Duration) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	paused, err := git.PausedOperation(root)
	if err != nil {
		return fmt.Errorf("inspect Git operation state: %w", err)
	}
	if paused != nil {
		return fmt.Errorf("%s in %s. Run git status and %s: %w", paused.Summary(), root, paused.Recovery(), paused)
	}

	configured, err := discoveryUpstreamConfigured(root)
	if err != nil || !configured {
		return err
	}
	refresh, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	if err := git.ValidateWorktreeIndex(refresh, root); err != nil {
		return err
	}
	tracked, err := git.TrackedStatusContext(refresh, root)
	if err != nil {
		return fmt.Errorf("inspect tracked journal changes: %w", err)
	}
	if len(tracked) != 0 {
		return fmt.Errorf("tracked changes in %s. Run git status and reconcile the changes before retrying", root)
	}

	var output bytes.Buffer
	pullErr := pullOverLocalPush(root, func() error {
		return git.StreamWithIsolatedIndex(refresh, root, &output, &output, pullRebaseArgs...)
	}, nil)
	if pullErr != nil && output.Len() > 0 {
		pullErr = fmt.Errorf("%w\n%s", pullErr, strings.TrimSpace(output.String()))
	}
	return finishDiscoveryPull(refresh, root, pullErr, timeout)
}

// A missing tracking ref is repairable by fetch. Only absent configuration
// is a local-only branch. Keep a detached HEAD or a failed Git probe distinct.
func discoveryUpstreamConfigured(root string) (bool, error) {
	ref, err := git.Output(root, "symbolic-ref", "--quiet", "HEAD")
	if err != nil {
		return false, fmt.Errorf("inspect attached journal branch: %w", err)
	}
	branch, ok := strings.CutPrefix(strings.TrimSpace(ref), "refs/heads/")
	if !ok || branch == "" {
		return false, fmt.Errorf("unexpected journal branch %q", strings.TrimSpace(ref))
	}
	_, err = git.Output(root, "config", "--get-all", "branch."+branch+".merge")
	if exit, ok := errors.AsType[*exec.ExitError](err); ok && exit.ExitCode() == 1 {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("read upstream configuration for %s: %w", branch, err)
	}
	return true, nil
}

func finishDiscoveryPull(ctx context.Context, root string, pullErr error, timeout time.Duration) error {
	if git.IsIndexSettlementError(pullErr) {
		return pullErr
	}
	paused, err := git.PausedOperation(root)
	if err != nil {
		return errors.Join(pullErr, fmt.Errorf("inspect Git operation state after pull in %s. Run git status: %w", root, err))
	}
	if pullErr != nil && paused != nil && paused.Op == "rebase" {
		inProgress, err := git.RebaseInProgress(root)
		if err != nil || !inProgress {
			return errors.Join(pullErr, fmt.Errorf("cannot verify the rebase started by the pull in %s. Run git status", root), err)
		}
		// An interrupted or timed-out pull may have left a rebase. Finish
		// its one authorized abort under the lock with a fresh deadline.
		ctx, cancel := context.WithTimeout(context.Background(), timeout)
		defer cancel()
		_, err = abortPullRebase(ctx, root, git.StreamWithIsolatedIndex)
		if err != nil {
			return errors.Join(pullErr, err)
		}
		return fmt.Errorf("aborted the rebase started by the pull in %s. Run moe sync to reconcile manually: %w", root, pullErr)
	}
	if paused != nil {
		return errors.Join(pullErr, fmt.Errorf("%s after pull in %s. Run git status and %s: %w", paused.Summary(), root, paused.Recovery(), paused))
	}
	if pullErr != nil {
		return fmt.Errorf("journal pull failed in %s. Run git status before retrying: %w", root, pullErr)
	}
	unmerged, err := journalIndexUnmerged(ctx, root)
	if err != nil {
		return fmt.Errorf("inspect the journal index after pull: %w", err)
	}
	if unmerged {
		return fmt.Errorf("unmerged index after pull in %s. Run git status to inspect conflicts", root)
	}
	return nil
}

func journalIndexUnmerged(ctx context.Context, root string) (bool, error) {
	if err := git.ValidateWorktreeIndex(ctx, root); err != nil {
		return false, err
	}
	out, err := git.OutputContext(ctx, root, "ls-files", "--unmerged")
	return out != "", err
}
