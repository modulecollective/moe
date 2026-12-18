package serve

import (
	"io"
	"os"
	"slices"
	"sync"
	"testing"
	"time"
)

// All producers must have returned before waiting. In particular, a test
// that drives ticks in another goroutine must join that goroutine first.
func waitRexWorkers(t *testing.T, h *rexHost) {
	t.Helper()
	done := rexWorkersDone(h)
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("Rex workers did not stop")
	}
}

func rexWorkersDone(h *rexHost) <-chan struct{} {
	done := make(chan struct{})
	go func() { h.workers.Wait(); close(done) }()
	return done
}

func TestRexWorkerJoinIncludesFinalClose(t *testing.T) {
	fake := newFakeRex(t)
	fake.nextBlocks("block:A")
	fake.autoExit(0)
	fake.setScreen("final screen")
	gate := &fakeHeartbeat{due: []string{DocketSubject}}
	s := rexServer(t, fake, Options{Root: t.TempDir(), MoeBin: "/bin/true", Heartbeat: gate})
	fake.hold("do-close")
	// Release non-cancellable calls even when an assertion fails, before
	// the server cleanup joins workers and removes their fixtures.
	t.Cleanup(func() { fake.release("do-close") })
	exited := make(chan struct{})
	onExit := s.children.onExit
	s.children.onExit = func(id string, at time.Time, err error, tail string) {
		onExit(id, at, err, tail)
		close(exited)
	}

	s.heartbeatTick()
	waitFor(t, "held final close", func() bool { return fake.called("do close block:A") })
	c, _ := s.children.get("heartbeat:docket")
	select {
	case <-c.done:
	default:
		t.Fatal("final close started before child completion")
	}
	select {
	case <-exited:
	default:
		t.Fatal("final close started before exit hooks finished")
	}
	h := testRex(s.children)
	h.cancel()
	joined := rexWorkersDone(h)
	select {
	case <-joined:
		t.Fatal("join returned while final close was held")
	case <-time.After(50 * time.Millisecond):
	}
	fake.release("do-close")
	select {
	case <-joined:
	case <-time.After(5 * time.Second):
		t.Fatal("join did not return after final close was released")
	}
	if c.tail() != "final screen" || !slices.Equal(gate.cleanList(), []bool{true}) {
		t.Fatalf("completion lost: tail %q, clean %v", c.tail(), gate.cleanList())
	}
	want := []string{
		"do capture block:A heartbeat:docket@I1 code=0 @I1",
		"do rename block:A heartbeat:docket@I1 -> done:heartbeat:docket@I1 code=0 @I1",
		"do close block:A done:heartbeat:docket@I1 code=0 @I1",
	}
	if calls := fake.calls(); len(calls) < 3 || !slices.Equal(calls[len(calls)-3:], want) {
		t.Fatalf("unexpected completed calls: %q", calls)
	}
}

type heldRideEndedHeartbeat struct {
	fakeHeartbeat
	entered chan struct{}
	release chan struct{}
}

func (h *heldRideEndedHeartbeat) RideEnded(project string, clean bool) {
	close(h.entered)
	<-h.release
	h.fakeHeartbeat.RideEnded(project, clean)
}

func TestRexWorkerJoinIncludesHeartbeatCompletion(t *testing.T) {
	fake := newFakeRex(t)
	fake.nextBlocks("block:A")
	fake.autoExit(1)
	gate := &heldRideEndedHeartbeat{
		fakeHeartbeat: fakeHeartbeat{due: []string{DocketSubject}},
		entered:       make(chan struct{}), release: make(chan struct{}),
	}
	s := rexServer(t, fake, Options{Root: t.TempDir(), MoeBin: "/bin/true", Heartbeat: gate})
	release := sync.OnceFunc(func() { close(gate.release) })
	t.Cleanup(release)
	s.heartbeatTick()
	select {
	case <-gate.entered:
	case <-time.After(5 * time.Second):
		t.Fatal("RideEnded did not start")
	}
	h := testRex(s.children)
	h.cancel()
	joined := rexWorkersDone(h)
	select {
	case <-joined:
		t.Fatal("join returned while RideEnded was held")
	case <-time.After(50 * time.Millisecond):
	}
	release()
	select {
	case <-joined:
	case <-time.After(5 * time.Second):
		t.Fatal("join did not return after RideEnded was released")
	}
	if !slices.Equal(gate.cleanList(), []bool{false}) || s.heartbeat.fails[DocketSubject] != 1 || s.heartbeat.skip[DocketSubject] != 1 {
		t.Fatalf("completion lost: clean %v, failures %v, skips %v", gate.cleanList(), s.heartbeat.fails, s.heartbeat.skip)
	}
	if fake.did("close") {
		t.Fatal("failed block closed")
	}
}

func TestRexWorkerCancellationLeavesLiveJob(t *testing.T) {
	for _, adopted := range []bool{false, true} {
		name := "dispatched"
		if adopted {
			name = "adopted"
		}
		t.Run(name, func(t *testing.T) {
			fake := newFakeRex(t)
			fake.nextBlocks("block:A")
			if adopted {
				fake.addBlock("session:S", "block:A", "heartbeat:docket@I1", nil)
			}
			gate := &fakeHeartbeat{due: []string{DocketSubject}}
			s := rexServer(t, fake, Options{Root: t.TempDir(), MoeBin: "/bin/true", Heartbeat: gate})
			if adopted {
				if err := testRex(s.children).adopt(); err != nil {
					t.Fatal(err)
				}
			} else {
				s.heartbeatTick()
			}
			// Dispatch clears a previous emit file; write the sentinel after it.
			path := rideRunPath(s.opts.Root, DocketSubject)
			if err := os.WriteFile(path, []byte("sentinel\n"), 0o644); err != nil {
				t.Fatal(err)
			}
			waitFor(t, "live Rex wait", func() bool { return fake.called("wait --json --for 30s -s session:S block:A") })
			before := fake.calls()
			h := testRex(s.children)
			h.cancel()
			waitRexWorkers(t, h)
			c, _ := s.children.get("heartbeat:docket")
			select {
			case <-c.done:
				t.Fatal("host cancellation fabricated a remote exit")
			default:
			}
			if len(gate.rideEndedList()) != 0 || len(s.heartbeat.fails) != 0 || len(s.heartbeat.skip) != 0 {
				t.Fatalf("live job acknowledged: ridden %v, failures %v, skips %v", gate.rideEndedList(), s.heartbeat.fails, s.heartbeat.skip)
			}
			if body, err := os.ReadFile(path); err != nil || string(body) != "sentinel\n" {
				t.Fatalf("live emit file changed: %q, %v", body, err)
			}
			if !slices.Equal(before, fake.calls()) {
				t.Fatalf("cancellation made remote calls: before %q, after %q", before, fake.calls())
			}
		})
	}
}

func TestRexHeartbeatPublishedExitWinsCancellation(t *testing.T) {
	for _, adopted := range []bool{false, true} {
		t.Run(map[bool]string{false: "dispatched", true: "adopted"}[adopted], func(t *testing.T) {
			fake := newFakeRex(t)
			fake.addBlock("session:S", "block:A", "heartbeat:docket@I1", intp(1))
			gate := &fakeHeartbeat{}
			s := rexServer(t, fake, Options{Root: t.TempDir(), Heartbeat: gate})
			entered, unblock := make(chan struct{}), make(chan struct{})
			release := sync.OnceFunc(func() { close(unblock) })
			t.Cleanup(release)
			original := s.children.onExit
			s.children.onExit = func(id string, at time.Time, err error, tail string) {
				close(entered)
				<-unblock
				original(id, at, err, tail)
			}
			c := testRex(s.children).register(rexJob{instance: "I1", session: "session:S", block: "block:A", id: "heartbeat:docket", label: "heartbeat:docket@I1"}, adopted, io.Discard)
			select {
			case <-entered:
			case <-time.After(5 * time.Second):
				t.Fatal("exit hook never entered")
			}
			if exited, _ := c.snapshot(); !exited {
				t.Fatal("exit not published")
			}
			testRex(s.children).cancel()
			release()
			waitRexWorkers(t, testRex(s.children))
			if !slices.Equal(gate.cleanList(), []bool{false}) || s.heartbeat.fails[DocketSubject] != 1 || s.heartbeat.skip[DocketSubject] != 1 || !c.isSettled() {
				t.Fatal("published exit lost on cancellation")
			}
		})
	}
}
