// Package repolock serializes mutating access to the bureaucracy repo.
//
// A single lock file at <root>/.moe/lock gates every moe code path that
// inspects-and-mutates the working tree. Acquire writes a JSON record
// naming the holder; Release removes the file. Every hold runs a
// heartbeat goroutine that rewrites heartbeat_at every few seconds, so
// other callers can distinguish "someone is working" from "someone
// crashed mid-op" without each call site predicting how long it holds.
//
// Staleness rules — stale means dead (or not being scheduled), never
// merely slow:
//
//   - heartbeat_at older than StaleThreshold → stale, next acquirer
//     takes over.
//   - owner names a pid on the same host that isn't running → stale.
//
// A holder that is alive but hung keeps the lock: other acquirers time
// out with a TimeoutError naming the pid and how long it has held.
//
// Lock scope is one-per-repo, not per-run. Bureaucracy ops are short
// and serializing them is fine; stage sessions escape the single-writer
// bottleneck by running on their own branch in a separate worktree —
// see internal/session.
//
// Same-process contention is out of contract: when the live on-disk
// record already names this process, Acquire fails immediately with a
// NestedError instead of waiting — a nested (or intra-process
// concurrent) acquisition can never succeed and is always a bug.
package repolock

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/modulecollective/moe/internal/atomicfile"
	"github.com/modulecollective/moe/internal/conversation/checkpoint"
	"github.com/modulecollective/moe/internal/journal"
)

// Default timing knobs. Short numbers on purpose: a crashed holder
// should be recovered from within seconds.
const (
	// DefaultBudget caps how long an interactive caller waits for a
	// contended lock before giving up.
	DefaultBudget = 30 * time.Second
	// CronBudget caps a cron-fired caller's wait. Longer than
	// DefaultBudget because no human is watching and deferring a tick
	// is worse than waiting a minute.
	CronBudget = 5 * time.Minute
	// HeartbeatInterval is how often every held lock rewrites
	// heartbeat_at.
	HeartbeatInterval = 5 * time.Second
	// StaleThreshold is the heartbeat age past which a holder is
	// declared dead and may be taken over. Four heartbeat intervals
	// gives a missed heartbeat or two of slack; a hold's length plays
	// no part, since every hold beats.
	StaleThreshold = 20 * time.Second
)

// Record is the on-disk JSON payload of .moe/lock. Exposed so callers
// can render it in error messages ("held by …").
type Record struct {
	Owner string `json:"owner"`
	// PidNS is the pid namespace the holder wrote from, as
	// PidNamespace's handle. Empty when it can't be read (non-Linux, no
	// /proc) or when an older binary wrote the record — both of which
	// read as "the pid probe is authoritative", see SamePidNS.
	PidNS       string    `json:"pid_ns,omitempty"`
	Run         string    `json:"run,omitempty"`
	Purpose     string    `json:"purpose"`
	AcquiredAt  time.Time `json:"acquired_at"`
	HeartbeatAt time.Time `json:"heartbeat_at"`
}

// Options configures Acquire. Zero-valued fields get sensible defaults.
type Options struct {
	// Purpose is a short label for the operation taking the lock
	// (run-new, push, stage-open, stage-close, …). Shown in error
	// messages so a contended caller knows who they're waiting on.
	Purpose string
	// Run optionally scopes the lock to a run ("<project>/<run>").
	// Advisory — the lock is repo-wide either way.
	Run string
	// Budget is the maximum wall-clock time Acquire will wait for a
	// contended lock. Defaults to DefaultBudget.
	Budget time.Duration
	// Now is injected for deterministic tests. Defaults to time.Now.
	Now func() time.Time
	// Sleep is injected for deterministic tests. Defaults to time.Sleep.
	Sleep func(time.Duration)
	// Hostname is injected for tests: hostname-failure paths, and
	// contention tests that model separate hosts within one process.
	// Defaults to os.Hostname.
	Hostname func() (string, error)
	// BackoffCap limits the per-retry sleep. Defaults to 2s. Tests
	// with short holds set this lower to avoid stranding waiters.
	BackoffCap time.Duration
	// Logger receives takeover and heartbeat-loss messages. Defaults
	// to os.Stderr. Set io.Discard in tests that shouldn't spew.
	Logger io.Writer

	// heartbeatInterval is the heartbeat tick, HeartbeatInterval
	// unless a test in this package shortens it to watch the real loop
	// tick without waiting out the wall clock.
	heartbeatInterval time.Duration
}

// Lock is an acquired lock on <root>/.moe/lock. Release it exactly once.
type Lock struct {
	path string
	rec  Record
	opts Options

	mu       sync.Mutex // guards rec during heartbeat rewrites
	stopHB   chan struct{}
	doneHB   chan struct{}
	released bool
}

// TimeoutError is returned by Acquire when the budget is exhausted and
// someone else still holds the lock. Holder is the record read at the
// moment of timeout.
type TimeoutError struct {
	Path   string
	Holder Record
}

func (e *TimeoutError) Error() string {
	age := ""
	if !e.Holder.AcquiredAt.IsZero() {
		// Every hold beats, so the heartbeat age alone is always a few
		// seconds; the hold's age is what tells a hung holder apart.
		age = fmt.Sprintf(" since %s ago", time.Since(e.Holder.AcquiredAt).Round(time.Second))
	}
	if !e.Holder.HeartbeatAt.IsZero() {
		age += fmt.Sprintf(", heartbeat %s ago", time.Since(e.Holder.HeartbeatAt).Round(time.Second))
	}
	return fmt.Sprintf("repolock: timed out waiting for %s (held by %s for %q%s)",
		e.Path, e.Holder.Owner, e.Holder.Purpose, age)
}

// NestedError is returned by Acquire when the live on-disk record names
// this same process: a nested acquisition can never succeed (we would
// wait on ourselves until stale-takeover or timeout), so it is reported
// immediately as a bug in the caller.
type NestedError struct {
	Path    string
	Holder  Record // the outer hold's record
	Purpose string // what the nested caller wanted the lock for
}

func (e *NestedError) Error() string {
	return fmt.Sprintf("repolock: %s already held by this process for %q (acquired %s ago) while acquiring for %q — nested Acquire is a bug",
		e.Path, e.Holder.Purpose, time.Since(e.Holder.AcquiredAt).Round(time.Second), e.Purpose)
}

// EnsureDir creates <root>/.moe, drops the `*` gitignore inside so
// nothing written there leaks into git history, and returns the
// directory.
//
// Exported because the lock isn't the only runtime state that lives
// under `.moe/` — `moe serve` keeps its activity snapshot there too — and
// a second copy of "mkdir, then remember the gitignore" is one more way
// for `.moe/` to show up in `git status`.
func EnsureDir(root string) (string, error) {
	dir := filepath.Join(root, ".moe")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", fmt.Errorf("repolock: mkdir %s: %w", dir, err)
	}
	if err := ensureGitignore(dir); err != nil {
		return "", err
	}
	return dir, nil
}

// Acquire obtains the repo-wide lock at <root>/.moe/lock.
//
// Retries with bounded backoff while someone else holds the lock,
// gives up after opts.Budget with a TimeoutError, and takes over a
// lock whose heartbeat has gone stale (see StaleThreshold). Fails
// immediately with a NestedError when the live holder is this same
// process (see the package doc). Ensures <root>/.moe exists and drops
// a `*` gitignore inside so the lock file never leaks into git
// history.
func Acquire(root string, opts Options) (*Lock, error) {
	opts = applyDefaults(opts)

	moeDir, err := EnsureDir(root)
	if err != nil {
		return nil, err
	}

	lockPath := filepath.Join(moeDir, "lock")
	localHost := hostHandle(moeDir, opts.Hostname)
	deadline := opts.Now().Add(opts.Budget)
	backoff := 50 * time.Millisecond

	for {
		now := opts.Now().UTC()
		rec := Record{
			Owner:       OwnerString(localHost),
			PidNS:       PidNamespace(),
			Run:         opts.Run,
			Purpose:     opts.Purpose,
			AcquiredAt:  now,
			HeartbeatAt: now,
		}
		if l, err := tryCreate(lockPath, rec, opts); err == nil {
			return l, nil
		} else if !errors.Is(err, os.ErrExist) {
			return nil, fmt.Errorf("repolock: open %s: %w", lockPath, err)
		}

		// Someone else holds it (or the file is stale/corrupt). Read the
		// record to decide between waiting and taking over. A stale or
		// unparseable record is only *removed* under the guard after a
		// fresh re-read still warrants it (see takeoverUnderGuard) — the
		// read here just routes; it never clobbers.
		existing, readErr := readRecord(lockPath)
		switch {
		case readErr == nil:
			if isStale(existing, now, localHost) {
				took, err := takeoverUnderGuard(moeDir, lockPath, localHost, opts)
				if err != nil {
					return nil, err
				}
				if took {
					continue
				}
				// Guard busy or the record went live under the guard —
				// degrade toward waiting rather than toward two holders.
			} else if existing.Owner == rec.Owner {
				// Only a record that is both live-looking and ours proves
				// a nested hold; a stale self-owned record (handled above)
				// is a crashed predecessor that happened to get our pid,
				// and takeover is the right move there.
				return nil, &NestedError{Path: lockPath, Holder: existing, Purpose: opts.Purpose}
			}
		case errors.Is(readErr, os.ErrNotExist):
			// File disappeared between ErrExist and read (holder released
			// in the gap). Retry immediately — the blocker is gone.
			continue
		default:
			// Unparseable record. tryCreate writes atomically (tmp+link),
			// so a partial mid-write file is impossible — anything we
			// can't parse is real garbage. Take it over, but only after
			// re-reading under the guard confirms it's still garbage.
			took, err := takeoverUnderGuard(moeDir, lockPath, localHost, opts)
			if err != nil {
				return nil, err
			}
			if took {
				continue
			}
		}

		// Live holder. Wait or give up.
		if !opts.Now().Before(deadline) {
			return nil, &TimeoutError{Path: lockPath, Holder: existing}
		}
		sleep := backoff
		if remaining := deadline.Sub(opts.Now()); sleep > remaining {
			sleep = remaining
		}
		if sleep > 0 {
			opts.Sleep(sleep)
		}
		if backoff < opts.BackoffCap {
			backoff *= 2
			if backoff > opts.BackoffCap {
				backoff = opts.BackoffCap
			}
		}
	}
}

// With acquires the repo-wide lock, finishes or discards an interrupted
// journal commit (journal.Recover) before fn can read, runs fn, and releases.
// Recovery never repeats the requested action.
func With(root string, opts Options, fn func() error) error {
	l, err := Acquire(root, opts)
	if err != nil {
		return err
	}
	defer l.Release()
	if err := journal.Recover(root); err != nil {
		return err
	}
	if err := checkpoint.Recover(root); err != nil {
		return err
	}
	return fn()
}

// Release stops the heartbeat goroutine and removes the lock file.
// Safe on a nil receiver and idempotent — calling twice is a no-op
// after the first success.
func (l *Lock) Release() error {
	if l == nil {
		return nil
	}
	l.mu.Lock()
	if l.released {
		l.mu.Unlock()
		return nil
	}
	l.released = true
	stopHB := l.stopHB
	doneHB := l.doneHB
	l.mu.Unlock()

	close(stopHB)
	<-doneHB
	return l.removeIfOwned()
}

// removeIfOwned removes the lock file under the guard, but only after
// confirming the on-disk record is still ours. If our hold went stale and
// was taken over while we ran, a blind remove would delete the new
// holder's lock and let the next acquirer become a second live holder —
// so a record that names someone else is left intact and the overlap is
// logged loudly (it is evidence an overlap already happened).
func (l *Lock) removeIfOwned() error {
	release, ok, err := acquireGuardRetry(filepath.Dir(l.path), l.opts)
	if err != nil {
		return err
	}
	if !ok {
		// Couldn't serialise the removal. Leaving the file is safe: it
		// goes stale in StaleThreshold and the next acquirer takes over.
		return fmt.Errorf("repolock: release could not acquire guard for %s; leaving lock (self-heals in %s)", l.path, StaleThreshold)
	}
	defer release()

	existing, err := readRecord(l.path)
	switch {
	case errors.Is(err, os.ErrNotExist):
		return nil
	case err != nil:
		// Unparseable. Only we write this file while we hold it, and
		// writes are atomic, so garbage means the world is already broken
		// — removing it leaves takeover-bait, the safe state.
		return removeLock(l.path)
	}
	l.mu.Lock()
	ours := existing.Owner == l.rec.Owner && existing.AcquiredAt.Equal(l.rec.AcquiredAt)
	ownerWas := l.rec.Owner
	l.mu.Unlock()
	if !ours {
		fmt.Fprintf(l.opts.Logger,
			"repolock: released after takeover — %s now held by %q (ours was %q); leaving new holder's record intact\n",
			l.path, existing.Owner, ownerWas)
		return nil
	}
	return removeLock(l.path)
}

// acquireGuardRetry takes the guard for Release, riding out a load spike
// on a busy guard before giving up. Release must not block unboundedly,
// but an ownership-conditioned removal must not race a concurrent takeover
// either, so it retries with capped backoff for ~2s and then degrades to
// leaving the file. The budget is attempt-counted, not deadline-based, so
// it stays bounded even under an injected frozen clock (opts.Now), while
// opts.Sleep keeps it fast in tests. Guard critical sections are
// milliseconds, so ~2s clears any realistic pileup with an order of
// magnitude of headroom while staying trivial next to the StaleThreshold
// stall a give-up would cost the next acquirer.
func acquireGuardRetry(moeDir string, opts Options) (release func(), ok bool, err error) {
	backoff := 5 * time.Millisecond
	const maxBackoff = 100 * time.Millisecond
	// 5+10+20+40+80 then 100ms × 20 ≈ 2.2s total sleep across 25 attempts.
	for range 25 {
		release, ok, err := acquireGuard(moeDir)
		if err != nil || ok {
			return release, ok, err
		}
		opts.Sleep(backoff)
		backoff *= 2
		if backoff > maxBackoff {
			backoff = maxBackoff
		}
	}
	return nil, false, nil
}

// removeLock unlinks the lock file, tolerating a concurrent removal.
func removeLock(path string) error {
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}

// record returns a copy of the on-disk record for this lock. Useful
// for tests and logging.
func (l *Lock) record() Record {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.rec
}

func applyDefaults(opts Options) Options {
	if opts.Now == nil {
		opts.Now = time.Now
	}
	if opts.Sleep == nil {
		opts.Sleep = time.Sleep
	}
	if opts.Hostname == nil {
		opts.Hostname = os.Hostname
	}
	if opts.Budget <= 0 {
		opts.Budget = DefaultBudget
	}
	if opts.BackoffCap <= 0 {
		opts.BackoffCap = 2 * time.Second
	}
	if opts.Logger == nil {
		opts.Logger = os.Stderr
	}
	if opts.heartbeatInterval <= 0 {
		opts.heartbeatInterval = HeartbeatInterval
	}
	return opts
}

// tryCreate materialises the lock file atomically: write a fully-formed
// temp file in the same directory, then link it to the lock path.
// link(2) refuses with EEXIST if the target exists, giving us the same
// "someone else got there first" signal as O_CREATE|O_EXCL but without
// the create-then-write window in which a peer could observe an empty
// lock file. Returns os.ErrExist on contention so Acquire's existing
// errors.Is branch keeps working.
func tryCreate(path string, rec Record, opts Options) (*Lock, error) {
	body, err := marshalRecord(rec)
	if err != nil {
		return nil, err
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), "lock.tmp.*")
	if err != nil {
		return nil, err
	}
	tmpPath := tmp.Name()
	defer os.Remove(tmpPath) // tmp pathname is disposable after link succeeds or fails
	if _, err := tmp.Write(body); err != nil {
		tmp.Close()
		return nil, err
	}
	if err := tmp.Close(); err != nil {
		return nil, err
	}
	if err := os.Link(tmpPath, path); err != nil {
		if errors.Is(err, os.ErrExist) {
			return nil, os.ErrExist
		}
		return nil, err
	}
	l := &Lock{path: path, rec: rec, opts: opts}
	l.startHeartbeat()
	return l, nil
}

// acquireGuard opens (creating on first use) <moeDir>/lock.guard and takes
// an exclusive nonblocking flock on a fresh fd. The guard serialises every
// write to .moe/lock that is conditioned on the file's current content —
// takeover, heartbeat rename-over, ownership-checked release — so a
// content judgement and the write it authorises can no longer interleave
// across contenders.
//
// Returns ok=false (with nil error) when the guard is already held: that is
// ordinary contention, and the caller degrades toward waiting. A non-nil
// error is a real filesystem failure. The returned release func unlocks and
// closes the fd; the guard file itself is never removed.
//
// flock, not fcntl, is load-bearing: BSD flocks attach to the open file
// description, so two goroutines opening the guard on separate fds conflict
// in-process — which the in-process contention tests require. POSIX fcntl
// locks are per-process and would silently no-op the guard under test.
func acquireGuard(moeDir string) (release func(), ok bool, err error) {
	p := filepath.Join(moeDir, "lock.guard")
	f, err := os.OpenFile(p, os.O_RDONLY|os.O_CREATE, 0o644)
	if err != nil {
		return nil, false, fmt.Errorf("repolock: open guard %s: %w", p, err)
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		f.Close()
		if errors.Is(err, syscall.EWOULDBLOCK) {
			return nil, false, nil
		}
		return nil, false, fmt.Errorf("repolock: flock guard %s: %w", p, err)
	}
	return func() {
		syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
		f.Close()
	}, true, nil
}

// takeoverUnderGuard re-reads the lock record while holding the guard and
// removes it only if the fresh read still warrants takeover — stale, or
// unparseable garbage. Returns took=true when the file was removed (or was
// already gone) and the caller should loop back to tryCreate; took=false
// when the guard was busy or the record now looks live and the caller
// should fall into the wait/backoff path.
//
// The re-read under the guard is the actual race fix: a concurrent takeover
// winner's remove+recreate and this loser's re-judge can no longer
// interleave, so the loser sees the winner's fresh record and declines to
// clobber it.
func takeoverUnderGuard(moeDir, lockPath, localHost string, opts Options) (took bool, err error) {
	release, ok, err := acquireGuard(moeDir)
	if err != nil {
		return false, err
	}
	if !ok {
		return false, nil // guard busy — ordinary contention
	}
	defer release()

	now := opts.Now().UTC()
	fresh, readErr := readRecord(lockPath)
	switch {
	case errors.Is(readErr, os.ErrNotExist):
		// Winner already removed it and hasn't recreated yet. Retry.
		return true, nil
	case readErr != nil:
		fmt.Fprintf(opts.Logger,
			"repolock: taking over unparseable lock at %s (parse error: %v)\n",
			lockPath, readErr)
	case isStale(fresh, now, localHost):
		fmt.Fprintf(opts.Logger,
			"repolock: taking over stale lock at %s (prev owner %q, purpose %q, heartbeat age %s)\n",
			lockPath, fresh.Owner, fresh.Purpose, now.Sub(fresh.HeartbeatAt).Round(time.Second))
	default:
		// Live record (or a takeover winner's fresh one) — leave it.
		return false, nil
	}
	if err := os.Remove(lockPath); err != nil && !errors.Is(err, os.ErrNotExist) {
		return false, fmt.Errorf("repolock: remove lock during takeover: %w", err)
	}
	return true, nil
}

func (l *Lock) startHeartbeat() {
	l.stopHB = make(chan struct{})
	l.doneHB = make(chan struct{})
	go l.heartbeatLoop()
}

func (l *Lock) heartbeatLoop() {
	defer close(l.doneHB)
	t := time.NewTicker(l.opts.heartbeatInterval)
	defer t.Stop()
	for {
		select {
		case <-l.stopHB:
			return
		case <-t.C:
			if !l.beat() {
				return
			}
		}
	}
}

// beat rewrites heartbeat_at. Before writing it re-reads the on-disk
// record and verifies the owner matches — if another process took over
// our lock (crash recovery, manual tampering), we stop rather than
// clobber their record. The read-verify-rename runs under the guard so a
// takeover can't land between the owner check and the rename and get
// resurrected. Returns false when the caller should exit the heartbeat
// loop.
func (l *Lock) beat() bool {
	release, ok, err := acquireGuard(filepath.Dir(l.path))
	if err != nil {
		// A guard error is a filesystem problem, not a lost lock — keep
		// the hold and try again next tick.
		fmt.Fprintf(l.opts.Logger, "repolock: heartbeat guard: %v\n", err)
		return true
	}
	if !ok {
		// Guard busy: skip this tick. One skipped beat costs nothing
		// against StaleThreshold, and a blocking beat could wedge the
		// heartbeat goroutine.
		return true
	}
	defer release()

	existing, err := readRecord(l.path)
	if err != nil {
		fmt.Fprintf(l.opts.Logger, "repolock: heartbeat lost (cannot read %s: %v)\n", l.path, err)
		return false
	}
	l.mu.Lock()
	if existing.Owner != l.rec.Owner || !existing.AcquiredAt.Equal(l.rec.AcquiredAt) {
		l.mu.Unlock()
		fmt.Fprintf(l.opts.Logger, "repolock: heartbeat lost (owner changed at %s)\n", l.path)
		return false
	}
	l.rec.HeartbeatAt = l.opts.Now().UTC()
	rec := l.rec
	l.mu.Unlock()

	body, marshalErr := marshalRecord(rec)
	if marshalErr != nil {
		fmt.Fprintf(l.opts.Logger, "repolock: heartbeat marshal: %v\n", marshalErr)
		return true // keep trying; a transient failure shouldn't drop the lock
	}
	// Rename-over is atomic within the same filesystem and keeps
	// concurrent readers from seeing a half-written file.
	tmp := l.path + ".tmp"
	if err := os.WriteFile(tmp, body, 0o644); err != nil {
		fmt.Fprintf(l.opts.Logger, "repolock: heartbeat write: %v\n", err)
		return true
	}
	if err := os.Rename(tmp, l.path); err != nil {
		_ = os.Remove(tmp)
		fmt.Fprintf(l.opts.Logger, "repolock: heartbeat rename: %v\n", err)
		return true
	}
	return true
}

func marshalRecord(rec Record) ([]byte, error) {
	b, err := json.MarshalIndent(rec, "", "  ")
	if err != nil {
		return nil, fmt.Errorf("repolock: marshal: %w", err)
	}
	return append(b, '\n'), nil
}

func readRecord(path string) (Record, error) {
	var rec Record
	b, err := os.ReadFile(path)
	if err != nil {
		return rec, err
	}
	if err := json.Unmarshal(b, &rec); err != nil {
		return rec, fmt.Errorf("repolock: parse %s: %w", path, err)
	}
	return rec, nil
}

// isStale returns true when rec was abandoned and another caller may
// safely take over. Two cheap signals: heartbeat age past threshold,
// and — if owner names a pid on this host, in a pid namespace we can
// answer for — the pid no longer existing.
// localHost is the caller's host handle (see hostHandle); passing it in
// avoids a re-lookup per iteration and keeps the comparison stable
// across the Acquire loop.
func isStale(rec Record, now time.Time, localHost string) bool {
	if rec.HeartbeatAt.IsZero() {
		// No heartbeat recorded at all — treat as stale only if the
		// acquisition time is also old, so a racing partial-write
		// doesn't get clobbered the instant it appears.
		return !rec.AcquiredAt.IsZero() && now.Sub(rec.AcquiredAt) > StaleThreshold
	}
	if now.Sub(rec.HeartbeatAt) > StaleThreshold {
		return true
	}
	host, pid, ok := ParseOwner(rec.Owner)
	if !ok {
		return false
	}
	if host != localHost {
		return false
	}
	if !SamePidNS(rec.PidNS) {
		// The pid was recorded in a namespace we cannot see into, so
		// ProcessAlive here answers about an unrelated pid, or none.
		// Returning false is exactly "heartbeat staleness alone decides":
		// the age check above has already run.
		return false
	}
	return !ProcessAlive(pid)
}

// ParseOwner splits an "<host>/<pid>" owner string. Returns ok=false
// for malformed or non-pid owners (tests may use sentinel names).
//
// Exported alongside OwnerString and ProcessAlive because
// internal/session's liveness record reuses this staleness shape
// verbatim — same owner string, same same-host-pid probe, same
// "ambiguity reads as alive" rule. A second implementation over there
// would be free to drift on exactly the question that decides whether a
// live process gets reaped.
func ParseOwner(owner string) (host string, pid int, ok bool) {
	i := strings.LastIndex(owner, "/")
	if i < 0 || i == len(owner)-1 {
		return "", 0, false
	}
	p, err := strconv.Atoi(owner[i+1:])
	if err != nil || p <= 0 {
		return "", 0, false
	}
	return owner[:i], p, true
}

// ProcessAlive tests whether pid exists on this host. Signal 0 is the
// portable "is this pid a thing?" probe; no signal is delivered. Only a
// gone-process error proves the pid is gone: EPERM (different uid)
// means the process exists but we can't signal it, and any other errno
// is ambiguous. Treating ambiguity as alive costs at worst a
// wait/timeout for a real dead pid; treating it as dead would steal a
// live lock — or, on internal/session's side, reap a live session.
//
// Two errors mean gone, and both legs are load-bearing. Raw ESRCH is
// what a bare kill(2) returns. os.ErrProcessDone is what os.Process
// itself reports once it knows the pid is unusable — since the pidfd
// work landed, os.FindProcess on a dead pid hands back an
// already-finished Process and Signal never reaches the kernel, so a
// probe that only looked for ESRCH read *every* dead pid as alive and
// this whole leg silently stopped firing.
func ProcessAlive(pid int) bool {
	if pid <= 0 {
		return false
	}
	p, err := os.FindProcess(pid)
	if err != nil {
		return false
	}
	err = p.Signal(syscall.Signal(0))
	if err == nil {
		return true
	}
	return !errors.Is(err, syscall.ESRCH) && !errors.Is(err, os.ErrProcessDone)
}

// PidNamespace names the pid namespace this process runs in, as Linux's
// "pid:[<inode>]" handle. Empty when there is nothing to read — no
// /proc, not Linux — which callers read as "can't tell", never as a
// namespace of its own.
//
// Exported next to ProcessAlive because it is that probe's missing
// half. ProcessAlive can only see pids in the caller's own namespace,
// and an agent harness's Bash sandbox gets a fresh one, so every
// process started outside it reads as gone. Comparing this handle with
// the writer's is how a reader learns whether the probe's answer is
// evidence at all.
func PidNamespace() string {
	ns, err := os.Readlink("/proc/self/ns/pid")
	if err != nil {
		return ""
	}
	return ns
}

// SamePidNS reports whether a pid probe run here can answer for a pid
// recorded by a writer in the named namespace. True means the probe's
// answer is evidence; false means it is about a different namespace's
// pid numbers and proves nothing in either direction.
//
// An empty recorded handle is deliberately true. It means the writer
// could not read its own namespace, or predates the field — and the
// pre-namespace rule was "the probe is authoritative", which is what
// keeps a record written by an older binary behaving as it did. On
// non-Linux both sides are empty, so nothing changes there at all.
//
// Shared by isStale, internal/session's claimDead, and the dash's
// probeLiveness: three readers of the same wrong evidence, one rule.
func SamePidNS(recorded string) bool {
	return recorded == "" || recorded == PidNamespace()
}

// OwnerString is what we write as Owner in a fresh record: <host>/<pid>.
// host is the caller's hostHandle output, supplied by Acquire so the
// owner string and the isStale comparison stay in agreement.
func OwnerString(host string) string {
	return fmt.Sprintf("%s/%d", host, os.Getpid())
}

// hostHandle returns a stable identifier for the host running this
// process. Prefers the injected hostname lookup (os.Hostname outside
// tests); on failure falls back to a per-checkout random ID cached at
// <moeDir>/instance-id so two boxes with broken hostname lookups don't
// both serialise to "unknown" and confuse the same-host pid-alive
// shortcut in isStale. Final "unknown" is only returned when the cache
// write also fails (e.g. read-only .moe/), preserving the prior
// semantics for that genuinely-unidentifiable case.
func hostHandle(moeDir string, hostname func() (string, error)) string {
	h, err := hostname()
	if err == nil && h != "" {
		return h
	}
	if id, err := instanceID(moeDir); err == nil && id != "" {
		return id
	}
	return "unknown"
}

// instanceID returns a per-checkout random identifier persisted at
// <moeDir>/instance-id. First call generates 16 bytes from crypto/rand
// and atomically links the file into place; subsequent calls re-read
// it. Concurrent first callers race via os.Link — losers re-read the
// winner's file. Mirrors the tmp+link pattern in tryCreate so a
// half-written file is never visible to a peer.
func instanceID(moeDir string) (string, error) {
	p := filepath.Join(moeDir, "instance-id")
	if id, err := readInstanceID(p); err == nil {
		return id, nil
	} else if !errors.Is(err, os.ErrNotExist) {
		return "", err
	}
	var buf [16]byte
	if _, err := rand.Read(buf[:]); err != nil {
		return "", fmt.Errorf("repolock: instance-id rand: %w", err)
	}
	id := hex.EncodeToString(buf[:])
	tmp, err := os.CreateTemp(moeDir, "instance-id.tmp.*")
	if err != nil {
		return "", err
	}
	tmpPath := tmp.Name()
	defer os.Remove(tmpPath)
	if _, err := tmp.Write([]byte(id + "\n")); err != nil {
		tmp.Close()
		return "", err
	}
	if err := tmp.Close(); err != nil {
		return "", err
	}
	if err := os.Link(tmpPath, p); err != nil {
		if errors.Is(err, os.ErrExist) {
			// Lost the race; another caller created it first.
			return readInstanceID(p)
		}
		return "", err
	}
	return id, nil
}

func readInstanceID(path string) (string, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	id := strings.TrimSpace(string(b))
	if id == "" {
		return "", fmt.Errorf("repolock: empty instance-id at %s", path)
	}
	return id, nil
}

// ensureGitignore drops `*` into <dir>/.gitignore so `.moe/`'s contents
// never appear in git status. Lazy-write: existing file is left alone.
//
// The write is atomic (tmp+rename, like tryCreate and instanceID): a
// plain os.WriteFile opens with O_TRUNC, leaving a window where the
// ignore file exists but is empty. Concurrent first-touch of a fresh
// `.moe/` — several moe processes, or the concurrency test's goroutines —
// would race that window and momentarily un-ignore `.moe/`, which a lock
// holder's `git status` can catch as a spurious dirty tree. Two racers
// write identical content, so last-writer-wins rename is idempotent.
func ensureGitignore(dir string) error {
	p := filepath.Join(dir, ".gitignore")
	if _, err := os.Stat(p); err == nil {
		return nil
	} else if !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("repolock: stat %s: %w", p, err)
	}
	if err := atomicfile.Write(p, []byte("*\n"), 0o600); err != nil {
		return fmt.Errorf("repolock: write %s: %w", p, err)
	}
	return nil
}
