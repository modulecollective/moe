//go:build linux

package git

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/modulecollective/moe/internal/git/gittest"
)

// TestHeadlessCancelWaitsForGroupHelper forces the ordering behind the
// hangup race: the group kill has reached a helper holding a flock, its
// Git leader has been reaped, and the helper is held at its exit event. A
// headless call must not return until that helper has exited, and the lock
// must be free the moment it does. The helper sends its own output to
// /dev/null, so no captured pipe keeps the call waiting instead.
func TestHeadlessCancelWaitsForGroupHelper(t *testing.T) {
	if _, err := exec.LookPath("flock"); err != nil {
		t.Skip("flock is needed for the helper's lock")
	}
	for _, tc := range []struct {
		name             string
		streamed, expire bool
	}{
		{"streamed cancel", true, false},
		{"streamed deadline", true, true},
		{"captured cancel", false, false},
		{"captured deadline", false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := gittest.Init(t)
			probe := t.TempDir()
			lockPath, readyPath := filepath.Join(probe, "lock"), filepath.Join(probe, "ready")
			helper := filepath.Join(probe, "helper")
			t.Setenv("MOE_TEST_HELPER_LOCK", lockPath)
			t.Setenv("MOE_TEST_HELPER_READY", readyPath)
			if err := os.WriteFile(helper, []byte(`#!/bin/sh
exec >/dev/null 2>&1 </dev/null
exec 9>"$MOE_TEST_HELPER_LOCK"
flock -n 9 || exit 2
echo "$$" >"$MOE_TEST_HELPER_READY.tmp"
mv "$MOE_TEST_HELPER_READY.tmp" "$MOE_TEST_HELPER_READY"
exec sleep 30
`), 0o700); err != nil {
				t.Fatal(err)
			}
			args := []string{"-c", "alias.hold=!" + helper, "hold"}

			ctx, cancel := context.WithCancel(context.Background())
			if tc.expire {
				ctx, cancel = context.WithTimeout(context.Background(), 2*time.Second)
			}
			defer cancel()
			returned := make(chan error, 1)
			go func() {
				if !tc.streamed {
					_, err := CombinedHeadless(ctx, dir, args...)
					returned <- err
					return
				}
				out, err := os.Create(filepath.Join(probe, "transcript"))
				if err != nil {
					returned <- err
					return
				}
				defer out.Close()
				returned <- StreamContext(ctx, dir, out, out, args...)
			}()

			pid := waitHelperPID(t, readyPath, returned)
			leader, err := gittest.ProcessGroup(pid)
			if err != nil {
				t.Fatal(err)
			}
			tracer := gittest.TraceExit(t, pid)
			if !tc.expire {
				cancel()
			}
			status, err := tracer.WaitStopped(10 * time.Second)
			if err != nil {
				t.Fatal(err)
			}
			if !status.Signaled() || status.Signal() != syscall.SIGKILL {
				t.Fatalf("helper exit status %v, want the group SIGKILL", status)
			}
			if err := gittest.WaitGone(leader, 5*time.Second); err != nil {
				t.Fatalf("Git leader %d not reaped: %v", leader, err)
			}
			select {
			case err := <-returned:
				t.Fatalf("call returned (%v) while the helper was still exiting with its lock", err)
			case <-time.After(500 * time.Millisecond):
			}
			if err := tryFlock(lockPath); !errors.Is(err, syscall.EWOULDBLOCK) {
				t.Fatalf("helper lock probe while held at exit: %v, want EWOULDBLOCK", err)
			}
			t.Logf("leader %d reaped, helper %d held at exit (%v), call still waiting", leader, pid, status)

			if err := tracer.Release(); err != nil {
				t.Fatal(err)
			}
			select {
			case err = <-returned:
			case <-time.After(10 * time.Second):
				t.Fatal("call did not return after the helper exited")
			}
			want := context.Canceled
			if tc.expire {
				want = context.DeadlineExceeded
			}
			if !errors.Is(err, want) {
				t.Errorf("call returned %v, want %v", err, want)
			}
			if err := tryFlock(lockPath); err != nil {
				t.Fatalf("helper lock not free when the call returned: %v", err)
			}
		})
	}
}

func waitHelperPID(t *testing.T, readyPath string, returned <-chan error) int {
	t.Helper()
	deadline := time.After(10 * time.Second)
	for {
		raw, err := os.ReadFile(readyPath)
		if err == nil {
			pid, err := strconv.Atoi(strings.TrimSpace(string(raw)))
			if err != nil || pid <= 0 {
				t.Fatalf("invalid helper pid %q", raw)
			}
			return pid
		}
		select {
		case err := <-returned:
			t.Fatalf("call returned before the helper was ready: %v", err)
		case <-deadline:
			t.Fatal("helper never took its lock")
		case <-time.After(5 * time.Millisecond):
		}
	}
}

func tryFlock(path string) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	return syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
}

// TestHeadlessCancelBeforeStartLaunchesNothing: a context already done when
// the call begins never reaches Git.
func TestHeadlessCancelBeforeStartLaunchesNothing(t *testing.T) {
	dir := gittest.Init(t)
	marker := filepath.Join(t.TempDir(), "started")
	args := []string{"-c", "alias.mark=!touch '" + marker + "'", "mark"}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := CombinedHeadless(ctx, dir, args...); !errors.Is(err, context.Canceled) {
		t.Errorf("captured: %v, want context.Canceled", err)
	}
	if err := StreamContext(ctx, dir, io.Discard, io.Discard, args...); !errors.Is(err, context.Canceled) {
		t.Errorf("streamed: %v, want context.Canceled", err)
	}
	if _, err := os.Stat(marker); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("Git ran after cancellation: %v", err)
	}
}

// TestHeadlessReportsGitStatus: the owner sees Git's own exit, output and
// environment through the supervisor, with no cancellation involved.
func TestHeadlessReportsGitStatus(t *testing.T) {
	dir := gittest.Init(t)
	gittest.Commit(t, dir, "seed")
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	out, err := CombinedHeadless(ctx, dir, "-c", `alias.env=!echo "prompt=$GIT_TERMINAL_PROMPT"; exit 7`, "env")
	if exitErr, ok := errors.AsType[*exec.ExitError](err); !ok || exitErr.ExitCode() != 7 || out != "prompt=0" {
		t.Errorf("exit 7: out=%q err=%v", out, err)
	}
	_, err = CombinedHeadless(ctx, dir, "-c", "alias.die=!kill -KILL $PPID", "die")
	if exitErr, ok := errors.AsType[*exec.ExitError](err); !ok || !strings.Contains(exitErr.Error(), "signal: killed") {
		t.Errorf("killed leader: %v, want signal: killed", err)
	}
	var stdout bytes.Buffer
	if err := StreamContext(ctx, dir, &stdout, io.Discard, "rev-parse", "HEAD"); err != nil || strings.TrimSpace(stdout.String()) != gittest.HeadSHA(t, dir) {
		t.Errorf("rev-parse: %q %v", &stdout, err)
	}
}
