package sync

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/modulecollective/moe/internal/agent/agenttest"
	"github.com/modulecollective/moe/internal/git"
	"github.com/modulecollective/moe/internal/git/gittest"
	"github.com/modulecollective/moe/internal/repolock"
)

func refreshLocked(t *testing.T, root string) error {
	t.Helper()
	return repolock.With(root, repolock.Options{Purpose: "docket-refresh"}, func() error {
		return RefreshForDiscovery(t.Context(), root)
	})
}

func requireDiscoveryError(t *testing.T, err error, substrings ...string) {
	t.Helper()
	if err == nil {
		t.Fatal("discovery unexpectedly succeeded")
	}
	for _, want := range substrings {
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("refresh error missing %q: %v", want, err)
		}
	}
}

func TestDiscoveryPullChecksTrackedDraftAndBranch(t *testing.T) {
	root, origin := pushMainFixture(t)
	gittest.WriteAndCommit(t, root, "draft.txt", "base\n", "tracked draft base")
	gittest.Run(t, root, "push")
	other := t.TempDir()
	gittest.Run(t, "", "clone", "-b", "main", origin, other)
	gittest.WriteAndCommit(t, other, "draft.txt", "remote edit\n", "peer edits the draft")
	gittest.Run(t, other, "push")
	local := gittest.HeadSHA(t, root)
	const draft = "local draft\n"
	gittest.WriteFile(t, filepath.Join(root, "draft.txt"), draft)

	for _, status := range []string{" M draft.txt", "M  draft.txt"} {
		err := refreshLocked(t, root)
		requireDiscoveryError(t, err, "tracked changes", "git status")
		got, readErr := os.ReadFile(filepath.Join(root, "draft.txt"))
		entries, statusErr := git.TrackedStatus(root)
		if readErr != nil || string(got) != draft || gittest.HeadSHA(t, root) != local ||
			statusErr != nil || len(entries) != 1 || entries[0].XY+" "+entries[0].Path != status {
			t.Fatalf("draft was disturbed: bytes %q, read %v, status %+v, status error %v", got, readErr, entries, statusErr)
		}
		gittest.Run(t, root, "add", "draft.txt")
	}
	if got := gittest.Output(t, root, "rev-parse", "@{u}"); got != local {
		t.Fatal("tracked draft was detected only after fetch")
	}

	gittest.Run(t, root, "checkout", "-b", "local-only")
	if err := refreshLocked(t, root); err != nil {
		t.Fatalf("local-only branch held: %v", err)
	}
	gittest.Run(t, root, "restore", "--staged", "--worktree", "draft.txt")
	gittest.Run(t, root, "checkout", "--detach")
	requireDiscoveryError(t, refreshLocked(t, root), "inspect attached journal branch")
	gittest.Run(t, root, "checkout", "main")
	if err := refreshLocked(t, root); err != nil || gittest.HeadSHA(t, root) != gittest.HeadSHA(t, other) {
		t.Fatalf("clean attached checkout did not refresh: %v", err)
	}
	t.Log("unstaged and staged drafts preserved before fetch; local-only proceeded; detached HEAD refused; clean main caught up")
}

func useDiscoveryGitShim(t *testing.T, script string) {
	t.Helper()
	real, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("DISCOVERY_REAL_GIT", real)
	agenttest.FakeOnPath(t, "git", "#!/bin/sh\n"+script+"\nexec \"$DISCOVERY_REAL_GIT\" \"$@\"\n")
}

// The Linux Git supervisor re-execs the test binary. Race instrumentation's
// default exit delay is test-runner overhead and would consume short Git
// deadlines before the transport or checkout reaches its gate.
func disableDiscoveryChildRaceExitDelay(t *testing.T) {
	t.Helper()
	t.Setenv("GORACE", strings.TrimSpace(os.Getenv("GORACE")+" atexit_sleep_ms=0"))
}

func TestDiscoveryPullAbortsOnlyItsOwnRebase(t *testing.T) {
	disableDiscoveryChildRaceExitDelay(t)
	for _, mode := range []string{"conflict", "pre-existing", "probe-before", "upstream-probe", "probe-after", "abort-fails", "success-with-pause", "deadline-after-conflict"} {
		t.Run(mode, func(t *testing.T) {
			root, origin := pushMainFixture(t)
			gittest.WriteAndCommit(t, root, "shared.txt", "base\n", "base content")
			gittest.Run(t, root, "push")
			peer := t.TempDir()
			gittest.Run(t, "", "clone", "-b", "main", origin, peer)
			gittest.WriteAndCommit(t, peer, "shared.txt", "remote\n", "peer edit")
			gittest.Run(t, peer, "push")
			gittest.WriteAndCommit(t, root, "shared.txt", "local\n", "local edit")
			gittest.Run(t, root, "config", "rebase.backend", "merge")
			local := gittest.HeadSHA(t, root)
			if mode == "pre-existing" {
				if err := git.Run(root, pullRebaseArgs...); err == nil {
					t.Fatal("fixture did not leave a conflicting rebase")
				}
			}

			attempts := filepath.Join(t.TempDir(), "attempts")
			t.Setenv("DISCOVERY_ATTEMPTS", attempts)
			t.Setenv("DISCOVERY_MODE", mode)
			useDiscoveryGitShim(t, `
if [ "$1" = config ] && [ "$2" = --get-all ] && [ "$DISCOVERY_MODE" = upstream-probe ]; then
  echo 'injected config read failure' >&2
  exit 73
fi
if [ "$1" = rev-parse ] && [ "$3" = --git-path ]; then
  if [ "$DISCOVERY_MODE" = probe-before ] ||
     { [ "$DISCOVERY_MODE" = probe-after ] && [ -d .git/rebase-merge ]; }; then
    echo 'injected state probe failure' >&2
    exit 73
  fi
fi
if [ "$1" = -c ] && [ "$3" = pull ]; then
  echo pull >>"$DISCOVERY_ATTEMPTS"
  if [ "$DISCOVERY_MODE" = deadline-after-conflict ]; then
    "$DISCOVERY_REAL_GIT" "$@" || exec sleep 15
    exit 74
  fi
  if [ "$DISCOVERY_MODE" = success-with-pause ]; then
    "$DISCOVERY_REAL_GIT" "$@"
    exit 0
  fi
fi
if [ "$1" = rebase ] && [ "$2" = --abort ]; then
  echo abort >>"$DISCOVERY_ATTEMPTS"
  if [ "$DISCOVERY_MODE" = abort-fails ]; then
    echo 'injected abort failure' >&2
    exit 71
  fi
fi`)
			var err error
			if mode == "deadline-after-conflict" {
				err = repolock.With(root, repolock.Options{Purpose: "docket-refresh"}, func() error {
					return refreshForDiscovery(t.Context(), root, 2*time.Second)
				})
				if !errors.Is(err, context.DeadlineExceeded) {
					t.Fatalf("expected timeout after real conflict: %v", err)
				}
			} else {
				err = refreshLocked(t, root)
			}

			var wantAttempts string
			switch mode {
			case "conflict", "deadline-after-conflict":
				requireDiscoveryError(t, err, "git", "pull", "CONFLICT", "aborted the rebase", "moe sync")
				wantAttempts = "pull\nabort\n"
				if gittest.HeadSHA(t, root) != local || gittest.Output(t, root, "show", "HEAD:shared.txt") != "local" ||
					gittest.Output(t, root, "status", "--porcelain") != "" {
					t.Fatal("abort failed to restore the local branch and clean index")
				}
				if err := repolock.With(root, repolock.Options{Purpose: "next-writer"}, func() error {
					return git.Run(root, "commit", "--allow-empty", "-m", "writer after abort")
				}); err != nil {
					t.Fatal(err)
				}
			case "pre-existing":
				requireDiscoveryError(t, err, "rebase paused", "git status")
			case "probe-before":
				requireDiscoveryError(t, err, "inspect Git operation state", "injected state probe failure")
			case "upstream-probe":
				requireDiscoveryError(t, err, "read upstream configuration", "injected config read failure")
			case "probe-after":
				requireDiscoveryError(t, err, "CONFLICT", "injected state probe failure", "git status")
				wantAttempts = "pull\n"
			case "success-with-pause":
				requireDiscoveryError(t, err, "rebase paused after pull", "git status")
				wantAttempts = "pull\n"
			case "abort-fails":
				requireDiscoveryError(t, err, "CONFLICT", "injected abort failure", "git status")
				wantAttempts = "pull\nabort\n"
				requireDiscoveryError(t, refreshLocked(t, root), "rebase paused")
			}
			got, readErr := os.ReadFile(attempts)
			if string(got) != wantAttempts || (readErr != nil && !(wantAttempts == "" && errors.Is(readErr, os.ErrNotExist))) {
				t.Fatalf("attempts = %q, %v, want %q", got, readErr, wantAttempts)
			}
			paused := mode == "pre-existing" || mode == "probe-after" || mode == "abort-fails" || mode == "success-with-pause"
			if unmerged := gittest.Output(t, root, "ls-files", "-u"); (unmerged != "") != paused {
				t.Fatalf("paused=%v, unmerged index=%q", paused, unmerged)
			}
			if paused && gittest.Output(t, root, "rev-parse", "ORIG_HEAD") != local {
				t.Fatal("local pre-rebase head was lost")
			}
			t.Logf("attempts %q, conflict retained %v: %v", wantAttempts, paused, err)
		})
	}
}

func TestDiscoveryPullRefusesUnmergedIndexAfterGitSuccess(t *testing.T) {
	root, origin := pushMainFixture(t)
	gittest.WriteAndCommit(t, root, "shared.txt", "base\n", "base content")
	gittest.Run(t, root, "push")
	peer := t.TempDir()
	gittest.Run(t, "", "clone", "-b", "main", origin, peer)
	gittest.WriteAndCommit(t, peer, "shared.txt", "remote\n", "peer edit")
	gittest.Run(t, peer, "push")
	gittest.WriteAndCommit(t, root, "other.txt", "journal commit\n", "local journal edit")
	// Induce a real autostash restoration conflict at the pull boundary.
	// The ordinary preflight test above checks an existing draft.
	useDiscoveryGitShim(t, `
if [ "$1" = -c ] && [ "$3" = pull ]; then
  printf '%s\n' 'draft during pull' >shared.txt
fi`)
	var realPullSucceeded bool
	previous := git.Hook
	git.Hook = func(dir string, args []string, _ time.Duration, err error) {
		if dir == root && len(args) > 2 && args[2] == "pull" {
			realPullSucceeded = err == nil
		}
	}
	t.Cleanup(func() { git.Hook = previous })
	requireDiscoveryError(t, refreshLocked(t, root), "unmerged index after pull", "git status")
	paused, err := git.PausedOperation(root)
	if !realPullSucceeded || err != nil || paused != nil || gittest.Output(t, root, "ls-files", "-u") == "" {
		t.Fatalf("expected zero exit with conflicts and no paused operation: zero=%v, paused=%v, probe=%v", realPullSucceeded, paused, err)
	}
	if stash := gittest.Output(t, root, "show", "stash@{0}:shared.txt"); stash != "draft during pull" {
		t.Fatalf("draft in Git's stash = %q", stash)
	}
	t.Log("Git returned exit 0 with an unmerged index and its draft stash; discovery refused")
}

func TestDiscoveryPullRetriesOverLocalPush(t *testing.T) {
	root, origin := pushMainFixture(t)
	head := gittest.Commit(t, root, "journal entry ready to push")
	attempts := filepath.Join(t.TempDir(), "attempts")
	t.Setenv("DISCOVERY_ATTEMPTS", attempts)
	useDiscoveryGitShim(t, `
if [ "$1" = -c ] && [ "$3" = pull ]; then
  if [ ! -f "$DISCOVERY_ATTEMPTS" ]; then
    echo pull >>"$DISCOVERY_ATTEMPTS"
    "$DISCOVERY_REAL_GIT" push || exit "$?"
    echo 'injected tracking-ref collision' >&2
    exit 73
  fi
  echo pull >>"$DISCOVERY_ATTEMPTS"
fi`)
	if err := refreshLocked(t, root); err != nil {
		t.Fatal(err)
	}
	if got, err := os.ReadFile(attempts); err != nil || string(got) != "pull\npull\n" {
		t.Fatalf("pull attempts = %q, %v", got, err)
	}
	if gittest.HeadSHA(t, root) != head || gittest.HeadSHA(t, origin) != head {
		t.Fatal("retry did not preserve the history the pusher published")
	}
	t.Log("a real push advanced the tracking ref; the injected fetch collision retried once and left both tips unchanged")
}

func TestDiscoveryPullDeadlineReleasesLocks(t *testing.T) {
	disableDiscoveryChildRaceExitDelay(t)
	if _, err := exec.LookPath("flock"); err != nil {
		t.Skip("transport probe requires flock")
	}
	root, origin := pushMainFixture(t)
	gittest.Run(t, root, "remote", "set-url", "origin", "ssh://test.invalid/journal")
	dir := t.TempDir()
	transport := filepath.Join(dir, "ssh")
	lock := filepath.Join(dir, "transport.lock")
	t.Setenv("DISCOVERY_TRANSPORT_LOCK", lock)
	t.Setenv("GIT_SSH_COMMAND", transport)
	t.Setenv("GIT_SSH_VARIANT", "ssh")
	if err := os.WriteFile(transport, []byte(`#!/bin/sh
exec 9>"$DISCOVERY_TRANSPORT_LOCK"
flock -n 9 || exit 2
if [ "$GIT_TERMINAL_PROMPT" != 0 ] || [ "$SSH_ASKPASS_REQUIRE" != never ]; then
  echo 'Git credential prompts were enabled' >&2
  exit 3
fi
echo 'upload transport is stalled with prompts disabled' >&2
exec sleep 15
`), 0o700); err != nil {
		t.Fatal(err)
	}
	err := repolock.With(root, repolock.Options{Purpose: "docket-refresh"}, func() error {
		return refreshForDiscovery(t.Context(), root, time.Second)
	})
	requireDiscoveryError(t, err, "timed out", "upload transport is stalled with prompts disabled")
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("refresh did not preserve the timeout cause: %v", err)
	}
	if out, err := exec.Command("flock", "-n", lock, "true").CombinedOutput(); err != nil {
		t.Fatalf("transport still holds its lock: %v (%s)", err, out)
	}
	gittest.Run(t, root, "remote", "set-url", "origin", origin)
	if err := refreshLocked(t, root); err != nil {
		t.Fatalf("restored transport could not refresh under the repo lock: %v", err)
	}
	t.Log("stalled upload timed out headlessly; transport flock and repository lock were available for retry")
}
