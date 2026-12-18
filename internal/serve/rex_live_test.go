//go:build unix

package serve

import (
	"errors"
	"io"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/modulecollective/moe/internal/conversation"
)

// liveRex is a private Rex server for the adapter check: its own socket,
// state and environment, started and stopped by the test. It never
// reaches the operator's Rex.
type liveRex struct {
	t    *testing.T
	dir  string
	sock string
	bin  string // wrapper serve calls as `rex`
	env  []string
	srv  *exec.Cmd
	log  *os.File
}

func startLiveRex(t *testing.T) *liveRex {
	t.Helper()
	real, err := exec.LookPath("rex")
	if err != nil {
		t.Skip("no rex binary")
	}
	// A short path: the socket must fit a sockaddr.
	dir, err := os.MkdirTemp("", "rx")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	u, err := user.Current()
	if err != nil {
		t.Fatal(err)
	}
	r := &liveRex{t: t, dir: dir, sock: filepath.Join(dir, "r.sock"), bin: filepath.Join(dir, "rex-cli")}
	r.env = []string{"HOME=" + dir, "XDG_STATE_HOME=" + dir, "XDG_CONFIG_HOME=" + dir, "XDG_RUNTIME_DIR=" + dir, "TMPDIR=" + dir, "SHELL=/bin/bash", "PATH=/usr/bin:/bin", "USER=" + u.Username}
	script := "#!/bin/sh\nexec env -i " + strings.Join(r.env, " ") + " " + real + " -S " + r.sock + " \"$@\"\n"
	if err := os.WriteFile(r.bin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	if r.log, err = os.Create(filepath.Join(dir, "server.log")); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { r.stop() })
	r.start(real)
	return r
}

func (r *liveRex) start(real string) {
	r.t.Helper()
	cmd := exec.Command(real, "server", "run", "--listen", r.sock, "--state-dir", filepath.Join(r.dir, "state"))
	cmd.Env = r.env
	cmd.Stdout, cmd.Stderr = r.log, r.log
	if err := cmd.Start(); err != nil {
		r.t.Fatal(err)
	}
	r.srv = cmd
	for range 200 {
		if exec.Command(r.bin, "--autostart=false", "--timeout", "2s", "whoami", "--json").Run() == nil {
			return
		}
		time.Sleep(25 * time.Millisecond)
	}
	body, _ := os.ReadFile(r.log.Name())
	r.t.Fatalf("private rex server did not answer: %s", body)
}

func (r *liveRex) stop() {
	if r.srv == nil {
		return
	}
	_ = r.srv.Process.Signal(syscall.SIGTERM)
	done := make(chan struct{})
	go func() { _ = r.srv.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		_ = r.srv.Process.Kill()
		<-done
	}
	r.srv = nil
}

// restart replaces the server process on the same state, as a Rex
// upgrade or crash does.
func (r *liveRex) restart() {
	r.t.Helper()
	r.stop()
	real, _ := exec.LookPath("rex")
	r.start(real)
}

// TestRexLiveAdapter drives the production adapter against a private Rex
// server: discovery, session creation, launch, exit, capture,
// acknowledgment and close on one instance, then a server restart with
// the blocks kept, where every guarded operation must refuse the old
// handle. Set MOE_REX_LIVE=1 to run it; it needs local sockets.
func TestRexLiveAdapter(t *testing.T) {
	if os.Getenv("MOE_REX_LIVE") == "" {
		t.Skip("set MOE_REX_LIVE=1 to drive a private Rex server")
	}
	r := startLiveRex(t)
	var log syncBuf
	t.Cleanup(func() { t.Logf("serve log:\n%s", log.String()) })
	prev := rexBin
	rexBin = r.bin
	t.Cleanup(func() { rexBin = prev })

	store, l := conversationJobFixture(t)
	if err := os.MkdirAll(filepath.Join(store.Root, ".moe"), 0o755); err != nil {
		t.Fatal(err)
	}
	h, err := discoverRex(store.Root, &log)
	if err != nil || h == nil {
		t.Fatalf("discovery: %v", err)
	}
	t.Cleanup(func() { h.cancel(); waitRexWorkers(t, h) })

	// One instance: a job that fails keeps its screen, acknowledged.
	bin, _ := argvRecorder(t, 7)
	s, jobs := conversationJobServer(t, store, bin)
	installTestRex(s.children, h)
	if err := dueTick(jobs); err != nil {
		t.Fatal(err)
	}
	child, ok := s.children.get(conversationChildPrefix + l.ID)
	if !ok {
		got, err := store.ReadLaunch(l.ID)
		t.Fatalf("not launched: %+v %v\n%s", got.Events, err, log.String())
	}
	select {
	case <-child.settled:
	case <-time.After(30 * time.Second):
		t.Fatalf("job did not settle: %s", log.String())
	}
	got := jobResult(t, store, l.ID, "failed")
	dispatch, _ := launchEvidence(got, conversation.LaunchDispatching)
	receipt, _ := launchEvidence(got, conversation.LaunchHostReceipt)
	exit, _ := launchEvidence(got, conversation.LaunchExited)
	t.Logf("instance %s session %s block %s exit %d", dispatch.Instance, dispatch.Session, receipt.Job, *exit.ExitCode)
	if dispatch.Instance == "" || !strings.HasPrefix(dispatch.Session, "session:") || !strings.HasPrefix(receipt.Job, "block:") || *exit.ExitCode != 7 {
		t.Fatalf("live evidence: %+v", got.Events)
	}
	blocks, absent, err := h.list(dispatch.Instance, dispatch.Session)
	if err != nil || absent || len(blocks) != 1 || blocks[0].ID != receipt.Job || blocks[0].Label != "done:"+conversationChildPrefix+l.ID {
		t.Fatalf("failed screen not kept and acknowledged: %+v %t %v", blocks, absent, err)
	}

	// A clean job on the same instance is closed after its durable exit.
	clean := prepareConversationJob(t, store, "clean-request")
	okBin, _ := argvRecorder(t, 0)
	s.opts.MoeBin = okBin
	if err := dueTick(jobs); err != nil {
		t.Fatal(err)
	}
	waitRexWorkers(t, h)
	jobResult(t, store, clean.ID, "not started")
	blocks, _, err = h.list(dispatch.Instance, dispatch.Session)
	if err != nil || len(blocks) != 1 {
		t.Fatalf("clean block not closed: %+v %v", blocks, err)
	}

	// A running job, then the server restarts with the blocks kept.
	running := prepareConversationJob(t, store, "running-request")
	sleeper := filepath.Join(t.TempDir(), "sleeper")
	if err := os.WriteFile(sleeper, []byte("#!/bin/sh\nexec sleep 600\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	s.opts.MoeBin = sleeper
	if err := dueTick(jobs); err != nil {
		t.Fatal(err)
	}
	runningLaunch := jobResult(t, store, running.ID, "launching")
	runningBlock, _ := launchEvidence(runningLaunch, conversation.LaunchHostReceipt)
	time.Sleep(time.Second) // the watcher reads the job, then enters its wait
	r.restart()
	after, err := h.rexStatus(h.ctx)
	if err != nil || after == dispatch.Instance {
		t.Fatalf("restart kept instance %s: %v", after, err)
	}
	t.Logf("restarted: instance %s", after)
	restored, absent, err := h.list(after, dispatch.Session)
	if err != nil || absent {
		t.Fatalf("restored session unreadable: %t %v", absent, err)
	}
	t.Logf("restored blocks on %s: %+v", after, restored)
	var kept bool
	for _, b := range restored {
		kept = kept || (b.ID == runningBlock.Job && b.Label == conversationChildPrefix+running.ID)
	}
	if !kept {
		t.Fatalf("restart did not restore the running block under its ID and label: %+v", restored)
	}
	waitFor(t, "restart recorded", func() bool {
		got, err := store.ReadLaunch(running.ID)
		return err == nil && lastUnknown(got) == rexRestartedDetail
	})
	for range 2 {
		if err := dueTick(jobs); err != nil {
			t.Fatal(err)
		}
	}
	old := rexJob{instance: dispatch.Instance, session: dispatch.Session, block: runningBlock.Job, id: conversationChildPrefix + running.ID, label: conversationChildPrefix + running.ID}
	if _, err := h.inspect(old); !errors.Is(err, errRexIdentity) {
		t.Fatalf("old handle inspected on a new instance: %v", err)
	}
	zero := 0
	for _, op := range []string{"capture", "rename", "close"} {
		if _, _, err := h.mutate(h.ctx, op, old, old.label, &zero); !errors.Is(err, errRexIdentity) {
			t.Fatalf("%s reached a new instance: %v", op, err)
		}
	}
	// A fresh handle on the new instance, bypassing serve's stale cache,
	// shows the program itself refuses the old instance.
	fresh := newRexHost(r.bin, store.Root, io.Discard)
	defer fresh.cancel()
	reply, err := fresh.do(fresh.ctx, rexRequest{Op: "close", Instance: dispatch.Instance, Session: dispatch.Session, Block: runningBlock.Job, Label: old.label, Code: &zero})
	if !errors.Is(err, errRexIdentity) || reply.Done {
		t.Fatalf("guarded close on the new instance: %+v %v", reply, err)
	}
	final := jobResult(t, store, running.ID, "launch status unknown")
	if _, exited := launchEvidence(final, conversation.LaunchExited); exited {
		t.Fatalf("restart produced an exit: %+v", final.Events)
	}
	restored, _, err = h.list(after, dispatch.Session)
	if err != nil {
		t.Fatal(err)
	}
	for _, b := range restored {
		if b.ID == runningBlock.Job && b.Label != conversationChildPrefix+running.ID {
			t.Fatalf("restored block relabelled: %+v", b)
		}
	}
	// New work binds to the new instance.
	inst, session, err := h.prepare()
	if err != nil || inst != after || session != dispatch.Session {
		t.Fatalf("new work did not bind to the replacement: %s %s %v", inst, session, err)
	}
}

// TestRexLiveSignalDeathIsPaced drives a job that kills itself with
// SIGKILL through the production watcher against a private Rex server.
// Rex reports its exit_code as -1, which is no exit, and its wait returns
// at once; the watcher must sleep between reads rather than spin. Set
// MOE_REX_LIVE=1 to run it; it needs local sockets.
func TestRexLiveSignalDeathIsPaced(t *testing.T) {
	if os.Getenv("MOE_REX_LIVE") == "" {
		t.Skip("set MOE_REX_LIVE=1 to drive a private Rex server")
	}
	prevDelay := rexRetryDelay
	rexRetryDelay = time.Second
	t.Cleanup(func() { rexRetryDelay = prevDelay })
	r := startLiveRex(t)
	// Count serve's Rex calls by operation: argv is
	// --autostart=false --timeout T OP ...
	calls := filepath.Join(r.dir, "calls")
	counter := filepath.Join(r.dir, "rex-count")
	if err := os.WriteFile(counter, []byte("#!/bin/sh\nprintf '%s\\n' \"$4\" >> "+calls+"\nexec "+r.bin+" \"$@\"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	count := func(op string) int {
		body, _ := os.ReadFile(calls)
		n := 0
		for _, line := range strings.Split(string(body), "\n") {
			if line == op {
				n++
			}
		}
		return n
	}
	var log syncBuf
	t.Cleanup(func() { t.Logf("serve log:\n%s", log.String()) })
	prev := rexBin
	rexBin = counter
	t.Cleanup(func() { rexBin = prev })

	store, l := conversationJobFixture(t)
	if err := os.MkdirAll(filepath.Join(store.Root, ".moe"), 0o755); err != nil {
		t.Fatal(err)
	}
	h, err := discoverRex(store.Root, &log)
	if err != nil || h == nil {
		t.Fatalf("discovery: %v", err)
	}
	t.Cleanup(func() { h.cancel(); waitRexWorkers(t, h) })
	killer := filepath.Join(t.TempDir(), "killer")
	if err := os.WriteFile(killer, []byte("#!/bin/sh\nkill -9 $$\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	s, jobs := conversationJobServer(t, store, killer)
	installTestRex(s.children, h)
	if err := dueTick(jobs); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the first wait", func() bool { return count("wait") >= 1 })
	start, reads := count("wait"), count("do")
	time.Sleep(4 * time.Second)
	waits := count("wait") - start
	t.Logf("in 4 s after the first wait: %d waits, %d rex do calls", waits, count("do")-reads)
	// About one wait per second; unpaced it is dozens a second.
	if waits > 7 {
		t.Errorf("%d waits in 4 s, want at most 7", waits)
	}
	if !strings.Contains(log.String(), "reports exit_code -1") {
		t.Errorf("log does not name the rejected exit:\n%s", log.String())
	}
	got, err := store.ReadLaunch(l.ID)
	if err != nil {
		t.Fatal(err)
	}
	if _, exited := launchEvidence(got, conversation.LaunchExited); exited {
		t.Fatalf("a signal death was recorded as an exit: %+v", got.Events)
	}
}
