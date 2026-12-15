//go:build linux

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

	"github.com/modulecollective/moe/internal/git"
	"github.com/modulecollective/moe/internal/git/gittest"
	"github.com/modulecollective/moe/internal/repolock"
)

func discoveryIndexPath(t *testing.T, root string) string {
	t.Helper()
	return gittest.Output(t, root, "rev-parse", "--path-format=absolute", "--git-path", "index")
}

func requireDiscoveryIndexReleased(t *testing.T, index string) {
	t.Helper()
	if _, err := os.Lstat(index + ".lock"); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("index lock remains at %s: %v", index, err)
	}
	if dirs, err := filepath.Glob(filepath.Join(filepath.Dir(index), "moe-discovery-index-*")); err != nil || len(dirs) != 0 {
		t.Fatalf("private indexes remain: %q, %v", dirs, err)
	}
}

func TestDiscoveryIndexDeadlines(t *testing.T) {
	disableDiscoveryChildRaceExitDelay(t)
	if _, err := exec.LookPath("flock"); err != nil {
		t.Skip("requires flock to check reaping at handoff")
	}
	for _, mode := range []string{"checkout", "retry-checkout", "abort"} {
		t.Run(mode, func(t *testing.T) {
			root, origin := pushMainFixture(t)
			gittest.WriteAndCommit(t, root, ".gitattributes", "*.txt filter=deadline\n", "filter attributes")
			gittest.WriteAndCommit(t, root, "shared.txt", "base\n", "base")
			gittest.Run(t, root, "push")
			peer := t.TempDir()
			gittest.Run(t, "", "clone", "-b", "main", origin, peer)
			switch mode {
			case "abort":
				gittest.WriteAndCommit(t, root, "shared.txt", "local\n", "local edit")
				gittest.WriteAndCommit(t, peer, "shared.txt", "peer\n", "rival edit")
			case "retry-checkout":
				gittest.WriteAndCommit(t, root, "rival-push.txt", "local\n", "commit for the rival pusher")
				gittest.Run(t, peer, "fetch", root, "main")
				gittest.Run(t, peer, "reset", "--hard", "FETCH_HEAD")
				gittest.WriteAndCommit(t, peer, "remote-only.txt", "peer\n", "peer adds one file after the rival push")
			default:
				gittest.WriteAndCommit(t, peer, "remote-only.txt", "peer\n", "peer adds one file")
			}
			if mode != "retry-checkout" {
				gittest.Run(t, peer, "push")
			}

			index := discoveryIndexPath(t, root)
			local := gittest.HeadSHA(t, root)
			probe := t.TempDir()
			t.Setenv("DISCOVERY_PROBE", probe)
			t.Setenv("DISCOVERY_INDEX", index)
			t.Setenv("DISCOVERY_MODE", mode)
			t.Setenv("DISCOVERY_PEER", peer)
			gate := filepath.Join(probe, "gate")
			gittest.WriteFile(t, gate, `#!/bin/sh
set -e
exec 9>"$DISCOVERY_PROBE/helper.lock"
flock -nx 9
test -f "$DISCOVERY_INDEX.lock"
test -f "$GIT_INDEX_FILE.lock"
echo "$DISCOVERY_OP" >"$DISCOVERY_PROBE/ready"
exec sleep 20
`)
			if err := os.Chmod(gate, 0o700); err != nil {
				t.Fatal(err)
			}
			gittest.Run(t, root, "config", "filter.deadline.smudge",
				`if [ "$DISCOVERY_STALL" = yes ]; then exec "$DISCOVERY_PROBE/gate"; else cat; fi`)
			gittest.Run(t, root, "config", "filter.deadline.clean", "cat")
			gittest.Run(t, root, "config", "filter.deadline.required", "true")
			useDiscoveryGitShim(t, `
if [ "$1" = -c ] && [ "$3" = pull ]; then
  if [ "$DISCOVERY_MODE" = retry-checkout ] && [ ! -f "$DISCOVERY_PROBE/attempts" ]; then
    echo pull >>"$DISCOVERY_PROBE/attempts"
    "$DISCOVERY_REAL_GIT" push || exit "$?"
    "$DISCOVERY_REAL_GIT" -C "$DISCOVERY_PEER" push || exit "$?"
    exit 73
  fi
  echo pull >>"$DISCOVERY_PROBE/attempts"
  export DISCOVERY_OP=pull
  if [ "$DISCOVERY_MODE" != abort ]; then export DISCOVERY_STALL=yes; fi
fi
if [ "$1" = rebase ] && [ "$2" = --abort ]; then
  echo abort >>"$DISCOVERY_PROBE/attempts"
  export DISCOVERY_OP=abort DISCOVERY_STALL=yes
fi`)
			err := repolock.With(root, repolock.Options{Purpose: "docket-refresh"}, func() error {
				return refreshForDiscovery(t.Context(), root, 2*time.Second)
			})
			requireDiscoveryError(t, err, "timed out", "git status")
			if !errors.Is(err, context.DeadlineExceeded) || git.IsIndexSettlementError(err) {
				t.Fatalf("expected a settled deadline: %v", err)
			}
			wantAttempts, wantGate := "pull\n", "pull\n"
			switch mode {
			case "retry-checkout":
				wantAttempts = "pull\npull\n"
			case "abort":
				wantAttempts, wantGate = "pull\nabort\n", "abort\n"
				requireDiscoveryError(t, err, "CONFLICT (content)", "abort failed", "git rebase --abort")
			}
			if out, err := os.ReadFile(filepath.Join(probe, "attempts")); err != nil || string(out) != wantAttempts {
				t.Fatalf("attempts = %q, %v, want %q", out, err, wantAttempts)
			}
			if out, err := os.ReadFile(filepath.Join(probe, "ready")); err != nil || string(out) != wantGate {
				t.Fatalf("checkout did not stall while holding both locks: %q, %v, want %q", out, err, wantGate)
			}

			err = repolock.With(root, repolock.Options{Purpose: "next-writer"}, func() error {
				requireDiscoveryIndexReleased(t, index)
				if out, err := exec.Command("flock", "-n", filepath.Join(probe, "helper.lock"), "true").CombinedOutput(); err != nil {
					t.Fatalf("helper flock held at handoff: %v (%s)", err, out)
				}
				if mode == "abort" {
					if gittest.Output(t, root, "ls-files", "-u") == "" {
						t.Fatal("timed-out abort lost the conflict index")
					}
					gittest.Run(t, root, "config", "--unset", "filter.deadline.smudge")
					gittest.Run(t, root, "config", "--unset", "filter.deadline.required")
					gittest.Run(t, root, "rebase", "--abort")
				}
				if head, status := gittest.HeadSHA(t, root), gittest.Output(t, root, "status", "--porcelain"); head != local || status != "" {
					t.Fatalf("local tip or bytes changed: HEAD=%s (want %s), status=%q", head, local, status)
				}
				return git.Run(root, "update-index", "--refresh")
			})
			if err != nil {
				t.Fatal(err)
			}
			if mode != "abort" {
				gittest.Run(t, root, "config", "--unset", "filter.deadline.smudge")
				gittest.Run(t, root, "config", "--unset", "filter.deadline.required")
				if err := refreshLocked(t, root); err != nil || gittest.HeadSHA(t, root) != gittest.HeadSHA(t, peer) {
					t.Fatalf("clean checkout did not catch up on retry: %v", err)
				}
			}
			t.Logf("attempts %q, %s checkout timed out with both index locks held, helper and index writable at handoff; recovery succeeded", wantAttempts, strings.TrimSpace(wantGate))
		})
	}
}

func TestDiscoveryIndexUncertainSettlementStopsGit(t *testing.T) {
	for _, mode := range []string{"preexisting-lock", "replaced-lock", "replaced-directory", "publication", "supervisor"} {
		t.Run(mode, func(t *testing.T) {
			if mode == "publication" && os.Geteuid() == 0 {
				t.Skip("root can rename out of a non-writable directory")
			}
			root, origin := pushMainFixture(t)
			gittest.WriteAndCommit(t, root, "shared.txt", "base\n", "base")
			gittest.Run(t, root, "push")
			peer := t.TempDir()
			gittest.Run(t, "", "clone", "-b", "main", origin, peer)
			if mode == "replaced-lock" || mode == "supervisor" {
				gittest.WriteAndCommit(t, root, "shared.txt", "local\n", "local edit")
			}
			if mode != "replaced-lock" {
				gittest.WriteAndCommit(t, peer, "shared.txt", "peer\n", "rival edit")
				gittest.Run(t, peer, "push")
			}
			index := discoveryIndexPath(t, root)
			probe := t.TempDir()
			t.Setenv("DISCOVERY_PROBE", probe)
			t.Setenv("DISCOVERY_INDEX", index)
			t.Setenv("DISCOVERY_MODE", mode)
			if mode == "preexisting-lock" {
				gittest.WriteFile(t, index+".lock", "preexisting")
			}
			useDiscoveryGitShim(t, `
if [ "$1" = -c ] && [ "$3" = pull ]; then
  echo pull >>"$DISCOVERY_PROBE/attempts"
  printf '%s' "$GIT_INDEX_FILE" >"$DISCOVERY_PROBE/private"
  case "$DISCOVERY_MODE" in
    replaced-lock)
      "$DISCOVERY_REAL_GIT" push || exit "$?"
      mv "$DISCOVERY_INDEX.lock" "$DISCOVERY_INDEX.original-lock"
      echo replacement >"$DISCOVERY_INDEX.lock"
      exit 73 ;;
    replaced-directory)
      mv .git .git.original
      mkdir .git
      echo replacement >.git/index.lock
      exit 73 ;;
    publication)
      "$DISCOVERY_REAL_GIT" "$@" || exit "$?"
      chmod 0500 "$(dirname "$GIT_INDEX_FILE")"
      exit 0 ;;
    supervisor)
      "$DISCOVERY_REAL_GIT" "$@" || {
        kill -KILL "$PPID"
        exit 73
      } ;;
  esac
fi
if [ "$1" = rebase ] && [ "$2" = --abort ]; then
  echo abort >>"$DISCOVERY_PROBE/attempts"
fi`)
			err := refreshLocked(t, root)
			requireDiscoveryError(t, err, "cannot settle the journal index", index+".lock", "git status")
			if !git.IsIndexSettlementError(err) {
				t.Fatalf("wrong failure class: %v", err)
			}
			wantAttempts, wantLock := "pull\n", ""
			switch mode {
			case "preexisting-lock":
				wantAttempts, wantLock = "", "preexisting"
			case "replaced-lock", "replaced-directory":
				wantLock = "replacement\n"
				requireDiscoveryError(t, err, "changed identity")
			case "publication":
				requireDiscoveryError(t, err, "publish private index", "permission denied")
				if got := gittest.HeadSHA(t, root); got != gittest.HeadSHA(t, peer) {
					t.Fatalf("Git did not advance HEAD before publication failed: %s", got)
				}
				if tracked := gittest.Output(t, root, "show", ":shared.txt"); tracked != "base" {
					t.Fatalf("real index changed despite publication failure: %q", tracked)
				}
			case "supervisor":
				requireDiscoveryError(t, err, "git supervisor ended without a result", "CONFLICT (content)")
				if paused, err := git.RebaseInProgress(root); err != nil || !paused {
					t.Fatalf("uncertain rebase was not preserved: %v, %v", paused, err)
				}
			}
			if got, err := os.ReadFile(index + ".lock"); err != nil || string(got) != wantLock {
				t.Fatalf("live lock = %q, %v, want %q", got, err, wantLock)
			}
			if got, err := os.ReadFile(filepath.Join(probe, "attempts")); string(got) != wantAttempts || (err != nil && wantAttempts != "") {
				t.Fatalf("attempts = %q, %v, want %q", got, err, wantAttempts)
			}
			if mode != "preexisting-lock" {
				name, err := os.ReadFile(filepath.Join(probe, "private"))
				if err != nil {
					t.Fatal(err)
				}
				privateDir := filepath.Dir(string(name))
				if mode == "replaced-directory" {
					privateDir = filepath.Join(root, ".git.original", filepath.Base(privateDir))
				}
				if err := os.Chmod(privateDir, 0o700); err != nil {
					t.Fatalf("private state wasn't preserved at %s: %v", privateDir, err)
				}
			}
			t.Logf("attempts %q; live lock and uncertain files retained: %v", wantAttempts, err)
		})
	}
}

func TestDiscoveryIndexLinkedWorktreeAndConcurrentStatus(t *testing.T) {
	root, origin := pushMainFixture(t)
	gittest.WriteAndCommit(t, root, ".gitattributes", "remote.txt filter=discovery-linked\n", "filter attributes")
	gittest.Run(t, root, "push")
	linked := filepath.Join(t.TempDir(), "linked")
	gittest.Run(t, root, "worktree", "add", "-b", "linked", linked)
	gittest.Run(t, linked, "branch", "--set-upstream-to=origin/main")
	gittest.Run(t, linked, "update-index", "--split-index")
	index, primary := discoveryIndexPath(t, linked), discoveryIndexPath(t, root)
	if filepath.Dir(index) == filepath.Dir(primary) {
		t.Fatal("linked worktree shares the primary index directory")
	}
	if gittest.Output(t, linked, "rev-parse", "--shared-index-path") == "" {
		t.Fatal("linked fixture lacks a split index")
	}
	gittest.WriteFile(t, primary+".lock", "primary lock")
	unrelated := filepath.Join(filepath.Dir(index), "unrelated.lock")
	gittest.WriteFile(t, unrelated, "unrelated lock")

	peer := t.TempDir()
	gittest.Run(t, "", "clone", "-b", "main", origin, peer)
	gittest.WriteAndCommit(t, peer, "remote.txt", "peer\n", "new peer file")
	gittest.Run(t, peer, "push")

	probe := t.TempDir()
	t.Setenv("DISCOVERY_PROBE", probe)
	gate := filepath.Join(probe, "gate")
	gittest.WriteFile(t, gate, `#!/bin/sh
set -e
test -f "$GIT_INDEX_FILE.lock"
: >"$DISCOVERY_PROBE/ready"
while [ ! -f "$DISCOVERY_PROBE/release" ]; do sleep .02; done
exec cat
`)
	if err := os.Chmod(gate, 0o700); err != nil {
		t.Fatal(err)
	}
	gittest.Run(t, linked, "config", "filter.discovery-linked.smudge", `"$DISCOVERY_PROBE/gate"`)
	gittest.Run(t, linked, "config", "filter.discovery-linked.clean", "cat")
	gittest.Run(t, linked, "config", "filter.discovery-linked.required", "true")

	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	finished := make(chan struct{})
	var refreshErr error
	go func() {
		defer close(finished)
		refreshErr = repolock.With(linked, repolock.Options{Purpose: "docket-refresh"}, func() error {
			return RefreshForDiscovery(ctx, linked)
		})
	}()
	defer func() {
		cancel()
		<-finished
	}()
	for {
		if _, err := os.Stat(filepath.Join(probe, "ready")); err == nil {
			break
		}
		select {
		case <-finished:
			t.Fatalf("refresh finished before the linked worktree filter: %v", refreshErr)
		case <-ctx.Done():
			t.Fatal("linked worktree filter never reached checkout")
		case <-time.After(10 * time.Millisecond):
		}
	}
	before, err := os.Lstat(index)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(index + ".lock"); err != nil {
		t.Fatalf("linked index lock absent during checkout: %v", err)
	}
	// Make status try to refresh stat data while MoE holds the live lock.
	now := time.Now()
	if err := os.Chtimes(filepath.Join(linked, ".gitattributes"), now, now); err != nil {
		t.Fatal(err)
	}
	if status := gittest.Output(t, linked, "status", "--porcelain"); status != "" {
		t.Fatalf("normal status could not read the live index: %q", status)
	}
	if got := gittest.Output(t, linked, "ls-files", "--", "remote.txt"); got != "" {
		t.Fatalf("reader saw the private index: %q", got)
	}
	if after, err := os.Lstat(index); err != nil || !os.SameFile(before, after) {
		t.Fatalf("status replaced the live index during checkout: %v", err)
	}
	gittest.WriteFile(t, filepath.Join(probe, "release"), "")
	<-finished
	if refreshErr != nil {
		t.Fatal(refreshErr)
	}
	requireDiscoveryIndexReleased(t, index)
	if got := gittest.Output(t, linked, "show", ":remote.txt"); got != "peer" {
		t.Fatalf("normal index reader cannot see the published file: %q", got)
	}
	if status := gittest.Output(t, linked, "status", "--porcelain"); status != "" {
		t.Fatalf("linked worktree is dirty after publication: %q", status)
	}
	for path, want := range map[string]string{primary + ".lock": "primary lock", unrelated: "unrelated lock"} {
		if content, err := os.ReadFile(path); err != nil || string(content) != want {
			t.Fatalf("foreign lock %s changed: %q, %v", path, content, err)
		}
	}
	t.Log("concurrent status read the old linked split index; normal readers saw the peer file after publication and both foreign locks survived")
}

func TestDiscoveryIndexRefusesRedirectedIndex(t *testing.T) {
	for _, mode := range []string{"variable", "symlink"} {
		t.Run(mode, func(t *testing.T) {
			root, origin := pushMainFixture(t)
			gittest.WriteAndCommit(t, root, "tracked.txt", "tracked\n", "tracked file")
			gittest.Run(t, root, "push")
			peer := t.TempDir()
			gittest.Run(t, "", "clone", "-b", "main", origin, peer)
			gittest.WriteAndCommit(t, peer, "new.txt", "peer\n", "peer adds file")
			gittest.Run(t, peer, "push")
			index := discoveryIndexPath(t, root)
			original, err := os.ReadFile(index)
			if err != nil {
				t.Fatal(err)
			}
			redirect := filepath.Join(t.TempDir(), "redirect-index")
			if err := os.WriteFile(redirect, original, 0o600); err != nil {
				t.Fatal(err)
			}

			want := "GIT_INDEX_FILE"
			if mode == "variable" {
				t.Setenv("GIT_INDEX_FILE", redirect)
			} else {
				if err := os.Remove(index); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink(redirect, index); err != nil {
					t.Fatal(err)
				}
				want = "unexpected worktree index location"
			}
			// An optional status refresh would otherwise write a new index.
			stamp := time.Now().Add(-time.Hour)
			if err := os.Chtimes(filepath.Join(root, "tracked.txt"), stamp, stamp); err != nil {
				t.Fatal(err)
			}
			err = refreshLocked(t, root)
			requireDiscoveryError(t, err, want, "git status")
			if !git.IsIndexSettlementError(err) {
				t.Fatalf("redirect was not rejected by the isolation boundary: %v", err)
			}
			requireDiscoveryIndexReleased(t, index)
			if mode == "symlink" {
				if target, err := os.Readlink(index); err != nil || target != redirect {
					t.Fatalf("preflight replaced the index symlink: %q, %v", target, err)
				}
			}
			if got, err := os.ReadFile(redirect); err != nil || string(got) != string(original) {
				t.Fatalf("preflight modified the redirected index: %v", err)
			}
			if tracking, head := gittest.Output(t, root, "rev-parse", "@{u}"), gittest.HeadSHA(t, root); tracking != head {
				t.Fatal("refresh fetched before refusing the redirected index")
			}
			t.Logf("preflight preserved the redirected index and left the tracking ref unchanged: %v", err)
		})
	}
}
