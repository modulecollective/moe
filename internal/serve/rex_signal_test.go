package serve

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/modulecollective/moe/internal/conversation"
	"github.com/modulecollective/moe/internal/git/gittest"
)

// A Rex job killed by a signal exits without a code: Rex's process read
// reports exit_code -1 and, usually, a reason. These tests drive that
// exit through the same paths a numeric failure takes.

const killedReason = "signal: killed"

// setBlockScreen gives one modelled block its own screen.
func (f *fakeRex) setBlockScreen(id, screen string) {
	f.update(func(s *fakeRexState) {
		for i := range s.Blocks {
			if s.Blocks[i].ID == id {
				s.Blocks[i].Screen = screen
			}
		}
	})
}

func exitEvents(s *server, id string) []activityEvent {
	s.activity.mu.Lock()
	defer s.activity.mu.Unlock()
	var out []activityEvent
	for _, e := range s.activity.events {
		if e.Kind == "exit" && e.Subject == id {
			out = append(out, e)
		}
	}
	return out
}

// TestRexSignalDeathFailsTheRide: a ride whose program a signal kills is a
// failure with Rex's reason — tail, emit file, log, activity, one
// notification and one backoff charge — and its acknowledged screen stays
// until the next eligible ride closes it, guarded by the same -1.
func TestRexSignalDeathFailsTheRide(t *testing.T) {
	for _, adopted := range []bool{false, true} {
		t.Run(fmt.Sprintf("adopted=%t", adopted), func(t *testing.T) {
			fake := newFakeRex(t)
			root := t.TempDir()
			gate := &fakeHeartbeat{due: []string{DocketSubject}}
			var log syncBuf
			s := rexServer(t, fake, Options{Root: root, MoeBin: "/bin/true", Heartbeat: gate, Logger: &log})
			var notifications atomic.Int32
			var notified error
			s.children.notify = func(_ string, err error) { notifications.Add(1); notified = err }
			emit := rideRunPath(root, DocketSubject)
			if err := os.MkdirAll(filepath.Dir(emit), 0o755); err != nil {
				t.Fatal(err)
			}
			if adopted {
				// A previous serve launched it; it died before this one started.
				fake.addBlock("session:S", "block:A", heartbeatLabel(heartbeatChildPrefix+DocketSubject, "I1"), nil)
				fake.kill("block:A", killedReason)
				fake.setBlockScreen("block:A", "before-kill")
				if err := os.WriteFile(emit, []byte("alpha/never\n"), 0o644); err != nil {
					t.Fatal(err)
				}
				if err := testRex(s.children).adopt(); err != nil {
					t.Fatal(err)
				}
			} else {
				fake.nextBlocks("block:A")
				fake.autoKill(killedReason)
				fake.setScreen("before-kill")
				launched := s.children.beforeLaunch
				s.children.beforeLaunch = func(id string) {
					launched(id)
					// The ride writes its emit file before it dies.
					_ = os.WriteFile(emit, []byte("alpha/never\n"), 0o644)
				}
				s.heartbeatTick()
			}
			waitRexWorkers(t, testRex(s.children))

			c, ok := s.children.get(heartbeatChildPrefix + DocketSubject)
			if !ok {
				t.Fatal("ride not registered")
			}
			exited, exitErr := c.snapshot()
			const want = "Rex job exited without a code: " + killedReason
			if !exited || exitErr == nil || exitErr.Error() != want || !errors.As(exitErr, new(rexNoCode)) {
				t.Fatalf("exit = %t, %v; want the failure %q", exited, exitErr, want)
			}
			if c.tail() != "before-kill" {
				t.Errorf("tail = %q, want the captured screen", c.tail())
			}
			if _, err := os.Stat(emit); !os.IsNotExist(err) {
				t.Errorf("emit file not consumed: %v", err)
			}
			if notifications.Load() != 1 || notified == nil || notified.Error() != want {
				t.Errorf("notifications = %d (%v), want one failure", notifications.Load(), notified)
			}
			if s.heartbeat.fails[DocketSubject] != 1 || s.heartbeat.skip[DocketSubject] != 1 {
				t.Errorf("backoff fails %v skip %v, want one ordinary charge", s.heartbeat.fails, s.heartbeat.skip)
			}
			if !adopted && !slices.Equal(gate.cleanList(), []bool{false}) {
				t.Errorf("RideEnded clean = %v, want one failure", gate.cleanList())
			}
			if strings.Count(log.String(), "child heartbeat:docket exited: "+want) != 1 {
				t.Errorf("log does not name the failure once:\n%s", log.String())
			}
			if strings.Contains(log.String(), "not an exit status") {
				t.Errorf("log rejected the exit:\n%s", log.String())
			}
			if events := exitEvents(s, c.id); len(events) != 1 || !events[0].Failed || events[0].Detail != "exited: "+want || events[0].Tail != "before-kill" {
				t.Errorf("activity exits = %+v, want one failed exit with the reason and tail", events)
			}
			label := heartbeatLabel(c.id, "I1")
			if !fake.called("do capture block:A "+label+" code=-1") || !fake.called("do rename block:A "+label+" -> done:"+label+" code=-1") {
				t.Errorf("rex calls = %q, want capture and rename guarded by -1", fake.calls())
			}
			if fake.blockLabel("block:A") != "done:"+label || fake.did("close") {
				t.Fatalf("effects = %q, want the failed screen acknowledged and kept", fake.effects())
			}

			// Cooldown holds one tick; the next ride closes the kept screen first.
			s.heartbeatTick()
			if want := map[bool]int{false: 1, true: 0}[adopted]; fake.count("do launch") != want {
				t.Fatal("cooldown did not hold the next ride")
			}
			if fake.did("close") {
				t.Fatal("cooldown closed the failed screen")
			}
			fake.nextBlocks("block:NEW")
			fake.noAutoExit()
			s.heartbeatTick()
			waitFor(t, "the next ride", func() bool { return fake.did("launch block:NEW") })
			effects := fake.effects()
			closed, launched := slices.Index(effects, "close block:A"), slices.Index(effects, "launch block:NEW "+label)
			if closed < 0 || closed > launched || !fake.called("do close block:A done:"+label+" code=-1") {
				t.Fatalf("effects %q calls %q, want block:A closed under -1 before the next launch", effects, fake.calls())
			}
			testRex(s.children).cancel()
			waitRexWorkers(t, testRex(s.children))
		})
	}
}

// TestRexSignalDeathAcknowledgment: a lost or held rename reply never
// replays the hooks, and the slot stays held until the rename lands.
func TestRexSignalDeathAcknowledgment(t *testing.T) {
	for _, mode := range []string{"lost reply", "held reply", "capture failure"} {
		t.Run(mode, func(t *testing.T) {
			prev := rexRetryDelay
			rexRetryDelay = 10 * time.Millisecond
			t.Cleanup(func() { rexRetryDelay = prev })
			fake := newFakeRex(t)
			fake.nextBlocks("block:A")
			fake.autoKill(killedReason)
			fake.setScreen("before-kill")
			switch mode {
			case "lost reply":
				fake.fail("do-rename", 1)
				fake.lost("do-rename")
			case "held reply":
				fake.hold("do-rename")
				t.Cleanup(func() { fake.release("do-rename") })
			case "capture failure":
				fake.fail("do-capture", 1)
			}
			gate := &fakeHeartbeat{due: []string{DocketSubject}}
			s := rexServer(t, fake, Options{Root: t.TempDir(), MoeBin: "/bin/true", Heartbeat: gate})
			var notifications, exits atomic.Int32
			s.children.notify = func(string, error) { notifications.Add(1) }
			onExit := s.children.onExit
			s.children.onExit = func(id string, at time.Time, err error, tail string) { exits.Add(1); onExit(id, at, err, tail) }
			s.heartbeatTick()
			c, _ := s.children.get(heartbeatChildPrefix + DocketSubject)
			switch mode {
			case "lost reply":
				waitFor(t, "the retried rename", func() bool { return fake.count("do rename") >= 2 })
				fake.fail("do-rename", 0)
			case "held reply":
				waitFor(t, "the held rename", func() bool { return fake.called("do rename") })
				replacement, err := s.children.spawn(c.id, "/bin/true", nil, s.opts.Root, io.Discard)
				if replacement != nil || err == nil || !strings.Contains(err.Error(), "completing") {
					t.Fatalf("pending acknowledgment allowed a replacement: %v, %v", replacement, err)
				}
				if fake.count("do launch") != 1 || fake.did("close") {
					t.Fatal("a replacement overtook the acknowledgment")
				}
				fake.release("do-rename")
			}
			waitRexWorkers(t, testRex(s.children))
			label := heartbeatLabel(c.id, "I1")
			if fake.blockLabel("block:A") != "done:"+label || fake.did("close") || strings.Count(strings.Join(fake.effects(), "\n"), "rename ") != 1 {
				t.Fatalf("effects = %q, want one acknowledgment and the screen kept", fake.effects())
			}
			if notifications.Load() != 1 || exits.Load() != 1 || s.heartbeat.fails[DocketSubject] != 1 {
				t.Fatalf("notify %d exits %d fails %d, want one each", notifications.Load(), exits.Load(), s.heartbeat.fails[DocketSubject])
			}
			_, exitErr := c.snapshot()
			if !errors.As(exitErr, new(rexNoCode)) {
				t.Fatalf("exit = %v, want the exit without a code", exitErr)
			}
			if wantTail := map[bool]string{true: "", false: "before-kill"}[mode == "capture failure"]; c.tail() != wantTail {
				t.Fatalf("tail = %q, want %q", c.tail(), wantTail)
			}
		})
	}
}

// TestRexNumericExitsKeepTheirPath: every numeric code, including the
// conventional signal statuses a trapped handler returns, stays a numeric
// exit; only a clean exit or a quota deferral closes its block.
func TestRexNumericExitsKeepTheirPath(t *testing.T) {
	for _, code := range []int{0, 7, 76, 130, 137, 255} {
		t.Run(fmt.Sprint(code), func(t *testing.T) {
			fake := newFakeRex(t)
			fake.nextBlocks("block:A")
			fake.autoExit(code)
			fake.update(func(s *fakeRexState) { reason := "exit status " + fmt.Sprint(code); s.AutoError = &reason })
			gate := &fakeHeartbeat{due: []string{DocketSubject}}
			s := rexServer(t, fake, Options{Root: t.TempDir(), MoeBin: "/bin/true", Heartbeat: gate})
			s.heartbeatTick()
			waitRexWorkers(t, testRex(s.children))
			c, _ := s.children.get(heartbeatChildPrefix + DocketSubject)
			_, exitErr := c.snapshot()
			var got interface{ ExitCode() int }
			switch {
			case code == 0 && exitErr != nil:
				t.Fatalf("exit = %v, want clean", exitErr)
			case code != 0 && (!errors.As(exitErr, &got) || got.ExitCode() != code || exitErr.Error() != fmt.Sprintf("exit status %d", code)):
				t.Fatalf("exit = %v, want exit status %d", exitErr, code)
			}
			if !fake.called(fmt.Sprintf("do capture block:A heartbeat:docket@I1 code=%d", code)) {
				t.Errorf("rex calls = %q, want capture guarded by %d", fake.calls(), code)
			}
			closed := code == 0 || code == 76
			if fake.did("close block:A") != closed {
				t.Errorf("effects = %q, closed want %t", fake.effects(), closed)
			}
		})
	}
}

// TestRexSignalDeathOnAnotherInstanceIsRefused: a restored shell that dies
// on a replacement server is not the job's exit, and a kept failure screen
// from the old instance is never closed from the new one.
func TestRexSignalDeathOnAnotherInstanceIsRefused(t *testing.T) {
	t.Run("running job", func(t *testing.T) {
		fake := newFakeRex(t)
		fake.nextBlocks("block:A")
		gate := &fakeHeartbeat{due: []string{DocketSubject}}
		s := rexServer(t, fake, Options{Root: t.TempDir(), MoeBin: "/bin/true", Heartbeat: gate})
		var notifications atomic.Int32
		s.children.notify = func(string, error) { notifications.Add(1) }
		s.heartbeatTick()
		waitFor(t, "the watcher's wait", func() bool { return fake.called("wait ") })
		fake.restart("I2")
		fake.kill("block:A", killedReason)
		waitFor(t, "the hold", func() bool {
			c, _ := s.children.get(heartbeatChildPrefix + DocketSubject)
			return c.holdReason() != ""
		})
		testRex(s.children).cancel()
		waitRexWorkers(t, testRex(s.children))
		c, _ := s.children.get(heartbeatChildPrefix + DocketSubject)
		if exited, _ := c.snapshot(); exited || notifications.Load() != 0 || len(gate.rideEndedList()) != 0 || len(s.heartbeat.fails) != 0 {
			t.Fatal("a restored shell's death became the ride's exit")
		}
		if fake.called("do capture") || len(fake.effects()) != 1 {
			t.Fatalf("calls %q effects %q, want nothing captured or changed", fake.calls(), fake.effects())
		}
	})
	t.Run("kept screen", func(t *testing.T) {
		fake := newFakeRex(t)
		fake.nextBlocks("block:A")
		fake.autoKill(killedReason)
		gate := &fakeHeartbeat{due: []string{DocketSubject}}
		s := rexServer(t, fake, Options{Root: t.TempDir(), MoeBin: "/bin/true", Heartbeat: gate})
		s.heartbeatTick()
		waitRexWorkers(t, testRex(s.children))
		fake.restart("I2")
		fake.kill("block:A", killedReason)
		fake.nextBlocks("block:NEW")
		fake.noAutoExit()
		s.heartbeatTick() // cooldown
		s.heartbeatTick()
		waitFor(t, "the next ride", func() bool { return fake.did("launch block:NEW") })
		if _, kept := fake.block("block:A"); !kept || fake.did("close") {
			t.Fatalf("effects %q, want the old instance's screen left alone", fake.effects())
		}
		testRex(s.children).cancel()
		waitRexWorkers(t, testRex(s.children))
	})
}

// handoffEvents counts the launch's events by kind.
func handoffEvents(t *testing.T, store *conversation.Store, id string) map[string]int {
	t.Helper()
	l, err := store.ReadLaunch(id)
	if err != nil {
		t.Fatal(err)
	}
	n := map[string]int{}
	for _, e := range l.Events {
		n[e.Kind]++
	}
	return n
}

// requireNoCodeFailure asserts the handoff settled once as a failure with
// Rex's reason and no numeric status.
func requireNoCodeFailure(t *testing.T, store *conversation.Store, id string) conversation.Launch {
	t.Helper()
	got := jobResult(t, store, id, "failed")
	n := handoffEvents(t, store, id)
	if n[conversation.LaunchHostReceipt] != 1 || n[conversation.LaunchExitedWithoutCode] != 1 || n[conversation.LaunchExited] != 0 || !got.Settled() {
		t.Fatalf("events = %v, want one receipt and one exit without a code", n)
	}
	e, _ := launchEvidence(got, conversation.LaunchExitedWithoutCode)
	if e.Detail != "Rex job exited without a code: "+killedReason || e.ExitCode != nil {
		t.Fatalf("exit event = %+v", e)
	}
	if r := got.Report(); !strings.Contains(r.Detail, killedReason) || strings.Contains(r.Detail, "exit 255") {
		t.Fatalf("report = %+v", r)
	}
	return got
}

// TestConversationRexSignalDeathSettlesTheHandoff: whichever observer sees
// the exit first — the watcher, or the monitor while the watcher's wait is
// held — the launch records one receipt and one exit without a code, the
// screen is acknowledged once and kept, nothing is relaunched or charged
// to the ride machinery, and the target is free for a new request.
func TestConversationRexSignalDeathSettlesTheHandoff(t *testing.T) {
	for _, first := range []string{"watcher", "monitor"} {
		t.Run(first, func(t *testing.T) {
			store, l := conversationJobFixture(t)
			l = rexDispatch(t, store, l)
			label := conversationChildPrefix + l.ID
			bin, argv := argvRecorder(t, 0)
			s, jobs := conversationJobServer(t, store, bin)
			var notifications, exits atomic.Int32
			s.children.notify = func(string, error) { notifications.Add(1) }
			onExit := s.children.onExit
			s.children.onExit = func(id string, at time.Time, err error, tail string) { exits.Add(1); onExit(id, at, err, tail) }
			fake := newFakeRex(t)
			h := conversationRex(t, s, fake)
			if first == "watcher" {
				fake.addBlock("session:S", "block:J", label, nil)
				fake.kill("block:J", killedReason)
				h.ready = false
				if err := h.reconcile(); err != nil {
					t.Fatal(err)
				}
				waitRexWorkers(t, h)
			} else {
				fake.addBlock("session:S", "block:J", label, nil)
				fake.hold("wait")
				t.Cleanup(func() { fake.release("wait") })
				if err := dueTick(jobs); err != nil {
					t.Fatal(err)
				}
				waitFor(t, "the watcher's wait", func() bool { return fake.called("wait ") })
				fake.kill("block:J", killedReason)
				if err := dueTick(jobs); err != nil {
					t.Fatal(err)
				}
				requireNoCodeFailure(t, store, l.ID)
				if fake.called("do rename") || fake.called("do capture") {
					t.Fatal("the monitor acknowledged the block itself")
				}
				fake.release("wait")
				waitRexWorkers(t, h)
			}
			got := requireNoCodeFailure(t, store, l.ID)
			if !fake.called("do rename block:J "+label+" -> done:"+label+" code=-1") || fake.count("do rename") != 1 || fake.blockLabel("block:J") != "done:"+label || fake.did("close") {
				t.Fatalf("calls %q, want one rename under -1 and the screen kept", fake.calls())
			}
			if exits.Load() != 1 || notifications.Load() != 0 || len(s.heartbeat.fails) != 0 {
				t.Fatalf("exits %d notifications %d fails %v, want one exit and no ride accounting", exits.Load(), notifications.Load(), s.heartbeat.fails)
			}
			head := gittest.HeadSHA(t, store.Root)
			for range 3 {
				if err := dueTick(jobs); err != nil {
					t.Fatal(err)
				}
			}
			if argv() != "" || fake.did("launch") || gittest.HeadSHA(t, store.Root) != head {
				t.Fatal("a settled handoff was observed again or relaunched")
			}
			// A separate request targets the run under normal admission.
			again := prepareConversationJob(t, store, "after-the-kill")
			if again.ID == got.ID {
				t.Fatal("the new request reused the settled launch")
			}
		})
	}
}

// TestConversationRexSignalDeathSurvivesAJournalFailure: the watcher keeps
// its proof across a refused write and acknowledges only after it lands.
func TestConversationRexSignalDeathSurvivesAJournalFailure(t *testing.T) {
	store, l := conversationJobFixture(t)
	l = rexDispatch(t, store, l)
	s, _ := conversationJobServer(t, store, "unused-moe")
	fake := newFakeRex(t)
	fake.addBlock("session:S", "block:J", conversationChildPrefix+l.ID, nil)
	fake.kill("block:J", killedReason)
	h := conversationRex(t, s, fake)
	hooks := t.TempDir()
	hook := filepath.Join(hooks, "commit-msg")
	rejected := filepath.Join(hooks, "rejected")
	script := "#!/bin/sh\nIFS= read -r subject < \"$1\"\ncase \"$subject\" in 'Record conversation launch exited_without_code '*) : > '" + rejected + "'; exit 1;; esac\n"
	if err := os.WriteFile(hook, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	gittest.Run(t, store.Root, "config", "core.hooksPath", hooks)
	h.ready = false
	if err := h.reconcile(); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the refused exit", func() bool { _, err := os.Stat(rejected); return err == nil })
	got, err := store.ReadLaunch(l.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.Settled() || fake.did("rename") || fake.did("close") {
		t.Fatal("the block was acknowledged before its exit was durable")
	}
	if err := os.Remove(hook); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the durable failure", func() bool { got, err := store.ReadLaunch(l.ID); return err == nil && got.Settled() })
	waitRexWorkers(t, h)
	requireNoCodeFailure(t, store, l.ID)
	if fake.count("do rename") != 1 || fake.did("close") {
		t.Fatalf("calls %q, want one acknowledgment after recovery", fake.calls())
	}
}

// TestConversationRexSignalDeathRestartCleanup: a serve restart finishes
// only the outstanding rename of a settled exit without a code, on its
// bound instance, receipted block and confirmed -1; it never replays the
// exit, and leaves the done: screen alone.
func TestConversationRexSignalDeathRestartCleanup(t *testing.T) {
	for _, tc := range []string{"before rename", "after rename", "code changed", "instance changed"} {
		t.Run(tc, func(t *testing.T) {
			prev := rexRetryDelay
			rexRetryDelay = 10 * time.Millisecond
			t.Cleanup(func() { rexRetryDelay = prev })
			store, l := conversationJobFixture(t)
			l = rexDispatch(t, store, l)
			label := conversationChildPrefix + l.ID
			l = jobEvent(t, store, l, conversation.LaunchEvent{Kind: conversation.LaunchHostReceipt, Host: "rex", Job: "block:J"})
			l = jobEvent(t, store, l, hostExitEvent(rexNoCode{reason: killedReason}))
			s, _ := conversationJobServer(t, store, "unused-moe")
			var exits atomic.Int32
			onExit := s.children.onExit
			s.children.onExit = func(id string, at time.Time, err error, tail string) { exits.Add(1); onExit(id, at, err, tail) }
			fake := newFakeRex(t)
			fake.addBlock("session:S", "block:J", label, nil)
			fake.kill("block:J", killedReason)
			switch tc {
			case "after rename":
				fake.relabel("block:J", "done:"+label)
			case "code changed":
				fake.exit("block:J", 7)
			case "instance changed":
				fake.restart("I2")
				fake.kill("block:J", killedReason)
			}
			h := conversationRex(t, s, fake)
			head := gittest.HeadSHA(t, store.Root)
			h.ready = false
			if err := h.reconcile(); err != nil {
				t.Fatal(err)
			}
			if tc == "code changed" {
				waitFor(t, "refused renames", func() bool { return fake.count("do rename") >= 2 })
				h.cancel()
			}
			waitRexWorkers(t, h)
			requireNoCodeFailure(t, store, l.ID)
			if gittest.HeadSHA(t, store.Root) != head || exits.Load() != 0 || fake.called("do inspect") || fake.called("do capture") || fake.did("close") {
				t.Fatalf("restart replayed the exit: calls %q effects %q", fake.calls(), fake.effects())
			}
			want := map[string]string{"before rename": "done:" + label, "after rename": "done:" + label, "code changed": label, "instance changed": label}[tc]
			if got := fake.blockLabel("block:J"); got != want {
				t.Fatalf("label = %q, want %q (calls %q)", got, want, fake.calls())
			}
			switch tc {
			case "before rename":
				if !fake.called("do rename block:J " + label + " -> done:" + label + " code=-1 @I1") {
					t.Fatalf("calls %q, want the rename guarded by -1 on I1", fake.calls())
				}
			case "after rename", "instance changed":
				if fake.called("do rename") {
					t.Fatalf("calls %q, want no rename", fake.calls())
				}
			}
		})
	}
}
