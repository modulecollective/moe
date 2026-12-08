package repolock

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// writeRecord plants a lock record on disk, marshalled the same way the
// package writes it.
func writeRecord(t *testing.T, path string, rec Record) {
	t.Helper()
	body, err := marshalRecord(rec)
	if err != nil {
		t.Fatalf("marshalRecord: %v", err)
	}
	if err := os.WriteFile(path, body, 0o644); err != nil {
		t.Fatalf("write record: %v", err)
	}
}

// TestTakeoverRejudgesUnderGuard is the regression test for the seeded
// bug. It uses the guard as a deterministic sync point: the test holds the
// guard (standing in for a takeover winner mid-write), so an acquirer that
// judged the record stale is frozen at the guard. The test then swaps a
// live record into place before releasing the guard — exactly the winner's
// remove+recreate — and asserts the frozen acquirer re-judges and declines
// to clobber the live record instead of taking over.
func TestTakeoverRejudgesUnderGuard(t *testing.T) {
	root := t.TempDir()
	moeDir := filepath.Join(root, ".moe")
	if err := os.MkdirAll(moeDir, 0o755); err != nil {
		t.Fatal(err)
	}
	lockPath := filepath.Join(moeDir, "lock")
	writeRecord(t, lockPath, Record{
		Owner:       "dead-host/99999999",
		Purpose:     "abandoned",
		AcquiredAt:  time.Now().UTC().Add(-time.Hour),
		HeartbeatAt: time.Now().UTC().Add(-time.Hour),
	})

	// Freeze any takeover: hold the guard the acquirer needs.
	release, ok, err := acquireGuard(moeDir)
	if err != nil || !ok {
		t.Fatalf("acquireGuard: ok=%v err=%v", ok, err)
	}

	opts := silentOpts("racer")
	opts.Hostname = staticHost("racer-host")
	opts.Budget = 2 * time.Second
	opts.BackoffCap = 5 * time.Millisecond
	type result struct {
		l   *Lock
		err error
	}
	done := make(chan result, 1)
	go func() {
		l, err := Acquire(root, opts)
		done <- result{l, err}
	}()

	// Let the acquirer spin on the busy guard, then stand in for a
	// takeover winner: write a fresh live record and release the guard.
	time.Sleep(60 * time.Millisecond)
	live := Record{
		Owner:       "winner-host/1",
		Purpose:     "winner",
		AcquiredAt:  time.Now().UTC(),
		HeartbeatAt: time.Now().UTC(),
	}
	writeRecord(t, lockPath, live)
	release()

	got := <-done
	if got.err == nil {
		got.l.Release()
		t.Fatal("acquirer took the lock; it should have re-judged the live record and waited")
	}
	var to *TimeoutError
	if !errors.As(got.err, &to) {
		t.Fatalf("err = %v, want *TimeoutError", got.err)
	}
	rec, err := readRecord(lockPath)
	if err != nil {
		t.Fatalf("readRecord: %v", err)
	}
	if rec.Owner != live.Owner {
		t.Errorf("disk owner = %q, want %q (acquirer clobbered the live record)", rec.Owner, live.Owner)
	}
}

// TestConcurrentTakeoverExclusivity races N acquirers over a pre-seeded
// stale record. Every one must eventually acquire, and no two may hold at
// once — the property the guarded takeover exists to preserve.
func TestConcurrentTakeoverExclusivity(t *testing.T) {
	root := t.TempDir()
	moeDir := filepath.Join(root, ".moe")
	if err := os.MkdirAll(moeDir, 0o755); err != nil {
		t.Fatal(err)
	}
	writeRecord(t, filepath.Join(moeDir, "lock"), Record{
		Owner:       "dead-host/99999999",
		Purpose:     "abandoned",
		AcquiredAt:  time.Now().UTC().Add(-time.Hour),
		HeartbeatAt: time.Now().UTC().Add(-time.Hour),
	})

	const goroutines = 16
	const holdFor = 3 * time.Millisecond
	opts := silentOpts("takeover")
	opts.Budget = 30 * time.Second
	opts.BackoffCap = 5 * time.Millisecond

	var active, maxActive, successes int32
	var wg sync.WaitGroup
	wg.Add(goroutines)
	for i := range goroutines {
		opts := opts
		opts.Hostname = staticHost(fmt.Sprintf("host-%d", i))
		go func() {
			defer wg.Done()
			l, err := Acquire(root, opts)
			if err != nil {
				t.Errorf("Acquire: %v", err)
				return
			}
			a := atomic.AddInt32(&active, 1)
			for {
				m := atomic.LoadInt32(&maxActive)
				if a <= m || atomic.CompareAndSwapInt32(&maxActive, m, a) {
					break
				}
			}
			time.Sleep(holdFor)
			atomic.AddInt32(&active, -1)
			atomic.AddInt32(&successes, 1)
			if err := l.Release(); err != nil {
				t.Errorf("Release: %v", err)
			}
		}()
	}
	wg.Wait()
	if successes != goroutines {
		t.Errorf("successes = %d, want %d", successes, goroutines)
	}
	if maxActive > 1 {
		t.Errorf("maxActive = %d, want 1 (takeover did not exclude)", maxActive)
	}
}

// TestReleaseAfterTakeoverLeavesFile: a holder whose hold went stale and
// was taken over must not delete the new holder's lock on Release. It
// leaves the file intact and logs the overlap.
func TestReleaseAfterTakeoverLeavesFile(t *testing.T) {
	root := t.TempDir()

	// Acquire lock1 with a clock frozen an hour in the past so its record
	// is born stale (no heartbeat to refresh it).
	past := time.Now().UTC().Add(-time.Hour)
	var logBuf bytes.Buffer
	opts1 := silentOpts("stale-holder")
	opts1.Hostname = staticHost("host-a")
	opts1.Now = func() time.Time { return past }
	opts1.Logger = &logBuf
	lock1, err := Acquire(root, opts1)
	if err != nil {
		t.Fatalf("Acquire lock1: %v", err)
	}

	// A second acquirer sees lock1 as stale and takes over.
	opts2 := silentOpts("takeover-holder")
	opts2.Hostname = staticHost("host-b")
	lock2, err := Acquire(root, opts2)
	if err != nil {
		t.Fatalf("Acquire lock2 (takeover): %v", err)
	}
	defer lock2.Release()

	lockPath := filepath.Join(root, ".moe", "lock")
	before, err := readRecord(lockPath)
	if err != nil {
		t.Fatalf("readRecord after takeover: %v", err)
	}
	if before.Purpose != "takeover-holder" {
		t.Fatalf("record after takeover = %q, want takeover-holder", before.Purpose)
	}

	// lock1 releases — it must not delete lock2's record.
	if err := lock1.Release(); err != nil {
		t.Fatalf("lock1.Release: %v", err)
	}
	after, err := readRecord(lockPath)
	if err != nil {
		t.Fatalf("readRecord after lock1 release: %v", err)
	}
	if after.Owner != before.Owner || after.Purpose != "takeover-holder" {
		t.Errorf("lock2's record was clobbered: owner=%q purpose=%q", after.Owner, after.Purpose)
	}
	if !strings.Contains(logBuf.String(), "released after takeover") {
		t.Errorf("expected 'released after takeover' log, got: %q", logBuf.String())
	}
}

// TestReleaseRetriesPastBusyGuard pins the release-side retry budget: a
// Release whose guard stays held longer than the old ~155ms give-up window
// must ride out the busy guard and still remove the lock, not abandon the
// file to the stale-threshold self-heal.
func TestReleaseRetriesPastBusyGuard(t *testing.T) {
	root := t.TempDir()
	l, err := Acquire(root, silentOpts("holder"))
	if err != nil {
		t.Fatalf("Acquire: %v", err)
	}
	moeDir := filepath.Join(root, ".moe")
	lockPath := filepath.Join(moeDir, "lock")

	// Hold the guard directly, comfortably past the old 155ms budget but
	// well inside the new ~2s one.
	release, ok, err := acquireGuard(moeDir)
	if err != nil || !ok {
		t.Fatalf("acquireGuard: ok=%v err=%v", ok, err)
	}

	relErr := make(chan error, 1)
	go func() { relErr <- l.Release() }()

	time.Sleep(500 * time.Millisecond)
	release()

	select {
	case err := <-relErr:
		if err != nil {
			t.Fatalf("Release: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Release did not return after the guard was freed")
	}
	if _, err := os.Stat(lockPath); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("lock file still present after Release: err=%v", err)
	}
}

// TestBeatSkipsOnBusyGuard: when the guard is held, a heartbeat tick skips
// (returns true, keeping the lock) rather than blocking or rewriting.
func TestBeatSkipsOnBusyGuard(t *testing.T) {
	root := t.TempDir()
	opts := silentOpts("holder")
	l, err := Acquire(root, opts)
	if err != nil {
		t.Fatalf("Acquire: %v", err)
	}
	defer l.Release()

	lockPath := filepath.Join(root, ".moe", "lock")
	before, err := readRecord(lockPath)
	if err != nil {
		t.Fatalf("readRecord: %v", err)
	}

	release, ok, err := acquireGuard(filepath.Join(root, ".moe"))
	if err != nil || !ok {
		t.Fatalf("acquireGuard: ok=%v err=%v", ok, err)
	}
	if beatOK := l.beat(); !beatOK {
		t.Error("beat returned false on busy guard; should skip and keep the lock")
	}
	release()

	after, err := readRecord(lockPath)
	if err != nil {
		t.Fatalf("readRecord after beat: %v", err)
	}
	if !after.HeartbeatAt.Equal(before.HeartbeatAt) {
		t.Errorf("heartbeat rewritten despite busy guard: before=%s after=%s", before.HeartbeatAt, after.HeartbeatAt)
	}
}

// silentOpts returns an Options suitable for tests: no retries beyond
// the fake clock, discarded logs, deterministic now.
func silentOpts(purpose string) Options {
	return Options{
		Purpose: purpose,
		Budget:  5 * time.Second,
		Logger:  io.Discard,
	}
}

// staticHost returns a Hostname injection yielding a fixed name.
// Contention tests give each acquirer a distinct name to model the
// only contention shape the lock still waits on — separate
// invocations — since a same-process holder now fails fast with
// NestedError.
func staticHost(name string) func() (string, error) {
	return func() (string, error) { return name, nil }
}

func TestAcquireReleaseRoundtrip(t *testing.T) {
	root := t.TempDir()
	l, err := Acquire(root, silentOpts("test"))
	if err != nil {
		t.Fatalf("Acquire: %v", err)
	}
	// The lock file should exist with a parseable record.
	b, err := os.ReadFile(filepath.Join(root, ".moe", "lock"))
	if err != nil {
		t.Fatalf("read lock: %v", err)
	}
	var rec Record
	if err := json.Unmarshal(b, &rec); err != nil {
		t.Fatalf("unmarshal: %v\n%s", err, b)
	}
	if rec.Purpose != "test" {
		t.Errorf("Purpose = %q, want %q", rec.Purpose, "test")
	}
	if rec.Owner == "" {
		t.Error("Owner empty")
	}
	if err := l.Release(); err != nil {
		t.Fatalf("Release: %v", err)
	}
	if _, err := os.Stat(filepath.Join(root, ".moe", "lock")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("lock file still present after Release: err=%v", err)
	}
	// Release again: idempotent.
	if err := l.Release(); err != nil {
		t.Fatalf("second Release: %v", err)
	}
}

func TestAcquireWritesGitignore(t *testing.T) {
	root := t.TempDir()
	l, err := Acquire(root, silentOpts("test"))
	if err != nil {
		t.Fatalf("Acquire: %v", err)
	}
	defer l.Release()
	b, err := os.ReadFile(filepath.Join(root, ".moe", ".gitignore"))
	if err != nil {
		t.Fatalf("read .gitignore: %v", err)
	}
	if string(b) != "*\n" {
		t.Errorf(".gitignore body = %q, want %q", b, "*\n")
	}
}

func TestContendedAcquireTimesOut(t *testing.T) {
	root := t.TempDir()
	holderOpts := silentOpts("holder")
	holderOpts.Hostname = staticHost("host-a")
	held, err := Acquire(root, holderOpts)
	if err != nil {
		t.Fatalf("first Acquire: %v", err)
	}
	defer held.Release()

	opts := silentOpts("waiter")
	opts.Hostname = staticHost("host-b")
	opts.Budget = 80 * time.Millisecond
	start := time.Now()
	_, err = Acquire(root, opts)
	elapsed := time.Since(start)
	if err == nil {
		t.Fatal("expected TimeoutError, got nil")
	}
	var toErr *TimeoutError
	if !errors.As(err, &toErr) {
		t.Fatalf("error is not *TimeoutError: %v", err)
	}
	if toErr.Holder.Purpose != "holder" {
		t.Errorf("Holder.Purpose = %q, want %q", toErr.Holder.Purpose, "holder")
	}
	// Should have waited roughly the budget, not given up instantly.
	if elapsed < 40*time.Millisecond {
		t.Errorf("timed out too fast (%s); did we actually wait?", elapsed)
	}
}

func TestStaleTakeover(t *testing.T) {
	root := t.TempDir()
	moeDir := filepath.Join(root, ".moe")
	if err := os.MkdirAll(moeDir, 0o755); err != nil {
		t.Fatal(err)
	}
	// Plant a stale lock: heartbeat well past threshold, owner is a
	// fake non-pid string so processAlive can't be the stale signal.
	stale := Record{
		Owner:       "other-host/99999999",
		Purpose:     "abandoned",
		AcquiredAt:  time.Now().UTC().Add(-time.Hour),
		HeartbeatAt: time.Now().UTC().Add(-time.Hour),
	}
	body, _ := json.MarshalIndent(stale, "", "  ")
	if err := os.WriteFile(filepath.Join(moeDir, "lock"), append(body, '\n'), 0o644); err != nil {
		t.Fatal(err)
	}
	l, err := Acquire(root, silentOpts("takeover"))
	if err != nil {
		t.Fatalf("Acquire over stale: %v", err)
	}
	defer l.Release()
	if l.record().Purpose != "takeover" {
		t.Errorf("Purpose = %q, want %q", l.record().Purpose, "takeover")
	}
}

func TestDeadPIDStaleness(t *testing.T) {
	root := t.TempDir()
	moeDir := filepath.Join(root, ".moe")
	if err := os.MkdirAll(moeDir, 0o755); err != nil {
		t.Fatal(err)
	}
	// Fresh heartbeat but owner is us-as-pid-1 (actually dead pid on this host).
	// Pid 999999 is almost certainly not alive; host matches ours so the
	// same-host + dead-pid check fires even though heartbeat is fresh.
	localHost := hostHandle(moeDir, os.Hostname)
	rec := Record{
		Owner:       fmt.Sprintf("%s/%d", localHost, 999_999),
		Purpose:     "crashed",
		AcquiredAt:  time.Now().UTC(),
		HeartbeatAt: time.Now().UTC(), // fresh heartbeat
	}
	body, _ := json.MarshalIndent(rec, "", "  ")
	if err := os.WriteFile(filepath.Join(moeDir, "lock"), append(body, '\n'), 0o644); err != nil {
		t.Fatal(err)
	}
	if !isStale(rec, time.Now().UTC(), localHost) {
		t.Skip("pid 999999 happens to exist on this host; skipping")
	}
	l, err := Acquire(root, silentOpts("takeover"))
	if err != nil {
		t.Fatalf("Acquire over dead-pid lock: %v", err)
	}
	defer l.Release()
}

// TestProcessAliveEPERMTreatedAsAlive guards the EPERM-as-alive
// branch. Pid 1 (launchd on macOS, init/systemd on linux) always
// exists; signalling it from a non-root uid yields EPERM, which
// processAlive must read as "alive." Skipped when the test runs as
// root because Signal(0) on pid 1 returns nil there and exercises
// the existing happy path instead.
func TestProcessAliveEPERMTreatedAsAlive(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("running as root — Signal(0) on pid 1 returns nil, not EPERM")
	}
	if !ProcessAlive(1) {
		t.Errorf("ProcessAlive(1) = false; want true (pid 1 exists, Signal(0) returns EPERM for non-root)")
	}
}

func TestOtherHostWithFreshHeartbeatIsNotStale(t *testing.T) {
	// Even if the PID is unknown-dead, a different host means we can't
	// test liveness — treat as live until heartbeat goes stale.
	rec := Record{
		Owner:       "some-other-host/1",
		Purpose:     "alive-elsewhere",
		AcquiredAt:  time.Now().UTC(),
		HeartbeatAt: time.Now().UTC(),
	}
	if isStale(rec, time.Now().UTC(), "this-host") {
		t.Error("remote-host record with fresh heartbeat incorrectly flagged stale")
	}
}

func TestConcurrentAcquireExclusivity(t *testing.T) {
	root := t.TempDir()
	const goroutines = 16
	const holdFor = 3 * time.Millisecond

	opts := silentOpts("concurrent")
	opts.Budget = 30 * time.Second
	opts.BackoffCap = 5 * time.Millisecond // short holds — tight poll

	var active atomic.Int32
	var maxActive int32
	var successes int32
	var wg sync.WaitGroup
	wg.Add(goroutines)
	for i := range goroutines {
		opts := opts
		opts.Hostname = staticHost(fmt.Sprintf("host-%d", i))
		go func() {
			defer wg.Done()
			l, err := Acquire(root, opts)
			if err != nil {
				t.Errorf("Acquire: %v", err)
				return
			}
			a := active.Add(1)
			for {
				m := atomic.LoadInt32(&maxActive)
				if a <= m || atomic.CompareAndSwapInt32(&maxActive, m, a) {
					break
				}
			}
			time.Sleep(holdFor)
			active.Add(-1)
			atomic.AddInt32(&successes, 1)
			if err := l.Release(); err != nil {
				t.Errorf("Release: %v", err)
			}
		}()
	}
	wg.Wait()
	if successes != goroutines {
		t.Errorf("successes = %d, want %d", successes, goroutines)
	}
	if maxActive > 1 {
		t.Errorf("maxActive = %d, want 1 (lock did not exclude)", maxActive)
	}
}

func TestHeartbeatRewritesHeartbeatAt(t *testing.T) {
	root := t.TempDir()
	opts := silentOpts("long")
	l, err := Acquire(root, opts)
	if err != nil {
		t.Fatalf("Acquire: %v", err)
	}
	defer l.Release()

	initial := l.record().HeartbeatAt
	// Force an immediate heartbeat rather than waiting a full tick.
	if ok := l.beat(); !ok {
		t.Fatal("beat returned false")
	}
	updated := l.record().HeartbeatAt
	if !updated.After(initial) {
		t.Errorf("heartbeat did not advance: initial=%s updated=%s", initial, updated)
	}
	// The on-disk record should reflect the update.
	rec, err := readRecord(filepath.Join(root, ".moe", "lock"))
	if err != nil {
		t.Fatalf("readRecord: %v", err)
	}
	if !rec.HeartbeatAt.Equal(updated) {
		t.Errorf("disk heartbeat %s != in-memory %s", rec.HeartbeatAt, updated)
	}
}

func TestBeatDetectsTakeover(t *testing.T) {
	root := t.TempDir()
	opts := silentOpts("holder")
	l, err := Acquire(root, opts)
	if err != nil {
		t.Fatalf("Acquire: %v", err)
	}
	defer l.Release()
	// Simulate a third party overwriting the lock file with a different
	// owner — e.g. a stale-takeover race. beat() should refuse to
	// clobber their record and return false.
	other := Record{
		Owner:       "other/1",
		Purpose:     "stolen",
		AcquiredAt:  time.Now().UTC(),
		HeartbeatAt: time.Now().UTC(),
	}
	body, _ := marshalRecord(other)
	if err := os.WriteFile(filepath.Join(root, ".moe", "lock"), body, 0o644); err != nil {
		t.Fatal(err)
	}
	if ok := l.beat(); ok {
		t.Error("beat returned true on a taken-over lock; should stop")
	}
	// Disk record must not have been clobbered.
	rec, err := readRecord(filepath.Join(root, ".moe", "lock"))
	if err != nil {
		t.Fatalf("readRecord: %v", err)
	}
	if rec.Owner != "other/1" {
		t.Errorf("disk owner = %q, want %q", rec.Owner, "other/1")
	}
}

func TestAcquireRespectsBudgetZeroUsesDefault(t *testing.T) {
	root := t.TempDir()
	l, err := Acquire(root, Options{Purpose: "default-budget", Logger: io.Discard})
	if err != nil {
		t.Fatalf("Acquire: %v", err)
	}
	defer l.Release()
}

func TestCorruptRecordTakeover(t *testing.T) {
	root := t.TempDir()
	moeDir := filepath.Join(root, ".moe")
	if err := os.MkdirAll(moeDir, 0o755); err != nil {
		t.Fatal(err)
	}
	lockPath := filepath.Join(moeDir, "lock")
	if err := os.WriteFile(lockPath, []byte("{"), 0o644); err != nil {
		t.Fatal(err)
	}

	l, err := Acquire(root, silentOpts("takeover-corrupt"))
	if err != nil {
		t.Fatalf("Acquire over corrupt: %v", err)
	}
	defer l.Release()
	if l.record().Purpose != "takeover-corrupt" {
		t.Errorf("Purpose = %q, want %q", l.record().Purpose, "takeover-corrupt")
	}
}

// TestTryCreateNoEmptyFileVisible churns Acquire/Release in parallel
// while a reader scrutinises the lock path. Every read must yield
// either ErrNotExist or a fully-parseable Record — never an empty or
// truncated body. Regression guard for the atomic-create invariant.
func TestTryCreateNoEmptyFileVisible(t *testing.T) {
	root := t.TempDir()
	moeDir := filepath.Join(root, ".moe")
	if err := os.MkdirAll(moeDir, 0o755); err != nil {
		t.Fatal(err)
	}
	lockPath := filepath.Join(moeDir, "lock")

	opts := silentOpts("race")
	opts.Budget = 30 * time.Second
	opts.BackoffCap = 5 * time.Millisecond

	stop := make(chan struct{})
	var wg sync.WaitGroup

	for i := range 4 {
		opts := opts
		opts.Hostname = staticHost(fmt.Sprintf("host-%d", i))
		wg.Go(func() {
			for {
				select {
				case <-stop:
					return
				default:
				}
				l, err := Acquire(root, opts)
				if err != nil {
					t.Errorf("Acquire: %v", err)
					return
				}
				if err := l.Release(); err != nil {
					t.Errorf("Release: %v", err)
					return
				}
			}
		})
	}

	var reads int64
	wg.Go(func() {
		for {
			select {
			case <-stop:
				return
			default:
			}
			b, err := os.ReadFile(lockPath)
			if errors.Is(err, os.ErrNotExist) {
				continue
			}
			if err != nil {
				t.Errorf("ReadFile: %v", err)
				return
			}
			atomic.AddInt64(&reads, 1)
			var rec Record
			if uerr := json.Unmarshal(b, &rec); uerr != nil {
				t.Errorf("unparseable lock file (%d bytes): %v\nbody=%q", len(b), uerr, b)
				return
			}
		}
	})

	time.Sleep(150 * time.Millisecond)
	close(stop)
	wg.Wait()
	if reads == 0 {
		t.Skip("reader never observed the lock file in the test window")
	}
}

// TestInstanceIDCreatesFileWhenMissing exercises the first-call path:
// no instance-id on disk, instanceID generates and persists a fresh
// random hex value.
func TestInstanceIDCreatesFileWhenMissing(t *testing.T) {
	moeDir := t.TempDir()
	id, err := instanceID(moeDir)
	if err != nil {
		t.Fatalf("instanceID: %v", err)
	}
	if id == "" {
		t.Fatal("instanceID returned empty string")
	}
	if len(id) != 32 {
		t.Errorf("id length = %d, want 32 hex chars", len(id))
	}
	b, err := os.ReadFile(filepath.Join(moeDir, "instance-id"))
	if err != nil {
		t.Fatalf("read instance-id: %v", err)
	}
	if got := strings.TrimSpace(string(b)); got != id {
		t.Errorf("on-disk id = %q, want %q", got, id)
	}
}

// TestInstanceIDReusesExistingFile exercises the read-existing path:
// a pre-written id is returned verbatim and the file is not rewritten.
func TestInstanceIDReusesExistingFile(t *testing.T) {
	moeDir := t.TempDir()
	want := "deadbeefdeadbeefdeadbeefdeadbeef"
	if err := os.WriteFile(filepath.Join(moeDir, "instance-id"), []byte(want+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	got, err := instanceID(moeDir)
	if err != nil {
		t.Fatalf("instanceID: %v", err)
	}
	if got != want {
		t.Errorf("id = %q, want %q", got, want)
	}
}

// TestInstanceIDConcurrentCreate races N goroutines on a fresh dir.
// All must observe the same id and exactly one instance-id file must
// remain on disk (no leaked tmp files).
func TestInstanceIDConcurrentCreate(t *testing.T) {
	moeDir := t.TempDir()
	const n = 16
	ids := make([]string, n)
	errs := make([]error, n)
	var wg sync.WaitGroup
	wg.Add(n)
	for i := range n {
		go func(i int) {
			defer wg.Done()
			ids[i], errs[i] = instanceID(moeDir)
		}(i)
	}
	wg.Wait()
	for i, err := range errs {
		if err != nil {
			t.Fatalf("goroutine %d: %v", i, err)
		}
	}
	for i := 1; i < n; i++ {
		if ids[i] != ids[0] {
			t.Fatalf("ids diverged: %q vs %q", ids[0], ids[i])
		}
	}
	entries, err := os.ReadDir(moeDir)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if e.Name() != "instance-id" {
			t.Errorf("leftover entry %q (want only instance-id)", e.Name())
		}
	}
}

// TestAcquireWithFailingHostnameUsesInstanceID forces the hostname
// failure path and asserts the recorded Owner is keyed off the cached
// instance-id rather than the literal "unknown" string.
func TestAcquireWithFailingHostnameUsesInstanceID(t *testing.T) {
	root := t.TempDir()
	opts := silentOpts("hostless")
	opts.Hostname = func() (string, error) { return "", errors.New("hostname unavailable") }
	l, err := Acquire(root, opts)
	if err != nil {
		t.Fatalf("Acquire: %v", err)
	}
	defer l.Release()

	id, err := readInstanceID(filepath.Join(root, ".moe", "instance-id"))
	if err != nil {
		t.Fatalf("readInstanceID: %v", err)
	}
	wantPrefix := id + "/"
	if !strings.HasPrefix(l.record().Owner, wantPrefix) {
		t.Errorf("Owner = %q, want prefix %q", l.record().Owner, wantPrefix)
	}
	if strings.HasPrefix(l.record().Owner, "unknown/") {
		t.Error("Owner still uses literal 'unknown' fallback")
	}
}

// TestTryCreateCleansUpTmpOnLoss verifies that a losing acquirer
// removes its tmp file. After a contended Acquire that times out, the
// only entries in <root>/.moe should be `lock` (held by the winner)
// and `.gitignore`.
func TestTryCreateCleansUpTmpOnLoss(t *testing.T) {
	root := t.TempDir()
	holderOpts := silentOpts("holder")
	holderOpts.Hostname = staticHost("host-a")
	held, err := Acquire(root, holderOpts)
	if err != nil {
		t.Fatalf("first Acquire: %v", err)
	}
	defer held.Release()

	opts := silentOpts("waiter")
	opts.Hostname = staticHost("host-b")
	opts.Budget = 80 * time.Millisecond
	opts.BackoffCap = 5 * time.Millisecond
	if _, err := Acquire(root, opts); err == nil {
		t.Fatal("expected TimeoutError, got nil")
	}

	entries, err := os.ReadDir(filepath.Join(root, ".moe"))
	if err != nil {
		t.Fatalf("readdir: %v", err)
	}
	for _, e := range entries {
		name := e.Name()
		if name != "lock" && name != ".gitignore" {
			t.Errorf(".moe contains unexpected entry %q (want only lock + .gitignore)", name)
		}
	}
}

// TestWithRunsFnAndReleases covers the happy path of With: fn runs while
// the lock is held, and the lock file is gone once With returns.
func TestWithRunsFnAndReleases(t *testing.T) {
	root := t.TempDir()
	lockPath := filepath.Join(root, ".moe", "lock")
	ran := false
	err := With(root, silentOpts("with"), func() error {
		ran = true
		if _, err := os.Stat(lockPath); err != nil {
			t.Errorf("lock file absent while fn runs: %v", err)
		}
		return nil
	})
	if err != nil {
		t.Fatalf("With: %v", err)
	}
	if !ran {
		t.Error("fn did not run")
	}
	if _, err := os.Stat(lockPath); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("lock file still present after With: err=%v", err)
	}
}

// TestWithPropagatesFnError verifies fn's error is returned verbatim and
// the lock is still released on the error path.
func TestWithPropagatesFnError(t *testing.T) {
	root := t.TempDir()
	want := errors.New("boom")
	got := With(root, silentOpts("with"), func() error { return want })
	if !errors.Is(got, want) {
		t.Errorf("With error = %v, want %v", got, want)
	}
	if _, err := os.Stat(filepath.Join(root, ".moe", "lock")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("lock file still present after With error: err=%v", err)
	}
}

// TestWithShortCircuitsOnAcquireError verifies that when Acquire fails
// (here: a live holder plus an exhausted budget), With returns the
// acquire error and never calls fn.
func TestWithShortCircuitsOnAcquireError(t *testing.T) {
	root := t.TempDir()
	holderOpts := silentOpts("holder")
	holderOpts.Hostname = staticHost("host-a")
	held, err := Acquire(root, holderOpts)
	if err != nil {
		t.Fatalf("first Acquire: %v", err)
	}
	defer held.Release()

	opts := silentOpts("with")
	opts.Hostname = staticHost("host-b")
	opts.Budget = 40 * time.Millisecond
	opts.BackoffCap = 5 * time.Millisecond
	ran := false
	err = With(root, opts, func() error {
		ran = true
		return nil
	})
	if ran {
		t.Error("fn ran despite acquire failure")
	}
	var te *TimeoutError
	if !errors.As(err, &te) {
		t.Fatalf("With error = %v, want *TimeoutError", err)
	}
}

// TestNestedAcquireFailsFast: a second Acquire by the process that
// already holds the lock returns NestedError on the first iteration —
// no sleeping, no takeover, no timeout.
func TestNestedAcquireFailsFast(t *testing.T) {
	root := t.TempDir()
	outer, err := Acquire(root, silentOpts("outer"))
	if err != nil {
		t.Fatalf("outer Acquire: %v", err)
	}
	defer outer.Release()

	opts := silentOpts("nested")
	opts.Sleep = func(d time.Duration) {
		t.Fatalf("nested Acquire slept %s; want immediate NestedError", d)
	}
	_, err = Acquire(root, opts)
	var ne *NestedError
	if !errors.As(err, &ne) {
		t.Fatalf("error = %v, want *NestedError", err)
	}
	if ne.Holder.Purpose != "outer" {
		t.Errorf("Holder.Purpose = %q, want %q", ne.Holder.Purpose, "outer")
	}
	if ne.Purpose != "nested" {
		t.Errorf("Purpose = %q, want %q", ne.Purpose, "nested")
	}
	// The outer hold must be untouched on disk.
	rec, err := readRecord(filepath.Join(root, ".moe", "lock"))
	if err != nil {
		t.Fatalf("readRecord: %v", err)
	}
	if rec.Purpose != "outer" {
		t.Errorf("disk record Purpose = %q, want %q (nested attempt clobbered the hold?)", rec.Purpose, "outer")
	}
}

// TestNestedWithFailsFast covers the historic chore-open shape: With
// inside With. The inner fn must never run; the outer hold's heartbeat
// keeps its record fresh, so waiting would burn the nested caller's
// whole budget.
func TestNestedWithFailsFast(t *testing.T) {
	root := t.TempDir()
	innerRan := false
	err := With(root, silentOpts("outer"), func() error {
		inner := silentOpts("nested")
		inner.Sleep = func(d time.Duration) {
			t.Fatalf("nested With slept %s; want immediate NestedError", d)
		}
		return With(root, inner, func() error {
			innerRan = true
			return nil
		})
	})
	var ne *NestedError
	if !errors.As(err, &ne) {
		t.Fatalf("error = %v, want *NestedError", err)
	}
	if innerRan {
		t.Error("inner fn ran despite nested acquisition")
	}
}

// TestStaleSelfOwnedRecordTakenOver: a record naming our own host/pid
// but with a stale heartbeat is a crashed predecessor whose pid we
// happened to inherit, not a nested hold — stale takeover must still
// win over the nesting guard.
func TestStaleSelfOwnedRecordTakenOver(t *testing.T) {
	root := t.TempDir()
	moeDir := filepath.Join(root, ".moe")
	if err := os.MkdirAll(moeDir, 0o755); err != nil {
		t.Fatal(err)
	}
	rec := Record{
		Owner:       OwnerString(hostHandle(moeDir, os.Hostname)),
		Purpose:     "predecessor",
		AcquiredAt:  time.Now().UTC().Add(-time.Hour),
		HeartbeatAt: time.Now().UTC().Add(-time.Hour),
	}
	body, _ := json.MarshalIndent(rec, "", "  ")
	if err := os.WriteFile(filepath.Join(moeDir, "lock"), append(body, '\n'), 0o644); err != nil {
		t.Fatal(err)
	}
	l, err := Acquire(root, silentOpts("takeover"))
	if err != nil {
		t.Fatalf("Acquire over stale self-owned record: %v", err)
	}
	defer l.Release()
	if l.record().Purpose != "takeover" {
		t.Errorf("Purpose = %q, want %q", l.record().Purpose, "takeover")
	}
}

// TestProcessAliveExitedPidIsDead is the other half of the EPERM guard,
// and the one that had quietly stopped holding: os.FindProcess on a pid
// that is gone hands back an already-finished Process, so Signal returns
// os.ErrProcessDone rather than ESRCH. A probe that only recognised
// ESRCH read every dead pid as alive, which turned the same-host pid leg
// of the staleness rule into a no-op.
//
// The pid comes from a child we ran to completion, so it is genuinely a
// pid this host has finished with.
func TestProcessAliveExitedPidIsDead(t *testing.T) {
	cmd := exec.Command(os.Args[0], "-test.run=^$")
	if err := cmd.Run(); err != nil {
		t.Fatalf("run throwaway child: %v", err)
	}
	if ProcessAlive(cmd.Process.Pid) {
		t.Errorf("ProcessAlive(%d) = true for a child that has exited", cmd.Process.Pid)
	}
}

// TestForeignPidNSFallsBackToTheHeartbeat is the sandbox-takeover bug,
// pinned. An agent harness's Bash sandbox shares the host's hostname
// but not its pid namespace, so a `moe` running there sees every host
// pid as gone — and the same-host fast path handed it a live holder's
// lock on the spot. With the writer's namespace recorded, a reader in a
// different one has no evidence and must wait out the heartbeat.
func TestForeignPidNSFallsBackToTheHeartbeat(t *testing.T) {
	const localHost = "this-host"
	// A pid that is almost certainly not alive, so the probe leg would
	// say "gone" wherever it is allowed to run.
	deadOwner := fmt.Sprintf("%s/%d", localHost, 999_999)
	if _, pid, _ := ParseOwner(deadOwner); ProcessAlive(pid) {
		t.Skip("pid 999999 happens to exist on this host")
	}
	now := time.Now().UTC()
	fresh, stale := now, now.Add(-2*StaleThreshold)

	for _, tc := range []struct {
		name  string
		pidNS string
		beat  time.Time
		want  bool
	}{
		{
			name:  "foreign namespace, fresh heartbeat — the bug",
			pidNS: "pid:[1]", // never this process's own handle
			beat:  fresh,
			want:  false,
		},
		{
			name:  "foreign namespace, stale heartbeat — the fallback still fires",
			pidNS: "pid:[1]",
			beat:  stale,
			want:  true,
		},
		{
			name:  "our own namespace — the fast path is preserved",
			pidNS: PidNamespace(),
			beat:  fresh,
			want:  true,
		},
		{
			name:  "no namespace recorded — an older writer stays probe-authoritative",
			pidNS: "",
			beat:  fresh,
			want:  true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rec := Record{
				Owner:       deadOwner,
				PidNS:       tc.pidNS,
				Purpose:     "held",
				AcquiredAt:  now.Add(-time.Minute),
				HeartbeatAt: tc.beat,
			}
			if got := isStale(rec, now, localHost); got != tc.want {
				t.Errorf("isStale = %v, want %v", got, tc.want)
			}
		})
	}
}

// TestAcquireStampsThePidNamespace: the guard above is only worth
// anything if writers actually record the field — and keep recording it
// through the heartbeat rewrite, which replaces the whole record.
func TestAcquireStampsThePidNamespace(t *testing.T) {
	root := t.TempDir()
	l, err := Acquire(root, silentOpts("stamp"))
	if err != nil {
		t.Fatal(err)
	}
	defer l.Release()

	want := PidNamespace()
	rec, err := readRecord(l.path)
	if err != nil {
		t.Fatal(err)
	}
	if rec.PidNS != want {
		t.Errorf("fresh record pid_ns = %q, want %q", rec.PidNS, want)
	}
	if !l.beat() {
		t.Fatal("beat() reported the lock lost")
	}
	rec, err = readRecord(l.path)
	if err != nil {
		t.Fatal(err)
	}
	if rec.PidNS != want {
		t.Errorf("post-heartbeat pid_ns = %q, want %q", rec.PidNS, want)
	}
}

func TestSamePidNS(t *testing.T) {
	if !SamePidNS("") {
		t.Error(`SamePidNS("") = false; an unrecorded namespace must leave the probe authoritative`)
	}
	if !SamePidNS(PidNamespace()) {
		t.Error("SamePidNS(own) = false; our own namespace is answerable")
	}
	if SamePidNS("pid:[1]") {
		t.Error(`SamePidNS("pid:[1]") = true; a foreign handle is unanswerable`)
	}
}

// fakeClock is a shared, settable clock for tests where a holder's
// heartbeat loop and a contending acquirer must agree on "now".
type fakeClock struct {
	mu  sync.Mutex
	now time.Time
}

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *fakeClock) Advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.Add(d)
}

// lockedWriter is a Logger the heartbeat goroutine may write to while
// the test reads it.
type lockedWriter struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (w *lockedWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.buf.Write(p)
}

func (w *lockedWriter) String() string {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.buf.String()
}

// waitForHeartbeat polls the on-disk record until heartbeat_at equals
// want — the real loop ticking, not a direct beat() call.
func waitForHeartbeat(t *testing.T, lockPath string, want time.Time) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for {
		rec, err := readRecord(lockPath)
		if err == nil && rec.HeartbeatAt.Equal(want) {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("heartbeat_at never reached %s (last: %+v, err %v); the hold is not beating", want, rec, err)
		}
		time.Sleep(time.Millisecond)
	}
}

// TestPlainHoldSurvivesPastStaleThreshold: a hold that sets no option
// at all still beats, so a slow holder outliving StaleThreshold is not
// taken over by a second acquirer.
func TestPlainHoldSurvivesPastStaleThreshold(t *testing.T) {
	root := t.TempDir()
	lockPath := filepath.Join(root, ".moe", "lock")
	clock := &fakeClock{now: time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC)}

	holderOpts := silentOpts("slow-holder")
	holderOpts.Hostname = staticHost("host-a")
	holderOpts.Now = clock.Now
	holderOpts.heartbeatInterval = 2 * time.Millisecond
	held, err := Acquire(root, holderOpts)
	if err != nil {
		t.Fatalf("holder Acquire: %v", err)
	}
	defer held.Release()

	clock.Advance(StaleThreshold + 10*time.Second)
	waitForHeartbeat(t, lockPath, clock.Now())

	var log lockedWriter
	waiterOpts := silentOpts("waiter")
	waiterOpts.Hostname = staticHost("host-b")
	waiterOpts.Now = clock.Now
	waiterOpts.Sleep = clock.Advance // well under StaleThreshold in total
	waiterOpts.Budget = time.Second
	waiterOpts.Logger = &log
	l, err := Acquire(root, waiterOpts)
	if err == nil {
		l.Release()
		t.Fatal("waiter took the lock from a live, beating holder")
	}
	var to *TimeoutError
	if !errors.As(err, &to) {
		t.Fatalf("err = %v, want *TimeoutError", err)
	}
	if strings.Contains(log.String(), "taking over") {
		t.Errorf("waiter logged a takeover: %q", log.String())
	}
	rec, err := readRecord(lockPath)
	if err != nil {
		t.Fatalf("readRecord: %v", err)
	}
	if rec.Purpose != "slow-holder" {
		t.Errorf("disk record purpose = %q, want the holder's", rec.Purpose)
	}
}

// TestReleaseStopsTheHeartbeat: once Release returns, no beat runs —
// nothing reappears in .moe/ and the loop logs nothing about a lost
// lock.
func TestReleaseStopsTheHeartbeat(t *testing.T) {
	root := t.TempDir()
	clock := &fakeClock{now: time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC)}
	var log lockedWriter
	opts := silentOpts("short")
	opts.Now = clock.Now
	opts.Logger = &log
	opts.heartbeatInterval = time.Millisecond
	l, err := Acquire(root, opts)
	if err != nil {
		t.Fatalf("Acquire: %v", err)
	}
	if err := l.Release(); err != nil {
		t.Fatalf("Release: %v", err)
	}
	clock.Advance(StaleThreshold)
	time.Sleep(50 * time.Millisecond) // dozens of would-be ticks

	entries, err := os.ReadDir(filepath.Join(root, ".moe"))
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if e.Name() == "lock" || strings.HasPrefix(e.Name(), "lock.tmp") || strings.HasPrefix(e.Name(), ".lock.tmp") {
			t.Errorf("%s reappeared in .moe/ after Release", e.Name())
		}
	}
	if got := log.String(); got != "" {
		t.Errorf("heartbeat logged after Release: %q", got)
	}
}

func TestTimeoutErrorNamesTheHoldAge(t *testing.T) {
	err := &TimeoutError{
		Path: "/r/.moe/lock",
		Holder: Record{
			Owner:       "host-a/42",
			Purpose:     "hung",
			AcquiredAt:  time.Now().Add(-3*time.Minute - 12*time.Second),
			HeartbeatAt: time.Now().Add(-2 * time.Second),
		},
	}
	want := `repolock: timed out waiting for /r/.moe/lock (held by host-a/42 for "hung" since 3m12s ago, heartbeat 2s ago)`
	if got := err.Error(); got != want {
		t.Errorf("Error() =\n  %s\nwant\n  %s", got, want)
	}
}
