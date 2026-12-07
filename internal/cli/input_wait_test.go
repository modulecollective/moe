package cli

import (
	"bytes"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/modulecollective/moe/internal/input"
)

// holdSlot writes this test process's pid into a slot marker, standing
// for a live waiter or standby.
func holdSlot(t *testing.T, dir, name string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, name), []byte(strconv.Itoa(os.Getpid())+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
}

func exists(dir, name string) bool {
	_, err := os.Stat(filepath.Join(dir, name))
	return err == nil
}

// waitFor polls cond until it holds or a few seconds pass.
func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
		if cond() {
			return
		}
	}
	t.Fatalf("timed out waiting for %s", what)
}

// standbyFixture is a primed session in a parked run whose prompt carried
// nothing, with fast polling.
func standbyFixture(t *testing.T) (root, dir string, args []string) {
	t.Helper()
	old := inputWaitPoll
	inputWaitPoll = 20 * time.Millisecond
	t.Cleanup(func() { inputWaitPoll = old })
	root = spawnFixture(t)
	seedParkedRun(t, root, "cache")
	dir = inputWaitDir(root, "moe", "cache", "design")
	if err := primeInputWait(dir, nil); err != nil {
		t.Fatal(err)
	}
	return root, dir, []string{"moe/cache", "--doc", "design", "--root", root, "--work", root, "--standby"}
}

type armResult struct {
	code   int
	stderr string
}

// arm runs one hook arm for a Stop event in the background.
func arm(args []string) <-chan armResult {
	done := make(chan armResult, 1)
	go func() {
		var out, errb bytes.Buffer
		code := runInputWaitFrom(strings.NewReader(`{"hook_event_name":"Stop"}`), args, &out, &errb)
		done <- armResult{code, errb.String()}
	}()
	return done
}

// An arm that finds a live waiter takes the standby slot and hands over
// nothing while the waiter lives, pending input or not. When the waiter
// slot frees it takes that, releases the standby slot, and waits as the
// waiter.
func TestInputWaitStandbyTakesOver(t *testing.T) {
	root, dir, args := standbyFixture(t)
	holdSlot(t, dir, waiterFile)
	done := arm(args)
	waitFor(t, "the standby slot", func() bool { return exists(dir, standbyFile) })
	if _, err := input.Add(root, "moe", "cache", "for whoever waits"); err != nil {
		t.Fatal(err)
	}
	select {
	case r := <-done:
		t.Fatalf("standby handed over while the waiter lives: %d %q", r.code, r.stderr)
	case <-time.After(200 * time.Millisecond):
	}

	// The waiter hands #1 over: it records it, then exits and its marker
	// goes. Hold the next input back until the standby has moved, to see
	// it move first.
	if err := recordHanded(dir, []int{1}); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(dir, waiterFile)); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "promotion", func() bool { return exists(dir, waiterFile) && !exists(dir, standbyFile) })
	if _, err := input.Add(root, "moe", "cache", "sent after the wake"); err != nil {
		t.Fatal(err)
	}
	r := <-done
	if r.code != 2 || !strings.Contains(r.stderr, "sent after the wake") {
		t.Fatalf("promoted standby = %d %q, want a hand-over", r.code, r.stderr)
	}
	if exists(dir, waiterFile) || exists(dir, standbyFile) {
		t.Fatal("a slot is still held after the hand-over")
	}
	if handed, _ := readIDs(dir, handedFile); !slices.Equal(handed, []int{1, 2}) {
		t.Fatalf("handed = %v, want both wakes'", handed)
	}
}

// A standby armed before its predecessor handed over must not hand that
// entry over again once promoted: the hand-over record is read at every
// poll, not once at arm.
func TestInputWaitPromotedStandbySkipsPredecessorsHandOver(t *testing.T) {
	root, dir, args := standbyFixture(t)
	holdSlot(t, dir, waiterFile)
	done := arm(args)
	waitFor(t, "the standby slot", func() bool { return exists(dir, standbyFile) })

	// The predecessor hands #1 over: it records it, then frees the slot.
	if _, err := input.Add(root, "moe", "cache", "the predecessor's"); err != nil {
		t.Fatal(err)
	}
	if err := recordHanded(dir, []int{1}); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(dir, waiterFile)); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "promotion", func() bool { return !exists(dir, standbyFile) })
	select {
	case r := <-done:
		t.Fatalf("promoted standby handed over the predecessor's entry: %d %q", r.code, r.stderr)
	case <-time.After(200 * time.Millisecond):
	}
	if _, err := input.Add(root, "moe", "cache", "the standby's own"); err != nil {
		t.Fatal(err)
	}
	r := <-done
	if r.code != 2 || strings.Contains(r.stderr, "the predecessor's") || !strings.Contains(r.stderr, "the standby's own") {
		t.Fatalf("promoted standby = %d %q", r.code, r.stderr)
	}
}

// With both slots held by live processes an arm exits 0 at once and
// writes nothing: no marker changes hands, no hand-over is recorded.
func TestInputWaitBothSlotsHeld(t *testing.T) {
	root, dir, args := standbyFixture(t)
	if _, err := input.Add(root, "moe", "cache", "pending"); err != nil {
		t.Fatal(err)
	}
	holdSlot(t, dir, waiterFile)
	holdSlot(t, dir, standbyFile)
	select {
	case r := <-arm(args):
		if r.code != 0 || r.stderr != "" {
			t.Fatalf("third arm = %d %q, want a quiet 0", r.code, r.stderr)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("third arm blocked with both slots held")
	}
	if exists(dir, handedFile) {
		t.Fatal("third arm recorded a hand-over")
	}
	for _, name := range []string{waiterFile, standbyFile} {
		if body, _ := os.ReadFile(filepath.Join(dir, name)); strings.TrimSpace(string(body)) != strconv.Itoa(os.Getpid()) {
			t.Fatalf("%s = %q", name, body)
		}
	}
	if f, _ := input.Load(root, "moe", "cache"); f.Notes[0].Delivered() {
		t.Fatal("third arm stamped a pending entry nobody handed over")
	}
}

// A stop arm stamps the hand-over record whichever slot it gets: the
// promoted standby holds the waiter slot at the wake turn's stop, so the
// arm there takes the standby slot, or none, and must still stamp.
func TestInputWaitStopStampsWithoutTheWaiterSlot(t *testing.T) {
	for _, held := range [][]string{{waiterFile}, {waiterFile, standbyFile}} {
		t.Run(strings.Join(held, "+"), func(t *testing.T) {
			root, dir, args := standbyFixture(t)
			if _, err := input.Add(root, "moe", "cache", "handed by the last wake"); err != nil {
				t.Fatal(err)
			}
			if err := recordHanded(dir, []int{1}); err != nil {
				t.Fatal(err)
			}
			for _, name := range held {
				holdSlot(t, dir, name)
			}
			done := arm(args)
			// The stamp marks the entry delivered, then drops it from the
			// hand-over record.
			waitFor(t, "the stamp", func() bool { return !exists(dir, handedFile) })
			if f, _ := input.Load(root, "moe", "cache"); f.Notes[0].DeliveredTo != "design" {
				t.Fatalf("dropped from the record unstamped: %+v", f.Notes[0])
			}
			if len(held) == 1 {
				waitFor(t, "the standby slot", func() bool { return exists(dir, standbyFile) })
				os.RemoveAll(dir) // settle ends the standby
			}
			if r := <-done; r.code != 0 || r.stderr != "" {
				t.Fatalf("arm = %d %q, want a quiet 0", r.code, r.stderr)
			}
		})
	}
}

// A hand-over recorded while a stop arm is stamping waits for the stamp
// and survives it: the stamp drops only what it stamped.
func TestInputWaitHandOverDuringStampSurvives(t *testing.T) {
	dir := t.TempDir()
	if err := writeIDs(dir, handedFile, []int{1}); err != nil {
		t.Fatal(err)
	}
	recorded := make(chan error, 1)
	err := stampHanded(dir, func(ids []int) error {
		if !slices.Equal(ids, []int{1}) {
			t.Errorf("stamping %v, want [1]", ids)
		}
		go func() { recorded <- recordHanded(dir, []int{9}) }()
		select {
		case err := <-recorded:
			t.Errorf("hand-over recorded while the stamp held the record (err %v)", err)
		case <-time.After(150 * time.Millisecond):
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-recorded:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(2 * time.Second):
		// The stamp's assert above already consumed it.
	}
	if handed, _ := readIDs(dir, handedFile); !slices.Equal(handed, []int{9}) {
		t.Fatalf("handed = %v, want the fresh hand-over alone", handed)
	}
}
