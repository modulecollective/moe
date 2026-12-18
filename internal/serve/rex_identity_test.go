package serve

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/modulecollective/moe/internal/conversation"
)

// These tests reproduce the reported failure: a Rex server restart
// restores every session, block ID and label, each block with a fresh
// shell, and that shell's exit was read as the original job's. The fake's
// restart does what Rex does; then the restored shell exits, clean or not.
// Serve must never take that exit, screen or label as the job's.

// requireTargetBlocked asserts that an unresolved launch still refuses a
// second launch request for its target.
func requireTargetBlocked(t *testing.T, store *conversation.Store, l conversation.Launch) {
	t.Helper()
	again, origin := l.Action, l.Origin
	again.ID, origin.Action = "again", "again"
	if _, err := store.PrepareLaunch(again, &origin, l.Target, l.Scope, conversation.LaunchExecution{Kind: conversation.LaunchRun}, time.Now()); !errors.Is(err, conversation.ErrUnresolved) {
		t.Fatalf("unresolved target accepted another launch: %v", err)
	}
}

// lastUnknown is the detail of the launch's latest unknown event.
func lastUnknown(l conversation.Launch) string {
	e, _ := launchEvidence(l, conversation.LaunchUnknown)
	return e.Detail
}

func TestRexRestartConfersNoConversationExit(t *testing.T) {
	for _, boundary := range []string{"startup", "late adoption", "in-flight wait", "due monitor pass"} {
		for _, receipted := range []bool{true, false} {
			for _, code := range []int{0, 1, rexNoExitCode} {
				name := fmt.Sprintf("%s/receipt=%t/shell-exit=%d", boundary, receipted, code)
				t.Run(name, func(t *testing.T) {
					store, l := conversationJobFixture(t)
					l = rexDispatch(t, store, l)
					label := conversationChildPrefix + l.ID
					if receipted {
						l = jobEvent(t, store, l, conversation.LaunchEvent{Kind: conversation.LaunchHostReceipt, Host: "rex", Job: "block:J"})
					}
					bin, argv := argvRecorder(t, 0)
					s, jobs := conversationJobServer(t, store, bin)
					fake := newFakeRex(t)
					fake.addBlock("session:S", "block:J", label, nil)
					h := conversationRex(t, s, fake)
					restart := func() {
						fake.restart("I2")
						fake.exit("block:J", code)
					}
					switch boundary {
					case "startup":
						restart()
						h.ready = false
					case "late adoption":
						restart()
					case "in-flight wait":
						if err := dueTick(jobs); err != nil {
							t.Fatal(err)
						}
						waitFor(t, "watcher in wait", func() bool { return fake.called("wait ") })
						restart()
						waitFor(t, "restart recorded", func() bool {
							got, err := store.ReadLaunch(l.ID)
							return err == nil && lastUnknown(got) == rexRestartedDetail
						})
					case "due monitor pass":
						fake.hold("wait")
						t.Cleanup(func() { fake.release("wait") })
						if err := dueTick(jobs); err != nil {
							t.Fatal(err)
						}
						waitFor(t, "watcher in wait", func() bool { return fake.called("wait ") })
						restart()
					}
					for range 3 {
						if err := dueTick(jobs); err != nil {
							t.Fatal(err)
						}
					}
					fake.release("wait")
					h.cancel()
					waitRexWorkers(t, h)

					got := jobResult(t, store, l.ID, "launch status unknown")
					if detail := lastUnknown(got); detail != rexRestartedDetail {
						t.Fatalf("unknown detail %q, want the restart named", detail)
					}
					if _, exited := launchEvidence(got, conversation.LaunchExited); exited || got.Settled() {
						t.Fatalf("restored shell's exit became the job's: %+v", got.Events)
					}
					// A pass before the restart rightly receipts the block
					// its own instance listed.
					wantReceipt := receipted || boundary == "in-flight wait" || boundary == "due monitor pass"
					if receipt, ok := launchEvidence(got, conversation.LaunchHostReceipt); ok != wantReceipt || (ok && receipt.Job != "block:J") {
						t.Fatalf("receipt invented or changed: %+v", got.Events)
					}
					if fake.called("do capture") || len(fake.effects()) != 0 || argv() != "" {
						t.Fatalf("restored block was captured, changed or relaunched: calls %q, effects %q, local %q", fake.calls(), fake.effects(), argv())
					}
					if fake.blockLabel("block:J") != label {
						t.Fatal("restored block's label changed")
					}
					requireTargetBlocked(t, store, got)
				})
			}
		}
	}
}

// A dispatch recorded before dispatches carried their instance confers
// no authority: the launch becomes unknown without one Rex call naming
// its block, at startup or later.
func TestRexLegacyDispatchConfersNoAuthority(t *testing.T) {
	for _, startup := range []bool{true, false} {
		t.Run(fmt.Sprintf("startup=%t", startup), func(t *testing.T) {
			store, l := conversationJobFixture(t)
			l = jobEvent(t, store, l, conversation.LaunchEvent{Kind: conversation.LaunchDispatching, Host: "rex"})
			l = jobEvent(t, store, l, conversation.LaunchEvent{Kind: conversation.LaunchHostReceipt, Host: "rex", Job: "block:J"})
			label := conversationChildPrefix + l.ID
			bin, argv := argvRecorder(t, 0)
			s, jobs := conversationJobServer(t, store, bin)
			fake := newFakeRex(t)
			fake.addBlock("session:S", "block:J", label, intp(0))
			h := conversationRex(t, s, fake)
			h.ready = !startup
			for range 3 {
				if err := dueTick(jobs); err != nil {
					t.Fatal(err)
				}
			}
			h.cancel()
			waitRexWorkers(t, h)
			got := jobResult(t, store, l.ID, "launch status unknown")
			if detail := lastUnknown(got); detail != rexUnboundDetail {
				t.Fatalf("unknown detail %q, want the missing binding named", detail)
			}
			if fake.called("do inspect") || fake.called("wait") || fake.called("do capture") || len(fake.effects()) != 0 || argv() != "" {
				t.Fatalf("legacy launch observed or touched its block: %q", fake.calls())
			}
			if _, ok := s.children.get(label); ok {
				t.Fatal("legacy block registered")
			}
			requireTargetBlocked(t, store, got)
		})
	}
}

// Evidence a previous instance left — an exit recorded but not yet
// acknowledged, or a successful screen awaiting its close — is never
// finished by a new instance, which cannot vouch for the block.
func TestRexRestartLeavesSettledEvidenceAlone(t *testing.T) {
	for _, tc := range []struct {
		name, label string
		code        int
	}{
		{"settled active label", "conversation:%s", 7},
		{"retained success awaiting close", "done:conversation:%s", 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store, l := conversationJobFixture(t)
			l = rexDispatch(t, store, l)
			l = jobEvent(t, store, l, conversation.LaunchEvent{Kind: conversation.LaunchHostReceipt, Host: "rex", Job: "block:J"})
			code := tc.code
			l = jobEvent(t, store, l, conversation.LaunchEvent{Kind: conversation.LaunchExited, ExitCode: &code, Detail: "job host observed process exit"})
			before := l.Report()
			bin, _ := argvRecorder(t, 0)
			s, jobs := conversationJobServer(t, store, bin)
			fake := newFakeRex(t)
			label := fmt.Sprintf(tc.label, l.ID)
			fake.addBlock("session:S", "block:J", label, intp(code))
			fake.restart("I2")
			fake.exit("block:J", code) // the restored shell agrees, by chance
			h := conversationRex(t, s, fake)
			h.ready = false
			for range 2 {
				if err := dueTick(jobs); err != nil {
					t.Fatal(err)
				}
			}
			h.cancel()
			waitRexWorkers(t, h)
			if len(fake.effects()) != 0 || fake.called("do capture") {
				t.Fatalf("new instance finished an old instance's block: %q", fake.calls())
			}
			if fake.blockLabel("block:J") != label {
				t.Fatal("old block relabelled")
			}
			got, err := store.ReadLaunch(l.ID)
			if err != nil || got.Report().State != before.State || len(got.Events) != len(l.Events) {
				t.Fatalf("settled evidence rewritten: %+v %v", got.Events, err)
			}
		})
	}
}

// A heartbeat ride whose server restarts under its wait is not reported
// as ended: the slot stays held, visibly, with nothing touched.
func TestRexRestartHoldsInFlightHeartbeat(t *testing.T) {
	fake := newFakeRex(t)
	fake.nextBlocks("block:B1")
	gate := &fakeHeartbeat{due: []string{DocketSubject}}
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, ".moe"), 0o755); err != nil {
		t.Fatal(err)
	}
	moe, _ := argvRecorder(t, 0)
	s := rexServer(t, fake, Options{Root: root, MoeBin: moe, Heartbeat: gate})
	h := testRex(s.children)
	t.Cleanup(func() { h.cancel(); waitRexWorkers(t, h) })
	s.heartbeatTick()
	waitFor(t, "ride in wait", func() bool { return fake.called("wait ") })
	if err := os.WriteFile(rideRunPath(root, DocketSubject), []byte("sentinel\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	fake.restart("I2")
	fake.exit("block:B1", 0)
	c, _ := s.children.get(heartbeatChildPrefix + DocketSubject)
	waitFor(t, "slot held", func() bool { return c.holdReason() != "" })
	s.heartbeatTick()
	if len(gate.rideEndedList()) != 0 || len(fake.effects()) != 1 || fake.called("do capture") {
		t.Fatalf("restored shell ended the ride: ended %v, calls %q, effects %q", gate.rideEndedList(), fake.calls(), fake.effects())
	}
	if body, err := os.ReadFile(rideRunPath(root, DocketSubject)); err != nil || string(body) != "sentinel\n" {
		t.Fatalf("hold consumed the emit file: %q, %v", body, err)
	}
	if lines := tickLines(s); len(lines) == 0 || !strings.Contains(lines[len(lines)-1], "held") {
		t.Errorf("tick lines = %q, want the hold named", lines)
	}
	if got, err := s.children.spawn("heartbeat:docket", moe, nil, root, io.Discard); got != nil || err == nil {
		t.Fatal("held slot allowed a replacement")
	}
	if fake.blockLabel("block:B1") != "heartbeat:docket@I1" {
		t.Fatal("restored block relabelled")
	}
}

// Every effect is checked against the job's instance on the connection
// that performs it, so a restart between two steps stops the second.
func TestRexInstanceChangeBetweenSteps(t *testing.T) {
	t.Run("before launch", func(t *testing.T) {
		store, l := conversationJobFixture(t)
		bin, argv := argvRecorder(t, 0)
		s, jobs := conversationJobServer(t, store, bin)
		fake := newFakeRex(t)
		h := conversationRex(t, s, fake)
		// Preflight and dispatch bind I1; the server restarts before the
		// launch call reaches it.
		before := s.children.beforeLaunch
		s.children.beforeLaunch = func(id string) {
			fake.restart("I2")
			if before != nil {
				before(id)
			}
		}
		if err := dueTick(jobs); err != nil {
			t.Fatal(err)
		}
		got := jobResult(t, store, l.ID, "launch failed")
		if dispatch, _ := launchEvidence(got, conversation.LaunchDispatching); dispatch.Instance != "I1" || fake.did("launch") || argv() != "" {
			t.Fatalf("launch reached a server the dispatch did not bind: %+v, %q", dispatch, fake.effects())
		}
		s.children.beforeLaunch = before
		retry := prepareConversationJob(t, store, "fresh-request")
		fake.autoExit(7)
		if err := dueTick(jobs); err != nil {
			t.Fatal(err)
		}
		waitRexWorkers(t, h)
		got = jobResult(t, store, retry.ID, "failed")
		if dispatch, _ := launchEvidence(got, conversation.LaunchDispatching); dispatch.Instance != "I2" {
			t.Fatalf("fresh request not bound to the new instance: %+v", dispatch)
		}
	})

	t.Run("between capture and acknowledgment", func(t *testing.T) {
		store, l := conversationJobFixture(t)
		bin, _ := argvRecorder(t, 0)
		s, jobs := conversationJobServer(t, store, bin)
		fake := newFakeRex(t)
		fake.nextBlocks("block:J")
		fake.autoExit(7)
		fake.hold("do-rename")
		t.Cleanup(func() { fake.release("do-rename") })
		h := conversationRex(t, s, fake)
		if err := dueTick(jobs); err != nil {
			t.Fatal(err)
		}
		waitFor(t, "acknowledgment in flight", func() bool { return fake.called("do rename") })
		fake.restart("I2")
		fake.release("do-rename")
		waitRexWorkers(t, h)
		// The exit came from the job's own instance before the restart.
		got := jobResult(t, store, l.ID, "failed")
		if exit, _ := launchEvidence(got, conversation.LaunchExited); exit.ExitCode == nil || *exit.ExitCode != 7 {
			t.Fatalf("observed exit lost: %+v", got.Events)
		}
		if fake.did("rename") || fake.blockLabel("block:J") != conversationChildPrefix+l.ID {
			t.Fatalf("acknowledgment reached the restored block: %q", fake.effects())
		}
	})

	t.Run("before a clean heartbeat close", func(t *testing.T) {
		fake := newFakeRex(t)
		fake.nextBlocks("block:B1")
		fake.autoExit(0)
		fake.hold("do-close")
		t.Cleanup(func() { fake.release("do-close") })
		gate := &fakeHeartbeat{due: []string{DocketSubject}}
		moe, _ := argvRecorder(t, 0)
		s := rexServer(t, fake, Options{Root: t.TempDir(), MoeBin: moe, Heartbeat: gate})
		h := testRex(s.children)
		s.heartbeatTick()
		waitFor(t, "close in flight", func() bool { return fake.called("do close") })
		fake.restart("I2")
		fake.release("do-close")
		waitRexWorkers(t, h)
		if fake.did("close") {
			t.Fatalf("close reached the restored block: %q", fake.effects())
		}
		h.cancel()
	})
}
