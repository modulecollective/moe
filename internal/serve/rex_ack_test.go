package serve

import (
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestRexAcknowledgedFailureSurvivesRestarts(t *testing.T) {
	fake := newFakeRex(t)
	fake.addBlock("session:S", "block:B", "done:heartbeat:beta@I1", intp(1))
	fake.addBlock("session:S", "block:X", "shell", nil)
	fake.addBlock("session:S", "block:D", "done:other", intp(0))
	fake.nextBlocks("block:A")
	fake.autoExit(1)
	fake.setScreen("failure screen")
	root := t.TempDir()
	gate := &fakeHeartbeat{due: []string{DocketSubject}}
	var log syncBuf
	s := rexServer(t, fake, Options{Root: root, MoeBin: "/bin/true", Heartbeat: gate, Logger: &log})
	var notifications, exits atomic.Int32
	s.children.notify = func(string, error) { notifications.Add(1) }
	onExit := s.children.onExit
	s.children.onExit = func(id string, at time.Time, err error, tail string) { exits.Add(1); onExit(id, at, err, tail) }
	s.heartbeatTick()
	waitRexWorkers(t, testRex(s.children))
	c, ok := s.children.get("heartbeat:docket")
	if !ok || c.tail() != "failure screen" || s.heartbeat.fails[DocketSubject] != 1 || s.heartbeat.skip[DocketSubject] != 1 || !slices.Equal(gate.cleanList(), []bool{false}) {
		t.Fatalf("failure was not reported once: child %v, fails %v, skips %v, clean %v", c, s.heartbeat.fails, s.heartbeat.skip, gate.cleanList())
	}
	if fake.blockLabel("block:A") != "done:heartbeat:docket@I1" || fake.did("close") {
		t.Fatal("failed screen was not acknowledged and retained")
	}
	testRex(s.children).cancel()
	sentinel := rideRunPath(root, DocketSubject)
	if err := os.WriteFile(sentinel, []byte("sentinel\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	var restarted *server
	for range 2 {
		freshGate := &fakeHeartbeat{due: []string{DocketSubject}}
		restarted = rexServer(t, fake, Options{Root: root, MoeBin: "/bin/true", Heartbeat: freshGate, Logger: &log})
		restarted.children.notify = func(string, error) { notifications.Add(1) }
		exit := restarted.children.onExit
		restarted.children.onExit = func(id string, at time.Time, err error, tail string) { exits.Add(1); exit(id, at, err, tail) }
		before := fake.count("do inspect")
		if err := testRex(restarted.children).adopt(); err != nil {
			t.Fatal(err)
		}
		waitRexWorkers(t, testRex(restarted.children))
		if len(restarted.children.all) != 0 || fake.count("do inspect") != before || len(freshGate.rideEndedList()) != 0 || len(restarted.heartbeat.fails) != 0 || len(restarted.heartbeat.skip) != 0 {
			t.Fatal("restart adopted or accounted for an acknowledged screen")
		}
		if b, err := os.ReadFile(sentinel); err != nil || string(b) != "sentinel\n" {
			t.Fatalf("restart consumed emit sentinel: %q, %v", b, err)
		}
		if notifications.Load() != 1 || exits.Load() != 1 || strings.Count(log.String(), "child heartbeat:docket exited:") != 1 {
			t.Fatalf("completion replayed: notify %d, exit %d, log %q", notifications.Load(), exits.Load(), log.String())
		}
		if fake.blockLabel("block:A") != "done:heartbeat:docket@I1" {
			t.Fatal("restart discarded failed screen")
		}
	}
	// The latest server has no old child registry entry to help cleanup.
	fake.nextBlocks("block:NEW")
	fake.noAutoExit()
	restarted.heartbeatTick()
	waitFor(t, "replacement watcher", func() bool { return fake.called("do inspect session:S block:NEW") })
	if _, ok := fake.block("block:A"); ok || fake.blockLabel("block:B") != "done:heartbeat:beta@I1" || fake.blockLabel("block:X") != "shell" || fake.blockLabel("block:D") != "done:other" {
		t.Fatal("cleanup did not stay within the project's done namespace")
	}
	effects := fake.effects()
	closed := slices.Index(effects, "close block:A")
	run := slices.Index(effects, "launch block:NEW heartbeat:docket@I1")
	if closed < 0 || closed >= run || strings.Count(strings.Join(effects, "\n"), "close ") != 1 {
		t.Fatalf("retained screen not closed before replacement: %q", effects)
	}
	testRex(restarted.children).cancel()
	waitRexWorkers(t, testRex(restarted.children))
}

func TestRexAcknowledgedSuccessCloseFailure(t *testing.T) {
	for _, restart := range []bool{false, true} {
		name := "same serve"
		if restart {
			name = "fresh serve"
		}
		t.Run(name, func(t *testing.T) {
			prev := rexRetryDelay
			rexRetryDelay = 10 * time.Millisecond
			t.Cleanup(func() { rexRetryDelay = prev })
			fake := newFakeRex(t)
			fake.nextBlocks("block:A")
			fake.autoExit(0)
			fake.fail("do-close", 1)
			root := t.TempDir()
			gate := &fakeHeartbeat{due: []string{DocketSubject}}
			s := rexServer(t, fake, Options{Root: root, MoeBin: "/bin/true", Heartbeat: gate})
			var reports atomic.Int32
			s.children.notify = func(string, error) { reports.Add(1) }
			s.heartbeatTick()
			waitRexWorkers(t, testRex(s.children))
			if fake.blockLabel("block:A") != "done:heartbeat:docket@I1" || reports.Load() != 1 || !fake.called("do close block:A") {
				t.Fatal("success close failure left an unacknowledged result")
			}
			if restart {
				testRex(s.children).cancel()
				gate = &fakeHeartbeat{due: []string{DocketSubject}}
				s = rexServer(t, fake, Options{Root: root, MoeBin: "/bin/true", Heartbeat: gate})
				s.children.notify = func(string, error) { reports.Add(1) }
				if err := testRex(s.children).adopt(); err != nil {
					t.Fatal(err)
				}
				waitRexWorkers(t, testRex(s.children))
				if fake.count("do inspect") != 1 || reports.Load() != 1 {
					t.Fatal("success notification replayed on restart")
				}
			}
			before := fake.count("do close block:A")
			s.heartbeatTick()
			if fake.did("launch block:NEW") || fake.count("do close block:A") != before+1 {
				t.Fatal("failed cleanup did not hold replacement or was not deduplicated")
			}
			fake.fail("do-close", 0)
			fake.nextBlocks("block:NEW")
			fake.noAutoExit()
			s.heartbeatTick()
			if _, ok := fake.block("block:A"); ok || !fake.did("launch block:NEW") {
				t.Fatal("next launch did not clean up retained success")
			}
			testRex(s.children).cancel()
			waitRexWorkers(t, testRex(s.children))
		})
	}
}

func TestRexAcknowledgementFollowsHooksAndHoldsReplacement(t *testing.T) {
	fake := newFakeRex(t)
	fake.nextBlocks("block:A")
	fake.autoExit(1)
	fake.hold("do-rename")
	gate := &fakeHeartbeat{due: []string{DocketSubject}}
	s := rexServer(t, fake, Options{Root: t.TempDir(), MoeBin: "/bin/true", Heartbeat: gate})
	notifyEntered, exitEntered := make(chan struct{}), make(chan struct{})
	notifyRelease, exitRelease := make(chan struct{}), make(chan struct{})
	releaseNotify := sync.OnceFunc(func() { close(notifyRelease) })
	releaseExit := sync.OnceFunc(func() { close(exitRelease) })
	t.Cleanup(func() { releaseNotify(); releaseExit(); fake.release("do-rename") })
	var notifications, exits atomic.Int32
	s.children.notify = func(string, error) { notifications.Add(1); close(notifyEntered); <-notifyRelease }
	onExit := s.children.onExit
	s.children.onExit = func(id string, at time.Time, err error, tail string) {
		exits.Add(1)
		close(exitEntered)
		<-exitRelease
		onExit(id, at, err, tail)
	}
	s.heartbeatTick()
	c, _ := s.children.get("heartbeat:docket")
	assertHeld := func() {
		t.Helper()
		replacement, err := s.children.spawn("heartbeat:docket", "/bin/true", nil, s.opts.Root, io.Discard)
		if replacement != nil || err == nil || !strings.Contains(err.Error(), "completing") {
			t.Fatalf("pending retirement allowed replacement: %v, %v", replacement, err)
		}
		if current, _ := s.children.get("heartbeat:docket"); current != c || fake.count("do launch") != 1 || fake.did("close") {
			t.Fatal("replacement overtook retirement")
		}
	}
	waitFor(t, "notifier", func() bool {
		select {
		case <-notifyEntered:
			return true
		default:
			return false
		}
	})
	if fake.called("do rename") {
		t.Fatal("acknowledged before notification returned")
	}
	path := rideRunPath(s.opts.Root, DocketSubject)
	if err := os.WriteFile(path, []byte("sentinel\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	s.heartbeatTick() // completion is still held in the notifier
	s.heartbeatTick() // retirement must hold before clearing the emit file
	if body, err := os.ReadFile(path); err != nil || string(body) != "sentinel\n" {
		t.Fatalf("pending retirement cleared the old emit file: %q, %v", body, err)
	}
	assertHeld()
	releaseNotify()
	waitFor(t, "exit hook", func() bool {
		select {
		case <-exitEntered:
			return true
		default:
			return false
		}
	})
	if fake.called("do rename") {
		t.Fatal("acknowledged before exit hook returned")
	}
	assertHeld()
	releaseExit()
	waitFor(t, "held acknowledgement", func() bool { return fake.called("do rename") })
	assertHeld()
	fake.release("do-rename")
	waitRexWorkers(t, testRex(s.children))
	if notifications.Load() != 1 || exits.Load() != 1 || s.heartbeat.fails[DocketSubject] != 1 || fake.blockLabel("block:A") != "done:heartbeat:docket@I1" {
		t.Fatal("retirement lost or duplicated completion")
	}
}

func TestRexAcknowledgementRecovery(t *testing.T) {
	for _, mode := range []string{"retry", "lost reply", "shutdown", "manually closed", "notify error"} {
		t.Run(mode, func(t *testing.T) {
			oldDelay := rexRetryDelay
			rexRetryDelay = 10 * time.Millisecond
			t.Cleanup(func() { rexRetryDelay = oldDelay })
			fake := newFakeRex(t)
			fake.nextBlocks("block:A")
			fake.autoExit(1)
			if mode != "notify error" && mode != "manually closed" {
				fake.fail("do-rename", 1)
			}
			if mode == "lost reply" {
				fake.lost("do-rename")
			}
			gate := &fakeHeartbeat{due: []string{DocketSubject}}
			var log syncBuf
			opts := Options{Root: t.TempDir(), MoeBin: "/bin/true", Heartbeat: gate, Logger: &log}
			if mode == "notify error" {
				opts.NotifyURL = "://invalid"
			}
			s := rexServer(t, fake, opts)
			var reports atomic.Int32
			notify := s.children.notify
			s.children.notify = func(id string, err error) {
				reports.Add(1)
				if notify != nil {
					notify(id, err)
				}
			}
			if mode == "manually closed" {
				onExit := s.children.onExit
				s.children.onExit = func(id string, at time.Time, err error, tail string) {
					onExit(id, at, err, tail)
					fake.removeBlock("block:A")
				}
			}
			s.heartbeatTick()
			if mode == "retry" || mode == "shutdown" {
				waitFor(t, "acknowledgement retry", func() bool { return fake.count("do rename") >= 2 })
				if current, err := s.children.spawn("heartbeat:docket", "/bin/true", nil, s.opts.Root, io.Discard); err == nil || current != nil {
					t.Fatal("unacknowledged exit allowed replacement")
				}
				if mode == "retry" {
					fake.fail("do-rename", 0)
				} else {
					testRex(s.children).cancel()
				}
			}
			if mode == "lost reply" {
				waitFor(t, "readback", func() bool { return fake.count("do rename") >= 2 })
				fake.fail("do-rename", 0)
			}
			waitRexWorkers(t, testRex(s.children))
			if reports.Load() != 1 || !slices.Equal(gate.cleanList(), []bool{false}) || s.heartbeat.fails[DocketSubject] != 1 || s.heartbeat.skip[DocketSubject] != 1 {
				t.Fatalf("acknowledgement replayed completion: reports %d, clean %v, fails %v, skips %v", reports.Load(), gate.cleanList(), s.heartbeat.fails, s.heartbeat.skip)
			}
			want := "done:heartbeat:docket@I1"
			if mode == "shutdown" {
				want = "heartbeat:docket@I1"
			}
			if mode == "manually closed" {
				want = ""
			}
			if got := fake.blockLabel("block:A"); got != want {
				t.Fatalf("label %q; want %q", got, want)
			}
			if mode == "lost reply" && strings.Count(strings.Join(fake.effects(), "\n"), "rename block:A") != 1 {
				t.Fatalf("lost reply renamed twice: %q", fake.effects())
			}
			if mode == "notify error" && !strings.Contains(log.String(), "notify build request:") {
				t.Fatalf("notification did not attempt and fail: %q", log.String())
			}
			if mode == "shutdown" {
				calls := len(fake.calls())
				if _, err := s.children.spawn("heartbeat:docket", "/bin/true", nil, s.opts.Root, io.Discard); err == nil {
					t.Fatal("cancelled host allowed replacement")
				}
				if len(fake.calls()) != calls {
					t.Fatal("acknowledgement retry continued after join")
				}
			}
			if fake.did("close") {
				t.Fatal("failed or absent block was closed during retirement")
			}
		})
	}
}

// TestRexRetainedCleanupScope: a launch closes this project's reported
// screens from its own server instance, and nothing else: not another
// project's, not a live job's, and not a screen from another instance or
// from before instances were recorded, even with the same project.
func TestRexRetainedCleanupScope(t *testing.T) {
	for _, lostReply := range []bool{false, true} {
		name := "close succeeds"
		if lostReply {
			name = "closed despite error"
		}
		t.Run(name, func(t *testing.T) {
			prev := rexRetryDelay
			rexRetryDelay = 10 * time.Millisecond
			t.Cleanup(func() { rexRetryDelay = prev })
			fake := newFakeRex(t)
			fake.addBlock("session:S", "block:A1", "done:heartbeat:docket@I1", intp(1))
			fake.addBlock("session:S", "block:A2", "done:heartbeat:docket@I1", intp(0))
			fake.addBlock("session:S", "block:OLDGEN", "done:heartbeat:docket@I0", nil)
			fake.addBlock("session:S", "block:LEGACY", "done:heartbeat:docket", nil)
			fake.addBlock("session:S", "block:OTHER", "done:heartbeat:alpha-other@I1", intp(0))
			fake.addBlock("session:S", "block:LIVE", "heartbeat:beta@I1", nil)
			fake.addBlock("session:S", "block:B", "done:heartbeat:beta@I1", intp(0))
			fake.nextBlocks("block:NEW")
			if lostReply {
				fake.fail("do-close", 1)
				fake.lost("do-close")
			}
			s := rexServer(t, fake, Options{Root: t.TempDir(), MoeBin: "/bin/true"})
			if lostReply {
				if _, err := s.children.spawn("heartbeat:docket", "/bin/true", nil, s.opts.Root, io.Discard); err == nil {
					t.Fatal("a lost close reply was taken as a close")
				}
				fake.fail("do-close", 0)
			}
			if _, err := s.children.spawn("heartbeat:docket", "/bin/true", nil, s.opts.Root, io.Discard); err != nil {
				t.Fatal(err)
			}
			if _, ok := fake.block("block:A1"); ok {
				t.Fatal("cleanup did not close all project results")
			}
			if _, ok := fake.block("block:A2"); ok {
				t.Fatal("cleanup did not close all project results")
			}
			for _, block := range []string{"block:OLDGEN", "block:LEGACY", "block:OTHER", "block:LIVE", "block:B"} {
				if _, ok := fake.block(block); !ok {
					t.Fatalf("cleanup closed %s", block)
				}
			}
			effects := fake.effects()
			if n := len(effects); n < 3 || effects[n-1] != "launch block:NEW heartbeat:docket@I1" {
				t.Fatalf("launch overtook cleanup: %q", effects)
			}
			testRex(s.children).cancel()
			waitRexWorkers(t, testRex(s.children))
		})
	}
}

func TestRexRetainedCleanupRequiresReadableListing(t *testing.T) {
	for _, tc := range []struct {
		name, out string
		status    int
	}{
		{"unreadable listing", "", 1},
		{"malformed reply", "{", 0},
		{"missing count", `{"instance":"I1","blocks":[]}`, 0},
		{"count disagrees", `{"instance":"I1","count":2,"blocks":[{"block_id":"block:A","label":"x"}]}`, 0},
		{"object with blocks", `{"instance":"I1","count":1,"blocks":{}}`, 0},
		{"unknown field", `{"instance":"I1","count":0,"blocks":{},"extra":1}`, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fake := newFakeRex(t)
			fake.reply("do-list", tc.out, tc.status)
			s := rexServer(t, fake, Options{Root: t.TempDir(), MoeBin: "/bin/true"})
			if c, err := s.children.spawn("heartbeat:docket", "/bin/true", nil, s.opts.Root, io.Discard); c != nil || err == nil {
				t.Fatal("uncertain listing allowed launch")
			}
			if len(fake.effects()) != 0 {
				t.Fatalf("uncertain listing mutated Rex: %q", fake.effects())
			}
		})
	}
}

// TestRexLegacyHeartbeatHoldsTheSlot: an active heartbeat block labelled
// before instances were recorded, or by another instance, may be a
// restored shell or the original job; serve cannot tell. It holds the
// automatic slot visibly and is never observed, acknowledged, closed or
// replaced, and its exit reaches no hook.
func TestRexLegacyHeartbeatHoldsTheSlot(t *testing.T) {
	for _, label := range []string{"heartbeat:docket", "heartbeat:docket@I0"} {
		t.Run(label, func(t *testing.T) {
			fake := newFakeRex(t)
			fake.addBlock("session:S", "block:LEGACY", label, intp(0))
			gate := &fakeHeartbeat{due: []string{DocketSubject}}
			var notifications atomic.Int32
			root := t.TempDir()
			if err := os.MkdirAll(filepath.Join(root, ".moe"), 0o755); err != nil {
				t.Fatal(err)
			}
			s := rexServer(t, fake, Options{Root: root, MoeBin: "/bin/true", Heartbeat: gate})
			s.children.notify = func(string, error) { notifications.Add(1) }
			if err := os.WriteFile(rideRunPath(root, DocketSubject), []byte("sentinel\n"), 0o644); err != nil {
				t.Fatal(err)
			}
			if err := testRex(s.children).adopt(); err != nil {
				t.Fatal(err)
			}
			s.heartbeatTick()
			waitRexWorkers(t, testRex(s.children))
			if len(fake.effects()) != 0 || fake.called("do inspect") || fake.called("wait") || len(gate.rideEndedList()) != 0 || notifications.Load() != 0 || len(s.heartbeat.fails) != 0 {
				t.Fatalf("legacy block was observed or touched: calls %q, effects %q", fake.calls(), fake.effects())
			}
			if body, err := os.ReadFile(rideRunPath(root, DocketSubject)); err != nil || string(body) != "sentinel\n" {
				t.Fatalf("hold consumed the emit file: %q, %v", body, err)
			}
			if lines := tickLines(s); len(lines) != 1 || !strings.Contains(lines[0], "block:LEGACY") || !strings.Contains(lines[0], "held") {
				t.Errorf("tick lines = %q, want the hold named", lines)
			}
			if c, err := s.children.spawn("heartbeat:docket", "/bin/true", nil, root, io.Discard); c != nil || err == nil {
				t.Fatal("held slot allowed a replacement")
			}
			testRex(s.children).cancel()
		})
	}
}
