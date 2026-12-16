// Package push implements the git-side primitives behind `moe <wf>
// push`: pre-flight checks on the sandbox clone, the
// rebase-onto-default sync used by the pre-push hook,
// fast-forward-merging the run branch into the target's default
// branch, deleting the remote branch on success, and the GitHub PR
// flow used when --pr is set.
//
// The entry-point handler (cli/push.go) keeps the bureaucracy-side
// glue (run.json status flips through enterTerminal, repolock around
// commits, the chain-back to a fresh build session on conflict). This
// package is the operations layer those steps delegate to. The Git
// primitives take explicit clone paths and refs and emit progress
// through cliout.
package push

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/modulecollective/moe/internal/cliout"
	"github.com/modulecollective/moe/internal/git"
	"github.com/modulecollective/moe/internal/project"
	"github.com/modulecollective/moe/internal/sandbox"
	"github.com/modulecollective/moe/internal/sync"
	"github.com/modulecollective/moe/internal/trailers"
)

// RemoteGit carries the ship context and per-transfer deadline. Its zero
// value keeps Git in foreground mode.
type RemoteGit struct {
	Context context.Context
	Timeout time.Duration
}

func (g RemoteGit) commandContext() (context.Context, context.CancelFunc) {
	ctx := g.Context
	if ctx == nil {
		ctx = context.Background()
	}
	if g.Timeout > 0 {
		return context.WithTimeout(ctx, g.Timeout)
	}
	return ctx, func() {}
}

// RebaseConflictError carries the failed rebase's diagnostic context
// from EnsureRebasedOntoDefault up to the caller, where it triggers
// the chain-back to a fresh build session. Populated only on a
// conflict; nil from EnsureRebasedOntoDefault means the run branch
// was already linear above the default tip or the rebase landed and
// verified cleanly. The rebase is aborted and the run branch is
// attached and clean at OriginalTip before this is returned.
type RebaseConflictError struct {
	Branch        string
	DefaultBranch string
	Conflicts     []string
	// OriginalTip is the run branch tip the abort restored; earlier
	// conflict resolutions are reachable from it.
	OriginalTip string
	// DefaultTip is the fetched default commit the rebase targeted.
	DefaultTip string
}

func (e *RebaseConflictError) Error() string {
	return fmt.Sprintf("push: rebase %s onto origin/%s hit conflicts in %d file(s); aborted",
		e.Branch, e.DefaultBranch, len(e.Conflicts))
}

// LinearReplayError reports a merge-free replay of a run branch that
// completed without conflicts but could not be shown to preserve the
// reviewed work: the replayed tree differs from the expected one, the
// replay left no commits above the default tip, or the default and the
// original tip do not merge cleanly. The replay is not promoted; the
// run branch is attached and clean at OriginalTip.
type LinearReplayError struct {
	Branch        string
	DefaultBranch string
	OriginalTip   string
	DefaultTip    string
	// Candidate is the replayed commit that failed the check.
	Candidate string
	// Check names the failed check.
	Check string
}

func (e *LinearReplayError) Error() string {
	return fmt.Sprintf("push: replaying %s onto origin/%s without merge commits failed a check: %s; kept %s at %s (default %s)",
		e.Branch, e.DefaultBranch, e.Check, e.Branch, e.OriginalTip, e.DefaultTip)
}

// EnsureRebasedOntoDefault fetches origin's default branch and leaves
// `branch` descending from the fetched tip D with no merge commits in
// D..branch. Merges already reachable from D are fine.
//
//   - Linear and includes D: the tip is kept exactly; no rebase.
//   - Linear and missing D: the branch is rebased onto D.
//   - A merge above D (whether or not D advanced): the branch is replayed
//     detached without merges, and the candidate is promoted only when it
//     descends from D linearly and its tree matches the original tip's
//     (D included) or the clean merge-tree of D and the tip (D advanced).
//
// Returns nil once the attached run branch satisfies the rule,
// *RebaseConflictError on a replay conflict, *LinearReplayError when a
// clean replay failed its preservation check, and a plain error on any
// probe, setup, abort, ref-update or checkout failure. Both typed errors
// come back with the run branch attached and clean at its original tip.
// HEAD must be attached to the run branch on entry.
func (g RemoteGit) EnsureRebasedOntoDefault(clonePath, branch, defaultBranch string, stdout io.Writer) error {
	cliout.Printf(stdout, "fetching origin/%s...\n", defaultBranch)
	if err := g.fetchDefault(clonePath, defaultBranch); err != nil {
		return err
	}

	originRef := "refs/remotes/origin/" + defaultBranch
	base, err := git.ResolveCommit(clonePath, originRef)
	if err != nil {
		return fmt.Errorf("push: resolve %s: %w", originRef, err)
	}
	r := rebaseTarget{dir: clonePath, branch: branch, defaultBranch: defaultBranch, base: base}
	if r.tip, err = git.ResolveCommit(clonePath, r.ref()); err != nil {
		return fmt.Errorf("push: resolve %s: %w", branch, err)
	}
	if err := r.requireAttached(); err != nil {
		return err
	}
	if paused, err := git.RebaseInProgress(clonePath); err != nil {
		return fmt.Errorf("push: check for a paused rebase in %s: %w", clonePath, err)
	} else if paused {
		return fmt.Errorf("push: %s is mid-rebase; finish or abort it before pushing %s", clonePath, branch)
	}
	h, err := readHistory(clonePath, base, r.tip)
	if err != nil {
		return err
	}
	switch {
	case h.includesBase && !h.hasMerge:
		return nil
	case !h.hasMerge:
		return r.rebaseLinear(stdout)
	default:
		return r.replayWithoutMerges(h, stdout)
	}
}

// rebaseTarget is one rebase attempt: the run branch at tip, onto base.
type rebaseTarget struct {
	dir, branch, defaultBranch string
	base, tip                  string
}

func (r rebaseTarget) ref() string { return "refs/heads/" + r.branch }

// rebaseArgs pins the replay shape against rebase.rebaseMerges,
// rebase.updateRefs and rebase.autoSquash in the clone's config.
func rebaseArgs(rest ...string) []string {
	return append([]string{"rebase", "--no-rebase-merges", "--no-update-refs", "--no-autosquash"}, rest...)
}

// rebaseLinear is the existing path for a linear branch missing base.
func (r rebaseTarget) rebaseLinear(stdout io.Writer) error {
	cliout.Printf(stdout, "rebasing %s onto origin/%s...\n", r.branch, r.defaultBranch)
	if out, err := git.Combined(r.dir, rebaseArgs(r.base)...); err != nil {
		return r.replayFailed(out, err)
	}
	if err := r.verifyShippable(); err != nil {
		return err
	}
	cliout.Printf(stdout, "rebased %s onto origin/%s\n", r.branch, r.defaultBranch)
	return nil
}

// replayWithoutMerges replays base..tip detached, checks the candidate
// and promotes it only when it preserves the reviewed work.
func (r rebaseTarget) replayWithoutMerges(h history, stdout io.Writer) error {
	cliout.Printf(stdout, "%s has merge commits above origin/%s; replaying it without them...\n", r.branch, r.defaultBranch)
	// Full IDs for both ends: the run branch stays at tip while Git
	// builds the candidate on a detached HEAD.
	if out, err := git.Combined(r.dir, rebaseArgs(r.base, r.tip)...); err != nil {
		return r.replayFailed(out, err)
	}
	candidate, err := git.ResolveCommit(r.dir, "HEAD")
	if err != nil {
		return r.stop("read the replayed commit", err, "")
	}
	if attached, err := r.headAttached(); err != nil {
		return r.stop("check HEAD after the replay", err, candidate)
	} else if attached {
		return r.stop("check HEAD after the replay", errors.New("HEAD is attached; the replay was expected to stay detached"), candidate)
	}
	if now, err := git.ResolveCommit(r.dir, r.ref()); err != nil || now != r.tip {
		return r.stop("check the run branch after the replay",
			fmt.Errorf("run branch moved to %q during the replay (%v)", now, err), candidate)
	}
	check, err := r.checkCandidate(h, candidate)
	if err != nil {
		if rerr := r.restore(); rerr != nil {
			return r.stop("restore the run branch after a failed check", fmt.Errorf("%w (after: %v)", rerr, err), candidate)
		}
		return err
	}
	if check != "" {
		if err := r.restore(); err != nil {
			return r.stop("restore the run branch after a failed replay check", err, candidate)
		}
		return &LinearReplayError{
			Branch: r.branch, DefaultBranch: r.defaultBranch,
			OriginalTip: r.tip, DefaultTip: r.base, Candidate: candidate, Check: check,
		}
	}
	msg := "moe push: replay " + r.branch + " onto " + r.base + " without merges"
	if out, err := git.Combined(r.dir, "update-ref", "-m", msg, r.ref(), candidate, r.tip); err != nil {
		if rerr := r.restore(); rerr != nil {
			return r.stop("promote the replay", fmt.Errorf("%w (%s); restore also failed: %v", err, out, rerr), candidate)
		}
		return r.stop("promote the replay", fmt.Errorf("%w (%s)", err, out), candidate)
	}
	if out, err := git.Combined(r.dir, "symbolic-ref", "-m", msg, "HEAD", r.ref()); err != nil {
		return r.stop("reattach HEAD to the promoted run branch", fmt.Errorf("%w (%s)", err, out), candidate)
	}
	if err := r.verifyShippable(); err != nil {
		return err
	}
	cliout.Printf(stdout, "replayed %s onto origin/%s without merge commits (%s -> %s)\n",
		r.branch, r.defaultBranch, git.ShortSHA(r.tip), git.ShortSHA(candidate))
	return nil
}

// checkCandidate returns the failed preservation check, or "" when the
// candidate may replace the run branch. An error means a check could
// not run.
func (r rebaseTarget) checkCandidate(h history, candidate string) (string, error) {
	if candidate == r.base {
		return "the replay left no commits above the default tip", nil
	}
	ch, err := readHistory(r.dir, r.base, candidate)
	if err != nil {
		return "", err
	}
	if !ch.includesBase || ch.hasMerge {
		return "", fmt.Errorf("push: replayed commit %s is not a linear descendant of %s", candidate, r.base)
	}
	got, err := git.ResolveTree(r.dir, candidate)
	if err != nil {
		return "", fmt.Errorf("push: read tree of %s: %w", candidate, err)
	}
	if h.includesBase {
		want, err := git.ResolveTree(r.dir, r.tip)
		if err != nil {
			return "", fmt.Errorf("push: read tree of %s: %w", r.tip, err)
		}
		if got != want {
			return fmt.Sprintf("replayed tree %s differs from the original tip's tree %s", got, want), nil
		}
		return "", nil
	}
	out, err := git.Output(r.dir, "merge-tree", "--write-tree", "--no-messages", r.base, r.tip)
	if exitCode(err) == 1 {
		return fmt.Sprintf("the default tip and the original tip do not merge cleanly (git merge-tree %s %s)", r.base, r.tip), nil
	}
	if err != nil {
		return "", fmt.Errorf("push: merge-tree %s %s: %w", r.base, r.tip, err)
	}
	want, _, _ := strings.Cut(strings.TrimSpace(out), "\n")
	if got != want {
		return fmt.Sprintf("replayed tree %s differs from the merge of the default and original tips %s", got, want), nil
	}
	return "", nil
}

// replayFailed handles a rebase that exited non-zero. A rebase paused
// at a conflict is aborted and the run branch restored before the typed
// conflict returns. A rebase that never started (or stopped for another
// reason) is not reported as a conflict.
func (r rebaseTarget) replayFailed(out string, rebaseErr error) error {
	paused, err := git.RebaseInProgress(r.dir)
	if err != nil {
		return r.stop("inspect the failed rebase", fmt.Errorf("%w (rebase: %v: %s)", err, rebaseErr, out), "")
	}
	if !paused {
		// Nothing to abort. Reattach if the failed start left HEAD
		// detached at the untouched tip.
		cause := fmt.Errorf("%w (%s)", rebaseErr, out)
		if err := r.restore(); err != nil {
			return r.stop("start the rebase", fmt.Errorf("%w; reattach also failed: %v", cause, err), "")
		}
		return r.stop("start the rebase", cause, "")
	}
	// Capture the conflict file list before the abort discards the
	// rebase state, so the kickoff prompt can name them.
	conflicts := unmergedPaths(r.dir)
	if abortOut, err := git.Combined(r.dir, "rebase", "--abort"); err != nil {
		// The paused state stays for inspection.
		return fmt.Errorf("push: rebase %s onto origin/%s failed and --abort also failed: %w (%s); rebase output: %s; tip %s, default %s",
			r.branch, r.defaultBranch, err, abortOut, out, r.tip, r.base)
	}
	if err := r.restore(); err != nil {
		return r.stop("restore the run branch after aborting the rebase", err, "")
	}
	return &RebaseConflictError{
		Branch:        r.branch,
		DefaultBranch: r.defaultBranch,
		Conflicts:     conflicts,
		OriginalTip:   r.tip,
		DefaultTip:    r.base,
	}
}

// restore leaves HEAD attached to the run branch at its original tip
// with a clean tracked checkout. A detached HEAD is switched back to
// the branch; Git refuses that switch rather than discard local edits.
func (r rebaseTarget) restore() error {
	attached, err := r.headAttached()
	if err != nil {
		return err
	}
	if !attached {
		if out, err := git.Combined(r.dir, "switch", "--quiet", "--no-guess", r.branch); err != nil {
			return fmt.Errorf("switch back to %s: %w (%s)", r.branch, err, out)
		}
	}
	return r.verifyCheckout(r.tip)
}

// verifyShippable checks the attached run branch after a rebase: a
// clean checkout whose tip descends from base with no merges above it.
func (r rebaseTarget) verifyShippable() error {
	tip, err := git.ResolveCommit(r.dir, r.ref())
	if err != nil {
		return r.stop("resolve the rebased run branch", err, "")
	}
	if err := r.verifyCheckout(tip); err != nil {
		return r.stop("verify the rebased checkout", err, tip)
	}
	h, err := readHistory(r.dir, r.base, tip)
	if err != nil {
		return err
	}
	if !h.includesBase || h.hasMerge {
		return r.stop("verify the rebased history",
			fmt.Errorf("%s is not a linear descendant of %s", tip, r.base), tip)
	}
	return nil
}

// verifyCheckout requires HEAD attached to the run branch at want, no
// paused rebase and no tracked changes.
func (r rebaseTarget) verifyCheckout(want string) error {
	if err := r.requireAttached(); err != nil {
		return err
	}
	got, err := git.ResolveCommit(r.dir, r.ref())
	if err != nil {
		return err
	}
	if got != want {
		return fmt.Errorf("%s is at %s, want %s", r.branch, got, want)
	}
	if paused, err := git.RebaseInProgress(r.dir); err != nil {
		return err
	} else if paused {
		return errors.New("a rebase is still in progress")
	}
	entries, err := git.TrackedStatus(r.dir)
	if err != nil {
		return err
	}
	if len(entries) > 0 {
		return fmt.Errorf("checkout has %d tracked change(s)\n%s", len(entries), listedPaths(entries))
	}
	return nil
}

// headAttached reports whether HEAD is a symbolic ref to the run
// branch. Detached reads as false; attached to another branch is an
// error.
func (r rebaseTarget) headAttached() (bool, error) {
	out, err := git.Output(r.dir, "symbolic-ref", "--quiet", "HEAD")
	if exitCode(err) == 1 {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("read HEAD: %w", err)
	}
	if ref := strings.TrimSpace(out); ref != r.ref() {
		return false, fmt.Errorf("HEAD is on %s, not %s", ref, r.ref())
	}
	return true, nil
}

func (r rebaseTarget) requireAttached() error {
	attached, err := r.headAttached()
	if err == nil && !attached {
		err = fmt.Errorf("HEAD is detached, not on %s", r.ref())
	}
	if err != nil {
		return fmt.Errorf("push: %s must have %s checked out: %w", r.dir, r.branch, err)
	}
	return nil
}

// stop renders a loud failure naming the step, branch and SHAs.
func (r rebaseTarget) stop(step string, err error, candidate string) error {
	shas := "tip " + r.tip + ", default " + r.base
	if candidate != "" {
		shas += ", candidate " + candidate
	}
	return fmt.Errorf("push: %s for %s in %s (%s): %w", step, r.branch, r.dir, shas, err)
}

// history is what readHistory learns about base..tip.
type history struct {
	includesBase bool
	hasMerge     bool
}

// readHistory reports whether tip descends from base and whether any
// merge commit sits in base..tip. Any probe failure is an error.
func readHistory(dir, base, tip string) (history, error) {
	var h history
	out, err := git.Combined(dir, "merge-base", "--is-ancestor", base, tip)
	switch {
	case err == nil:
		h.includesBase = true
	case exitCode(err) == 1:
	default:
		return h, fmt.Errorf("push: check whether %s descends from %s: %w (%s)", tip, base, err, out)
	}
	merges, err := git.Output(dir, "rev-list", "--merges", "--max-count=1", base+".."+tip)
	if err != nil {
		return h, fmt.Errorf("push: list merge commits in %s..%s: %w", base, tip, err)
	}
	h.hasMerge = strings.TrimSpace(merges) != ""
	return h, nil
}

// exitCode returns Git's exit status, or -1 when err is not an exit.
func exitCode(err error) int {
	if exitErr, ok := errors.AsType[*exec.ExitError](err); ok {
		return exitErr.ExitCode()
	}
	return -1
}

// DefaultAdvanced reports whether origin's default branch has moved
// past the local run branch — the one cause of a rejected ff-push that
// a retry can fix. It fetches origin/<defaultBranch>, then checks
// whether origin/<defaultBranch> is an ancestor of <branch>:
//
//   - not an ancestor → origin advanced past the branch tip → true.
//   - is an ancestor  → the branch still contains origin's tip, so the
//     ff-push rejection had another cause (auth, protected branch,
//     network) → false.
//
// This is the same fetch + is-ancestor probe EnsureRebasedOntoDefault
// opens with, run after a rejected ff-push to decide whether looping
// back through the pre-push hooks — which re-fetch and re-rebase — could
// turn the push into a fast-forward. Gating retry on it also stops an
// infinite loop on a persistent non-advance rejection: those return
// false and give up on the first attempt.
func (g RemoteGit) DefaultAdvanced(clonePath, branch, defaultBranch string) (bool, error) {
	if err := g.fetchDefault(clonePath, defaultBranch); err != nil {
		return false, err
	}
	originRef := "refs/remotes/origin/" + defaultBranch
	originSHA, err := git.RevParse(clonePath, originRef)
	if err != nil {
		return false, fmt.Errorf("push: resolve %s: %w", originRef, err)
	}
	branchSHA, err := git.RevParse(clonePath, "refs/heads/"+branch)
	if err != nil {
		return false, fmt.Errorf("push: resolve %s: %w", branch, err)
	}
	// origin/<default> already an ancestor of the branch → the branch
	// contains origin's tip → origin did not advance past it.
	if _, err := git.Combined(clonePath, "merge-base", "--is-ancestor", originSHA, branchSHA); err == nil {
		return false, nil
	}
	return true, nil
}

func (g RemoteGit) fetch(clonePath string, args ...string) (string, error) {
	ctx, cancel := g.commandContext()
	defer cancel()
	args = append([]string{"fetch"}, args...)
	if ctx.Done() != nil {
		return git.CombinedHeadless(ctx, clonePath, args...)
	}
	return git.CombinedContext(ctx, clonePath, args...)
}

func (g RemoteGit) fetchDefault(clonePath, defaultBranch string) error {
	if out, err := g.fetch(clonePath, "origin", defaultBranch); err != nil {
		return fmt.Errorf("push: fetch origin/%s: %w (%s)", defaultBranch, err, out)
	}
	return nil
}

// FetchRegisteredDefault reads the project's default tip into FETCH_HEAD.
// The run clone's origin may still point at the bureaucracy's submodule.
func (g RemoteGit) FetchRegisteredDefault(clonePath, remote, defaultBranch string) (string, error) {
	ref := "refs/heads/" + defaultBranch
	if out, err := g.fetch(clonePath, "--no-tags", "--no-prune", "--no-prune-tags",
		"--no-recurse-submodules", "--refmap=", "--", remote, ref); err != nil {
		return "", fmt.Errorf("fetch registered default %s: %w (%s)", ref, err, out)
	}
	tip, err := git.ResolveCommit(clonePath, "FETCH_HEAD")
	if err != nil {
		return "", fmt.Errorf("resolve fetched default %s: %w", ref, err)
	}
	return tip, nil
}

// PushBranch pushes `branch` to `remote` with -u so a fresh branch
// gets tracking set. Streams stdout/stderr so credential prompts and
// progress stay visible. force=true switches to --force-with-lease
// for the case where origin already has the branch and the local
// copy may have been rewritten (rebased) since the previous push;
// the lease still refuses to overwrite a concurrent third-party
// update.
func (g RemoteGit) PushBranch(clonePath, branch, remote string, force bool, stdout, stderr io.Writer) error {
	cliout.Printf(stdout, "pushing %s to %s...\n", branch, remote)
	args := []string{"push", "-u"}
	if force {
		args = append(args, "--force-with-lease")
	}
	args = append(args, "origin", branch)
	ctx, cancel := g.commandContext()
	defer cancel()
	if err := git.StreamContext(ctx, clonePath, stdout, stderr, args...); err != nil {
		return fmt.Errorf("push: publish branch %s: %w", branch, err)
	}
	return nil
}

// OriginHasBranch returns true when origin currently advertises
// refs/heads/<branch> — i.e. a prior `--pr` cycle already pushed this
// branch and the upcoming push needs --force-with-lease (when paired
// with a rebase). Uses `git ls-remote` because the clone may not have
// a remote-tracking ref for the run branch.
func (g RemoteGit) OriginHasBranch(clonePath, branch string) (bool, error) {
	ctx, cancel := g.commandContext()
	defer cancel()
	out, err := git.OutputContext(ctx, clonePath, "ls-remote", "--heads", "origin", branch)
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
		return false, fmt.Errorf("push: advertise branch %s: %w", branch, err)
	}
	if err != nil {
		// Treat ls-remote failure as "unknown" → fall back to plain push.
		// A real network failure will surface again on the actual push.
		return false, nil
	}
	for line := range strings.SplitSeq(out, "\n") {
		if _, ref, ok := strings.Cut(line, "\t"); ok && ref == "refs/heads/"+branch {
			return true, nil
		}
	}
	return false, nil
}

// FastForwardToDefault fast-forwards the remote's default branch to
// the tip of `branch` via `git push origin <branch>:<default>`. The
// push is rejected server-side if it isn't a fast-forward — no
// --force, ever.
func (g RemoteGit) FastForwardToDefault(clonePath, branch, defaultBranch string, stdout, stderr io.Writer) error {
	ctx, cancel := g.commandContext()
	defer cancel()
	if err := git.StreamContext(ctx, clonePath, stdout, stderr, "push", "origin", branch+":"+defaultBranch); err != nil {
		return fmt.Errorf("push: ff-merge %s into %s: %w", branch, defaultBranch, err)
	}
	return nil
}

// DeleteRemoteBranch removes `branch` from origin. The caller decides
// whether failure is fatal — the merge path treats it as a soft
// warning because the merge has already landed by then.
func (g RemoteGit) DeleteRemoteBranch(clonePath, branch string, stdout, stderr io.Writer) error {
	cliout.Printf(stdout, "deleting %s on origin...\n", branch)
	ctx, cancel := g.commandContext()
	defer cancel()
	if err := git.StreamContext(ctx, clonePath, stdout, stderr, "push", "origin", "--delete", branch); err != nil {
		return fmt.Errorf("push: delete remote branch %s: %w", branch, err)
	}
	return nil
}

// CheckCleanWorkTree refuses to push when the sandbox has uncommitted
// changes — staged, unstaged, or untracked. The agent is responsible
// for committing inside the sandbox before exiting; if it didn't, the
// loose edits would silently be left behind by the push and we'd ship
// a branch that doesn't reflect the agent's actual work. `rerun` is
// the rendered command whose agent writes the run's code; the error
// offers it as the way back, and drops that clause when rerun is empty.
// This package names no stage — the caller (cli/push.go) renders it.
//
// A Claude Code sandbox's bind-mount targets are not agent edits and
// are filtered out by sandbox.DropMountTargets. The runtime plants one
// for each host path it masks (`.mcp.json`, `.claude/*`, `.bashrc`, …)
// in the clone, and the agent cannot remove them. Push runs outside
// the sandbox, after the agent exits, where each is an untracked
// 0-byte mode-0444 regular file; from inside one it is a /dev/null
// character device. The refusal lists what survived the filter, so a
// miss names its paths instead of only a count.
func CheckCleanWorkTree(clonePath, rerun string) error {
	entries, err := git.Status(clonePath)
	if err != nil {
		return fmt.Errorf("push: git status in sandbox: %w", err)
	}
	entries = sandbox.DropMountTargets(clonePath, entries)
	if len(entries) == 0 {
		return nil
	}
	return fmt.Errorf(`push: sandbox clone has %d uncommitted file(s) — the agent edited but did not commit
%s       sandbox: %s
       %s`, len(entries), listedPaths(entries), clonePath, commitHint(rerun, "commit manually in the sandbox"))
}

// listedPathsCap bounds the paths a clean-tree refusal prints.
const listedPathsCap = 10

// listedPaths renders the entries' paths one per indented line, capped
// at listedPathsCap with an "and N more" line for the rest.
func listedPaths(entries []git.StatusEntry) string {
	var b strings.Builder
	for i, e := range entries {
		if i == listedPathsCap {
			fmt.Fprintf(&b, "         … and %d more\n", len(entries)-i)
			break
		}
		fmt.Fprintf(&b, "         %s %s\n", e.XY, e.Path)
	}
	return b.String()
}

// commitHint is the way-back clause both guards end on: re-run the
// agent's stage and have it commit, or the manual alternative. With no
// rerun command only the manual half survives.
func commitHint(rerun, manual string) string {
	if rerun == "" {
		return manual
	}
	return "re-run `" + rerun + "` and ask the agent to commit, or " + manual
}

// CheckBranchHasCommits confirms the sandbox clone has `branch` and
// that it's ahead of `base`. A branch at zero commits-ahead means the
// agent didn't actually commit anything. `rerun` is the rendered
// command whose agent writes the run's code, as for CheckCleanWorkTree.
func CheckBranchHasCommits(clonePath, branch, base, rerun string) error {
	if !git.HasRef(clonePath, "refs/heads/"+branch) {
		return fmt.Errorf("push: branch %q does not exist in sandbox clone; %s", branch, commitHint(rerun, "commit to it manually in the sandbox"))
	}
	// If AheadOf can't compute a count — an unknown base ref (a sandbox
	// clone of a detached submodule has no local `main`), or any other
	// rev-list failure — deliberately skip this guard. Blocking a push
	// on a count we couldn't compute is the wrong-refusal bug; the push
	// itself surfaces any real error a moment later.
	n, err := git.AheadOf(clonePath, base, branch)
	if err != nil {
		return nil
	}
	if n == 0 {
		return fmt.Errorf("push: branch %q has no commits ahead of %q; nothing to push", branch, base)
	}
	return nil
}

// EnsureOrigin makes sure origin in the sandbox clone points at
// `remote`. Fresh clones have origin pointing at the local submodule
// path (the clone source), which cannot be pushed to GitHub.
//
// It is also the first config write push makes, so the sandbox's
// leftover config.lock is cleared here — see clearSandboxConfigLock.
func EnsureOrigin(clonePath, remote string) error {
	if err := clearSandboxConfigLock(clonePath); err != nil {
		return err
	}
	out, err := git.Output(clonePath, "remote", "get-url", "origin")
	if err != nil {
		if combined, err := git.Combined(clonePath, "remote", "add", "origin", remote); err != nil {
			return fmt.Errorf("push: add origin: %w (%s)", err, combined)
		}
		return nil
	}
	current := strings.TrimSpace(out)
	if current == remote {
		return nil
	}
	if combined, err := git.Combined(clonePath, "remote", "set-url", "origin", remote); err != nil {
		return fmt.Errorf("push: set-url origin: %w (%s)", err, combined)
	}
	return nil
}

// clearSandboxConfigLock removes a `.git/config.lock` the agent
// sandbox left behind in the clone.
//
// Claude Code's Bash sandbox (2.1.257) protects git config in every
// add-dir repo by bind-mounting masks over `.git/config` *and*
// `.git/config.lock`, so a sandboxed command can never take the lock.
// The mount needs a target, and config.lock does not normally exist,
// so the runtime creates one on the real filesystem — a 0-byte file —
// and never removes it. To git that is somebody's live lock: every
// config write afterwards (`remote set-url` here, `push -u` two steps
// later) dies with "could not lock config file .git/config: File
// exists", and every sdlc push after a build or review stage hits it.
//
// A real git lock is empty only for the instant between create and
// write, and git removes it on any exit short of SIGKILL, so a 0-byte
// config.lock that is still there when push runs has no writer.
// Anything with content is left alone — that is an in-flight config
// write, and the git error that follows names it.
func clearSandboxConfigLock(clonePath string) error {
	gitDir, err := git.Output(clonePath, "rev-parse", "--absolute-git-dir")
	if err != nil {
		return nil
	}
	lock := filepath.Join(strings.TrimSpace(gitDir), "config.lock")
	info, err := os.Stat(lock)
	if err != nil || !info.Mode().IsRegular() || info.Size() != 0 {
		return nil
	}
	if err := os.Remove(lock); err != nil {
		return fmt.Errorf("push: remove stale sandbox config.lock: %w", err)
	}
	return nil
}

// GHRepoSpec derives the owner/repo spec that `gh --repo` wants from a
// project's remote URL. Accepts HTTPS
// (https://github.com/owner/repo[.git]) and SSH
// (git@github.com:owner/repo[.git]) forms.
func GHRepoSpec(pj *project.Metadata) (string, error) {
	remote, err := pj.RegisteredRemote()
	if err != nil {
		return "", err
	}
	s := strings.TrimSuffix(remote, ".git")
	// SSH form: git@host:owner/repo
	if i := strings.Index(s, "@"); i >= 0 {
		if j := strings.Index(s, ":"); j >= 0 && j > i {
			return s[j+1:], nil
		}
	}
	// HTTPS form: https://host/owner/repo
	if _, after, ok := strings.Cut(s, "://"); ok {
		if _, path, ok := strings.Cut(after, "/"); ok {
			return path, nil
		}
	}
	return "", fmt.Errorf("push: cannot derive owner/repo from remote %q", remote)
}

// FindOpenPR returns (url, exists, err) for an open PR on `branch` in
// `repo`. Uses `gh pr list` rather than `gh pr view` because list
// returns an empty array on no-match (exit 0) while view exits non-zero
// in the same case, and distinguishing "no PR" from "gh failed" matters.
// Bounded by sync.GH's deadline, like every other gh call moe makes.
func FindOpenPR(repo, branch string) (string, bool, error) {
	out, err := sync.GH("pr", "list",
		"--repo", repo,
		"--head", branch,
		"--state", "open",
		"--json", "url",
		"--limit", "1",
	)
	if err != nil {
		return "", false, fmt.Errorf("push: %w", err)
	}
	var items []struct {
		URL string `json:"url"`
	}
	if err := json.Unmarshal(out, &items); err != nil {
		return "", false, fmt.Errorf("push: parse gh pr list output: %w", err)
	}
	if len(items) == 0 {
		return "", false, nil
	}
	return items[0].URL, true, nil
}

// CreatePR runs `gh pr create` through sync.GHContext and returns the URL
// printed on stdout. Errors from gh (auth, permissions, repo not found)
// carry its stderr. A deadline or interruption can leave the outcome
// unknown. Each retry calls FindOpenPR before it attempts creation.
func CreatePR(ctx context.Context, repo, head, base, title, bodyFile string) (string, error) {
	out, err := sync.GHContext(ctx, "pr", "create",
		"--repo", repo,
		"--head", head,
		"--base", base,
		"--title", title,
		"--body-file", bodyFile,
	)
	if err != nil {
		return "", fmt.Errorf("push: %w", err)
	}
	for line := range strings.SplitSeq(string(out), "\n") {
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, "https://") {
			return line, nil
		}
	}
	return "", fmt.Errorf("push: gh pr create succeeded but printed no URL: %q", out)
}

// MergedSHA returns the merge SHA recorded in the most recent
// MoE-Merged trailer for the run, or "" if none has been recorded.
func MergedSHA(root, projectID, runID string) string {
	return TrailerValue(root, projectID, runID, "MoE-Merged")
}

// TrailerValue pulls the value from the most recent `<trailer>:` line
// in any commit scoped to the run identified by (projectID, runID).
// Returns "" when no such commit exists.
//
// This is the branch-deleting path — reconcileOnePushedRun reads MoE-PR
// then MoE-Merged through here, and a wrong read can flip a still-open
// run to merged and delete its remote branch. So it is doubly guarded:
// the greps are anchored and project-scoped (a prefix-extending sibling
// like `auth-2`, or the same slug in another project, can't match), and
// because the bodies are already in hand each record is re-parsed and
// its exact MoE-Run / MoE-Project trailers checked before the requested
// value is extracted, which also rejects a commit that merely quotes
// another run's trailer line.
func TrailerValue(root, projectID, runID, trailer string) string {
	out, err := git.Output(root, "log",
		"--all-match",
		"--grep", trailers.GrepPattern("MoE-Run", runID),
		"--grep", trailers.GrepPattern("MoE-Project", projectID),
		"--grep", trailer+":",
		"--format=%B", "-z",
	)
	if err != nil {
		return ""
	}
	prefix := trailer + ":"
	for body := range strings.SplitSeq(out, "\x00") {
		// Re-verify identity from the body before trusting the record —
		// grep anchoring narrows the candidate set, this makes the match
		// exact.
		var gotRun, gotProject, value string
		haveValue := false
		for line := range strings.SplitSeq(body, "\n") {
			line = strings.TrimSpace(line)
			if v, ok := strings.CutPrefix(line, "MoE-Run:"); ok && gotRun == "" {
				gotRun = strings.TrimSpace(v)
				continue
			}
			if v, ok := strings.CutPrefix(line, "MoE-Project:"); ok && gotProject == "" {
				gotProject = strings.TrimSpace(v)
				continue
			}
			if !haveValue && strings.HasPrefix(line, prefix) {
				value = strings.TrimSpace(strings.TrimPrefix(line, prefix))
				haveValue = true
			}
		}
		if gotRun == runID && gotProject == projectID && haveValue {
			return value
		}
	}
	return ""
}

// unmergedPaths reports the files git left in a conflicted (UU/AA/...)
// state — the same set `git status -s` would show with U/A markers.
// Used to name conflicting paths in the chain-back kickoff after the
// rebase has been --abort'd.
func unmergedPaths(clonePath string) []string {
	entries, err := git.Status(clonePath)
	if err != nil {
		return nil
	}
	var out []string
	for _, e := range entries {
		// XY codes: UU/AA/DD/AU/UA/DU/UD all indicate unmerged state.
		if e.XY[0] == 'U' || e.XY[1] == 'U' || e.XY == "AA" || e.XY == "DD" {
			out = append(out, e.Path)
		}
	}
	return out
}
