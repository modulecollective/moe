package serve

import (
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

// TestRexListingValidatesWholeReply: a block listing from the guarded
// program is accepted whole or not at all. Lua renders an empty list as
// {}, accepted only beside a zero count.
func TestRexListingValidatesWholeReply(t *testing.T) {
	for _, tc := range []struct {
		name  string
		reply string
		valid bool
	}{
		{"empty object", `{"instance":"I1","count":0,"blocks":{}}`, true},
		{"empty array", `{"instance":"I1","count":0,"blocks":[]}`, true},
		{"rows", `{"instance":"I1","count":2,"blocks":[{"block_id":"block:A","label":""},{"block_id":"block:C","label":"shell"}]}`, true},
		{"malformed", `{`, false},
		{"no instance", `{"count":0,"blocks":{}}`, false},
		{"other instance", `{"instance":"I2","count":0,"blocks":{}}`, false},
		{"no count", `{"instance":"I1","blocks":[]}`, false},
		{"null array", `{"instance":"I1","count":0,"blocks":null}`, false},
		{"object with a count", `{"instance":"I1","count":1,"blocks":{}}`, false},
		{"count disagrees", `{"instance":"I1","count":3,"blocks":[{"block_id":"block:A","label":"x"}]}`, false},
		{"string", `{"instance":"I1","count":0,"blocks":""}`, false},
		{"null row", `{"instance":"I1","count":1,"blocks":[null]}`, false},
		{"missing ID", `{"instance":"I1","count":1,"blocks":[{"label":"heartbeat:alpha@I1"}]}`, false},
		{"invalid ID type", `{"instance":"I1","count":1,"blocks":[{"block_id":1,"label":"x"}]}`, false},
		{"invalid label type", `{"instance":"I1","count":1,"blocks":[{"block_id":"block:A","label":1}]}`, false},
		{"unknown field", `{"instance":"I1","count":0,"blocks":{},"revision":3}`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fake := newFakeRex(t)
			fake.reply("do-list", tc.reply, 0)
			h := newRexHost(fake.bin, t.TempDir(), io.Discard)
			t.Cleanup(h.cancel)
			blocks, absent, err := h.list("I1", "session:OLD")
			if (err == nil) != tc.valid || absent {
				t.Fatalf("list = %v, %t, error = %v; valid = %t", blocks, absent, err, tc.valid)
			}
			if !tc.valid && blocks != nil {
				t.Fatalf("invalid listing returned partial blocks: %v", blocks)
			}
		})
	}
}

func seedStartupRexSession(t *testing.T, root string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Join(root, ".moe"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(rexSessionPath(root), []byte("session:OLD\n"), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestRexStartupWaitsForReconciliation(t *testing.T) {
	for _, tc := range []struct {
		name   string
		out    string
		status int
	}{
		{"unavailable", "", 1},
		{"malformed", `{`, 0},
		{"no instance", `{"count":0,"blocks":{}}`, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fake := rexStartupFake(t)
			fake.update(func(s *fakeRexState) { s.Sessions = append(s.Sessions, "session:OLD") })
			fake.reply("do-list", tc.out, tc.status)
			root := t.TempDir()
			seedStartupRexSession(t, root)
			for _, project := range []string{"alpha", "beta"} {
				if err := os.WriteFile(rideRunPath(root, project), []byte("sentinel\n"), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			moe, localArgv := argvRecorder(t, 0)
			gate := &fakeHeartbeat{due: []string{"alpha", "beta"}}
			var log syncBuf
			s := newTestServer(t, Options{Root: root, MoeBin: moe, Heartbeat: gate, Logger: &log})
			s.activity.recordRideRun("alpha", "prior-run")
			s.heartbeat.record("alpha", true)
			s.selectHost()
			for range 2 {
				s.heartbeatTick()
			}
			if testAdoptionError(s) == nil || testPermanentError(s) != nil || testRex(s.children).sessionID() != "session:OLD" {
				t.Fatalf("adoption = %v, host = %v, ID = %q", testAdoptionError(s), testPermanentError(s), testRex(s.children).sessionID())
			}
			if body, _ := os.ReadFile(rexSessionPath(root)); string(body) != "session:OLD\n" {
				t.Fatalf("session identity changed: %q", body)
			}
			if len(fake.effects()) != 0 || fake.called("wait") || fake.called("do inspect") {
				t.Fatalf("unreconciled startup touched Rex: %q", fake.calls())
			}
			if localArgv() != "" || len(gate.rideEndedList()) != 0 || len(s.children.all) != 0 {
				t.Fatal("unreconciled startup dispatched or recorded a child")
			}
			for _, project := range []string{"alpha", "beta"} {
				body, err := os.ReadFile(rideRunPath(root, project))
				if err != nil || string(body) != "sentinel\n" {
					t.Fatalf("%s emit file changed: %q, %v", project, body, err)
				}
			}
			s.activity.mu.Lock()
			alpha := *s.activity.projects["alpha"]
			beta := *s.activity.projects["beta"]
			s.activity.mu.Unlock()
			if alpha.runID != "prior-run" || !alpha.held || !beta.held || !strings.Contains(beta.decision, "rex adoption pending") {
				t.Fatalf("hold lost activity state: alpha = %+v, beta = %+v", alpha, beta)
			}
			s.heartbeat.mu.Lock()
			left, fails := s.heartbeat.skip["alpha"], s.heartbeat.fails["alpha"]
			s.heartbeat.mu.Unlock()
			if left != 1 || fails != 1 || gate.passCount() != 2 || !strings.Contains(log.String(), "heartbeat adoption retry") {
				t.Fatalf("outage consumed backoff or lost tick/log: left %d, fails %d, passes %d, log %q", left, fails, gate.passCount(), log.String())
			}
			s.heartbeat.record("alpha", false)

			// The recovered list includes a live alpha, an already-exited
			// gamma, and blocks that must not become heartbeat children.
			fake.reply("do-list", "", 0)
			fake.addBlock("session:OLD", "block:A", "heartbeat:alpha@I1", nil)
			fake.addBlock("session:OLD", "block:EXIT", "heartbeat:gamma@I1", intp(1))
			fake.addBlock("session:OLD", "block:D", "dash", nil)
			fake.addBlock("session:OLD", "block:X", "shell", nil)
			fake.nextBlocks("block:B")
			s.heartbeatTick()
			a, ok := s.children.get("heartbeat:alpha")
			if !ok || testBlock(s.children, a) != "block:A" || testAdoptionError(s) != nil {
				t.Fatalf("alpha not reconciled before dispatch: child %v, error %v", a, testAdoptionError(s))
			}
			// The adopted live ride holds the server's one slot.
			if _, ok := s.children.get("heartbeat:docket"); ok || len(s.children.all) != 2 {
				t.Fatalf("ride dispatched beside adopted alpha or foreign block adopted: %d children", len(s.children.all))
			}
			if fake.did("launch") || fake.did("create") || fake.did("close block:X") {
				t.Fatalf("recovery duplicated alpha, replaced session, or closed foreign block: %q", fake.effects())
			}
			if body, _ := os.ReadFile(rideRunPath(root, "alpha")); string(body) != "sentinel\n" {
				t.Fatalf("adoption consumed live alpha's emit file: %q", body)
			}
			g, ok := s.children.get("heartbeat:gamma")
			if !ok || testBlock(s.children, g) != "block:EXIT" {
				t.Fatalf("gamma not adopted from block:EXIT: child %v", g)
			}
			select {
			case <-g.settled:
			case <-time.After(5 * time.Second):
				t.Fatal("adopted exited gamma never settled")
			}
			s.heartbeat.mu.Lock()
			gammaFails := s.heartbeat.fails["gamma"]
			s.heartbeat.mu.Unlock()
			if gammaFails != 1 {
				t.Fatalf("adopted exited block backoff = %d, want 1", gammaFails)
			}
			waitFor(t, "live watcher", func() bool { return fake.called("wait --json --for 30s -s session:OLD block:A") })
			before := fake.count("do list")
			s.heartbeatTick()
			if current, _ := s.children.get("heartbeat:alpha"); current != a || fake.count("do list") != before {
				t.Fatalf("later tick repeated adoption: %q", fake.calls())
			}
			if fake.did("launch") {
				t.Fatalf("launched while adopted alpha held the slot: %q", fake.effects())
			}
			fake.exit("block:A", 1)
			select {
			case <-a.settled:
			case <-time.After(5 * time.Second):
				t.Fatal("adopted alpha never settled")
			}
			// Alpha's exit frees the slot for the one root ride.
			fake.autoExit(1)
			s.heartbeatTick()
			b, ok := s.children.get("heartbeat:docket")
			if !ok || testBlock(s.children, b) != "block:B" {
				t.Fatalf("root ride not dispatched once the slot freed: child %v", b)
			}
			waitRexWorkers(t, testRex(s.children))
			launches := 0
			for _, e := range fake.effects() {
				if strings.HasPrefix(e, "launch ") {
					launches++
				}
			}
			if fake.did("close block:D") || launches != 1 {
				t.Fatalf("want the root ride the only launch, the dash block left alone: %q", fake.effects())
			}
			waitFor(t, "completion backoff", func() bool {
				s.heartbeat.mu.Lock()
				defer s.heartbeat.mu.Unlock()
				return s.heartbeat.fails["alpha"] == 1 && s.heartbeat.fails[DocketSubject] == 1
			})
			if got := slices.Sorted(slices.Values(gate.rideEndedList())); !slices.Equal(got, []string{"alpha", DocketSubject, "gamma"}) {
				t.Fatalf("RideEnded = %v; want each completion, adopted or dispatched, recorded once", got)
			}
			s.activity.mu.Lock()
			counts := map[string]int{}
			for _, event := range s.activity.events {
				if event.Kind == "exit" {
					counts[event.Subject]++
				}
			}
			s.activity.mu.Unlock()
			if counts["heartbeat:alpha"] != 1 || counts["heartbeat:gamma"] != 1 || counts["heartbeat:docket"] != 1 {
				t.Fatalf("completion hooks = %v", counts)
			}
		})
	}
}

func TestRexStartupRejectsPartialAdoption(t *testing.T) {
	for _, tc := range []struct {
		name  string
		setup func(*fakeRex)
	}{
		{"no count", func(f *fakeRex) { f.reply("do-list", `{"instance":"I1","blocks":[]}`, 0) }},
		{"row without an ID", func(f *fakeRex) {
			f.reply("do-list", `{"instance":"I1","count":2,"blocks":[{"block_id":"block:A","label":"heartbeat:alpha@I1"},{"label":""}]}`, 0)
		}},
		{"malformed instance suffix", func(f *fakeRex) {
			f.addBlock("session:OLD", "block:A", "heartbeat:alpha@I1", nil)
			f.addBlock("session:OLD", "block:B", "heartbeat:beta@", nil)
		}},
		{"two spellings of one job", func(f *fakeRex) {
			f.addBlock("session:OLD", "block:A", "heartbeat:alpha@I1", nil)
			f.addBlock("session:OLD", "block:B", "heartbeat:alpha", nil)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fake := rexStartupFake(t)
			fake.update(func(s *fakeRexState) { s.Sessions = append(s.Sessions, "session:OLD") })
			tc.setup(fake)
			root := t.TempDir()
			seedStartupRexSession(t, root)
			s := newTestServer(t, Options{Root: root, MoeBin: "/bin/true", Heartbeat: &fakeHeartbeat{due: []string{"alpha"}}})
			s.selectHost()
			s.heartbeatTick()
			if testAdoptionError(s) == nil || len(s.children.all) != 0 || len(fake.effects()) != 0 || fake.called("wait") || fake.called("do inspect") {
				t.Fatalf("invalid listing partially reconciled: error %v, calls %q", testAdoptionError(s), fake.calls())
			}
		})
	}
}

func TestRexStartupRecoversOnIdleTick(t *testing.T) {
	fake := rexStartupFake(t)
	fake.update(func(s *fakeRexState) { s.Sessions = append(s.Sessions, "session:OLD") })
	fake.fail("do-list", 1)
	root := t.TempDir()
	seedStartupRexSession(t, root)
	gate := &fakeHeartbeat{quiet: []string{"alpha"}}
	s := newTestServer(t, Options{Root: root, MoeBin: "/bin/true", Heartbeat: gate})
	s.selectHost()
	fake.fail("do-list", 0)
	s.heartbeatTick()
	if testAdoptionError(s) != nil || !testRex(s.children).ready || len(fake.effects()) != 0 || len(s.children.all) != 0 {
		t.Fatalf("idle recovery failed: error %v, calls %q", testAdoptionError(s), fake.calls())
	}
	before := len(fake.calls())
	s.heartbeatTick()
	if len(fake.calls()) != before {
		t.Fatalf("idle tick repeated adoption: %q", fake.calls()[before:])
	}
	gate.due, gate.quiet = []string{"alpha"}, nil
	fake.nextBlocks("block:A")
	fake.autoExit(1)
	s.heartbeatTick()
	waitRexWorkers(t, testRex(s.children))
	waitFor(t, "eligible ride after idle recovery", func() bool { return len(gate.rideEndedList()) == 1 })
	if testRex(s.children).sessionID() != "session:OLD" || fake.did("create") {
		t.Fatalf("empty block list replaced the session: %q", fake.effects())
	}
}

func TestRexStartupMissingSessionRetainsIdentityOnFailedReplacement(t *testing.T) {
	for _, other := range []bool{false, true} {
		t.Run(map[bool]string{false: "no sessions", true: "another moe session"}[other], func(t *testing.T) {
			fake := rexStartupFake(t)
			fake.dropSession("session:S")
			if other {
				fake.update(func(s *fakeRexState) { s.Sessions = append(s.Sessions, "session:OLD2") })
			}
			fake.fail("do-create", 1)
			fake.autoExit(1)
			root := t.TempDir()
			seedStartupRexSession(t, root)
			gate := &fakeHeartbeat{due: []string{"alpha"}}
			s := newTestServer(t, Options{Root: root, MoeBin: "/bin/true", Heartbeat: gate})
			s.selectHost()
			creates := func() int { return fake.count("do create") }
			// Startup adopts nothing from the missing session and
			// launches nothing; replacement waits for a ride.
			if testAdoptionError(s) != nil || creates() != 0 || len(fake.effects()) != 0 {
				t.Fatalf("startup adoption %v or replaced the session: %q", testAdoptionError(s), fake.calls())
			}
			s.heartbeatTick()
			if testRex(s.children).sessionID() != "session:OLD" || len(s.children.all) != 0 {
				t.Fatalf("failed replacement lost identity: ID %q", testRex(s.children).sessionID())
			}
			if body, _ := os.ReadFile(rexSessionPath(root)); string(body) != "session:OLD\n" {
				t.Fatalf("failed replacement changed persisted ID: %q", body)
			}
			if creates() != 1 {
				t.Fatalf("the ride must make one replacement attempt: %q", fake.calls())
			}

			// Absence was true on that tick; it is not cached permission
			// to create another session while the next probe is unavailable.
			fake.fail("do-session", 1)
			s.heartbeatTick()
			if creates() != 1 || len(s.children.all) != 0 || len(gate.rideEndedList()) != 0 || testRex(s.children).sessionID() != "session:OLD" {
				t.Fatalf("later uncertainty created a replacement/phantom: %q", fake.calls())
			}
			fake.fail("do-session", 0)
			fake.fail("do-create", 0)
			fake.nextSessions("session:NEW")
			fake.nextBlocks("block:A", "block:B")
			s.heartbeatTick()
			waitRexWorkers(t, testRex(s.children))
			waitFor(t, "replacement ride backoff", func() bool {
				s.heartbeat.mu.Lock()
				defer s.heartbeat.mu.Unlock()
				return s.heartbeat.fails[DocketSubject] == 1
			})
			if creates() != 2 || testRex(s.children).sessionID() != "session:NEW" {
				t.Fatalf("confirmed absence did not recover: %q", fake.calls())
			}
			if body, _ := os.ReadFile(rexSessionPath(root)); string(body) != "session:NEW\n" {
				t.Fatalf("successful replacement not persisted: %q", body)
			}
			if b, _ := fake.block("block:A"); b.Session != "session:NEW" || b.Label != "done:heartbeat:docket@I1" {
				t.Fatalf("ride missing from replacement: %+v", b)
			}
			s.heartbeat.record(DocketSubject, false)
			s.heartbeatTick()
			waitRexWorkers(t, testRex(s.children))
			waitFor(t, "second ride", func() bool { return len(gate.rideEndedList()) == 2 })
			if b, _ := fake.block("block:B"); creates() != 2 || b.Session != "session:NEW" {
				t.Fatalf("next ride did not reuse replacement: %q", fake.calls())
			}
		})
	}
}
