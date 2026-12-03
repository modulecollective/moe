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

func TestStreamContextDeadlineReleasesTransportLock(t *testing.T) {
	if _, err := exec.LookPath("flock"); err != nil {
		t.Skip("flock is needed for the transport's lock")
	}
	dir := gittest.Init(t)
	gittest.Commit(t, dir, "seed")
	origin := gittest.InitBare(t)
	probe := t.TempDir()
	lockPath, readyPath := filepath.Join(probe, "lock"), filepath.Join(probe, "ready")
	receivePack := filepath.Join(probe, "receive-pack")
	t.Setenv("MOE_TEST_TRANSPORT_LOCK", lockPath)
	t.Setenv("MOE_TEST_TRANSPORT_READY", readyPath)
	if err := os.WriteFile(receivePack, []byte(`#!/bin/sh
exec 9>"$MOE_TEST_TRANSPORT_LOCK"
flock -n 9 || exit 2
echo 'transport holding lock' >&2
echo "$$" >"$MOE_TEST_TRANSPORT_READY"
exec sleep 12
`), 0o700); err != nil {
		t.Fatal(err)
	}

	const budget = time.Second
	ctx, cancel := context.WithTimeout(context.Background(), budget)
	defer cancel()
	var stderr bytes.Buffer
	started := time.Now()
	err := StreamContext(ctx, dir, io.Discard, &stderr,
		"push", "--receive-pack="+receivePack, origin, "HEAD:refs/heads/main")
	elapsed := time.Since(started)
	if !errors.Is(err, context.DeadlineExceeded) || !strings.Contains(err.Error(), "timed out after ") {
		t.Errorf("push returned %v, want a wrapped deadline", err)
	}
	if elapsed > budget+5*time.Second {
		t.Errorf("push took %s, want %s plus scheduling slack", elapsed, budget)
	}
	ready, err := os.ReadFile(readyPath)
	if err != nil {
		t.Fatalf("receive-pack did not report holding the lock: %v", err)
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(ready)))
	if err != nil || pid <= 0 {
		t.Fatalf("invalid transport pid %q", ready)
	}
	if !strings.Contains(stderr.String(), "transport holding lock") {
		t.Errorf("streamed stderr = %q, want transport diagnostic", &stderr)
	}
	lock, err := os.Open(lockPath)
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Close()
	releasedBy := time.Now().Add(time.Second)
	for {
		err = syscall.Flock(int(lock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
		if err == nil {
			t.Logf("deadline after %s, transport stderr %q, receive-pack lock released", elapsed, strings.TrimSpace(stderr.String()))
			break
		}
		if !errors.Is(err, syscall.EWOULDBLOCK) {
			t.Fatalf("probe receive-pack lock: %v", err)
		}
		if time.Now().After(releasedBy) {
			// The helper is still holding the lock. Retire it even if this
			// test is running against a leader-only cancellation.
			_ = syscall.Kill(pid, syscall.SIGKILL)
			t.Fatal("receive-pack still holds its lock after Git's deadline")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestStreamContextReportsIndexLockOnce(t *testing.T) {
	dir := gittest.Init(t)
	const lockMessage = "fatal: Unable to create 'index.lock': File exists"
	gittest.Run(t, dir, "config", "alias.stream-probe", `!echo 'live output'; echo "`+lockMessage+`" >&2; exit 73`)
	attempts := 0
	previous := Hook
	Hook = func(string, []string, time.Duration, error) { attempts++ }
	t.Cleanup(func() { Hook = previous })
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	var stdout, stderr bytes.Buffer
	err := StreamContext(ctx, dir, &stdout, &stderr, "stream-probe")
	if attempts != 1 || stdout.String() != "live output\n" || stderr.String() != lockMessage+"\n" ||
		err == nil || !strings.Contains(err.Error(), "exit status 73") {
		t.Fatalf("attempts=%d stdout=%q stderr=%q err=%v", attempts, &stdout, &stderr, err)
	}
}
