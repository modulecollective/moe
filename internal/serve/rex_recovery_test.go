package serve

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

// TestRexSessionCheck: the recorded session is replaced only when the
// answering instance's own reply proves it absent; an unusable reply is
// no evidence either way.
func TestRexSessionCheck(t *testing.T) {
	for _, tc := range []struct {
		name    string
		reply   string
		status  int
		replace bool
		wantErr bool
	}{
		{"present", `{"instance":"I1"}`, 0, false, false},
		{"absent", `{"instance":"I1","absent":true}`, 0, true, false},
		{"unreachable", "", 1, false, true},
		{"malformed", "{", 0, false, true},
		{"no instance", `{"absent":true}`, 0, false, true},
		{"unknown field", `{"instance":"I1","absent":true,"sessions":[]}`, 0, false, true},
		{"absent elsewhere", `{"instance":"I2","absent":true}`, 0, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fake := newFakeRex(t)
			fake.reply("do-session", tc.reply, tc.status)
			fake.nextSessions("session:NEW")
			h := newRexHost(fake.bin, t.TempDir(), io.Discard)
			t.Cleanup(h.cancel)
			h.session = "session:S"
			_, session, err := h.prepare()
			if (err != nil) != tc.wantErr || fake.did("create") != tc.replace {
				t.Fatalf("prepare = %q, %v; effects %q", session, err, fake.effects())
			}
			if !tc.replace && h.sessionID() != "session:S" {
				t.Fatalf("session replaced without proof: %q", h.sessionID())
			}
		})
	}
	// Against the model: another session with the same label is not ours.
	fake := newFakeRex(t)
	fake.dropSession("session:S")
	fake.update(func(s *fakeRexState) { s.Sessions = append(s.Sessions, "session:OTHER", "session:S2") })
	fake.nextSessions("session:NEW")
	h := newRexHost(fake.bin, t.TempDir(), io.Discard)
	t.Cleanup(h.cancel)
	h.session = "session:S"
	if _, session, err := h.prepare(); err != nil || session != "session:NEW" {
		t.Fatalf("prepare = %q, %v; want a replacement for the absent session", session, err)
	}
}

func TestRexHeartbeatRecoversKilledSession(t *testing.T) {
	for _, tc := range []struct {
		name string
		live bool
	}{
		{"killed while live", true},
		{"killed with retained failure", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			prev := rexRetryDelay
			rexRetryDelay = 10 * time.Millisecond
			t.Cleanup(func() { rexRetryDelay = prev })
			fake := newFakeRex(t)
			fake.nextBlocks("block:B1")
			moe, localArgv := argvRecorder(t, 0)
			gate := &fakeHeartbeat{due: []string{DocketSubject}}
			var log syncBuf
			s := rexServer(t, fake, Options{Addr: "127.0.0.1:0", Root: t.TempDir(), MoeBin: moe, Heartbeat: gate, Logger: &log})

			s.heartbeatTick()
			first, ok := s.children.get("heartbeat:docket")
			if !ok {
				t.Fatal("initial ride was not registered")
			}
			waitFor(t, "live watcher", func() bool { return fake.called("wait --json --for 30s -s session:S block:B1") })
			before := len(fake.effects())
			s.heartbeatTick()
			if len(fake.effects()) != before {
				t.Fatalf("single-flight dispatched beside live ride: %q", fake.effects())
			}

			if tc.live {
				fake.dropSession("session:S")
			} else {
				fake.exit("block:B1", 1)
			}
			waitFor(t, "first ride completion", func() bool { return len(gate.rideEndedList()) == 1 })
			waitRexWorkers(t, testRex(s.children))
			if tc.live && !errors.Is(first.exitErr, errRexBlockGone) {
				t.Fatalf("killed ride exit = %v", first.exitErr)
			}
			if !tc.live {
				fake.dropSession("session:S")
			}
			if gate.cleanList()[0] {
				t.Fatal("killed/failed ride was acknowledged as clean")
			}
			waitFor(t, "failure backoff", func() bool {
				s.heartbeat.mu.Lock()
				defer s.heartbeat.mu.Unlock()
				return s.heartbeat.skip[DocketSubject] == 1
			})
			before = len(fake.calls())
			s.heartbeatTick()
			if len(fake.calls()) != before {
				t.Fatalf("recovery bypassed cool-off: %q", fake.calls())
			}

			// During an outage the retained handle must still hold
			// dispatch. Only a later valid reply licenses recovery.
			fake.fail("do-session", 1)
			fake.fail("do-list", 1)
			s.heartbeatTick()
			if fake.did("create") || fake.count("do launch") != 1 || len(gate.rideEndedList()) != 1 {
				t.Fatalf("outage dispatched replacement: %q", fake.effects())
			}

			fake.fail("do-session", 0)
			fake.fail("do-list", 0)
			fake.nextSessions("session:NEW")
			fake.nextBlocks("block:B2", "block:B3")
			fake.autoExit(1)
			s.heartbeatTick()
			recovered, ok := s.children.get("heartbeat:docket")
			if !ok || recovered == first || testBlock(s.children, recovered) != "block:B2" {
				t.Fatalf("replacement ride = %#v", recovered)
			}
			waitFor(t, "recovered ride completion", func() bool { return len(gate.rideEndedList()) == 2 })
			waitRexWorkers(t, testRex(s.children))
			if body, err := os.ReadFile(rexSessionPath(s.opts.Root)); err != nil || string(body) != "session:NEW\n" {
				t.Fatalf("replacement session file = %q, %v", body, err)
			}

			// Another ordinary ride uses the replacement session.
			waitFor(t, "second failure backoff", func() bool {
				s.heartbeat.mu.Lock()
				defer s.heartbeat.mu.Unlock()
				return s.heartbeat.fails[DocketSubject] == 2
			})
			s.heartbeat.record(DocketSubject, false)
			s.heartbeatTick()
			waitFor(t, "third ride completion", func() bool { return len(gate.rideEndedList()) == 3 })
			waitRexWorkers(t, testRex(s.children))
			creates := 0
			for _, e := range fake.effects() {
				if strings.HasPrefix(e, "create ") {
					creates++
				}
				// The session serve replaced is the ride's; nothing else
				// is launched into it.
				if strings.HasPrefix(e, "launch ") && !strings.HasSuffix(e, " heartbeat:docket@I1") {
					t.Fatalf("rex launched %q beside the ride", e)
				}
			}
			if b, _ := fake.block("block:B3"); creates != 1 || localArgv() != "" || b.Session != "session:NEW" {
				t.Fatalf("creates = %d, local argv = %q; effects = %q", creates, localArgv(), fake.effects())
			}
		})
	}
}

// TestRexLaunchRecoversMissingSession: a heartbeat whose session its
// instance proves gone — before preflight or between preflight and the
// listing — creates one replacement and runs there; later launches reuse
// it.
func TestRexLaunchRecoversMissingSession(t *testing.T) {
	for _, race := range []bool{false, true} {
		t.Run(map[bool]string{false: "at preflight", true: "after preflight"}[race], func(t *testing.T) {
			fake := newFakeRex(t)
			if race {
				fake.reply("do-list@session:S", `{"instance":"I1","absent":true}`, 0)
			} else {
				fake.dropSession("session:S")
			}
			fake.update(func(s *fakeRexState) { s.Sessions = append(s.Sessions, "session:OTHER") })
			fake.nextSessions("session:NEW")
			fake.nextBlocks("block:B1", "block:B2")
			root := t.TempDir()
			cs := newChildren()
			h := newRexHost(fake.bin, root, io.Discard)
			installTestRex(cs, h)
			t.Cleanup(func() { h.cancel(); waitRexWorkers(t, h) })
			h.session = "session:S"
			c, err := cs.spawn("heartbeat:docket", "/bin/echo", []string{"two words"}, root, io.Discard)
			if err != nil || testBlock(cs, c) != "block:B1" {
				t.Fatalf("spawn = %v, %v", c, err)
			}
			if b, _ := fake.block("block:B1"); b.Session != "session:NEW" || b.Argv[len(b.Argv)-1] != "two words" {
				t.Fatalf("launched block = %+v", b)
			}
			body, err := os.ReadFile(rexSessionPath(root))
			if err != nil || string(body) != "session:NEW\n" || h.sessionID() != "session:NEW" {
				t.Fatalf("session = %q, file = %q, err = %v", h.sessionID(), body, err)
			}
			if c, err := cs.spawn("heartbeat:beta", "/bin/echo", nil, root, io.Discard); err != nil || testBlock(cs, c) != "block:B2" {
				t.Fatalf("later spawn = %v, %v", c, err)
			}
			if b, _ := fake.block("block:B2"); b.Session != "session:NEW" || fake.count("do create") != 1 {
				t.Errorf("later launch did not use the replacement: %q", fake.calls())
			}
		})
	}
}

func TestRexLaunchUncertaintyPreservesSession(t *testing.T) {
	for _, tc := range []struct {
		name  string
		setup func(*fakeRex)
	}{
		{"lost reply, unreadable readback", func(f *fakeRex) { f.fail("do-launch", 1); f.fail("do-list@session:S", 1) }},
		{"failed launch, no label", func(f *fakeRex) { f.fail("do-launch", 1) }},
		{"malformed successful launch", func(f *fakeRex) { f.reply("do-launch", `{"instance":"I1"}`, 0) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fake := newFakeRex(t)
			tc.setup(fake)
			root := t.TempDir()
			if err := os.MkdirAll(filepath.Dir(rexSessionPath(root)), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(rexSessionPath(root), []byte("session:S\n"), 0o644); err != nil {
				t.Fatal(err)
			}
			cs := newChildren()
			h := newRexHost(fake.bin, root, io.Discard)
			installTestRex(cs, h)
			t.Cleanup(h.cancel)
			h.session = "session:S"
			if c, err := cs.spawn("heartbeat:docket", "/bin/true", nil, root, io.Discard); err == nil || c != nil {
				t.Fatalf("spawn = %v, %v; want unresolved", c, err)
			}
			body, err := os.ReadFile(rexSessionPath(root))
			if err != nil || string(body) != "session:S\n" || h.sessionID() != "session:S" || fake.did("create") {
				t.Fatalf("session = %q, file = %q, err = %v, calls = %q", h.sessionID(), body, err, fake.calls())
			}
		})
	}
}

func TestRexRecoveryCreationFailureIsBounded(t *testing.T) {
	fake := newFakeRex(t)
	fake.dropSession("session:S")
	fake.fail("do-create", 1)
	cs := newChildren()
	installTestRex(cs, newRexHost(fake.bin, t.TempDir(), io.Discard))
	t.Cleanup(func() { testRex(cs).cancel(); waitRexWorkers(t, testRex(cs)) })
	testRex(cs).session = "session:S"
	c, err := cs.spawn("heartbeat:docket", "/bin/true", nil, testRex(cs).root, io.Discard)
	if c != nil || err == nil || testRex(cs).sessionID() != "session:S" {
		t.Fatalf("spawn = %v, %v, session = %q", c, err, testRex(cs).sessionID())
	}
	if _, ok := cs.get("heartbeat:docket"); ok {
		t.Fatal("registered a phantom child")
	}
	if got := fake.calls(); !slices.Equal(got, []string{"do status", "do session session:S @I1", "do create moe @I1"}) {
		t.Fatalf("calls = %q; want status, session check and one creation", got)
	}
	// A watcher that had not observed the disappearance can still
	// finish after the failed replacement rather than retry forever.
	if _, err := testRex(cs).waitExit(rexJob{instance: "I1", session: "session:S", block: "block:old-live", id: "heartbeat:docket", label: "heartbeat:docket@I1"}); !errors.Is(err, errRexBlockGone) {
		t.Fatalf("old watcher after failed replacement = %v", err)
	}
}

func TestRexWaitMissingSessionAndOutage(t *testing.T) {
	for _, tc := range []struct {
		name  string
		setup func(*fakeRex)
		gone  bool
	}{
		{"session gone", func(f *fakeRex) { f.dropSession("session:S") }, true},
		{"block gone", func(f *fakeRex) {}, true},
		{"running", func(f *fakeRex) { f.addBlock("session:S", "block:B1", "heartbeat:docket@I1", nil) }, false},
		{"outage", func(f *fakeRex) { f.fail("do-inspect", 1) }, false},
		{"invalid reply", func(f *fakeRex) { f.reply("do-inspect", "{}", 0) }, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			prev, prevBound := rexRetryDelay, rexWaitBound
			rexRetryDelay, rexWaitBound = 10*time.Millisecond, 50*time.Millisecond
			t.Cleanup(func() { rexRetryDelay, rexWaitBound = prev, prevBound })
			fake := newFakeRex(t)
			tc.setup(fake)
			h := newRexHost(fake.bin, t.TempDir(), io.Discard)
			h.session = "session:S"
			result := make(chan error, 1)
			joined := make(chan struct{})
			go func() {
				defer close(joined)
				_, err := h.waitExit(rexJob{instance: "I1", session: "session:S", block: "block:B1", id: "heartbeat:docket", label: "heartbeat:docket@I1"})
				result <- err
			}()
			t.Cleanup(func() { h.cancel(); <-joined })
			if tc.gone {
				waitFor(t, "vanished watcher", func() bool { return len(result) == 1 })
				if err := <-result; !errors.Is(err, errRexBlockGone) {
					t.Fatalf("wait = %v; want vanished block", err)
				}
			} else {
				waitFor(t, "repeated reads", func() bool { return fake.count("do inspect") >= 2 })
				h.cancel()
				waitFor(t, "cancelled watcher", func() bool { return len(result) == 1 })
				if err := <-result; !errors.Is(err, context.Canceled) {
					t.Fatalf("wait = %v; want uncertainty held until cancellation", err)
				}
			}
			if h.sessionID() != "session:S" || len(fake.effects()) != 0 {
				t.Fatalf("watcher changed identity: %q, %q", h.sessionID(), fake.effects())
			}
		})
	}
}
