package serve

import (
	"context"
	"errors"
	"io"
	"net"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"
)

// TestRexExitEvidenceRequiresPresence: an inspect reply is an exit only
// with an explicit integer code; an unusable reply is no evidence at all.
func TestRexExitEvidenceRequiresPresence(t *testing.T) {
	for _, tc := range []struct {
		reply         string
		valid, exited bool
		code          int
	}{
		{`{}`, false, false, 0}, {`null`, false, false, 0},
		{`{"instance":"I1","label":"heartbeat:docket@I1","exit_code":null}`, true, false, 0},
		{`{"instance":"I1","label":"heartbeat:docket@I1","exit_code":"0"}`, true, false, 0},
		{`{"instance":"I1","label":"heartbeat:docket@I1","exit_code":-2}`, true, false, 0},
		{`{"instance":"I1","label":"heartbeat:docket@I1","exit_code":-1}`, true, true, -1},
		{`{"instance":"I1","label":"heartbeat:docket@I1","exit_code":-1,"exit_error":"signal: killed"}`, true, true, -1},
		{`{"instance":"I1","label":"heartbeat:docket@I1","exit_error":"signal: killed"}`, true, false, 0},
		{`{"instance":"I1","label":"heartbeat:docket@I1","exit_code":-1,"exit_error":7}`, false, false, 0},
		{`{"instance":"I1","label":"heartbeat:docket@I1","exit_code":256}`, true, false, 0},
		{`{"instance":"I1","label":"heartbeat:docket@I1"}`, true, false, 0},
		{`{"instance":"I1","label":"heartbeat:docket@I1","exit_code":0,"extra":true}`, false, false, 0},
		{`{"instance":"I1","exit_code":0}`, false, false, 0},
		{`{"instance":"I1","label":"heartbeat:docket@I1","exit_code":0}`, true, true, 0},
		{`{"instance":"I1","label":"heartbeat:docket@I1","exit_code":7}`, true, true, 7},
	} {
		t.Run(tc.reply, func(t *testing.T) {
			fake := newFakeRex(t)
			fake.reply("do-inspect", tc.reply, 0)
			h := newRexHost(fake.bin, t.TempDir(), io.Discard)
			defer h.cancel()
			r, err := h.inspect(rexJob{instance: "I1", session: "session:S", block: "block:A", id: "heartbeat:docket", label: "heartbeat:docket@I1"})
			out, exited := r.exit()
			if (err == nil) != tc.valid || exited != tc.exited || out.code != tc.code {
				t.Fatalf("inspect = %d, %t, %v", out.code, exited, err)
			}
		})
	}
}

func TestRexInvalidEvidenceCannotAcknowledge(t *testing.T) {
	prev := rexRetryDelay
	rexRetryDelay = 10 * time.Millisecond
	t.Cleanup(func() { rexRetryDelay = prev })
	fake := newFakeRex(t)
	fake.nextBlocks("block:A")
	fake.reply("wait", `{"exit_code":0}`, 0)
	fake.reply("do-inspect", `{"instance":"I1","label":"heartbeat:docket@I1","exit_code":-2,"exit_error":"signal: killed"}`, 0)
	gate := &fakeHeartbeat{due: []string{DocketSubject}}
	s := rexServer(t, fake, Options{Root: t.TempDir(), MoeBin: "/bin/true", Heartbeat: gate})
	s.heartbeatTick()
	waitFor(t, "invalid exit readback", func() bool { return fake.count("do inspect") >= 2 })
	testRex(s.children).cancel()
	waitRexWorkers(t, testRex(s.children))
	c, _ := s.children.get("heartbeat:docket")
	if exited, _ := c.snapshot(); exited || len(gate.rideEndedList()) != 0 || fake.called("do rename") || fake.called("do close") {
		t.Fatal("incomplete exit became a result")
	}
}

func TestRexOwnedLabelsValidateBeforeAdoption(t *testing.T) {
	for _, label := range []string{"heartbeat:docket", "heartbeat:docket@I2", "heartbeat:", "heartbeat:../outside", "heartbeat:UPPER", "heartbeat:docket@", "heartbeat:docket@a b", "done:heartbeat:../outside", "done:heartbeat:docket@"} {
		t.Run(label, func(t *testing.T) {
			fake := newFakeRex(t)
			fake.addBlock("session:S", "block:A", "heartbeat:docket@I1", nil)
			fake.addBlock("session:S", "block:B", label, nil)
			s := rexServer(t, fake, Options{Root: t.TempDir(), MoeBin: "/bin/true"})
			if err := testRex(s.children).adopt(); err == nil {
				t.Fatal("invalid or duplicate owned label accepted")
			}
			if len(s.children.all) != 0 || fake.called("wait") || fake.called("do inspect") {
				t.Fatal("listing partially adopted")
			}
			if _, err := testRex(s.children).findLabel("I1", "session:S", "heartbeat:docket@I1"); err == nil {
				t.Fatal("launch readback accepted ambiguous listing")
			}
		})
	}
}

func TestRexCommandIDsRequired(t *testing.T) {
	for _, reply := range []string{`{}`, `null`, `{"instance":"I1"}`, `{"instance":"I1","block_ids":{}}`, `{"instance":"I1","block_ids":[]}`, `{"instance":"I1","block_ids":[""]}`, `{"instance":"I1","block_ids":[null]}`, `{"instance":"I1","block_ids":["block:A",""]}`, `{"instance":"I1","block_ids":["shell"]}`} {
		t.Run("launch "+reply, func(t *testing.T) {
			fake := newFakeRex(t)
			fake.reply("do-launch", reply, 0)
			h := newRexHost(fake.bin, t.TempDir(), io.Discard)
			defer h.cancel()
			h.session = "session:S"
			if block, err := h.launch("I1", "session:S", "heartbeat:docket@I1", []string{"/bin/true"}); block != "" || err == nil {
				t.Fatalf("invalid reply accepted: %q, %v", block, err)
			}
			if fake.called("do create") {
				t.Fatal("invalid reply became absence evidence")
			}
		})
	}
	for _, reply := range []string{`{}`, `{"instance":"I1"}`, `{"instance":"I1","session":""}`, `{"instance":"I1","session":"block:S"}`} {
		t.Run("create "+reply, func(t *testing.T) {
			fake := newFakeRex(t)
			fake.reply("do-create", reply, 0)
			h := newRexHost(fake.bin, t.TempDir(), io.Discard)
			defer h.cancel()
			if _, _, err := h.prepare(); err == nil {
				t.Fatal("invalid creation accepted")
			}
			if fake.called("do launch") || h.sessionID() != "" {
				t.Fatal("invalid creation launched work or published identity")
			}
			if calls := fake.calls(); len(calls) != 2 || calls[1] != "do create moe @I1" {
				t.Fatalf("unsafe creation: %q", calls)
			}
		})
	}
}

// TestRexSessionPersistencePrecedesWork: a session created for new work
// is recorded before anything runs in it, and a candidate whose record
// failed is published, not recreated, on the next attempt.
func TestRexSessionPersistencePrecedesWork(t *testing.T) {
	fake := newFakeRex(t)
	fake.dropSession("session:S")
	fake.nextSessions("session:NEW")
	root := t.TempDir()
	// A directory makes rename fail even as root; the candidate must survive.
	if err := os.MkdirAll(rexSessionPath(root), 0755); err != nil {
		t.Fatal(err)
	}
	s := newTestServer(t, Options{Root: root, MoeBin: "/bin/true"})
	h := newRexHost(fake.bin, root, io.Discard)
	h.session = "session:OLD"
	installTestRex(s.children, h)
	t.Cleanup(func() { h.cancel(); waitRexWorkers(t, h) })
	if _, err := s.children.spawn("heartbeat:docket", "/bin/true", nil, root, io.Discard); err == nil {
		t.Fatal("failed persistence accepted")
	}
	if h.sessionID() != "session:OLD" || h.candidate != "session:NEW" || fake.called("do launch") {
		t.Fatalf("unrecorded session dispatched or replaced identity: %q", fake.calls())
	}
	if err := os.Remove(rexSessionPath(root)); err != nil {
		t.Fatal(err)
	}
	fake.hold("do-launch")
	result := make(chan error, 1)
	go func() {
		_, err := s.children.spawn("heartbeat:docket", "/bin/true", nil, root, io.Discard)
		result <- err
	}()
	t.Cleanup(func() { fake.release("do-launch"); <-result })
	waitFor(t, "labelled launch after persistence", func() bool { return fake.called("do launch session:NEW heartbeat:docket@I1") })
	if body, _ := os.ReadFile(rexSessionPath(root)); string(body) != "session:NEW\n" {
		t.Fatalf("launch before durable identity: %q", body)
	}
	if fake.count("do create") != 1 {
		t.Fatalf("candidate recreated: %q", fake.calls())
	}
}

func TestRexIdentityReadFailuresHoldAndRecover(t *testing.T) {
	for _, directory := range []bool{false, true} {
		t.Run(map[bool]string{false: "empty", true: "directory"}[directory], func(t *testing.T) {
			fake := rexStartupFake(t)
			root := t.TempDir()
			if err := os.MkdirAll(filepath.Dir(rexSessionPath(root)), 0755); err != nil {
				t.Fatal(err)
			}
			if directory {
				if err := os.Mkdir(rexSessionPath(root), 0755); err != nil {
					t.Fatal(err)
				}
			} else if err := os.WriteFile(rexSessionPath(root), nil, 0600); err != nil {
				t.Fatal(err)
			}
			gate := &fakeHeartbeat{quiet: []string{DocketSubject}}
			s := newTestServer(t, Options{Root: root, MoeBin: "/bin/true", Heartbeat: gate})
			s.selectHost()
			t.Cleanup(func() { testRex(s.children).cancel(); waitRexWorkers(t, testRex(s.children)) })
			s.heartbeatTick()
			if s.activity.snapshot(time.Now()).HostError == "" || len(fake.effects()) != 0 {
				t.Fatal("unresolved identity did not hold idle host")
			}
			if err := os.Remove(rexSessionPath(root)); err != nil {
				t.Fatal(err)
			}
			seedStartupRexSession(t, root)
			fake.addBlock("session:OLD", "block:A", "heartbeat:docket@I1", nil)
			s.heartbeatTick()
			if _, ok := s.children.get("heartbeat:docket"); !ok || s.activity.snapshot(time.Now()).HostError != "" {
				t.Fatal("idle recovery did not adopt and clear hold")
			}
		})
	}
}

// A controlled listener exercises Serve's return paths without local sockets.
type lifecycleListener struct {
	entered chan struct{}
	closed  chan struct{}
	once    sync.Once
	err     error
}

func (l *lifecycleListener) Accept() (net.Conn, error) {
	close(l.entered)
	if l.err != nil {
		return nil, l.err
	}
	<-l.closed
	return nil, net.ErrClosed
}
func (l *lifecycleListener) Close() error   { l.once.Do(func() { close(l.closed) }); return nil }
func (l *lifecycleListener) Addr() net.Addr { return &net.TCPAddr{} }

type lifecycleHost struct {
	cs      *children
	stopped bool
}

func (h *lifecycleHost) reconcile() error { return nil }
func (h *lifecycleHost) spawn(string, string, []string, string, io.Writer) (*child, error) {
	panic("unexpected spawn")
}
func (h *lifecycleHost) shutdown(ctx context.Context, _ io.Writer) {
	h.cs.mu.RLock()
	defer h.cs.mu.RUnlock()
	h.stopped = h.cs.stopping && ctx.Err() == nil
}
func TestServerCleansHostOnEitherListenerReturn(t *testing.T) {
	for _, failure := range []bool{false, true} {
		t.Run(map[bool]string{false: "stop", true: "listener failure"}[failure], func(t *testing.T) {
			s := newTestServer(t, Options{Root: t.TempDir()})
			host := &lifecycleHost{cs: s.children}
			s.children.host = host
			listener := &lifecycleListener{entered: make(chan struct{}), closed: make(chan struct{})}
			sentinel := errors.New("listener failed")
			if failure {
				listener.err = sentinel
			}
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			result := make(chan error, 1)
			go func() { result <- s.serve(ctx, listener) }()
			<-listener.entered
			if !failure {
				cancel()
			}
			select {
			case err := <-result:
				if failure && !errors.Is(err, sentinel) {
					t.Fatalf("lost listener error: %v", err)
				}
			case <-time.After(5 * time.Second):
				t.Fatal("server did not stop")
			}
			if !host.stopped {
				t.Fatal("host cleanup skipped or stopping flag late")
			}
			if _, err := os.Stat(filepath.Join(s.opts.Root, ".moe", "serve.json")); !os.IsNotExist(err) {
				t.Fatalf("activity survived: %v", err)
			}
		})
	}
}

func TestRexRecordedIdentityRetriesMissingDiscovery(t *testing.T) {
	for _, missingCLI := range []bool{true, false} {
		t.Run(map[bool]string{true: "missing CLI", false: "whoami failure"}[missingCLI], func(t *testing.T) {
			fake := rexStartupFake(t)
			if missingCLI {
				useRexBin(t, "moe-test-no-rex")
			} else {
				fake.reply("whoami", "", 1)
			}
			root := t.TempDir()
			seedStartupRexSession(t, root)
			gate := &fakeHeartbeat{quiet: []string{DocketSubject}}
			s := newTestServer(t, Options{Root: root, MoeBin: "/bin/true", Heartbeat: gate})
			s.selectHost()
			s.heartbeatTick()
			if testRex(s.children) == nil || s.activity.snapshot(time.Now()).HostError == "" {
				t.Fatal("recorded identity selected local or hid discovery hold")
			}
			t.Cleanup(func() { testRex(s.children).cancel(); waitRexWorkers(t, testRex(s.children)) })
			useRexBin(t, fake.bin)
			fake.reply("whoami", "", 0)
			fake.addBlock("session:OLD", "block:A", "heartbeat:docket@I1", nil)
			s.heartbeatTick()
			if _, ok := s.children.get("heartbeat:docket"); !ok || s.activity.snapshot(time.Now()).HostError != "" {
				t.Fatal("idle discovery recovery did not adopt existing work")
			}
		})
	}
}

func TestRexLostLaunchReplyRecovery(t *testing.T) {
	for _, mode := range []string{"readback", "later tick", "duplicate label"} {
		t.Run(mode, func(t *testing.T) {
			fake := newFakeRex(t)
			fake.nextBlocks("block:A")
			fake.fail("do-launch", 1)
			fake.lost("do-launch")
			fake.hold("do-launch")
			gate := &fakeHeartbeat{due: []string{DocketSubject}}
			s := rexServer(t, fake, Options{Root: t.TempDir(), MoeBin: "/bin/true", Heartbeat: gate})
			t.Cleanup(func() { testRex(s.children).cancel(); waitRexWorkers(t, testRex(s.children)) })
			tickDone := make(chan struct{})
			go func() { s.heartbeatTick(); close(tickDone) }()
			t.Cleanup(func() { fake.release("do-launch"); <-tickDone })
			waitFor(t, "in-flight launch", func() bool { return fake.called("do launch") })
			switch mode {
			case "later tick":
				fake.fail("do-list", 1)
			case "duplicate label":
				fake.addBlock("session:S", "block:B", "heartbeat:docket@I1", nil)
			}
			fake.release("do-launch")
			<-tickDone
			if mode != "readback" {
				if _, ok := s.children.get("heartbeat:docket"); ok {
					t.Fatal("uncertain readback registered a child")
				}
			}
			if mode == "duplicate label" {
				s.heartbeatTick()
				if len(s.children.all) != 0 || fake.count("do launch") != 1 {
					t.Fatal("ambiguous readback dispatched or partially registered")
				}
				return
			}
			fake.fail("do-list", 0)
			path := rideRunPath(s.opts.Root, DocketSubject)
			if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(path, []byte("sentinel"), 0600); err != nil {
				t.Fatal(err)
			}
			s.heartbeatTick()
			if body, _ := os.ReadFile(path); string(body) != "sentinel" {
				t.Fatal("recovery erased the running job emit file")
			}
			c, ok := s.children.get("heartbeat:docket")
			if !ok || testBlock(s.children, c) != "block:A" || fake.count("do launch") != 1 {
				t.Fatalf("lost reply duplicated or lost job: %q", fake.calls())
			}
			waitFor(t, "recovered observer", func() bool { return fake.called("do inspect session:S block:A @I1") })
		})
	}
}

func TestRexSessionDirectoryFailureRetainsCandidate(t *testing.T) {
	fake := newFakeRex(t)
	fake.nextSessions("session:NEW")
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, ".moe"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	h := newRexHost(fake.bin, root, io.Discard)
	defer h.cancel()
	if err := h.establish("I1"); err == nil || h.candidate != "session:NEW" || h.sessionID() != "" {
		t.Fatalf("persistence failure discarded or published candidate: %v", err)
	}
	if err := os.Remove(filepath.Join(root, ".moe")); err != nil {
		t.Fatal(err)
	}
	if err := h.establish("I1"); err != nil {
		t.Fatal(err)
	}
	if fake.count("do create") != 1 || fake.did("launch") || h.sessionID() != "session:NEW" {
		t.Fatalf("retry recreated session or started work: %q", fake.calls())
	}
}
