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
	"unicode/utf8"
)

// An armed test serve discovers its host. On a box running a real Rex
// server that would launch real blocks, so discovery looks for a name
// that never resolves; the Rex tests point it at a fake (useRexBin).
func init() { rexBin = "moe-test-no-rex" }

// rexServer is a test server whose children are hosted by fake, in a
// session that already exists.
func rexServer(t *testing.T, fake *fakeRex, opts Options) *server {
	t.Helper()
	s := newTestServer(t, opts)
	h := newRexHost(fake.bin, opts.Root, opts.Logger)
	h.session = "session:S"
	installTestRex(s.children, h)
	return s
}

// TestRexLaunchArgvIsExact pins the one launch that puts a ride in Rex:
// the block is labelled with the child id and the server instance it was
// launched on (which is how a restarted serve finds it and knows it is the
// same job), kept open so its status and screen survive the exit, not
// focused, started in the root, and the ride's own argv reaches moe whole
// behind an env prefix carrying the variables serve adds: the serve
// handshake and the launch origin a run endpoint reports.
func TestRexLaunchArgvIsExact(t *testing.T) {
	prevStamp := serveLaunchStamp
	serveLaunchStamp = "7@2026-11-12T00:00:00Z"
	t.Cleanup(func() { serveLaunchStamp = prevStamp })
	t.Setenv("MOE_HOME", "/wrong/root")
	fake := newFakeRex(t)
	fake.nextBlocks("block:B1")
	fake.autoExit(0)
	moe, _ := argvRecorder(t, 0)
	root := t.TempDir()
	gate := &fakeHeartbeat{due: []string{DocketSubject}}
	s := rexServer(t, fake, Options{Addr: "127.0.0.1:0", Root: root, MoeBin: moe, Heartbeat: gate})

	s.heartbeatTick()
	waitFor(t, "the ride to be recorded", func() bool { return len(gate.rideEndedList()) == 1 })

	want := "do launch session:S heartbeat:docket@I1 --cwd " + root +
		" -- /usr/bin/env MOE_HOME=" + root + " MOE_SERVE_AGENT=1 MOE_LAUNCH_HOST=rex MOE_SERVE_LAUNCH=heartbeat:docket/7@2026-11-12T00:00:00Z " + moe +
		" docket ride --emit-run " + rideRunPath(root, DocketSubject) + " @I1"
	calls := fake.calls()
	if len(calls) < 4 || calls[0] != "do status" || calls[1] != "do session session:S @I1" || calls[2] != "do list session:S @I1" || calls[3] != want {
		t.Errorf("rex calls = %q\nwant status, session check, cleanup listing then %q", calls, want)
	}
	if b, _ := fake.block("block:B1"); !slices.Equal(b.Argv[len(b.Argv)-3:], []string{"ride", "--emit-run", rideRunPath(root, DocketSubject)}) || b.Cwd != root {
		t.Errorf("launched block = %+v, want argv and cwd as data", b)
	}
}

// TestRexExitReachesTheGate: the exit the job's own instance reports is
// the ride's result, so a clean block reads as a clean ride and a failed
// one as a failure — and only the clean one is consumed by closing its
// block.
func TestRexExitReachesTheGate(t *testing.T) {
	for _, tc := range []struct {
		code      int
		wantClean bool
	}{{0, true}, {1, false}} {
		fake := newFakeRex(t)
		fake.nextBlocks("block:B1")
		fake.autoExit(tc.code)
		fake.setScreen("the last screen")
		moe, _ := argvRecorder(t, 0)
		gate := &fakeHeartbeat{due: []string{DocketSubject}}
		s := rexServer(t, fake, Options{Addr: "127.0.0.1:0", Root: t.TempDir(), MoeBin: moe, Heartbeat: gate})

		s.heartbeatTick()
		waitFor(t, "the ride to be recorded", func() bool { return len(gate.rideEndedList()) == 1 })
		if got := gate.cleanList()[0]; got != tc.wantClean {
			t.Errorf("exit %d: RideEnded clean = %v, want %v", tc.code, got, tc.wantClean)
		}
		c, _ := s.children.get(heartbeatChildPrefix + DocketSubject)
		if got := c.tail(); !strings.Contains(got, "the last screen") {
			t.Errorf("exit %d: tail = %q, want the captured screen", tc.code, got)
		}
		if tc.wantClean {
			waitFor(t, "the clean block to close", func() bool { return fake.did("close block:B1") })
		} else {
			waitRexWorkers(t, testRex(s.children))
			if fake.did("close") || fake.blockLabel("block:B1") != "done:heartbeat:docket@I1" {
				t.Errorf("exit %d: effects %q, want the failed block renamed and kept for the operator", tc.code, fake.effects())
			}
		}
	}
}

// TestRexWaitIsOnlyAWakeup: neither a wait payload nor a wait failure is
// an exit. Only the guarded process read reports one, so a wait that
// claims an exit while the job still runs changes nothing, and a dropped
// wait is followed by another read.
func TestRexWaitIsOnlyAWakeup(t *testing.T) {
	prev := rexRetryDelay
	rexRetryDelay = 10 * time.Millisecond
	t.Cleanup(func() { rexRetryDelay = prev })
	fake := newFakeRex(t)
	fake.nextBlocks("block:B1")
	fake.reply("wait", `{"exit_code":0}`, 0)
	moe, _ := argvRecorder(t, 0)
	gate := &fakeHeartbeat{due: []string{DocketSubject}}
	s := rexServer(t, fake, Options{Addr: "127.0.0.1:0", Root: t.TempDir(), MoeBin: moe, Heartbeat: gate})

	s.heartbeatTick()
	waitFor(t, "several reads", func() bool { return fake.count("do inspect session:S block:B1 @I1") >= 3 })
	if len(gate.rideEndedList()) != 0 {
		t.Fatal("a wait payload was taken as the exit")
	}
	fake.reply("wait", "", 1)
	fake.exit("block:B1", 0)
	waitFor(t, "the ride to be recorded", func() bool { return len(gate.rideEndedList()) == 1 })
	if !gate.cleanList()[0] {
		t.Error("RideEnded clean = false, want the process read's exit 0")
	}
}

// TestRexQuickWaitIsPaced: a wait that returns at once while the guarded
// read shows no exit must not spin the watcher, whatever the wait said. A
// code the read rejects is the real case: Rex's wait returns at once every
// time for a block that has one. The watcher reads once more after a quick
// wait, then sleeps rexRetryDelay before each later read, and names a
// rejected exit once.
func TestRexQuickWaitIsPaced(t *testing.T) {
	for _, tc := range []struct {
		name    string
		arrange func(*fakeRex)
		logged  int
	}{
		{"rejected code", func(f *fakeRex) { f.autoExit(-2) }, 1},
		{"payload, status 0", func(f *fakeRex) { f.reply("wait", `{"exit_code":0}`, 0) }, 0},
		{"signal payload, status 1", func(f *fakeRex) { f.reply("wait", `{"exit_code":-1,"error":"signal: killed"}`, 1) }, 0},
		{"empty, status 1", func(f *fakeRex) { f.reply("wait", "", 1) }, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			prev := rexRetryDelay
			rexRetryDelay = 500 * time.Millisecond
			t.Cleanup(func() { rexRetryDelay = prev })
			fake := newFakeRex(t)
			fake.nextBlocks("block:B1")
			tc.arrange(fake)
			moe, _ := argvRecorder(t, 0)
			gate := &fakeHeartbeat{due: []string{DocketSubject}}
			var log syncBuf
			s := rexServer(t, fake, Options{Addr: "127.0.0.1:0", Root: t.TempDir(), MoeBin: moe, Heartbeat: gate, Logger: &log})

			s.heartbeatTick()
			waitFor(t, "the first read", func() bool { return fake.count("do inspect session:S block:B1 @I1") >= 1 })
			time.Sleep(1600 * time.Millisecond)
			// Reads at about 0, 0, 0.5, 1.0 and 1.5 s; unpaced it is ~80 a second.
			if n := fake.count("do inspect session:S block:B1 @I1"); n < 3 || n > 7 {
				t.Errorf("%d reads in 1.6 s, want 3–7 (one at once, then one per rexRetryDelay)", n)
			}
			if n := fake.count("wait"); n > 7 {
				t.Errorf("%d waits in 1.6 s, want at most 7", n)
			}
			if len(gate.rideEndedList()) != 0 {
				t.Error("a quick wait was taken as an exit")
			}
			if got := strings.Count(log.String(), "reports exit_code -2"); got != tc.logged {
				t.Errorf("log names the rejected exit %d times, want %d:\n%s", got, tc.logged, log.String())
			}
			if fake.called("do capture") || fake.called("do rename") || fake.called("do close") {
				t.Errorf("rex calls = %q, want no mutation without an exit", fake.calls())
			}
			testRex(s.children).cancel()
			waitRexWorkers(t, testRex(s.children))
		})
	}
}

// TestRexExitEvidenceIsStrict: only an explicit integer exit in 0–255, or
// Rex's -1 for an exit without a code, is an exit; a missing, null, other
// negative or fractional code is none, and the reason never classifies.
func TestRexExitEvidenceIsStrict(t *testing.T) {
	reason := func(s string) *string { return &s }
	for _, tc := range []struct {
		raw    string
		why    *string
		code   int
		exited bool
		err    string
	}{
		{``, nil, 0, false, ""}, {`null`, nil, 0, false, ""}, {`-2`, nil, 0, false, ""}, {`256`, nil, 0, false, ""},
		{`1.5`, nil, 0, false, ""}, {`-1.0`, nil, 0, false, ""}, {`"0"`, nil, 0, false, ""}, {`"-1"`, nil, 0, false, ""},
		{``, reason("signal: killed"), 0, false, ""}, {`-2`, reason("signal: killed"), 0, false, ""},
		{`0`, nil, 0, true, ""}, {`0`, reason("signal: killed"), 0, true, ""}, {`17`, nil, 17, true, "exit status 17"},
		{`137`, reason("exit status 137"), 137, true, "exit status 137"}, {`255`, nil, 255, true, "exit status 255"},
		{`-1`, nil, -1, true, "Rex job exited without a code"},
		{`-1`, reason(""), -1, true, "Rex job exited without a code"},
		{`-1`, reason("signal: killed"), -1, true, "Rex job exited without a code: signal: killed"},
		{`-1`, reason("not a signal at all"), -1, true, "Rex job exited without a code: not a signal at all"},
		{`-1`, reason("  signal: terminated\nand more\x1b[31m"), -1, true, "Rex job exited without a code: signal: terminated"},
		{`-1`, reason("a\tb\x07c"), -1, true, "Rex job exited without a code: a bc"},
	} {
		out, exited := rexReply{ExitCode: []byte(tc.raw), ExitError: tc.why}.exit()
		if out.code != tc.code || exited != tc.exited {
			t.Errorf("exit(%q, %v) = %d, %t; want %d, %t", tc.raw, tc.why, out.code, exited, tc.code, tc.exited)
		}
		got := ""
		if err := out.err(); err != nil {
			got = err.Error()
		}
		if exited && got != tc.err {
			t.Errorf("exit(%q) error = %q, want %q", tc.raw, got, tc.err)
		}
	}
	long := strings.Repeat("é", 200)
	out, _ := rexReply{ExitCode: []byte(`-1`), ExitError: &long}.exit()
	if len(out.reason) > rexReasonLimit+len("…") || !utf8.ValidString(out.reason) || !strings.HasSuffix(out.reason, "…") {
		t.Errorf("long reason = %d bytes %q, want at most %d, valid UTF-8, marked as cut", len(out.reason), out.reason, rexReasonLimit)
	}
	var withCode interface{ ExitCode() int }
	if errors.As(out.err(), &withCode) || quotaDeferred(out.err()) {
		t.Error("an exit without a code carries a status")
	}
}

// TestRexCaptureFailureKeepsTheExit: the tail is a courtesy; the exit is
// the result.
func TestRexCaptureFailureKeepsTheExit(t *testing.T) {
	fake := newFakeRex(t)
	fake.nextBlocks("block:B1")
	fake.autoExit(1)
	fake.fail("do-capture", 1)
	moe, _ := argvRecorder(t, 0)
	gate := &fakeHeartbeat{due: []string{DocketSubject}}
	s := rexServer(t, fake, Options{Addr: "127.0.0.1:0", Root: t.TempDir(), MoeBin: moe, Heartbeat: gate})

	s.heartbeatTick()
	waitFor(t, "the ride to be recorded", func() bool { return len(gate.rideEndedList()) == 1 })
	if gate.cleanList()[0] {
		t.Error("RideEnded clean = true, want the known exit 1")
	}
}

// TestRexUnresolvedLaunch: a launch that errors may still have created
// the block. The one block carrying the label on the same instance and
// session is this launch; no match means nothing this tick — and above
// all nothing local.
func TestRexUnresolvedLaunch(t *testing.T) {
	t.Run("label found", func(t *testing.T) {
		fake := newFakeRex(t)
		fake.nextBlocks("block:B9")
		fake.autoExit(0)
		fake.fail("do-launch", 1)
		fake.lost("do-launch")
		moe, argv := argvRecorder(t, 0)
		gate := &fakeHeartbeat{due: []string{DocketSubject}}
		s := rexServer(t, fake, Options{Addr: "127.0.0.1:0", Root: t.TempDir(), MoeBin: moe, Heartbeat: gate})

		s.heartbeatTick()
		waitFor(t, "the ride to be recorded", func() bool { return len(gate.rideEndedList()) == 1 })
		if !fake.called("do inspect session:S block:B9 @I1") {
			t.Errorf("rex calls = %q, want the found block watched", fake.calls())
		}
		if argv() != "" {
			t.Errorf("moe ran locally: %q", argv())
		}
		if fake.did("create") || testRex(s.children).sessionID() != "session:S" {
			t.Errorf("unresolved launch replaced its session: %q", fake.effects())
		}
	})
	t.Run("no match", func(t *testing.T) {
		fake := newFakeRex(t)
		fake.fail("do-launch", 1)
		fake.addBlock("session:S", "block:X", "shell", nil)
		moe, argv := argvRecorder(t, 0)
		gate := &fakeHeartbeat{due: []string{DocketSubject}}
		s := rexServer(t, fake, Options{Addr: "127.0.0.1:0", Root: t.TempDir(), MoeBin: moe, Heartbeat: gate})

		s.heartbeatTick()
		if _, ok := s.children.get(heartbeatChildPrefix + DocketSubject); ok {
			t.Error("a child was registered for a launch nobody can find")
		}
		if fake.called("do inspect") || fake.called("wait") {
			t.Errorf("rex calls = %q, want nothing watched", fake.calls())
		}
		time.Sleep(50 * time.Millisecond)
		if argv() != "" {
			t.Errorf("moe ran locally: %q", argv())
		}
	})
}

// TestRexRetention: a failed block stays for the operator to read, and
// the next launch of that project is what closes it — before launching,
// so the label is never on two blocks at once.
func TestRexRetention(t *testing.T) {
	fake := newFakeRex(t)
	fake.nextBlocks("block:B1", "block:B2")
	fake.autoExit(1)
	moe, _ := argvRecorder(t, 0)
	gate := &fakeHeartbeat{due: []string{DocketSubject}}
	s := rexServer(t, fake, Options{Addr: "127.0.0.1:0", Root: t.TempDir(), MoeBin: moe, Heartbeat: gate})

	s.heartbeatTick()
	waitFor(t, "the first ride", func() bool { return len(gate.rideEndedList()) == 1 })
	waitRexWorkers(t, testRex(s.children))
	if fake.did("close") {
		t.Fatal("failed block closed on exit")
	}

	fake.autoExit(0)
	s.heartbeat.record(DocketSubject, false) // spend the cool-off the failure earned
	s.heartbeatTick()
	waitFor(t, "the second ride", func() bool { return len(gate.rideEndedList()) == 2 })
	waitFor(t, "the clean block to close", func() bool { return fake.did("close block:B2") })

	want := []string{"launch block:B1 heartbeat:docket@I1", "rename block:B1 done:heartbeat:docket@I1", "close block:B1", "launch block:B2 heartbeat:docket@I1", "rename block:B2 done:heartbeat:docket@I1", "close block:B2"}
	if got := fake.effects(); !slices.Equal(got, want) {
		t.Errorf("effects = %q\nwant %q", got, want)
	}
}

// TestRexKeptBlockGoneDoesNotWedge covers a kept failed block that is no
// longer there when the next launch comes to close it: the operator read
// the screen and closed it, or it went with its session. Its instance
// proves it absent, and that must not hold the project back, or every
// later tick retries the same close and the project is never ridden again
// until serve restarts. A close that fails with the block still listed
// does hold the launch.
func TestRexKeptBlockGoneDoesNotWedge(t *testing.T) {
	fake := newFakeRex(t)
	fake.nextBlocks("block:B1", "block:B2")
	fake.autoExit(1)
	moe, _ := argvRecorder(t, 0)
	gate := &fakeHeartbeat{due: []string{DocketSubject}}
	s := rexServer(t, fake, Options{Addr: "127.0.0.1:0", Root: t.TempDir(), MoeBin: moe, Heartbeat: gate})

	s.heartbeatTick()
	waitFor(t, "the first ride", func() bool { return len(gate.rideEndedList()) == 1 })
	waitRexWorkers(t, testRex(s.children))

	fake.fail("do-close", 1)
	fake.autoExit(0)
	s.heartbeat.record(DocketSubject, false) // spend the cool-off the failure earned
	s.heartbeatTick()
	if fake.did("launch block:B2") {
		t.Fatal("launched beside a kept block that would not close")
	}

	// The operator closes B1 by hand; the instance now proves it absent.
	fake.removeBlock("block:B1")
	fake.fail("do-close", 0)
	s.heartbeatTick()
	waitFor(t, "the second ride", func() bool { return len(gate.rideEndedList()) == 2 })
}

// TestRexFirstLaunchCreatesTheSession: the first ride creates an empty
// session on the instance it binds to, records it, and is the only block
// in it.
func TestRexFirstLaunchCreatesTheSession(t *testing.T) {
	fake := newFakeRex(t)
	fake.nextSessions("session:NEW")
	fake.nextBlocks("block:B1")
	fake.autoExit(0)
	moe, _ := argvRecorder(t, 0)
	root := t.TempDir()
	gate := &fakeHeartbeat{due: []string{DocketSubject}}
	s := rexServer(t, fake, Options{Addr: "127.0.0.1:0", Root: root, MoeBin: moe, Heartbeat: gate})
	testRex(s.children).session = ""

	s.heartbeatTick()
	waitFor(t, "the ride to be recorded", func() bool { return len(gate.rideEndedList()) == 1 })

	if !slices.Contains(fake.calls(), "do create moe @I1") {
		t.Errorf("rex calls = %q, want an empty session created on the bound instance", fake.calls())
	}
	if got := fake.effects(); len(got) < 2 || got[0] != "create session:NEW" || got[1] != "launch block:B1 heartbeat:docket@I1" {
		t.Errorf("effects = %q, want the session and then the first block", got)
	}
	body, err := os.ReadFile(rexSessionPath(root))
	if err != nil || strings.TrimSpace(string(body)) != "session:NEW" {
		t.Errorf(".moe/rex-session = %q, %v; want session:NEW", body, err)
	}
}

// useRexBin points discovery at bin for one test.
func useRexBin(t *testing.T, bin string) {
	old := rexBin
	rexBin = bin
	t.Cleanup(func() { rexBin = old })
}

// TestRexDiscovery: a Rex that is absent or not answering selects the
// local host; one that answers but can't be driven — too old, or without
// the instance-checked operations — is an error that withholds every
// dispatch rather than launching locally beside jobs it may still be
// running.
func TestRexDiscovery(t *testing.T) {
	t.Run("not on PATH", func(t *testing.T) {
		s := newTestServer(t, Options{Addr: "127.0.0.1:0", Root: t.TempDir(), MoeBin: "/bin/true"})
		s.selectHost()
		if testRex(s.children) != nil || testPermanentError(s) != nil {
			t.Errorf("rex = %v, hostErr = %v; want the local host", testRex(s.children), testPermanentError(s))
		}
		if got := s.activity.snapshot(time.Now()).Host; got != "local pty" {
			t.Errorf("host = %q, want local pty", got)
		}
	})
	t.Run("no server", func(t *testing.T) {
		fake := newFakeRex(t)
		fake.reply("whoami", "", 1)
		useRexBin(t, fake.bin)
		s := newTestServer(t, Options{Addr: "127.0.0.1:0", Root: t.TempDir(), MoeBin: "/bin/true"})
		s.selectHost()
		if testRex(s.children) != nil || testPermanentError(s) != nil {
			t.Errorf("rex = %v, hostErr = %v; want the local host", testRex(s.children), testPermanentError(s))
		}
	})
	t.Run("answers", func(t *testing.T) {
		fake := newFakeRex(t)
		useRexBin(t, fake.bin)
		s := newTestServer(t, Options{Addr: "127.0.0.1:0", Root: t.TempDir(), MoeBin: "/bin/true"})
		s.selectHost()
		if testRex(s.children) == nil || testPermanentError(s) != nil {
			t.Fatalf("rex = %v, hostErr = %v; want the rex host", testRex(s.children), testPermanentError(s))
		}

		if got := s.activity.snapshot(time.Now()).Host; got != "rex" {
			t.Errorf("host = %q, want rex", got)
		}
	})
	for _, tc := range []struct {
		name  string
		setup func(*fakeRex)
		want  string
	}{
		{"too old", func(f *fakeRex) { f.reply("version", `{"api_revision":7}`, 0) }, "revision 7"},
		{"no guarded program", func(f *fakeRex) { f.reply("do-status", "", 1) }, "instance-checked"},
		{"no instance", func(f *fakeRex) { f.reply("do-status", `{"instance":""}`, 0) }, "instance-checked"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fake := newFakeRex(t)
			tc.setup(fake)
			useRexBin(t, fake.bin)
			moe, argv := argvRecorder(t, 0)
			var log syncBuf
			gate := &fakeHeartbeat{due: []string{DocketSubject}}
			s := newTestServer(t, Options{Addr: "127.0.0.1:0", Root: t.TempDir(), MoeBin: moe, Heartbeat: gate, Logger: &log})
			s.selectHost()
			if err := testPermanentError(s); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("hostErr = %v, want %q refused", err, tc.want)
			}
			s.heartbeatTick()
			time.Sleep(50 * time.Millisecond)
			if argv() != "" || len(fake.effects()) != 0 {
				t.Errorf("a ride was dispatched: moe %q, rex %q", argv(), fake.effects())
			}
			if !strings.Contains(log.String(), "rex host unusable") {
				t.Errorf("log = %q, want the withheld dispatch named", log.String())
			}
			if lines := tickLines(s); len(lines) != 1 || !strings.HasPrefix(lines[0], DocketSubject+" held — ") || !strings.Contains(lines[0], "rex host unusable") {
				t.Errorf("tick lines = %q, want the hold, not a ride", lines)
			}
		})
	}
}

// TestRexAdoptsAtStartup: what a previous serve left in the session on
// the same server instance is picked up before the first tick. A live
// block holds its project; an exited one is consumed; neither tells the
// gate it rode, and the emit file a live job may still write is left
// alone.
func TestRexAdoptsAtStartup(t *testing.T) {
	fake := newFakeRex(t)
	fake.addBlock("session:OLD", "block:A", "heartbeat:docket@I1", nil)
	fake.addBlock("session:OLD", "block:X", "shell", nil)
	useRexBin(t, fake.bin)
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, ".moe"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(rexSessionPath(root), []byte("session:OLD\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(rideRunPath(root, DocketSubject), []byte("pulse-x\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	moe, argv := argvRecorder(t, 0)
	gate := &fakeHeartbeat{due: []string{DocketSubject}}
	s := newTestServer(t, Options{Addr: "127.0.0.1:0", Root: root, MoeBin: moe, Heartbeat: gate})
	s.selectHost()
	t.Cleanup(func() { testRex(s.children).cancel(); waitRexWorkers(t, testRex(s.children)) })

	if _, ok := s.children.get("shell"); ok {
		t.Error("a foreign block was adopted")
	}
	s.heartbeatTick()
	if len(fake.effects()) != 0 || argv() != "" {
		t.Errorf("tick launched beside an adopted live job: rex %q, moe %q", fake.effects(), argv())
	}
	if _, err := os.Stat(rideRunPath(root, DocketSubject)); err != nil {
		t.Errorf("emit file of the live job: %v, want it left for the exit to read", err)
	}

	fake.exit("block:A", 0)
	c, _ := s.children.get(heartbeatChildPrefix + DocketSubject)
	waitFor(t, "the adopted job to finish", func() bool { exited, _ := c.snapshot(); return exited })
	waitFor(t, "the adopted block to close", func() bool { return fake.did("close block:A") })
	if got := gate.rideEndedList(); !slices.Equal(got, []string{DocketSubject}) {
		t.Errorf("RideEnded = %v, want the adopted job's completion recorded once", got)
	}
}

// TestRexStaleSessionStartsFresh: a session file naming a session the
// answering instance proves absent is not an error; the first ride
// creates a new one, rewrites the file, and runs in it.
func TestRexStaleSessionStartsFresh(t *testing.T) {
	fake := newFakeRex(t)
	fake.dropSession("session:S")
	fake.nextSessions("session:NEW")
	fake.nextBlocks("block:B1")
	fake.autoExit(0)
	useRexBin(t, fake.bin)
	root := t.TempDir()
	_ = os.MkdirAll(filepath.Join(root, ".moe"), 0o755)
	_ = os.WriteFile(rexSessionPath(root), []byte("session:GONE\n"), 0o644)
	moe, _ := argvRecorder(t, 0)
	gate := &fakeHeartbeat{due: []string{DocketSubject}}
	s := newTestServer(t, Options{Addr: "127.0.0.1:0", Root: root, MoeBin: moe, Heartbeat: gate})
	s.selectHost()

	s.heartbeatTick()
	waitFor(t, "the ride to be recorded", func() bool { return len(gate.rideEndedList()) == 1 })
	if got := fake.effects(); len(got) < 2 || got[0] != "create session:NEW" || got[1] != "launch block:B1 heartbeat:docket@I1" {
		t.Errorf("effects = %q, want a new session and the ride in it", got)
	}
	if b, _ := fake.block("block:B1"); b.ID != "" && b.Session != "session:NEW" {
		t.Errorf("ride launched in %s, want session:NEW", b.Session)
	}
	if body, _ := os.ReadFile(rexSessionPath(root)); strings.TrimSpace(string(body)) != "session:NEW" {
		t.Errorf(".moe/rex-session = %q, want session:NEW", body)
	}
}

// rexStartupFake is a fake Rex that answers discovery.
func rexStartupFake(t *testing.T) *fakeRex {
	fake := newFakeRex(t)
	useRexBin(t, fake.bin)
	return fake
}

// TestRexStartupCreatesNoSession: serve places no UI in Rex, so a host
// with no recorded session makes none at startup. The first ride creates
// the session and is the only thing launched into it.
func TestRexStartupCreatesNoSession(t *testing.T) {
	fake := rexStartupFake(t)
	fake.nextSessions("session:NEW")
	fake.nextBlocks("block:B1")
	fake.autoExit(0)
	moe, _ := argvRecorder(t, 0)
	root := t.TempDir()
	gate := &fakeHeartbeat{due: []string{DocketSubject}}
	s := newTestServer(t, Options{Addr: "127.0.0.1:0", Root: root, MoeBin: moe, Heartbeat: gate})
	s.selectHost()

	h := testRex(s.children)
	if h == nil || !h.ready || testPermanentError(s) != nil || testAdoptionError(s) != nil {
		t.Fatalf("rex = %v, hostErr = %v, adoption = %v; want a ready rex host", h, testPermanentError(s), testAdoptionError(s))
	}
	if len(fake.effects()) != 0 || h.sessionID() != "" {
		t.Fatalf("startup created a session or launched a block: %q", fake.effects())
	}
	if _, err := os.Stat(rexSessionPath(root)); !os.IsNotExist(err) {
		t.Fatalf(".moe/rex-session: %v, want none before the first ride", err)
	}

	s.heartbeatTick()
	waitFor(t, "the ride to be recorded", func() bool { return len(gate.rideEndedList()) == 1 })
	waitRexWorkers(t, h)
	want := []string{"create session:NEW", "launch block:B1 heartbeat:docket@I1", "rename block:B1 done:heartbeat:docket@I1", "close block:B1"}
	if got := fake.effects(); !slices.Equal(got, want) {
		t.Errorf("effects = %q, want %q", got, want)
	}
}

// TestRexStartupLeavesLeftoverUIBlock: a `ui` block an older serve opened
// may still hold drafts. Startup adopts the heartbeat beside it and
// neither closes, adopts nor relaunches it — it is an operator block now.
func TestRexStartupLeavesLeftoverUIBlock(t *testing.T) {
	fake := rexStartupFake(t)
	fake.addBlock("session:S", "block:UI", "ui", nil)
	fake.addBlock("session:S", "block:A", "heartbeat:docket@I1", nil)
	root := t.TempDir()
	_ = os.MkdirAll(filepath.Join(root, ".moe"), 0o755)
	_ = os.WriteFile(rexSessionPath(root), []byte("session:S\n"), 0o644)
	s := newTestServer(t, Options{Addr: "127.0.0.1:0", Root: root, MoeBin: "/bin/true"})
	s.selectHost()
	t.Cleanup(func() { testRex(s.children).cancel(); waitRexWorkers(t, testRex(s.children)) })

	if _, ok := s.children.get(heartbeatChildPrefix + DocketSubject); !ok {
		t.Error("the heartbeat block was not adopted")
	}
	if _, ok := s.children.get("ui"); ok {
		t.Error("the leftover ui block was adopted as a child")
	}
	if len(fake.effects()) != 0 {
		t.Errorf("effects = %q, want the ui block left alone and nothing launched", fake.effects())
	}
}

// TestShutdownLeavesRexChildrenAlone: the four-phase wind-down is for
// the PTYs serve owns. A Rex job finishes on its own; shutdown sends it
// nothing.
func TestShutdownLeavesRexChildrenAlone(t *testing.T) {
	fake := newFakeRex(t)
	fake.addBlock("session:S", "block:A", "heartbeat:docket@I1", nil)
	localCS := newChildren()
	if _, err := localCS.spawn("p/local", "/bin/sh", []string{"-c", "sleep 30"}, t.TempDir(), io.Discard); err != nil {
		t.Fatal(err)
	}
	cs := newChildren()
	installTestRex(cs, newRexHost(fake.bin, t.TempDir(), io.Discard))
	t.Cleanup(func() { testRex(cs).cancel(); waitRexWorkers(t, testRex(cs)) })
	testRex(cs).session = "session:S"
	testRex(cs).register(rexJob{instance: "I1", session: "session:S", block: "block:A", id: "heartbeat:docket", label: "heartbeat:docket@I1"}, true, io.Discard)
	waitFor(t, "the rex watcher to start", func() bool { return fake.called("wait") })
	before := len(fake.calls())

	cs.shutdown(context.Background(), io.Discard)

	localCS.shutdown(context.Background(), io.Discard)
	local, _ := localCS.get("p/local")
	if exited, _ := local.snapshot(); !exited {
		t.Error("local child survived shutdown")
	}
	waitRexWorkers(t, testRex(cs))
	if after := fake.calls(); len(after) != before {
		t.Errorf("shutdown made rex calls: %q", after[before:])
	}
	rex, _ := cs.get("heartbeat:docket")
	if exited, _ := rex.snapshot(); exited {
		t.Error("rex child recorded an exit serve never saw")
	}
}

func testRex(cs *children) *rexHost { h, _ := cs.host.(*rexHost); return h }
func installTestRex(cs *children, h *rexHost) {
	h.children = cs
	h.ready = true
	cs.host = h
}
func testBlock(cs *children, c *child) string {
	cs.mu.RLock()
	defer cs.mu.RUnlock()
	return testRex(cs).jobs[c].block
}
func testAdoptionError(s *server) error {
	if message := s.activity.snapshot(time.Now()).HostError; message != "" {
		return errors.New(message)
	}
	return nil
}
func testPermanentError(s *server) error {
	if h := testRex(s.children); h != nil {
		return h.permanentErr
	}
	return nil
}
