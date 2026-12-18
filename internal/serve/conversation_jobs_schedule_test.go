//go:build unix

package serve

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/modulecollective/moe/internal/actionorigin"
	"github.com/modulecollective/moe/internal/conversation"
	"github.com/modulecollective/moe/internal/git"
	"github.com/modulecollective/moe/internal/git/gittest"
	"github.com/modulecollective/moe/internal/runsock"
	"github.com/modulecollective/moe/internal/runsock/runsocktest"
)

// testClock is the monitor's controllable clock.
type testClock struct {
	mu sync.Mutex
	at time.Time
}

func (c *testClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.at
}

func (c *testClock) Advance(d time.Duration) {
	c.mu.Lock()
	c.at = c.at.Add(d)
	c.mu.Unlock()
}

// quietHarness drives the monitor pass by pass over the quiet workload with a
// started coordinator, fake Rex, in-memory owner transport and a fake clock.
type quietHarness struct {
	t        *testing.T
	store    *conversation.Store
	launches []conversation.Launch
	s        *server
	jobs     *conversationJobs
	fake     *fakeRex
	h        *rexHost
	clock    *testClock
	start    string // HEAD before the first pass
	elapsed  time.Duration

	resolved atomic.Int64
	gitCalls atomic.Int64
	rexSeen  int
}

type passCost struct {
	git, resolved int
	probes        map[string]int // Rex process reads by block
	calls         []string       // every Rex call during the pass
}

func newQuietHarness(t *testing.T, n int) *quietHarness {
	t.Helper()
	q := &quietHarness{t: t}
	// Parked watchers must stay in their held wait however slowly the
	// passes run (the race detector), so no wait times out into a read.
	bound := rexWaitBound
	rexWaitBound = time.Hour
	t.Cleanup(func() { rexWaitBound = bound })
	// Installed before any goroutine can run Git, and restored after the
	// cleanups registered below have stopped them.
	prior := git.Hook
	git.Hook = func(string, []string, time.Duration, error) { q.gitCalls.Add(1) }
	t.Cleanup(func() { git.Hook = prior })
	root := newGitServeRoot(t)
	q.store = &conversation.Store{Root: root}
	q.launches = quietConversationJobs(t, q.store, n)
	network := runsocktest.New()
	t.Cleanup(runsock.SetTransport(network.Listen, network.Dial))
	q.s = quietServer(t, q.store, &q.resolved)
	c := q.s.conversationService()
	if err := c.ReconcileBeforeStart(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := c.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	q.fake = quietRex(t, q.launches)
	q.h = newRexHost(q.fake.bin, root, io.Discard)
	q.h.session = "session:S"
	installTestRex(q.s.children, q.h)
	q.h.ready = false // the first pass adopts every open block
	t.Cleanup(func() { q.h.cancel(); waitRexWorkers(t, q.h) })
	q.jobs = newConversationJobs(q.s)
	q.clock = &testClock{at: time.Now()}
	q.jobs.now = q.clock.Now
	q.start = gittest.HeadSHA(t, root)
	return q
}

// pass advances the clock by d and runs one monitor pass.
func (q *quietHarness) pass(d time.Duration) passCost {
	q.t.Helper()
	cost, err := q.tryPass(d)
	if err != nil {
		q.t.Fatal(err)
	}
	return cost
}

func (q *quietHarness) tryPass(d time.Duration) (passCost, error) {
	q.t.Helper()
	q.clock.Advance(d)
	q.elapsed += d
	gitBefore, resolvedBefore := q.gitCalls.Load(), q.resolved.Load()
	err := q.jobs.tick(context.Background())
	cost := passCost{git: int(q.gitCalls.Load() - gitBefore), resolved: int(q.resolved.Load() - resolvedBefore), probes: map[string]int{}}
	calls := q.fake.calls()
	cost.calls = calls[q.rexSeen:]
	q.rexSeen = len(calls)
	for _, call := range cost.calls {
		if rest, ok := strings.CutPrefix(call, "do inspect "); ok {
			if fields := strings.Fields(rest); len(fields) > 1 {
				cost.probes[fields[1]]++
			}
		}
	}
	return cost, err
}

// until runs one-second passes until done holds, failing after limit passes.
func (q *quietHarness) until(what string, limit int, done func() bool) int {
	q.t.Helper()
	for i := 1; i <= limit; i++ {
		q.pass(time.Second)
		if done() {
			return i
		}
	}
	q.t.Fatalf("%s not noticed within %d one-second passes", what, limit)
	return 0
}

// parked waits until n watchers sit in their held wait, after the one
// process read each makes first, and drops those reads from the next
// pass's cost.
func (q *quietHarness) parked(n int) {
	q.t.Helper()
	waitFor(q.t, "watchers parked in wait", func() bool { return countCalls(q.fake.calls(), "wait ", "") >= n })
	q.rexSeen = len(q.fake.calls())
}

func (q *quietHarness) launch(id string) conversation.Launch {
	q.t.Helper()
	l, err := q.store.ReadLaunch(id)
	if err != nil {
		q.t.Fatal(err)
	}
	return l
}

func (q *quietHarness) kinds(id string) []string {
	var kinds []string
	for _, e := range q.launch(id).Events {
		kinds = append(kinds, e.Kind)
	}
	return kinds
}

// monitorCommits lists journal commits since the harness began that record
// conversation evidence.
func (q *quietHarness) monitorCommits() []string {
	q.t.Helper()
	out, err := git.Output(q.store.Root, "log", "--format=%s", q.start+"..HEAD")
	if err != nil {
		q.t.Fatal(err)
	}
	var subjects []string
	for line := range strings.SplitSeq(strings.TrimSpace(out), "\n") {
		if strings.HasPrefix(line, "Record conversation") || strings.HasPrefix(line, "Recover MoE conversation") {
			subjects = append(subjects, line)
		}
	}
	return subjects
}

func (q *quietHarness) rewriteState() {
	q.t.Helper()
	body, err := git.Output(q.store.Root, "show", "HEAD:conversation/state.json")
	if err != nil {
		q.t.Fatal(err)
	}
	var compact bytes.Buffer
	if err := json.Compact(&compact, []byte(body)); err != nil {
		q.t.Fatal(err)
	}
	gittest.WriteAndCommit(q.t, q.store.Root, "conversation/state.json", compact.String(), "Rewrite conversation state as a checkpoint would")
}

func countCalls(calls []string, prefix, contains string) int {
	n := 0
	for _, c := range calls {
		if strings.HasPrefix(c, prefix) && strings.Contains(c, contains) {
			n++
		}
	}
	return n
}

func TestConversationJobsIdleBound(t *testing.T) {
	for _, n := range []int{1, 10} {
		t.Run(fmt.Sprintf("jobs=%d", n), func(t *testing.T) {
			q := newQuietHarness(t, n)
			first := q.pass(0)
			if len(first.probes) != n || first.resolved != n {
				t.Fatalf("startup pass probed %d jobs and resolved %d actions, want %d each", len(first.probes), first.resolved, n)
			}
			q.parked(n)
			checks := map[string][]int{}
			var refreshes []int
			for second := 1; second <= 200; second++ {
				switch second {
				case 100:
					gittest.WriteAndCommit(t, q.store.Root, "unrelated.txt", "journal work", "Unrelated journal commit")
				case 105:
					q.rewriteState()
				}
				cost := q.pass(time.Second)
				for block, k := range cost.probes {
					if k != 1 {
						t.Fatalf("second %d probed %s %d times", second, block, k)
					}
					checks[block] = append(checks[block], second)
				}
				if cost.resolved > 0 {
					if cost.resolved != n {
						t.Fatalf("second %d refresh resolved %d actions, want %d", second, cost.resolved, n)
					}
					refreshes = append(refreshes, second)
					continue
				}
				limit := 1
				switch second {
				case 100:
					limit = 2 // HEAD moved: one listing finds nothing changed
				case 105:
					limit = 3 // and the rewritten index is decoded once
				}
				if cost.git > limit {
					t.Fatalf("second %d cost %d Git calls, want at most %d", second, cost.git, limit)
				}
				if len(cost.probes) == 0 && len(cost.calls) != countCalls(cost.calls, "wait ", "") {
					t.Fatalf("second %d made Rex calls between due checks: %q", second, cost.calls)
				}
			}
			// Backoff doubles from one second to the cap, measured from each
			// completed check; the commits at 100 and 105 do not reset it.
			want := []int{1, 3, 7, 15, 31, 61, 91, 121, 151, 181}
			for i := range n {
				if got := checks[quietBlock(i)]; !slices.Equal(got, want) {
					t.Fatalf("%s checked at %v, want %v", quietBlock(i), got, want)
				}
			}
			if want := []int{60, 120, 180}; !slices.Equal(refreshes, want) {
				t.Fatalf("safety refreshes at %v, want %v", refreshes, want)
			}
			// A deliberately slow pass is followed by one check per job, not a burst.
			slow := q.pass(5 * time.Minute)
			if len(slow.probes) != n || slow.resolved != n {
				t.Fatalf("after a slow pass: %d jobs probed, %d resolved", len(slow.probes), slow.resolved)
			}
			for block, k := range slow.probes {
				if k != 1 {
					t.Fatalf("slow pass probed %s %d times", block, k)
				}
			}
			if next := q.pass(time.Second); len(next.probes) != 0 || next.resolved != 0 {
				t.Fatalf("catch-up burst after a slow pass: %+v", next)
			}
			if commits := q.monitorCommits(); len(commits) != 0 {
				t.Fatalf("idle monitor wrote the journal: %q", commits)
			}
			all := q.fake.calls()
			if q.fake.did("launch") || q.fake.did("rename") || q.fake.did("close") {
				t.Fatalf("idle monitor launched or acknowledged: %q", all)
			}
		})
	}
}

func TestConversationJobsNoticeProgressWhileQuiet(t *testing.T) {
	q := newQuietHarness(t, 10)
	bin, argv := argvRecorder(t, 0)
	q.s.opts.MoeBin = bin
	// Job 7's watcher will see its exit; job 8's watcher is stuck in a
	// wait that never returns, so its exit is visible only through the
	// monitor's process read.
	q.fake.reply("wait@"+quietBlock(7), "", 0)
	q.fake.reply("wait@"+quietBlock(8), "", 0)
	q.fake.hold("wait@" + quietBlock(7))
	q.fake.hold("wait@" + quietBlock(8))
	t.Cleanup(func() { q.fake.release("wait@" + quietBlock(7)); q.fake.release("wait@" + quietBlock(8)) })
	q.pass(0)
	q.parked(10)
	for range 70 { // every job now waits 30 seconds between checks
		q.pass(time.Second)
	}

	t.Run("prepared launch", func(t *testing.T) {
		fresh := prepareQuietLaunch(t, q.store, "fresh")
		q.fake.nextBlocks("block:fresh")
		cost := q.pass(time.Second)
		quiet := 0
		for i := range q.launches {
			quiet += cost.probes[quietBlock(i)]
		}
		if countCalls(cost.calls, "do launch ", "conversation:"+fresh.ID) != 1 || quiet != 0 {
			t.Fatalf("new launch not dispatched on the next pass, or quiet jobs probed: %q", cost.calls)
		}
		if receipt, ok := launchEvidence(q.launch(fresh.ID), conversation.LaunchHostReceipt); !ok || receipt.Job != "block:fresh" {
			t.Fatalf("dispatch receipt missing: %v", q.kinds(fresh.ID))
		}
		q.pass(time.Second)
		if n := countCalls(q.fake.calls(), "do launch ", ""); n != 1 {
			t.Fatalf("launch dispatched %d times", n)
		}
	})

	t.Run("launch changed without an index edit", func(t *testing.T) {
		stateBlob := func() string {
			blob, err := git.Output(q.store.Root, "rev-parse", "HEAD:conversation/state.json")
			if err != nil {
				t.Fatal(err)
			}
			return blob
		}
		stateBefore := stateBlob()
		id := q.launches[3].ID
		quietEvent(t, q.store, id, conversation.LaunchEvent{Kind: conversation.LaunchWaiting, Owner: "gone-owner-3", Stage: "build", Detail: "provider reset pending"})
		if stateBlob() != stateBefore {
			t.Fatal("fixture edited the index")
		}
		cost := q.pass(time.Second)
		for i := range q.launches {
			if want := map[bool]int{true: 1}[i == 3]; cost.probes[quietBlock(i)] != want {
				t.Fatalf("changed launch not checked alone among the quiet jobs: %v", cost.probes)
			}
		}
		if kinds := q.kinds(id); kinds[len(kinds)-1] != conversation.LaunchUnknown || kinds[len(kinds)-2] != conversation.LaunchWaiting {
			t.Fatalf("return to unknown after the wait not recorded: %v", kinds)
		}
	})

	t.Run("owner loss and return", func(t *testing.T) {
		owned := prepareQuietLaunch(t, q.store, "owned")
		owner, err := runsock.Listen(runsock.RuntimeDir(), runsock.Identity{Root: q.store.Root, Project: "alpha", Run: "owned"}, runsock.Status{Origin: runsock.Origin{Host: "rex", ConversationLaunch: owned.ID}})
		if err != nil {
			t.Fatal(err)
		}
		defer owner.Close()
		generation := owner.Snapshot().Generation
		quietEvent(t, q.store, owned.ID, conversation.LaunchEvent{Kind: conversation.LaunchDispatching, Host: "rex", Instance: "I1", Session: "session:S"})
		quietEvent(t, q.store, owned.ID, conversation.LaunchEvent{Kind: conversation.LaunchHostReceipt, Host: "rex", Job: "block:owned"})
		quietEvent(t, q.store, owned.ID, conversation.LaunchEvent{Kind: conversation.LaunchClaimed, Owner: generation})
		quietEvent(t, q.store, owned.ID, conversation.LaunchEvent{Kind: conversation.LaunchAdmitted, Owner: generation, Stage: "build"})
		q.fake.addBlock("session:S", "block:owned", conversationChildPrefix+owned.ID, nil)
		q.until("matching owner", 1, func() bool { return slices.Contains(q.kinds(owned.ID), conversation.LaunchObserved) })
		for range 70 {
			q.pass(time.Second)
		}
		owner.Update(func(s *runsock.Status) { s.Origin.ConversationLaunch = "elsewhere" })
		q.until("owner loss", 30, func() bool {
			kinds := q.kinds(owned.ID)
			return kinds[len(kinds)-1] == conversation.LaunchUnknown
		})
		for range 70 {
			q.pass(time.Second)
		}
		owner.Update(func(s *runsock.Status) { s.Origin.ConversationLaunch = owned.ID })
		q.until("owner return", 30, func() bool {
			kinds := q.kinds(owned.ID)
			return kinds[len(kinds)-1] == conversation.LaunchObserved
		})
		for range 40 {
			q.pass(time.Second)
		}
		kinds := q.kinds(owned.ID)
		if want := []string{conversation.LaunchAdmitted, conversation.LaunchObserved, conversation.LaunchUnknown, conversation.LaunchObserved}; !slices.Equal(kinds[len(kinds)-4:], want) {
			t.Fatalf("owner transitions recorded as %v, want each once", kinds)
		}
	})

	t.Run("missing host restored", func(t *testing.T) {
		lost := prepareQuietLaunch(t, q.store, "lost")
		quietEvent(t, q.store, lost.ID, conversation.LaunchEvent{Kind: conversation.LaunchDispatching, Host: "rex", Instance: "I1", Session: "session:S"})
		q.pass(time.Second)
		if kinds := q.kinds(lost.ID); kinds[len(kinds)-1] != conversation.LaunchUnknown {
			t.Fatalf("missing host not recorded unknown: %v", kinds)
		}
		for range 70 {
			q.pass(time.Second)
		}
		q.fake.addBlock("session:S", "block:lost", conversationChildPrefix+lost.ID, nil)
		q.until("restored host", 30, func() bool {
			receipt, ok := launchEvidence(q.launch(lost.ID), conversation.LaunchHostReceipt)
			return ok && receipt.Job == "block:lost"
		})
		if child, ok := q.s.children.get(conversationChildPrefix + lost.ID); !ok || child.job != "block:lost" {
			t.Fatal("restored block not adopted")
		}
	})

	t.Run("exit during backoff", func(t *testing.T) {
		id := q.launches[7].ID
		q.fake.exit(quietBlock(7), 7)
		q.fake.release("wait@" + quietBlock(7))
		// The watcher records the exit with no monitor pass at all.
		waitFor(t, "watcher exit receipt", func() bool { return q.launch(id).Settled() })
		waitFor(t, "acknowledgment", func() bool { return countCalls(q.fake.calls(), "do rename "+quietBlock(7), "") == 1 })
		q.rexSeen = len(q.fake.calls()) // the watcher's own reads are not monitor probes
		for range 40 {
			if cost := q.pass(time.Second); cost.probes[quietBlock(7)] != 0 {
				t.Fatalf("settled job still probed: %q", cost.calls)
			}
		}
		if exits := strings.Count(strings.Join(q.kinds(id), " "), conversation.LaunchExited); exits != 1 || countCalls(q.fake.calls(), "do rename "+quietBlock(7), "") != 1 {
			t.Fatalf("exit settled %d times, acknowledged %d", exits, countCalls(q.fake.calls(), "do rename "+quietBlock(7), ""))
		}
	})

	t.Run("exit visible only through last_exit", func(t *testing.T) {
		id := q.launches[8].ID
		q.fake.exit(quietBlock(8), 3)
		q.until("last_exit", 30, func() bool { return q.launch(id).Settled() })
		if countCalls(q.fake.calls(), "do rename "+quietBlock(8), "") != 0 {
			t.Fatal("monitor acknowledged the block itself")
		}
		q.fake.release("wait@" + quietBlock(8))
		waitFor(t, "acknowledgment after the durable exit", func() bool { return countCalls(q.fake.calls(), "do rename "+quietBlock(8), "") == 1 })
		exit, _ := launchEvidence(q.launch(id), conversation.LaunchExited)
		if exits := strings.Count(strings.Join(q.kinds(id), " "), conversation.LaunchExited); exits != 1 || *exit.ExitCode != 3 {
			t.Fatalf("dropped wait settled %d times: %v", exits, q.kinds(id))
		}
	})

	all := q.fake.calls()
	if countCalls(all, "do launch ", "") != 1 || argv() != "" {
		t.Fatalf("quiet jobs were relaunched: %q, local %q", all, argv())
	}
	for i, l := range q.launches {
		if i != 7 && i != 8 && q.launch(l.ID).Settled() {
			t.Fatalf("quiet job %d settled without a host exit", i)
		}
	}
	// A target whose launch is still unresolved refuses another one.
	first := q.launches[0]
	again, origin := first.Action, first.Origin
	again.ID, origin.Action = "again", "again"
	if _, err := q.store.PrepareLaunch(again, &origin, first.Target, first.Scope, conversation.LaunchExecution{Kind: conversation.LaunchRun}, time.Now()); !errors.Is(err, conversation.ErrUnresolved) {
		t.Fatalf("unresolved target accepted another launch: %v", err)
	}
}

func TestConversationJobsSafetyRefreshResolvesNonLaunchAction(t *testing.T) {
	root := newGitServeRoot(t)
	store := &conversation.Store{Root: root}
	turn, err := store.Accept("effect", "Apply the effect.", time.Now().UTC())
	if err != nil {
		t.Fatal(err)
	}
	var user conversation.OperatorMessage
	if err := json.Unmarshal(turn.Events[0].Payload, &user); err != nil {
		t.Fatal(err)
	}
	a := conversation.Action{ID: "effect", MessageID: user.MessageID, Kind: "fixture_effect", Target: "alpha/target", Arguments: json.RawMessage(`{}`)}
	for _, e := range []struct {
		kind    string
		payload any
	}{{conversation.ActionIntent, a}, {conversation.Terminal, conversation.TurnStatus{State: "interrupted"}}} {
		event, err := conversation.NewEvent(turn.Reference.ID, uint64(len(turn.Events)+1), time.Now().UTC(), e.kind, e.payload)
		if err != nil {
			t.Fatal(err)
		}
		turn.Events = append(turn.Events, event)
	}
	if err := store.Checkpoint(turn.Reference.ID, turn.Events, nil); err != nil {
		t.Fatal(err)
	}
	var outcome atomic.Value
	outcome.Store("unknown")
	var resolved atomic.Int64
	network := runsocktest.New()
	t.Cleanup(conversation.SetLocalTransport(network.Listen, network.Dial))
	s := newTestServer(t, Options{Root: root, ConversationWorker: func(context.Context, conversation.Execution, func(string, any) error) (conversation.WorkerResult, error) {
		t.Error("sealed request executed a model")
		return conversation.WorkerResult{}, nil
	}, ConversationCatalog: conversation.Catalog{{
		Definition: conversation.NewToolDefinition("fixture_effect", "Fixture effect.", map[string]conversation.ToolProperty{}, nil, true),
		Target:     func(json.RawMessage) (string, json.RawMessage, error) { return "", nil, errors.New("no live effect") },
		Apply: func(context.Context, conversation.Action, *actionorigin.Origin) (conversation.ActionResult, error) {
			return conversation.ActionResult{}, errors.New("effect replayed")
		},
		Recover: func(context.Context, conversation.Action, *actionorigin.Origin) (conversation.ActionResult, error) {
			resolved.Add(1)
			return conversation.ActionResult{State: outcome.Load().(string)}, nil
		},
	}}})
	if err := s.prepareConversation(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.stopConversation)
	c := s.conversationService()
	if err := c.ReconcileBeforeStart(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := c.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	jobs := newConversationJobs(s)
	clock := &testClock{at: time.Now()}
	jobs.now = clock.Now
	jobs.reconciled()
	// Coordinator construction and the pre-start reconciliation each resolve
	// pending work once; the monitor's own refreshes are counted from here.
	startup := resolved.Load()
	for second := 1; second <= 120; second++ {
		if second == 90 {
			outcome.Store("completed") // its receipt landed elsewhere
		}
		clock.Advance(time.Second)
		before := resolved.Load()
		if err := jobs.tick(context.Background()); err != nil {
			t.Fatal(err)
		}
		wantCall := second == 60 || second == 120
		if got := resolved.Load() - before; (got == 1) != wantCall || got > 1 {
			t.Fatalf("second %d resolved %d times", second, got)
		}
	}
	state, err := store.Snapshot()
	if err != nil {
		t.Fatal(err)
	}
	var outcomes []string
	for _, ref := range state.Turns {
		if ref.Kind != conversation.Recovery {
			continue
		}
		r, err := store.Read(ref.ID)
		if err != nil {
			t.Fatal(err)
		}
		var link conversation.RecoveryMessage
		if err := json.Unmarshal(r.Events[0].Payload, &link); err != nil {
			t.Fatal(err)
		}
		outcomes = append(outcomes, link.Action.Outcome)
	}
	if !slices.Equal(outcomes, []string{"unknown", "completed"}) {
		t.Fatalf("non-launch outcomes recorded as %v", outcomes)
	}
	// Resolved work is no longer pending; later safety refreshes cost nothing.
	clock.Advance(time.Minute)
	if err := jobs.tick(context.Background()); err != nil || resolved.Load() != startup+2 {
		t.Fatalf("resolved action still pending: %d resolutions after startup, %v", resolved.Load()-startup, err)
	}
}

func TestConversationJobsRetryFailedReadFromFreshEvidence(t *testing.T) {
	q := newQuietHarness(t, 2)
	q.pass(0)
	q.parked(2)
	for range 40 {
		q.pass(time.Second)
	}
	id := q.launches[0].ID
	path := "conversation/launches/" + id + ".json"
	good, err := git.Output(q.store.Root, "show", "HEAD:"+path)
	if err != nil {
		t.Fatal(err)
	}
	gittest.WriteAndCommit(t, q.store.Root, path, "{}\n", "Corrupt launch")
	for range 2 {
		if _, err := q.tryPass(time.Second); err == nil {
			t.Fatal("malformed launch accepted")
		}
	}
	gittest.WriteAndCommit(t, q.store.Root, path, good, "Restore launch")
	quietEvent(t, q.store, id, conversation.LaunchEvent{Kind: conversation.LaunchWaiting, Owner: "gone-owner-0", Stage: "build", Detail: "provider reset pending"})
	cost := q.pass(time.Second)
	if cost.probes[quietBlock(0)] != 1 || cost.probes[quietBlock(1)] != 0 {
		t.Fatalf("recovered read did not check the changed job alone: %v", cost.probes)
	}
}

func TestConversationJobsRetryOwedReceipt(t *testing.T) {
	root := newGitServeRoot(t)
	store := &conversation.Store{Root: root}
	l := prepareQuietLaunch(t, store, "unreceipted")
	quietEvent(t, store, l.ID, conversation.LaunchEvent{Kind: conversation.LaunchDispatching, Host: "rex", Instance: "I1", Session: "session:S"})
	// No coordinator: a refused write cannot start its checkpoint recovery,
	// so every attempt counted below is the monitor's own.
	s := newTestServer(t, Options{Root: root})
	fake := quietRex(t, nil)
	fake.addBlock("session:S", "block:unreceipted", conversationChildPrefix+l.ID, nil)
	h := newRexHost(fake.bin, root, io.Discard)
	h.session = "session:S"
	installTestRex(s.children, h)
	h.ready = false
	t.Cleanup(func() { h.cancel(); waitRexWorkers(t, h) })
	jobs := newConversationJobs(s)
	clock := &testClock{at: time.Now()}
	jobs.now = clock.Now

	hooks := t.TempDir()
	attempts := filepath.Join(hooks, "attempts")
	script := "#!/bin/sh\nIFS= read -r subject < \"$1\"\ncase \"$subject\" in 'Record conversation launch host_receipt '*) echo >> '" + attempts + "'; exit 1;; esac\n"
	if err := os.WriteFile(filepath.Join(hooks, "commit-msg"), []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	gittest.Run(t, root, "config", "core.hooksPath", hooks)
	refused := func() int {
		body, _ := os.ReadFile(attempts)
		return strings.Count(string(body), "\n")
	}
	// Adoption offers the receipt when it registers the block; the monitor
	// offers it again in the same pass, and on the next pass because it is owed.
	if err := jobs.tick(context.Background()); err != nil {
		t.Fatal(err)
	}
	first := refused()
	if first != 2 {
		t.Fatalf("first pass offered the receipt %d times, want adoption and monitor", first)
	}
	clock.Advance(time.Second)
	if err := jobs.tick(context.Background()); err != nil {
		t.Fatal(err)
	}
	if refused() != first+1 {
		t.Fatalf("owed receipt retried %d times on the next pass", refused()-first)
	}
	gittest.Run(t, root, "config", "--unset", "core.hooksPath")
	if err := jobs.tick(context.Background()); err != nil {
		t.Fatal(err)
	}
	got, err := store.ReadLaunch(l.ID)
	if err != nil {
		t.Fatal(err)
	}
	if receipt, ok := launchEvidence(got, conversation.LaunchHostReceipt); !ok || receipt.Job != "block:unreceipted" {
		t.Fatalf("owed receipt not retried: %+v", got.Events)
	}
	if fake.did("launch") {
		t.Fatal("adoption relaunched")
	}
}

func TestConversationJobsWaitForCoordinatorBeforeDispatch(t *testing.T) {
	store, l := conversationJobFixture(t)
	bin, argv := argvRecorder(t, 0)
	network := runsocktest.New()
	t.Cleanup(conversation.SetLocalTransport(network.Listen, network.Dial))
	t.Cleanup(runsock.SetTransport(network.Listen, network.Dial))
	s := newTestServer(t, Options{Root: store.Root, MoeBin: bin, ConversationWorker: func(context.Context, conversation.Execution, func(string, any) error) (conversation.WorkerResult, error) {
		t.Error("sealed launch request executed a model")
		return conversation.WorkerResult{}, nil
	}, ConversationCatalog: conversation.Catalog{testLaunchResolver(func(_ context.Context, _ conversation.Action, o *actionorigin.Origin) (conversation.ActionResult, error) {
		got, err := store.ReadLaunch(conversation.LaunchID(o))
		return got.Report(), err
	})}})
	if err := s.prepareConversation(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.stopConversation)
	jobs := newConversationJobs(s)
	clock := &testClock{at: time.Now()}
	jobs.now = clock.Now
	head := gittest.HeadSHA(t, store.Root)
	for range 3 {
		if err := jobs.tick(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
	if argv() != "" || gittest.HeadSHA(t, store.Root) != head || !jobs.refreshOwed {
		t.Fatal("launch dispatched or refresh cleared before the coordinator was available")
	}
	if err := s.conversationService().Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	// Same instant: a prepared launch is eligible as soon as the coordinator is.
	if err := jobs.tick(context.Background()); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "dispatched local job", func() bool { return strings.TrimSpace(argv()) == "conversation-launch "+l.ID })
	if jobs.refreshOwed {
		t.Fatal("owed refresh not performed once the coordinator was available")
	}
}

func TestConversationJobsCancelInterruptsWait(t *testing.T) {
	root := newGitServeRoot(t)
	s := newTestServer(t, Options{Root: root})
	jobs := newConversationJobs(s)
	passes := make(chan struct{}, 4)
	jobs.now = func() time.Time {
		select {
		case passes <- struct{}{}:
		default:
		}
		return time.Now()
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go s.runConversationJobs(ctx, jobs, done)
	select {
	case <-passes:
	case <-time.After(5 * time.Second):
		t.Fatal("first pass never ran")
	}
	time.Sleep(50 * time.Millisecond) // into the one-second wait
	cancelled := time.Now()
	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("cancellation did not interrupt the wait")
	}
	if waited := time.Since(cancelled); waited > 500*time.Millisecond {
		t.Fatalf("cancellation waited %v for the next pass", waited)
	}
}

func TestConversationJobsRestartChecksOnlyUnsettled(t *testing.T) {
	q := newQuietHarness(t, 2)
	settled := prepareQuietLaunch(t, q.store, "settled")
	zero := 0
	quietEvent(t, q.store, settled.ID, conversation.LaunchEvent{Kind: conversation.LaunchDispatching, Host: "rex", Instance: "I1", Session: "session:S"})
	quietEvent(t, q.store, settled.ID, conversation.LaunchEvent{Kind: conversation.LaunchHostReceipt, Host: "rex", Job: "block:settled"})
	quietEvent(t, q.store, settled.ID, conversation.LaunchEvent{Kind: conversation.LaunchExited, ExitCode: &zero, Detail: "job host observed process exit"})
	q.start = gittest.HeadSHA(t, q.store.Root)
	q.pass(0)
	q.parked(2)
	for range 40 {
		q.pass(time.Second)
	}
	// A restarted server's tracker starts with nothing scheduled.
	q.jobs = newConversationJobs(q.s)
	q.jobs.now = q.clock.Now
	cost := q.pass(time.Second)
	if len(cost.probes) != 2 || cost.probes[quietBlock(0)] != 1 || cost.probes[quietBlock(1)] != 1 {
		t.Fatalf("restart did not check each unsettled job once: %v", cost.probes)
	}
	if _, tracked := q.jobs.schedule[settled.ID]; tracked {
		t.Fatal("settled launch scheduled after restart")
	}
	if commits := q.monitorCommits(); len(commits) != 0 {
		t.Fatalf("restart rewrote evidence: %q", commits)
	}
}
