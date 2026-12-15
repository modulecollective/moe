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

func TestDiscoveryLocalOnlySkipsIndexReads(t *testing.T) {
	root, _ := pushMainFixture(t)
	gittest.Run(t, root, "branch", "--unset-upstream")
	index := discoveryIndexPath(t, root)
	if err := os.Rename(index, index+".saved"); err != nil {
		t.Fatal(err)
	}
	trace := filepath.Join(t.TempDir(), "git.trace")
	t.Setenv("GIT_TRACE", trace)
	stopWatch := gittest.WatchIndexFIFO(t, index)
	err := refreshLocked(t, root)
	stopWatch()
	if err != nil {
		t.Fatal(err)
	}
	calls, err := os.ReadFile(trace)
	if err != nil {
		t.Fatal(err)
	}
	for _, command := range []string{"rev-parse --absolute-git-dir --path-format", "status --porcelain", "pull --rebase", "ls-files --unmerged"} {
		if strings.Contains(string(calls), command) {
			t.Fatalf("local-only refresh attempted %s:\n%s", command, calls)
		}
	}
	requireDiscoveryIndexReleased(t, index)
}

func TestDiscoveryIndexReadDeadlines(t *testing.T) {
	disableDiscoveryChildRaceExitDelay(t)
	if _, err := exec.LookPath("flock"); err != nil {
		t.Skip("requires flock to verify helper exit")
	}
	for _, phase := range []string{"status", "unmerged"} {
		t.Run(phase, func(t *testing.T) {
			root, origin := pushMainFixture(t)
			gittest.WriteAndCommit(t, root, ".gitattributes", "tracked.txt filter=deadline\n", "filter attributes")
			gittest.WriteAndCommit(t, root, "tracked.txt", "original bytes\n", "tracked file")
			gittest.Run(t, root, "push")
			peer := t.TempDir()
			gittest.Run(t, "", "clone", "-b", "main", origin, peer)
			gittest.WriteAndCommit(t, peer, "peer.txt", "peer bytes\n", "pending peer edit")
			gittest.Run(t, peer, "push")
			head, peerHead := gittest.HeadSHA(t, root), gittest.HeadSHA(t, peer)
			index := discoveryIndexPath(t, root)

			probe := t.TempDir()
			t.Setenv("DISCOVERY_READ_PROBE", probe)
			t.Setenv("DISCOVERY_READ_PHASE", phase)
			gate := filepath.Join(probe, "gate")
			gittest.WriteFile(t, gate, `#!/bin/sh
set -e
exec 9>"$DISCOVERY_READ_PROBE/helper.lock"
flock -nx 9
touch "$DISCOVERY_READ_PROBE/ready"
exec sleep 9
`)
			if err := os.Chmod(gate, 0o700); err != nil {
				t.Fatal(err)
			}

			stopWatch := func() {}
			if phase == "status" {
				gittest.Run(t, root, "config", "filter.deadline.clean", `exec "$DISCOVERY_READ_PROBE/gate"`)
				stamp := time.Now().Add(-time.Hour)
				if err := os.Chtimes(filepath.Join(root, "tracked.txt"), stamp, stamp); err != nil {
					t.Fatal(err)
				}
			} else {
				traceFIFO := filepath.Join(probe, "trace-fifo")
				stopWatch = gittest.WatchIndexFIFO(t, traceFIFO)
			}
			useDiscoveryGitShim(t, `
if [ "$1" = -c ] && [ "$3" = pull ]; then
  echo pull >>"$DISCOVERY_READ_PROBE/writes"
fi
if [ "$1" = rebase ] && [ "$2" = --abort ]; then
  echo abort >>"$DISCOVERY_READ_PROBE/writes"
fi
if [ "$1" = ls-files ] && [ "$2" = --unmerged ] && [ "$DISCOVERY_READ_PHASE" = unmerged ]; then
  exec 9>"$DISCOVERY_READ_PROBE/helper.lock"
  flock -nx 9
  touch "$DISCOVERY_READ_PROBE/ready"
  export GIT_TRACE="$DISCOVERY_READ_PROBE/trace-fifo"
fi`)

			start := time.Now()
			err := repolock.With(root, repolock.Options{Purpose: "docket-refresh"}, func() error {
				return refreshForDiscovery(context.Background(), root, 2*time.Second)
			})
			stopWatch()
			if elapsed := time.Since(start); elapsed > 6*time.Second {
				t.Errorf("%s exceeded the test deadline: %s", phase, elapsed)
			}
			if !errors.Is(err, context.DeadlineExceeded) {
				t.Fatalf("%s should time out: %v", phase, err)
			}
			wantDiagnostic := "inspect tracked journal changes"
			wantHead := head
			if phase == "unmerged" {
				wantDiagnostic, wantHead = "inspect the journal index after pull", peerHead
			}
			requireDiscoveryError(t, err, wantDiagnostic)
			if _, err := os.Stat(filepath.Join(probe, "ready")); err != nil {
				t.Fatalf("%s never reached the blocking read: %v", phase, err)
			}
			writes, err := os.ReadFile(filepath.Join(probe, "writes"))
			if phase == "status" && !errors.Is(err, os.ErrNotExist) || phase == "unmerged" && (err != nil || string(writes) != "pull\n") {
				t.Fatalf("%s Git writes = %q, %v", phase, writes, err)
			}
			if err := repolock.With(root, repolock.Options{Purpose: "next-writer"}, func() error {
				requireDiscoveryIndexReleased(t, index)
				if out, err := exec.Command("flock", "-n", filepath.Join(probe, "helper.lock"), "true").CombinedOutput(); err != nil {
					t.Fatalf("%s held its flock at handoff: %v (%s)", phase, err, out)
				}
				if got := gittest.HeadSHA(t, root); got != wantHead {
					t.Fatalf("%s left HEAD at %s, want %s", phase, got, wantHead)
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			if phase == "status" {
				gittest.Run(t, root, "config", "--unset", "filter.deadline.clean")
			}
			t.Setenv("DISCOVERY_READ_PHASE", "")
			if err := refreshLocked(t, root); err != nil || gittest.HeadSHA(t, root) != peerHead {
				t.Fatalf("%s retry failed to reach peer: %v", phase, err)
			}
			t.Logf("%s reached its deadline, released the helper flock before handoff and recovered", phase)
		})
	}
}

func TestDiscoveryRechecksIndexAfterSuccessfulPull(t *testing.T) {
	disableDiscoveryChildRaceExitDelay(t)
	root, origin := pushMainFixture(t)
	peer := t.TempDir()
	gittest.Run(t, "", "clone", "-b", "main", origin, peer)
	gittest.WriteAndCommit(t, peer, "peer.txt", "peer bytes\n", "pending peer edit")
	gittest.Run(t, peer, "push")
	peerHead := gittest.HeadSHA(t, peer)
	index := discoveryIndexPath(t, root)
	fifo := filepath.Join(t.TempDir(), "index-fifo")
	trace := filepath.Join(t.TempDir(), "git.trace")
	t.Setenv("GIT_TRACE", trace)

	// Replace the index after the successful pull has published it and
	// released its index lock, at the follow-up operation-state probe.
	var pulled, replaced bool
	previous := git.Hook
	git.Hook = func(dir string, args []string, _ time.Duration, err error) {
		if dir != root || err != nil {
			return
		}
		if len(args) > 2 && args[2] == "pull" {
			pulled = true
		}
		if !pulled || replaced || len(args) < 4 || args[0] != "rev-parse" || args[3] != "MERGE_HEAD" {
			return
		}
		if err := os.Rename(index, index+".saved"); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(fifo, index); err != nil {
			t.Fatal(err)
		}
		replaced = true
	}
	t.Cleanup(func() { git.Hook = previous })
	stopWatch := gittest.WatchIndexFIFO(t, fifo)
	err := refreshLocked(t, root)
	stopWatch()
	requireDiscoveryError(t, err, "inspect the journal index after pull", index)
	if !replaced || !git.IsIndexSettlementError(err) || gittest.HeadSHA(t, root) != peerHead {
		t.Fatalf("post-pull refusal: replaced=%t, err=%v", replaced, err)
	}
	if calls, err := os.ReadFile(trace); err != nil || strings.Contains(string(calls), "built-in: git ls-files --unmerged") {
		t.Fatalf("Git started the final read against the invalid index: %v\n%s", err, calls)
	}
	requireDiscoveryIndexReleased(t, index)
	if err := os.Rename(index+".saved", index); err != nil {
		t.Fatal(err)
	}
	if err := refreshLocked(t, root); err != nil || gittest.HeadSHA(t, root) != peerHead {
		t.Fatalf("retry after restoring the index changed the fetched tip: %v", err)
	}
}
