package cli

import (
	"bytes"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/modulecollective/moe/internal/git/gittest"
	"github.com/modulecollective/moe/internal/input"
	"github.com/modulecollective/moe/internal/run"
)

// seedDesignPassage commits a design canvas with text on line 3.
func seedDesignPassage(t *testing.T, root, slug string) {
	t.Helper()
	canvas := filepath.Join(root, run.ContentPath("moe", slug, "design"))
	if err := os.MkdirAll(filepath.Dir(canvas), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(canvas, []byte("# Design\n\nThe cache expires hourly.\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gittest.Run(t, root, "add", "-A")
	gittest.Run(t, root, "commit", "-q", "-m", "design passage")
}

// `input add --at` saves a held comment through the canvas routing and
// says how to send it; a bad address is refused with the reason; `input
// send` releases what is held and says so, and again finds nothing.
func TestInputAddAtAndSend(t *testing.T) {
	root := spawnFixture(t)
	t.Chdir(root)
	seedParkedRun(t, root, "cache")
	seedDesignPassage(t, root, "cache")

	var out, errb bytes.Buffer
	if code := runInputAdd([]string{"moe/cache", "--at", "design:3", "Why", "hourly?"}, &out, &errb); code != 0 {
		t.Fatalf("input add --at exited %d: %s", code, errb.String())
	}
	if got := out.String(); !strings.Contains(got, "comment saved on moe/cache#1 at design:3 blob ") || !strings.Contains(got, "moe input send moe/cache") {
		t.Fatalf("add --at output = %q", got)
	}
	out.Reset()
	errb.Reset()
	if code := runInputAdd([]string{"moe/cache", "--at", "design:30", "x"}, &out, &errb); code == 0 {
		t.Fatal("a comment outside the canvas was accepted")
	}
	if !strings.Contains(errb.String(), "outside design") {
		t.Fatalf("refusal = %q", errb.String())
	}

	f, _ := input.Load(root, "moe", "cache")
	if len(f.Notes) != 1 || !f.Notes[0].Held {
		t.Fatalf("record = %+v", f.Notes)
	}
	out.Reset()
	if code := runInputSend([]string{"moe/cache"}, &out, &errb); code != 0 {
		t.Fatalf("input send exited %d: %s", code, errb.String())
	}
	if !strings.Contains(out.String(), "#1") {
		t.Fatalf("send output = %q", out.String())
	}
	out.Reset()
	if code := runInputSend([]string{"moe/cache"}, &out, &errb); code != 0 {
		t.Fatalf("second send exited %d: %s", code, errb.String())
	}
	if !strings.Contains(out.String(), "nothing") {
		t.Fatalf("empty send output = %q", out.String())
	}
	f, _ = input.Load(root, "moe", "cache")
	if f.Notes[0].Held || !f.Notes[0].Pending() {
		t.Fatalf("after send = %+v", f.Notes[0])
	}
}

// The hook waiter: with no primed session it exits 0 and does nothing; a
// primed one skips what the prompt carried, waits for pending input,
// hands it over on stderr with exit 2, and the next arm stamps that; a
// second waiter while one is alive steps aside. The prompt's entry is
// never the waiter's to stamp: a turn that fails after a wake leaves it
// pending for the next attempt, and only a turn that settles with a zero
// exit stamps it.
func TestInputWaitHook(t *testing.T) {
	old := inputWaitPoll
	inputWaitPoll = 20 * time.Millisecond
	t.Cleanup(func() { inputWaitPoll = old })
	root := spawnFixture(t)
	md := seedParkedRun(t, root, "cache")
	args := []string{"moe/cache", "--doc", "design", "--root", root, "--work", root}

	var out, errb bytes.Buffer
	if code := runInputWait(args, &out, &errb); code != 0 || errb.Len() != 0 {
		t.Fatalf("unprimed wait = %d %q", code, errb.String())
	}

	addOn(t, root, "moe", "cache", "carried by the prompt")
	dir := inputWaitDir(root, "moe", "cache", "design")
	if err := primeInputWait(dir, []int{1}); err != nil {
		t.Fatal(err)
	}
	added := make(chan struct{})
	go func() {
		defer close(added)
		time.Sleep(150 * time.Millisecond)
		if _, err := input.Add(root, "moe", "cache", "sent mid-session"); err != nil {
			t.Error(err)
		}
	}()
	errb.Reset()
	if code := runInputWait(args, &out, &errb); code != 2 {
		t.Fatalf("wait = %d, want 2; stderr=%q", code, errb.String())
	}
	<-added // one process here: let the writer release the lock first
	if got := errb.String(); !strings.Contains(got, "## Operator input") || !strings.Contains(got, "sent mid-session") || strings.Contains(got, "carried by the prompt") {
		t.Fatalf("handed block = %q", got)
	}
	f, _ := input.Load(root, "moe", "cache")
	if f.Notes[0].Delivered() || f.Notes[1].Delivered() {
		t.Fatalf("stamped by the first wake: %+v", f.Notes)
	}
	if handed, _ := readIDs(dir, handedFile); !slices.Equal(handed, []int{2}) {
		t.Fatalf("handed = %v, want only the wake's", handed)
	}

	// A live waiter and a live standby hold both slots: a third arm steps
	// aside, after stamping what the last wake handed over.
	holdSlot(t, dir, waiterFile)
	holdSlot(t, dir, standbyFile)
	errb.Reset()
	if code := runInputWait(args, &out, &errb); code != 0 {
		t.Fatalf("third arm = %d %q", code, errb.String())
	}
	os.Remove(filepath.Join(dir, waiterFile))
	os.Remove(filepath.Join(dir, standbyFile))

	// The next arm takes the waiter slot and goes on skipping the
	// prompt's entry, still pending, until the turn fails and settle
	// removes the session's waiter state.
	sess := &stageSession{root: root, projectID: "moe", runID: "cache", docID: "design",
		stdout: io.Discard, stderr: io.Discard, md: md, deliveredInputIDs: []int{1}}
	settled := make(chan int)
	go func() {
		time.Sleep(150 * time.Millisecond)
		settled <- sess.settle(3)
	}()
	errb.Reset()
	if code := runInputWait(args, &out, &errb); code != 0 || errb.Len() != 0 {
		t.Fatalf("arm after wake = %d %q, want a quiet 0", code, errb.String())
	}
	if code := <-settled; code != 3 {
		t.Fatalf("settle(3) = %d", code)
	}
	f, _ = input.Load(root, "moe", "cache")
	if f.Notes[1].DeliveredTo != "design" {
		t.Fatalf("handed entry not stamped: %+v", f.Notes[1])
	}
	if pending := f.Pending(); len(pending) != 1 || pending[0].ID != 1 {
		t.Fatalf("pending after a failed turn = %+v, want the prompt's entry", pending)
	}

	// The next attempt's turn succeeds: settle stamps the prompt's entry.
	if code := sess.settle(0); code != 0 {
		t.Fatalf("settle(0) = %d", code)
	}
	f, _ = input.Load(root, "moe", "cache")
	if f.Notes[0].DeliveredTo != "design" {
		t.Fatalf("prompt's entry not stamped by a good turn: %+v", f.Notes[0])
	}
}

// At session start no turn has run: the waiter stamps nothing, skips what
// the prompt carries, and records only what it hands over, so the first
// stop stamps that and leaves the prompt's entry to settle.
func TestInputWaitAtSessionStart(t *testing.T) {
	old := inputWaitPoll
	inputWaitPoll = 20 * time.Millisecond
	t.Cleanup(func() { inputWaitPoll = old })
	root := spawnFixture(t)
	seedParkedRun(t, root, "cache")
	args := []string{"moe/cache", "--doc", "design", "--root", root, "--work", root}
	addOn(t, root, "moe", "cache", "carried by the prompt")
	dir := inputWaitDir(root, "moe", "cache", "design")
	if err := primeInputWait(dir, []int{1}); err != nil {
		t.Fatal(err)
	}
	added := make(chan struct{})
	go func() {
		defer close(added)
		time.Sleep(150 * time.Millisecond)
		if _, err := input.Add(root, "moe", "cache", "sent before the first turn"); err != nil {
			t.Error(err)
		}
	}()
	var out, errb bytes.Buffer
	start := strings.NewReader(`{"hook_event_name":"SessionStart","source":"startup"}`)
	if code := runInputWaitFrom(start, args, &out, &errb); code != 2 {
		t.Fatalf("start wait = %d %q", code, errb.String())
	}
	<-added
	if got := errb.String(); strings.Contains(got, "carried by the prompt") || !strings.Contains(got, "sent before the first turn") {
		t.Fatalf("handed block = %q", got)
	}
	f, _ := input.Load(root, "moe", "cache")
	if f.Notes[0].Delivered() || f.Notes[1].Delivered() {
		t.Fatalf("stamped at session start: %+v", f.Notes)
	}
	if handed, _ := readIDs(dir, handedFile); !slices.Equal(handed, []int{2}) {
		t.Fatalf("handed = %v, want only the wake's", handed)
	}
	go func() {
		time.Sleep(150 * time.Millisecond)
		os.RemoveAll(dir)
	}()
	errb.Reset()
	if code := runInputWaitFrom(strings.NewReader(`{"hook_event_name":"Stop"}`), args, &out, &errb); code != 0 || errb.Len() != 0 {
		t.Fatalf("stop arm = %d %q", code, errb.String())
	}
	f, _ = input.Load(root, "moe", "cache")
	if f.Notes[0].Delivered() || f.Notes[1].DeliveredTo != "design" {
		t.Fatalf("first stop should stamp only the wake's entry: %+v", f.Notes)
	}
}
