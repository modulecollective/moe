//go:build linux

package cli

import (
	"bytes"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/modulecollective/moe/internal/git/gittest"
	"github.com/modulecollective/moe/internal/repolock"
	"github.com/modulecollective/moe/internal/run"
	"github.com/modulecollective/moe/internal/serve"
)

func TestDocketRefreshRefusesInvalidIndexBeforeGitReads(t *testing.T) {
	for _, caller := range []string{"ride", "heartbeat"} {
		for _, mode := range []string{"fifo", "symlink", "override", "linked"} {
			t.Run(caller+"/"+mode, func(t *testing.T) {
				root, stages, _ := kickFixture(t)
				docketRuns(t, root)
				_, peer := newDiscoveryPeer(t, root)
				trace := filepath.Join(t.TempDir(), "git.trace")
				indexPath := func(root string) string {
					return gittest.Output(t, root, "rev-parse", "--path-format=absolute", "--git-path", "index")
				}
				primary := indexPath(root)
				primaryBytes, err := os.ReadFile(primary)
				if err != nil {
					t.Fatal(err)
				}
				if mode == "linked" {
					linked := filepath.Join(t.TempDir(), "linked")
					gittest.Run(t, root, "worktree", "add", "-b", "linked", linked)
					gittest.Run(t, linked, "branch", "--set-upstream-to=origin/main")
					root = linked
					t.Setenv("MOE_HOME", root)
				}
				index := indexPath(root)
				opts := boundHeartbeat(t, root)
				gate := opts.Heartbeat.(*heartbeatGate)
				head, tracking := gittest.HeadSHA(t, root), gittest.Output(t, root, "rev-parse", "@{u}")
				if _, err := run.New(peer, "moe", parkedRunOptions("imported", "# Peer brief\n")); err != nil {
					t.Fatal(err)
				}
				gittest.Run(t, peer, "push")

				fifo := index
				restore := func() {
					if err := os.Remove(index); err != nil {
						t.Fatal(err)
					}
					if err := os.Rename(index+".saved", index); err != nil {
						t.Fatal(err)
					}
				}
				if mode == "override" {
					fifo = filepath.Join(t.TempDir(), "redirect-index")
					t.Setenv("GIT_INDEX_FILE", fifo)
					restore = func() {
						if err := os.Unsetenv("GIT_INDEX_FILE"); err != nil {
							t.Fatal(err)
						}
					}
				} else if err := os.Rename(index, index+".saved"); err != nil {
					t.Fatal(err)
				}
				if mode == "symlink" {
					fifo = filepath.Join(t.TempDir(), "target")
					if err := os.Symlink(fifo, index); err != nil {
						t.Fatal(err)
					}
				}

				t.Setenv("GIT_TRACE", trace)
				stopWatch := gittest.WatchIndexFIFO(t, fifo)
				var log bytes.Buffer
				emit := filepath.Join(t.TempDir(), "emit")
				var discCode int
				var decisions []serve.HeartbeatDecision
				if caller == "ride" {
					discCode = Run([]string{"docket", "ride", "--emit-run", emit}, &log, &log)
				} else {
					decisions = gate.Due(&log)
				}
				stopWatch()
				if caller == "ride" && discCode != 1 {
					t.Fatalf("ride exit = %d: %s", discCode, &log)
				}
				if caller == "heartbeat" && (len(decisions) != 1 || decisions[0].Project != serve.DocketSubject ||
					!decisions[0].Held || decisions[0].Ride || decisions[0].Reason != "bureaucracy sync failed" || len(gate.allTickPRs()) != 0) {
					t.Fatalf("heartbeat decisions = %+v: %s", decisions, &log)
				}
				want := index
				if mode == "override" {
					want = "GIT_INDEX_FILE"
				}
				if out := log.String(); !strings.Contains(out, want) || !strings.Contains(out, "index") ||
					!strings.Contains(out, "git status") {
					t.Fatalf("missing index diagnostic for %q: %s", want, out)
				}
				if mode == "symlink" {
					if got, err := os.Readlink(index); err != nil || got != fifo {
						t.Fatalf("index symlink changed: %s, %v", got, err)
					}
				}
				calls, err := os.ReadFile(trace)
				if err != nil {
					t.Fatal(err)
				}
				for _, command := range []string{"status", "pull", "fetch", "rebase", "ls-files", "log", "worktree"} {
					if strings.Contains(string(calls), "built-in: git "+command+" ") {
						t.Fatalf("started %s against invalid index:\n%s", command, calls)
					}
				}
				for _, path := range []string{index + ".lock", emit} {
					if _, err := os.Lstat(path); !errors.Is(err, os.ErrNotExist) {
						t.Fatalf("unexpected file %s: %v", path, err)
					}
				}
				if dirs, err := filepath.Glob(filepath.Join(filepath.Dir(index), "moe-discovery-index-*")); err != nil || len(dirs) != 0 {
					t.Fatalf("private indexes = %v, %v", dirs, err)
				}
				if len(*stages) != 0 || gittest.HeadSHA(t, root) != head || gittest.Output(t, root, "rev-parse", "@{u}") != tracking {
					t.Fatal("refusal changed refs or dispatched")
				}
				if err := gate.withRepo(repolock.Options{Purpose: "probe-handoff"}, func() error { return nil }); err != nil {
					t.Fatal(err)
				}
				restore()
				gittest.WriteAndCommit(t, root, "writer.txt", "writer\n", "journal writer after refusal")
				if caller == "ride" {
					log.Reset()
					if code := Run([]string{"docket", "ride", "--emit-run", emit}, &log, &log); code != 0 {
						t.Fatalf("retry = %d: %s", code, &log)
					}
				} else {
					assertIdleDiscovery(t, gate.Due(io.Discard))
				}
				if got := discoveryBacklogRows(t, opts); len(got) != 1 || got[0].DocketRank != 0 {
					t.Fatalf("Backlog after retry = %+v", got)
				}
				if mode == "linked" {
					if got, err := os.ReadFile(primary); err != nil || !bytes.Equal(got, primaryBytes) {
						t.Fatalf("primary index changed during linked refresh: %v", err)
					}
				}
			})
		}
	}
}
