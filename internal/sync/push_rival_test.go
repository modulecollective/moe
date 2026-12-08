package sync

import (
	"bytes"
	"context"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"github.com/modulecollective/moe/internal/git"
	"github.com/modulecollective/moe/internal/git/gittest"
)

// countedPush is a push closure for PushOverLocalRival that counts its
// own attempts — the client side of the count, which sees a retry the
// remote's hook never does when the retry has nothing to send.
func countedPush(root string, args ...string) (func() error, *atomic.Int32) {
	var n atomic.Int32
	return func() error {
		n.Add(1)
		var out bytes.Buffer
		return git.Stream(root, &out, &out, args...)
	}, &n
}

// inBackground runs fn on its own goroutine and hands back its result.
func inBackground(fn func() error) <-chan error {
	done := make(chan error, 1)
	go func() { done <- fn() }()
	return done
}

func await(t *testing.T, done <-chan error) error {
	t.Helper()
	select {
	case err := <-done:
		return err
	case <-time.After(60 * time.Second):
		t.Fatal("held push did not return within 60s of release")
		return nil
	}
}

// heldPush starts push against a gated origin, waits until it is parked
// in pre-receive, runs rival to completion, then releases the held push
// and returns its result.
func heldPush(t *testing.T, gate *gittest.PushGate, push func() error, rival func()) error {
	t.Helper()
	done := inBackground(push)
	gate.WaitHeld()
	rival()
	gate.Release()
	return await(t, done)
}

// TestPushOverLocalRivalRetriesWhenRivalPublishedSameCommit is the
// reported failure: sync's push (with sync's arguments) loses to a plain
// push of the same tip from the same repo — serve's pusher — and the
// helper retries once to a clean "Everything up-to-date".
func TestPushOverLocalRivalRetriesWhenRivalPublishedSameCommit(t *testing.T) {
	root, origin := pushMainFixture(t)
	head := gittest.Commit(t, root, "Bump project pointers")
	gate := gittest.HoldFirstPush(t, origin, false)

	push, attempts := countedPush(root, "push", "--recurse-submodules=on-demand")
	var told string
	err := heldPush(t, gate, func() error {
		return PushOverLocalRival(context.Background(), root, push, func(tip string) { told = tip })
	}, func() { gittest.Run(t, root, "push") })

	if err != nil {
		t.Fatalf("PushOverLocalRival: %v", err)
	}
	if got := attempts.Load(); got != 2 {
		t.Fatalf("push attempts = %d, want 2 (one refused, one retry)", got)
	}
	if told != head {
		t.Fatalf("retrying told tip %q, want HEAD %s", told, head)
	}
	if got := gittest.Output(t, root, "rev-parse", "refs/remotes/origin/main"); got != head {
		t.Fatalf("tracking ref = %s, want HEAD %s", got, head)
	}
	if got := gittest.HeadSHA(t, origin); got != head {
		t.Fatalf("origin main = %s, want HEAD %s", got, head)
	}
}

// TestPushMainRetriesWhenRivalPublishedSameCommit: the mirror image —
// the pusher's PushMain is the one held, a sync-shaped push lands first,
// and PushMain returns nil instead of starting the back-off.
func TestPushMainRetriesWhenRivalPublishedSameCommit(t *testing.T) {
	root, origin := pushMainFixture(t)
	head := gittest.Commit(t, root, "Bump project pointers")
	gate := gittest.HoldFirstPush(t, origin, false)

	var attempts atomic.Int32
	prev := git.Hook
	git.Hook = func(dir string, args []string, _ time.Duration, _ error) {
		if dir == root && slices.Equal(args, []string{"push"}) {
			attempts.Add(1)
		}
	}
	t.Cleanup(func() { git.Hook = prev })

	err := heldPush(t, gate, func() error {
		return PushMain(context.Background(), root)
	}, func() { gittest.Run(t, root, "push", "--recurse-submodules=on-demand") })

	if err != nil {
		t.Fatalf("PushMain: %v", err)
	}
	if got := attempts.Load(); got != 2 {
		t.Fatalf("PushMain push attempts = %d, want 2", got)
	}
	if got := gittest.HeadSHA(t, origin); got != head {
		t.Fatalf("origin main = %s, want HEAD %s", got, head)
	}
}

// TestPushOverLocalRivalFastForwardsOverRivalsAncestor: a journal verb
// committed between the two pushes, so the loser holds one commit more
// than the winner published. Still a plain fast-forward on retry.
func TestPushOverLocalRivalFastForwardsOverRivalsAncestor(t *testing.T) {
	root, origin := pushMainFixture(t)
	gittest.Commit(t, root, "Bump project pointers")
	head := gittest.Commit(t, root, "journal: record something")
	gate := gittest.HoldFirstPush(t, origin, false)

	push, attempts := countedPush(root, "push")
	err := heldPush(t, gate, func() error {
		return PushOverLocalRival(context.Background(), root, push, nil)
	}, func() { gittest.Run(t, root, "push", "origin", "HEAD~1:main") })

	if err != nil {
		t.Fatalf("PushOverLocalRival: %v", err)
	}
	if got := attempts.Load(); got != 2 {
		t.Fatalf("push attempts = %d, want 2", got)
	}
	if got := gittest.HeadSHA(t, origin); got != head {
		t.Fatalf("origin main = %s, want HEAD %s", got, head)
	}
	// Held, rival, and the retry's fast-forward all reached the hook.
	if got := gate.Count(); got != 3 {
		t.Fatalf("pushes reaching origin = %d, want 3", got)
	}
}

// TestPushOverLocalRivalDoesNotRetryWhenOriginUnmoved: a refusal that
// leaves origin where it was (a declining hook, and by the same rule
// auth, network, branch protection) fails once, as before. The tip is
// an ancestor of HEAD here, so only the "origin moved" condition keeps
// this from retrying.
func TestPushOverLocalRivalDoesNotRetryWhenOriginUnmoved(t *testing.T) {
	root, origin := pushMainFixture(t)
	gittest.Commit(t, root, "Bump project pointers")
	gate := gittest.HoldFirstPush(t, origin, true)

	push, attempts := countedPush(root, "push")
	called := false
	err := PushOverLocalRival(context.Background(), root, push, func(string) { called = true })

	if err == nil {
		t.Fatal("PushOverLocalRival: want the declined push's error, got nil")
	}
	if got := attempts.Load(); got != 1 || called {
		t.Fatalf("push attempts = %d (retrying called: %v), want 1 and no retry", got, called)
	}
	if got := gate.Count(); got != 1 {
		t.Fatalf("pushes reaching origin = %d, want 1", got)
	}
}

// TestPushOverLocalRivalDoesNotRetryOverForeignHistory: another
// machine lands a commit local main lacks while this push is held.
// Origin moved, but not to anything this repo contains: fail once and
// leave it to `moe sync`, which pulls first.
func TestPushOverLocalRivalDoesNotRetryOverForeignHistory(t *testing.T) {
	root, origin := pushMainFixture(t)
	gittest.Commit(t, root, "Bump project pointers")
	other := t.TempDir()
	gittest.Run(t, "", "clone", "-q", "-b", "main", origin, other)
	foreign := gittest.Commit(t, other, "elsewhere: a turn on another machine")
	gate := gittest.HoldFirstPush(t, origin, false)

	push, attempts := countedPush(root, "push")
	called := false
	err := heldPush(t, gate, func() error {
		return PushOverLocalRival(context.Background(), root, push, func(string) { called = true })
	}, func() { gittest.Run(t, other, "push", "origin", "main") })

	if err == nil {
		t.Fatal("PushOverLocalRival: want the refused push's error, got nil")
	}
	if got := attempts.Load(); got != 1 || called {
		t.Fatalf("push attempts = %d (retrying called: %v), want 1 and no retry", got, called)
	}
	if got := gittest.HeadSHA(t, origin); got != foreign {
		t.Fatalf("origin main = %s, want the foreign commit %s", got, foreign)
	}
}

// TestPushOverLocalRivalDoesNotRetryWithoutUpstream: sync's first
// `-u origin HEAD` push has no upstream and so no `before`. Even when
// origin moves under it to HEAD itself — every other condition for a
// retry holding — it fails once.
func TestPushOverLocalRivalDoesNotRetryWithoutUpstream(t *testing.T) {
	root := t.TempDir()
	gittest.InitAt(t, root)
	gittest.Run(t, root, "checkout", "-q", "-b", "main")
	gittest.Commit(t, root, "seed")
	origin := gittest.InitBare(t)
	gittest.Run(t, root, "remote", "add", "origin", origin)
	gittest.Run(t, root, "push", "origin", "main")
	gittest.Commit(t, root, "Bump project pointers")
	gate := gittest.HoldFirstPush(t, origin, false)

	push, attempts := countedPush(root, "push", "--recurse-submodules=on-demand", "-u", "origin", "HEAD")
	called := false
	err := heldPush(t, gate, func() error {
		return PushOverLocalRival(context.Background(), root, push, func(string) { called = true })
	}, func() { gittest.Run(t, root, "push", "origin", "main") })

	if err == nil {
		t.Fatal("PushOverLocalRival: want the refused first push's error, got nil")
	}
	if got := attempts.Load(); got != 1 || called {
		t.Fatalf("push attempts = %d (retrying called: %v), want 1 and no retry", got, called)
	}
}

// TestRemoteTipTakesTheExactRef: ls-remote patterns match trailing path
// components, so a ref that merely ends in the upstream's name must not
// be read as its tip.
func TestRemoteTipTakesTheExactRef(t *testing.T) {
	root, origin := pushMainFixture(t)
	decoy := gittest.Commit(t, root, "decoy")
	gittest.Run(t, root, "push", "origin", "HEAD:refs/heads/x/refs/heads/main")
	gittest.Run(t, origin, "update-ref", "-d", "refs/heads/main")

	tip, ok := remoteTip(context.Background(), root, upstreamTarget{remote: "origin", ref: "refs/heads/main"})
	if !ok {
		t.Fatal("remoteTip: probe did not answer")
	}
	if tip != "" {
		t.Fatalf("remoteTip = %q, want \"\" (main is gone; %s is the decoy at refs/heads/x/refs/heads/main)", tip, decoy)
	}
}
