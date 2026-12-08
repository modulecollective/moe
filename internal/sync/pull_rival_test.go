package sync

import (
	"bytes"
	"errors"
	"io"
	"strings"
	"testing"

	"github.com/modulecollective/moe/internal/git"
	"github.com/modulecollective/moe/internal/git/gittest"
)

// errCollision stands in for the fetch's "cannot lock ref" failure. The
// rule never reads it; only the refs the fake leaves behind count.
var errCollision = errors.New("cannot lock ref 'refs/remotes/origin/main'")

// swapPullOnce replaces the real pull for one test. fn gets the attempt
// number (1-based) and the real pull to call through to.
func swapPullOnce(t *testing.T, fn func(n int, real func() error) error) *int {
	t.Helper()
	prev := pullOnce
	n := 0
	pullOnce = func(root string, stdout, stderr io.Writer) error {
		n++
		return fn(n, func() error { return prev(root, stdout, stderr) })
	}
	t.Cleanup(func() { pullOnce = prev })
	return &n
}

// collideThenPull is the reported shape: serve's pusher publishes HEAD
// mid-fetch (a real push, which writes the tracking ref), the fetch
// fails, and the retry runs the real pull.
func collideThenPull(t *testing.T, root string) func(int, func() error) error {
	return func(n int, real func() error) error {
		if n == 1 {
			gittest.Run(t, root, "push")
			return errCollision
		}
		return real()
	}
}

// TestPullRebaseRetriesWhenLocalPushMovedTrackingRef: the pull's fetch
// loses to the pusher's push of the same history; the helper says so
// and the retry lands.
func TestPullRebaseRetriesWhenLocalPushMovedTrackingRef(t *testing.T) {
	root, origin := pushMainFixture(t)
	head := gittest.Commit(t, root, "journal: close a stage")
	attempts := swapPullOnce(t, collideThenPull(t, root))

	var stdout, stderr bytes.Buffer
	if err := PullRebase(root, &stdout, &stderr); err != nil {
		t.Fatalf("PullRebase: %v\nstderr=%s", err, stderr.String())
	}
	if *attempts != 2 {
		t.Fatalf("pull attempts = %d, want 2", *attempts)
	}
	want := "moe: origin/main moved to " + git.ShortSHA(head) + " during the pull (a local push, usually moe serve) — retrying\n"
	if !strings.Contains(stderr.String(), want) {
		t.Fatalf("stderr missing the retry notice %q:\n%s", want, stderr.String())
	}
	if got := gittest.HeadSHA(t, root); got != head {
		t.Fatalf("HEAD = %s, want %s", got, head)
	}
	if got := gittest.HeadSHA(t, origin); got != head {
		t.Fatalf("origin main = %s, want %s", got, head)
	}
}

// TestPullOverLocalPushRetriesOnUpdateRefToHead: the same rule with the
// tracking ref moved by update-ref rather than a push — only the refs
// count, not how they got there.
func TestPullOverLocalPushRetriesOnUpdateRefToHead(t *testing.T) {
	root, _ := pushMainFixture(t)
	head := gittest.Commit(t, root, "journal: close a stage")

	n := 0
	var told, toldRef string
	err := pullOverLocalPush(root, func() error {
		n++
		if n == 1 {
			gittest.Run(t, root, "update-ref", "refs/remotes/origin/main", "HEAD")
			return errCollision
		}
		return nil
	}, func(tracking, tip string) { toldRef, told = tracking, tip })

	if err != nil {
		t.Fatalf("pullOverLocalPush: %v", err)
	}
	if n != 2 || told != head || toldRef != "origin/main" {
		t.Fatalf("attempts = %d, told %q %q; want 2, origin/main %s", n, toldRef, told, head)
	}
}

// TestPullOverLocalPushDoesNotRetryWhenTrackingRefUnmoved: a network or
// auth failure leaves the tracking ref where it was and fails once.
func TestPullOverLocalPushDoesNotRetryWhenTrackingRefUnmoved(t *testing.T) {
	root, _ := pushMainFixture(t)
	gittest.Commit(t, root, "journal: close a stage")

	n, called := 0, false
	err := pullOverLocalPush(root, func() error { n++; return errCollision },
		func(string, string) { called = true })

	if !errors.Is(err, errCollision) {
		t.Fatalf("pullOverLocalPush = %v, want the pull's error", err)
	}
	if n != 1 || called {
		t.Fatalf("attempts = %d (retrying called: %v), want 1 and no retry", n, called)
	}
}

// TestPullOverLocalPushDoesNotRetryOverForeignHistory: the fetch
// succeeded (tracking ref now at another machine's commit HEAD lacks)
// and a later step failed. Fails once, as before.
func TestPullOverLocalPushDoesNotRetryOverForeignHistory(t *testing.T) {
	root, origin := pushMainFixture(t)
	gittest.Commit(t, root, "journal: close a stage")
	other := t.TempDir()
	gittest.Run(t, "", "clone", "-q", "-b", "main", origin, other)
	foreign := gittest.Commit(t, other, "elsewhere: a turn on another machine")
	gittest.Run(t, other, "push", "origin", "main")

	n, called := 0, false
	err := pullOverLocalPush(root, func() error {
		n++
		gittest.Run(t, root, "fetch", "-q")
		return errCollision
	}, func(string, string) { called = true })

	if !errors.Is(err, errCollision) {
		t.Fatalf("pullOverLocalPush = %v, want the pull's error", err)
	}
	if n != 1 || called {
		t.Fatalf("attempts = %d (retrying called: %v), want 1 and no retry", n, called)
	}
	if got := gittest.Output(t, root, "rev-parse", "refs/remotes/origin/main"); got != foreign {
		t.Fatalf("tracking ref = %s, want the foreign commit %s", got, foreign)
	}
}

// TestPullOverLocalPushLeavesPausedRebaseAlone: a real conflicting pull.
// While the rebase is paused HEAD is detached on top of the fetched
// tip, so the tracking ref moved *and* is an ancestor of HEAD — only the
// paused-rebase condition keeps this from retrying.
func TestPullOverLocalPushLeavesPausedRebaseAlone(t *testing.T) {
	root, origin := pushMainFixture(t)
	other := t.TempDir()
	gittest.Run(t, "", "clone", "-q", "-b", "main", origin, other)
	gittest.WriteAndCommit(t, other, "canvas.md", "theirs\n", "elsewhere: edit canvas")
	gittest.Run(t, other, "push", "origin", "main")
	gittest.WriteAndCommit(t, root, "canvas.md", "ours\n", "here: edit canvas")

	n, called := 0, false
	var out bytes.Buffer
	err := pullOverLocalPush(root, func() error {
		n++
		return pullOnce(root, &out, &out)
	}, func(string, string) { called = true })

	if err == nil {
		t.Fatalf("pullOverLocalPush: want the conflict's error, got nil\n%s", out.String())
	}
	if n != 1 || called {
		t.Fatalf("attempts = %d (retrying called: %v), want 1 and no retry", n, called)
	}
	if paused, _ := git.RebaseInProgress(root); !paused {
		t.Fatal("rebase not left paused for the caller's recovery path")
	}
}

// TestPullOverLocalPushSingleAttemptWithoutUpstream: no upstream, no
// `before` — a failed pull is returned as is. (Both callers skip the
// pull entirely without an upstream; this pins the helper's own floor.)
func TestPullOverLocalPushSingleAttemptWithoutUpstream(t *testing.T) {
	root := t.TempDir()
	gittest.InitAt(t, root)
	gittest.Run(t, root, "checkout", "-q", "-b", "main")
	gittest.Commit(t, root, "seed")

	n, called := 0, false
	err := pullOverLocalPush(root, func() error { n++; return errCollision },
		func(string, string) { called = true })

	if !errors.Is(err, errCollision) || n != 1 || called {
		t.Fatalf("err = %v, attempts = %d, retrying called: %v; want the error, 1, false", err, n, called)
	}
}

// TestPullOverLocalPushReturnsSecondFailure: the retry also fails; its
// error is the result and there is no third attempt.
func TestPullOverLocalPushReturnsSecondFailure(t *testing.T) {
	root, _ := pushMainFixture(t)
	gittest.Commit(t, root, "journal: close a stage")
	second := errors.New("second attempt failed")

	n := 0
	err := pullOverLocalPush(root, func() error {
		n++
		if n == 1 {
			gittest.Run(t, root, "push")
			return errCollision
		}
		gittest.Commit(t, root, "a hand-made commit outside moe")
		gittest.Run(t, root, "push")
		return second
	}, func(string, string) {})

	if !errors.Is(err, second) {
		t.Fatalf("pullOverLocalPush = %v, want the second attempt's error", err)
	}
	if n != 2 {
		t.Fatalf("attempts = %d, want 2 and no third", n)
	}
}

// TestAutoPullRetriesOverLocalPush: the stage-open call site. The
// collision no longer reads as "[auto-sync skipped] … working offline";
// the open proceeds on a current tree.
func TestAutoPullRetriesOverLocalPush(t *testing.T) {
	root, origin := pushMainFixture(t)
	head := gittest.Commit(t, root, "journal: close a stage")
	attempts := swapPullOnce(t, collideThenPull(t, root))

	var stdout, stderr bytes.Buffer
	if err := AutoPull(root, true, &stdout, &stderr); err != nil {
		t.Fatalf("AutoPull: %v\nstderr=%s", err, stderr.String())
	}
	if strings.Contains(stderr.String(), "[auto-sync skipped]") {
		t.Fatalf("AutoPull warned offline over a retried collision:\n%s", stderr.String())
	}
	if *attempts != 2 {
		t.Fatalf("pull attempts = %d, want 2", *attempts)
	}
	if local, remote := gittest.HeadSHA(t, root), gittest.HeadSHA(t, origin); local != head || remote != head {
		t.Fatalf("HEAD = %s, origin = %s; want both at %s", local, remote, head)
	}
}

// TestAutoPullStillWarnsOfflineOnUnretriedFailure: a pull failure that
// is not the collision keeps AutoPull's warn-and-continue policy.
func TestAutoPullStillWarnsOfflineOnUnretriedFailure(t *testing.T) {
	root, _ := pushMainFixture(t)
	attempts := swapPullOnce(t, func(int, func() error) error { return errCollision })

	var stdout, stderr bytes.Buffer
	if err := AutoPull(root, true, &stdout, &stderr); err != nil {
		t.Fatalf("AutoPull: %v", err)
	}
	if !strings.Contains(stderr.String(), "[auto-sync skipped] git pull failed") {
		t.Fatalf("stderr missing the offline warning:\n%s", stderr.String())
	}
	if *attempts != 1 {
		t.Fatalf("pull attempts = %d, want 1", *attempts)
	}
}
