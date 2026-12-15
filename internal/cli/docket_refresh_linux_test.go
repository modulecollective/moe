//go:build linux

package cli

import (
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/modulecollective/moe/internal/git"
	"github.com/modulecollective/moe/internal/git/gittest"
	"github.com/modulecollective/moe/internal/repolock"
	"github.com/modulecollective/moe/internal/serve/pty"
)

func TestDocketRefreshInterruptKeepsRepoLocked(t *testing.T) {
	if _, err := exec.LookPath("flock"); err != nil {
		t.Skip("requires flock to track the Git process group")
	}
	for _, phase := range []string{"status", "transport", "retry", "checkout", "clean-checkout", "replay", "pull-conflict", "abort"} {
		t.Run(phase, func(t *testing.T) {
			root := spawnFixture(t)
			if phase != "clean-checkout" && phase != "status" {
				seedParkedRun(t, root, "spark")
				docketRuns(t, root, "moe/spark")
				writeChoreDefinition(t, root, "moe", "readme-refresh")
				gittest.Run(t, root, "commit", "--allow-empty", "-m", "work: touch\n\nMoE-Chore-Touched: moe/readme-refresh\n")
			}
			wantRuns := gittest.Output(t, root, "ls-tree", "-r", "HEAD", "projects/moe/runs")
			gittest.WriteAndCommit(t, root, ".gitattributes", "z-last.txt filter=discovery-gate\nremote-only.txt filter=discovery-gate\nreplay-only.txt filter=discovery-gate\n", "filter setup")
			gittest.WriteAndCommit(t, root, "a-first.txt", "base\n", "first file")
			gittest.WriteAndCommit(t, root, "z-last.txt", "base\n", "filtered file")
			gittest.WriteAndCommit(t, root, "zz-after.txt", "base\n", "last file")
			origin, peer := newDiscoveryPeer(t, root)

			dir := t.TempDir()
			t.Setenv("MOE_DISCOVERY_TEST_DIR", dir)
			t.Setenv("MOE_DISCOVERY_TEST_PHASE", phase)
			t.Setenv("MOE_DISCOVERY_TEST_ORIGIN", origin)
			prepareDocketInterrupt(t, root, peer, dir, phase)
			local := gittest.HeadSHA(t, root)
			tracking := gittest.Output(t, root, "rev-parse", "@{u}")
			if phase == "retry" {
				tracking = local // The real push updates this before the retry.
			}
			if phase != "transport" && phase != "retry" && phase != "status" {
				tracking = gittest.HeadSHA(t, peer) // Fetch completes before the stall.
			}
			t.Setenv("MOE_DISCOVERY_TEST_HEAD", local)
			t.Setenv("MOE_DISCOVERY_TEST_TRACKING", tracking)

			cmd := docketRefreshProcess(t, "ride")
			terminal, err := pty.Start(cmd)
			if err != nil {
				t.Fatal(err)
			}
			drained := make(chan struct{})
			go func() {
				defer close(drained)
				_, _ = io.Copy(io.Discard, terminal.File())
			}()
			t.Cleanup(func() {
				_ = terminal.File().Close()
				<-drained
			})
			exited := make(chan error, 1)
			go func() { exited <- cmd.Wait() }()
			waited := false
			t.Cleanup(func() {
				if !waited {
					_ = cmd.Process.Kill()
					<-exited
				}
			})
			waitDocketInterruptGate(t, dir)
			if phase == "clean-checkout" || phase == "checkout" || phase == "replay" {
				index := strings.TrimSpace(gittest.Output(t, root, "rev-parse", "--path-format=absolute", "--git-path", "index"))
				if _, err := os.Stat(index + ".lock"); err != nil {
					t.Fatalf("checkout has no live index lock before interruption: %v", err)
				}
				active, err := os.ReadFile(filepath.Join(dir, "active-index"))
				if err != nil {
					t.Fatal(err)
				}
				if len(active) > 0 {
					if _, err := os.Stat(string(active) + ".lock"); err != nil {
						t.Fatalf("Git does not hold its private index lock: %v", err)
					}
				}
			}
			if phase == "retry" {
				if attempts, err := os.ReadFile(filepath.Join(dir, "attempts")); err != nil || string(attempts) != "pull\npull\n" {
					t.Fatalf("did not reach the second pull: %q, %v", attempts, err)
				}
			}

			writer := docketRefreshProcess(t, "writer")
			var writerLog strings.Builder
			writer.Stdout, writer.Stderr = &writerLog, &writerLog
			if err := writer.Start(); err != nil {
				t.Fatal(err)
			}
			writerDone := make(chan error, 1)
			go func() { writerDone <- writer.Wait() }()
			writerWaited := false
			t.Cleanup(func() {
				if !writerWaited {
					_ = writer.Process.Kill()
					<-writerDone
				}
			})

			switch phase {
			case "retry", "status":
				err = cmd.Process.Signal(syscall.SIGTERM)
			case "checkout":
				err = syscall.Kill(-cmd.Process.Pid, syscall.SIGINT)
			default:
				_, err = terminal.File().Write([]byte{3})
			}
			if err != nil {
				t.Fatal(err)
			}
			if phase == "abort" {
				// Serve can send two Ctrl-Cs and then hang up. A second signal
				// must leave the owner holding the lock while abort is stalled.
				if _, err := terminal.File().Write([]byte{3}); err != nil {
					t.Fatal(err)
				}
				if err := terminal.File().Close(); err != nil {
					t.Fatal(err)
				}
				out, err := docketRefreshProcess(t, "contender").CombinedOutput()
				if err == nil || !strings.Contains(string(out), "timed out waiting") || !strings.Contains(string(out), "docket-refresh") {
					t.Fatalf("abort lost repolock during interruption: %v\n%s", err, out)
				}
				gittest.WriteFile(t, filepath.Join(dir, "release"), "")
			}

			select {
			case err := <-writerDone:
				writerWaited = true
				if err != nil {
					t.Fatalf("second lock holder: %v\n%s", err, &writerLog)
				}
				t.Log(strings.TrimSpace(writerLog.String()))
			case <-time.After(10 * time.Second):
				t.Fatal("second lock holder did not finish")
			}

			select {
			case err := <-exited:
				waited = true
				exit, ok := errors.AsType[*exec.ExitError](err)
				body, readErr := os.ReadFile(filepath.Join(dir, "ride.log"))
				if !ok || exit.ExitCode() != exitInterrupted || readErr != nil {
					t.Fatalf("interrupted ride = %v, log = %q (%v)", err, body, readErr)
				}
				requireSyncText(t, string(body), "docket: bureaucracy sync", "context canceled")
				if phase == "status" {
					requireSyncText(t, string(body), "inspect tracked journal changes")
					if _, err := os.Stat(filepath.Join(dir, "status-pulls")); !errors.Is(err, os.ErrNotExist) {
						t.Fatalf("ride tried to pull after status interruption: %v", err)
					}
				}
				if phase == "abort" || phase == "pull-conflict" {
					requireSyncText(t, string(body), "CONFLICT", "aborted the rebase")
				}
				if phase == "replay" {
					requireSyncText(t, string(body), "aborted the rebase")
					if attempts, err := os.ReadFile(filepath.Join(dir, "abort-attempts")); err != nil || string(attempts) != "abort\n" {
						t.Fatalf("authorized abort attempts = %q, %v", attempts, err)
					}
				}
				t.Log(strings.TrimSpace(string(body)))
			case <-time.After(5 * time.Second):
				t.Fatal("interrupted ride did not exit")
			}
			gittest.WriteFile(t, filepath.Join(dir, "release"), "")
			if phase != "abort" {
				if _, err := os.Stat(filepath.Join(dir, "continued")); !errors.Is(err, os.ErrNotExist) {
					t.Fatalf("interrupted Git work continued: %v", err)
				}
			}
			if _, err := os.Stat(filepath.Join(dir, "emit")); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("interrupted ride emitted a run: %v", err)
			}
			if got := gittest.Output(t, root, "ls-tree", "-r", "HEAD", "projects/moe/runs"); got != wantRuns {
				t.Fatalf("interrupted ride ran bookkeeping: %s", got)
			}
			if got := gittest.HeadSHA(t, root); got != local {
				t.Fatalf("HEAD changed after lock handoff: %s, want %s", got, local)
			}
			if phase == "checkout" {
				out, err := docketRefreshProcess(t, "ride").CombinedOutput()
				var exit *exec.ExitError
				if !errors.As(err, &exit) || exit.ExitCode() != 1 {
					t.Fatalf("partial checkout ride = %v, output %q", err, out)
				}
				body, _ := os.ReadFile(filepath.Join(dir, "ride.log"))
				requireSyncText(t, string(body), "tracked changes", "git status")
				if scratch, err := os.ReadFile(filepath.Join(root, "scratch.txt")); err != nil || string(scratch) != "untracked scratch\n" {
					t.Fatalf("scratch bytes = %q, %v", scratch, err)
				}
				t.Log("partial checkout remains visible and the next ride reports tracked changes")
			}
			if phase == "clean-checkout" {
				before := gittest.HeadSHA(t, root)
				log, err := docketRefreshProcess(t, "pause").CombinedOutput()
				if err != nil || !strings.Contains(string(log), "new docket rides paused") {
					t.Fatalf("moe serve pause after interruption: %v\n%s", err, log)
				}
				if pause := gittest.HeadSHA(t, root); pause == before {
					t.Fatal("moe serve pause did not commit")
				}
				gittest.Run(t, root, "config", "--unset", "filter.discovery-gate.smudge")
				log, err = docketRefreshProcess(t, "ride").CombinedOutput()
				body, _ := os.ReadFile(filepath.Join(dir, "ride.log"))
				if err != nil || !strings.Contains(string(body), "the docket is empty") {
					t.Fatalf("moe docket ride after interruption: %v\n%s\n%s", err, body, log)
				}
				if file := gittest.Output(t, root, "show", "HEAD:remote-only.txt"); file != "peer" {
					t.Fatalf("retried checkout lost the peer file: %q", file)
				}
				if override := gittest.Output(t, root, "show", "HEAD:overrides.json"); !strings.Contains(override, `"rides_paused": true`) {
					t.Fatalf("retry lost the pause: %s", override)
				}
				if status := gittest.Output(t, root, "status", "--porcelain"); status != "" {
					t.Fatalf("recovered journal is dirty: %s", status)
				}
				if _, err := os.Stat(filepath.Join(dir, "emit")); !errors.Is(err, os.ErrNotExist) {
					t.Fatalf("retry emitted a run: %v", err)
				}
				t.Log("moe serve pause committed; retry applied the peer file, preserved the pause and left the docket empty")
			}
		})
	}
}

func prepareDocketInterrupt(t *testing.T, root, peer, dir, phase string) {
	t.Helper()
	// An inherited flock measures the lifetime of the shell and its wait
	// child independently of Git's output pipes and the ride's exit.
	writeExecutable(t, filepath.Join(dir, "gate"), `#!/bin/sh
set -e
dir="$MOE_DISCOVERY_TEST_DIR"
exec 9>"$dir/git-group.lock"
flock -xn 9
printf '%s' "${GIT_INDEX_FILE-}" >"$dir/active-index"
: >"$dir/ready"
for attempt in $(seq 1 500); do
  if [ -f "$dir/release" ]; then
    : >"$dir/continued"
    exec "$@"
  fi
  sleep .02
done
exit 73
`)
	entry := "remote-only.txt"
	switch phase {
	case "status":
		gittest.Run(t, root, "config", "filter.discovery-gate.clean", `exec "$MOE_DISCOVERY_TEST_DIR/gate" cat`)
		stamp := time.Now().Add(-time.Hour)
		if err := os.Chtimes(filepath.Join(root, "z-last.txt"), stamp, stamp); err != nil {
			t.Fatal(err)
		}
	case "clean-checkout":
		gittest.Run(t, root, "config", "filter.discovery-gate.smudge", `"$MOE_DISCOVERY_TEST_DIR/gate" cat`)
	case "checkout":
		gittest.WriteFile(t, filepath.Join(root, "scratch.txt"), "untracked scratch\n")
		entry = "z-last.txt"
		gittest.WriteAndCommit(t, peer, "a-first.txt", "peer first\n", "first checkout write")
		gittest.WriteAndCommit(t, peer, "zz-after.txt", "peer last\n", "last checkout write")
		gittest.Run(t, root, "config", "filter.discovery-gate.smudge", `"$MOE_DISCOVERY_TEST_DIR/gate" cat`)
	case "replay":
		gittest.WriteAndCommit(t, root, "replay-only.txt", "local replay\n", "local-only replay")
		gittest.Run(t, root, "config", "rebase.backend", "merge")
		gittest.Run(t, root, "config", "filter.discovery-gate.smudge", `if [ "$MOE_DISCOVERY_TEST_OP" = pull ]; then exec "$MOE_DISCOVERY_TEST_DIR/gate" cat; else cat; fi`)
	case "abort", "pull-conflict":
		entry = "z-last.txt"
		gittest.WriteAndCommit(t, root, entry, "local\n", "local conflicting edit")
		gittest.Run(t, root, "config", "rebase.backend", "merge")
	case "retry":
		gittest.WriteAndCommit(t, root, "retry.txt", "local\n", "entry published by rival")
	}
	if phase != "retry" {
		gittest.WriteAndCommit(t, peer, entry, "peer\n", "peer entry")
		gittest.Run(t, peer, "push")
	}
	if phase == "transport" || phase == "retry" {
		gittest.Run(t, root, "remote", "set-url", "origin", "ssh://discovery.invalid/journal")
		writeExecutable(t, filepath.Join(dir, "ssh"), `#!/bin/sh
set -e
exec "$MOE_DISCOVERY_TEST_DIR/gate" git-upload-pack "$MOE_DISCOVERY_TEST_ORIGIN"
`)
		t.Setenv("GIT_SSH_COMMAND", filepath.Join(dir, "ssh"))
		t.Setenv("GIT_SSH_VARIANT", "ssh")
	}
	realGit, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("MOE_DISCOVERY_TEST_REAL_GIT", realGit)
	writeExecutable(t, filepath.Join(dir, "git"), `#!/bin/sh
set -e
case "$MOE_DISCOVERY_TEST_PHASE:$1:$2:${3-}" in
  status:-c:*:pull)
    echo pull >>"$MOE_DISCOVERY_TEST_DIR/status-pulls"
    ;;
  retry:-c:*:pull)
    attempts="$MOE_DISCOVERY_TEST_DIR/attempts"
    if [ ! -f "$attempts" ]; then
      echo pull >>"$attempts"
      "$MOE_DISCOVERY_TEST_REAL_GIT" -c remote.origin.pushurl="$MOE_DISCOVERY_TEST_ORIGIN" push origin main
      exit 74
    fi
    echo pull >>"$attempts" ;;
  pull-conflict:-c:*:pull)
    "$MOE_DISCOVERY_TEST_REAL_GIT" "$@" || {
      exec "$MOE_DISCOVERY_TEST_DIR/gate" false
    } ;;
  replay:-c:*:pull)
    export MOE_DISCOVERY_TEST_OP=pull ;;
  replay:rebase:--abort:)
    flock -xn "$MOE_DISCOVERY_TEST_DIR/git-group.lock" true
    test ! -f "$MOE_DISCOVERY_TEST_DIR/continued"
    echo abort >>"$MOE_DISCOVERY_TEST_DIR/abort-attempts" ;;
  abort:rebase:--abort:)
    exec "$MOE_DISCOVERY_TEST_DIR/gate" "$MOE_DISCOVERY_TEST_REAL_GIT" "$@" ;;
esac
exec "$MOE_DISCOVERY_TEST_REAL_GIT" "$@"
`)
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Cleanup(func() {
		// Also release a surviving Git group when the regression fails.
		_ = os.WriteFile(filepath.Join(dir, "release"), nil, 0o600)
		_ = exec.Command("flock", "-w", "12", filepath.Join(dir, "git-group.lock"), "true").Run()
	})
}

func waitDocketInterruptGate(t *testing.T, dir string) {
	t.Helper()
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
		if _, err := os.Stat(filepath.Join(dir, "ready")); err == nil {
			return
		}
	}
	body, _ := os.ReadFile(filepath.Join(dir, "ride.log"))
	t.Fatalf("Git did not reach the interruption gate: %s", body)
}

func docketRefreshProcess(t *testing.T, mode string) *exec.Cmd {
	t.Helper()
	cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestDocketRefreshProcess$")
	cmd.Dir = os.Getenv("MOE_HOME")
	cmd.Env = append(os.Environ(), "MOE_DISCOVERY_TEST_MODE="+mode)
	if mode == "ride" {
		spawned := ""
		switch os.Getenv("MOE_DISCOVERY_TEST_PHASE") {
		case "transport", "abort":
			spawned = "1"
		}
		cmd.Env = append(cmd.Env, "MOE_SERVE_AGENT="+spawned, "TERM=xterm-256color",
			"TMPDIR="+os.Getenv("MOE_DISCOVERY_TEST_DIR"))
	}
	return cmd
}

func TestDocketRefreshProcess(t *testing.T) {
	mode := os.Getenv("MOE_DISCOVERY_TEST_MODE")
	if mode == "" {
		return
	}
	root, dir := os.Getenv("MOE_HOME"), os.Getenv("MOE_DISCOVERY_TEST_DIR")
	phase := os.Getenv("MOE_DISCOVERY_TEST_PHASE")
	if mode == "ride" {
		log, err := os.Create(filepath.Join(dir, "ride.log"))
		if err != nil {
			t.Fatal(err)
		}
		code := Run([]string{"docket", "ride", "--emit-run", filepath.Join(dir, "emit")}, log, log)
		_ = log.Close()
		os.Exit(code)
	}
	if mode == "pause" {
		os.Exit(Run([]string{"serve", "pause"}, os.Stdout, os.Stderr))
	}
	budget := 8 * time.Second
	if mode == "contender" {
		budget = 300 * time.Millisecond
	}
	err := repolock.With(root, repolock.Options{Purpose: "second-writer", Budget: budget}, func() error {
		out, err := exec.Command("flock", "-n", filepath.Join(dir, "git-group.lock"), "true").CombinedOutput()
		if err != nil {
			return fmt.Errorf("Git group still held its flock at repolock handoff: %w (%s)", err, out)
		}
		if head := gittest.HeadSHA(t, root); head != os.Getenv("MOE_DISCOVERY_TEST_HEAD") {
			t.Fatalf("handoff HEAD = %s", head)
		}
		if want, tracking := os.Getenv("MOE_DISCOVERY_TEST_TRACKING"), gittest.Output(t, root, "rev-parse", "@{u}"); tracking != want {
			t.Fatalf("handoff tracking ref = %s, want %s", tracking, want)
		}
		if paused, err := git.PausedOperation(root); err != nil || paused != nil {
			t.Fatalf("handoff operation = %v, %v", paused, err)
		}
		if phase == "checkout" {
			if first, err := os.ReadFile(filepath.Join(root, "a-first.txt")); err != nil || string(first) != "peer first\n" {
				t.Fatalf("fast-forward did not reach checkout: %q, %v", first, err)
			}
			if last, err := os.ReadFile(filepath.Join(root, "zz-after.txt")); err != nil || string(last) != "base\n" {
				t.Fatalf("checkout wrote past the stalled filter: %q, %v", last, err)
			}
		} else if phase != "status" {
			if status := gittest.Output(t, root, "status", "--porcelain"); status != "" {
				t.Fatalf("handoff checkout = %q", status)
			}
		}
		index := strings.TrimSpace(gittest.Output(t, root, "rev-parse", "--path-format=absolute", "--git-path", "index"))
		if _, err := os.Lstat(index + ".lock"); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("index lock remained at repolock handoff: %v", err)
		}
		if phase == "replay" {
			file, err := os.ReadFile(filepath.Join(root, "replay-only.txt"))
			if err != nil || string(file) != "local replay\n" {
				t.Fatalf("abort did not restore the local bytes: %q, %v", file, err)
			}
		}
		if phase == "clean-checkout" || phase == "replay" {
			if err := git.Run(root, "update-index", "--refresh"); err != nil {
				t.Fatalf("clean checkout could not write its index: %v", err)
			}
		}
		fmt.Println("second process acquired repolock after Git stopped and verified HEAD, tracking ref, checkout and index lock")
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}
