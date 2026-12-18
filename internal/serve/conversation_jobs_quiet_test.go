//go:build unix

package serve

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/modulecollective/moe/internal/actionorigin"
	"github.com/modulecollective/moe/internal/conversation"
	"github.com/modulecollective/moe/internal/git"
	"github.com/modulecollective/moe/internal/git/gittest"
	"github.com/modulecollective/moe/internal/runsock/runsocktest"
)

// This file reproduces the reported idle workload: launches that were
// dispatched through Rex, receipted, claimed and admitted, whose owners are
// gone and whose shells are still open, so each stays unknown. It uses only
// seams the pre-change monitor also has, so the same measurement runs on both.

const quietUnknown = "matching run owner unavailable; host exit not observed"

// prepareQuietLaunch records one sealed start_run request and its launch
// intent for alpha/<slug>.
func prepareQuietLaunch(t *testing.T, store *conversation.Store, slug string) conversation.Launch {
	t.Helper()
	gittest.WriteAndCommit(t, store.Root, "projects/alpha/runs/"+slug+"/run.json", `{"id":"`+slug+`","project":"alpha","workflow":"sdlc","status":"in_progress"}`, "Open "+slug)
	at := time.Now().UTC()
	turn, err := store.Accept("start-"+slug, "Start "+slug+".", at)
	if err != nil {
		t.Fatal(err)
	}
	var user conversation.OperatorMessage
	if err := json.Unmarshal(turn.Events[0].Payload, &user); err != nil {
		t.Fatal(err)
	}
	a := conversation.Action{ID: "start", MessageID: user.MessageID, Kind: "start_run", Target: "alpha/" + slug, Arguments: json.RawMessage(`{"project":"alpha","slug":"` + slug + `","source":"run","scope":"build"}`)}
	intent, err := conversation.NewEvent(turn.Reference.ID, 2, at, conversation.ActionIntent, a)
	if err != nil {
		t.Fatal(err)
	}
	turn.Events = append(turn.Events, intent)
	if err := store.Checkpoint(turn.Reference.ID, turn.Events, nil); err != nil {
		t.Fatal(err)
	}
	state, err := store.Snapshot()
	if err != nil {
		t.Fatal(err)
	}
	l, err := store.PrepareLaunch(a, &actionorigin.Origin{Conversation: state.ID, Turn: turn.Reference.ID, Message: user.MessageID, Action: a.ID}, a.Target, "build", conversation.LaunchExecution{Kind: conversation.LaunchRun}, at)
	if err != nil {
		t.Fatal(err)
	}
	status, err := conversation.NewEvent(turn.Reference.ID, 3, at, conversation.Terminal, conversation.TurnStatus{State: "interrupted"})
	if err != nil {
		t.Fatal(err)
	}
	turn.Events = append(turn.Events, status)
	if err := store.Checkpoint(turn.Reference.ID, turn.Events, nil); err != nil {
		t.Fatal(err)
	}
	return l
}

func quietEvent(t *testing.T, store *conversation.Store, id string, e conversation.LaunchEvent) conversation.Launch {
	t.Helper()
	e.At = time.Now().UTC()
	l, err := store.AppendLaunch(id, e)
	if err != nil {
		t.Fatal(err)
	}
	return l
}

func quietBlock(i int) string { return fmt.Sprintf("block:quiet-%d", i) }

// quietConversationJobs commits n admitted, receipted, unknown Rex launches.
func quietConversationJobs(t *testing.T, store *conversation.Store, n int) []conversation.Launch {
	t.Helper()
	var launches []conversation.Launch
	for i := range n {
		l := prepareQuietLaunch(t, store, fmt.Sprintf("quiet-%d", i))
		owner := fmt.Sprintf("gone-owner-%d", i)
		quietEvent(t, store, l.ID, conversation.LaunchEvent{Kind: conversation.LaunchDispatching, Host: "rex"})
		quietEvent(t, store, l.ID, conversation.LaunchEvent{Kind: conversation.LaunchHostReceipt, Host: "rex", Job: quietBlock(i)})
		quietEvent(t, store, l.ID, conversation.LaunchEvent{Kind: conversation.LaunchClaimed, Owner: owner})
		quietEvent(t, store, l.ID, conversation.LaunchEvent{Kind: conversation.LaunchAdmitted, Owner: owner, Stage: "build"})
		launches = append(launches, quietEvent(t, store, l.ID, conversation.LaunchEvent{Kind: conversation.LaunchUnknown, Detail: quietUnknown}))
	}
	return launches
}

// quietRex is a session holding each launch's open block. Every shell is
// still running (a null last exit), and each wait sleeps without polling.
func quietRex(t *testing.T, launches []conversation.Launch) *fakeRex {
	t.Helper()
	fake := newFakeRex(t)
	var blocks []rexBlock
	for i, l := range launches {
		blocks = append(blocks, rexBlock{ID: quietBlock(i), Label: conversationChildPrefix + l.ID})
	}
	fake.trackBlocks(blocks...)
	fake.reply("ls", `{"sessions":[{"session_id":"session:S"}]}`, 0)
	fake.reply("block-call", `{"last_exit":null}`, 0)
	fake.reply("wait", "", 1)
	body, err := os.ReadFile(fake.bin)
	if err != nil {
		t.Fatal(err)
	}
	old := "while [ -e \"$D/$k.hold\" ]"
	sleeper := "if [ \"$k\" = wait ] && [ -e \"$D/wait.sleep\" ]; then exec sleep 86400; fi\n" + old
	if strings.Count(string(body), old) != 1 {
		t.Fatal("fake mutation did not match")
	}
	if err := os.WriteFile(fake.bin, []byte(strings.Replace(string(body), old, sleeper, 1)), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(fake.dir+"/wait.sleep", nil, 0o644); err != nil {
		t.Fatal(err)
	}
	return fake
}

// quietServer is a prepared, not yet started, conversation service whose
// launch resolver reports committed launch evidence and counts its calls.
func quietServer(t *testing.T, store *conversation.Store, resolved *atomic.Int64) *server {
	t.Helper()
	network := runsocktest.New()
	t.Cleanup(conversation.SetLocalTransport(network.Listen, network.Dial))
	s := newTestServer(t, Options{Root: store.Root, MoeBin: "unused-moe", ConversationWorker: func(context.Context, conversation.Execution, func(string, any) error) (conversation.WorkerResult, error) {
		t.Error("sealed launch request executed a model")
		return conversation.WorkerResult{}, nil
	}, ConversationCatalog: conversation.Catalog{testLaunchResolver(func(_ context.Context, _ conversation.Action, o *actionorigin.Origin) (conversation.ActionResult, error) {
		resolved.Add(1)
		l, err := store.ReadLaunch(conversation.LaunchID(o))
		return l.Report(), err
	})}})
	if err := s.prepareConversation(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.stopConversation)
	return s
}

type cpuSample struct {
	at        time.Time
	self, kid time.Duration
}

func sampleCPU(t *testing.T) cpuSample {
	t.Helper()
	var self, kids syscall.Rusage
	if err := syscall.Getrusage(syscall.RUSAGE_SELF, &self); err != nil {
		t.Fatal(err)
	}
	if err := syscall.Getrusage(syscall.RUSAGE_CHILDREN, &kids); err != nil {
		t.Fatal(err)
	}
	cpu := func(r syscall.Rusage) time.Duration {
		return time.Duration(r.Utime.Nano() + r.Stime.Nano())
	}
	return cpuSample{at: time.Now(), self: cpu(self), kid: cpu(kids)}
}

// TestConversationJobsMeasureIdleCPU runs the resident monitor over the
// reported workload in real time and logs its CPU per elapsed minute. It is
// evidence for the build canvas, not a pass/fail gate: set
// MOE_MEASURE_CONVERSATION_JOBS=<seconds> to run it.
func TestConversationJobsMeasureIdleCPU(t *testing.T) {
	seconds, _ := strconv.Atoi(os.Getenv("MOE_MEASURE_CONVERSATION_JOBS"))
	if seconds <= 0 {
		t.Skip("set MOE_MEASURE_CONVERSATION_JOBS=<seconds> to measure")
	}
	var gitCalls atomic.Int64
	prior := git.Hook
	git.Hook = func(string, []string, time.Duration, error) { gitCalls.Add(1) }
	t.Cleanup(func() { git.Hook = prior })
	root := newGitServeRoot(t)
	store := &conversation.Store{Root: root}
	launches := quietConversationJobs(t, store, 10)
	gitCalls.Store(0)
	var resolved atomic.Int64
	s := quietServer(t, store, &resolved)
	fake := quietRex(t, launches)
	h := newRexHost(fake.bin, root, io.Discard)
	h.session = "session:S"
	installTestRex(s.children, h)
	h.ready = false
	t.Cleanup(func() { h.cancel(); waitRexWorkers(t, h) })

	head := gittest.HeadSHA(t, root)

	begin := sampleCPU(t)
	if err := s.startPreparedConversation(context.Background()); err != nil {
		t.Fatal(err)
	}
	started := sampleCPU(t)
	t.Logf("startup: %v elapsed, %v process + %v child CPU, %d git calls, %d rex calls, %d resolver calls",
		started.at.Sub(begin.at).Round(time.Millisecond), (started.self - begin.self).Round(time.Millisecond), (started.kid - begin.kid).Round(time.Millisecond),
		gitCalls.Load(), len(fake.calls()), resolved.Load())

	time.Sleep(5 * time.Second) // warmup: the first resident passes
	before, gitBefore, rexBefore, resolvedBefore := sampleCPU(t), gitCalls.Load(), len(fake.calls()), resolved.Load()
	time.Sleep(time.Duration(seconds) * time.Second)
	after, gitAfter, rexAfter, resolvedAfter := sampleCPU(t), gitCalls.Load(), len(fake.calls()), resolved.Load()

	elapsed := after.at.Sub(before.at)
	self, kids := after.self-before.self, after.kid-before.kid
	perMinute := func(d time.Duration) time.Duration {
		return time.Duration(float64(d) * float64(time.Minute) / float64(elapsed)).Round(time.Millisecond)
	}
	t.Logf("warm: %v elapsed; process %v + child %v CPU = %v per elapsed minute (%.2f%% of one core); %d git calls, %d rex calls, %d resolver calls",
		elapsed.Round(time.Millisecond), self.Round(time.Millisecond), kids.Round(time.Millisecond), perMinute(self+kids),
		100*float64(self+kids)/float64(elapsed), gitAfter-gitBefore, rexAfter-rexBefore, resolvedAfter-resolvedBefore)

	if got := gittest.HeadSHA(t, root); got != head {
		t.Errorf("idle monitor wrote the journal: %s -> %s", head, got)
	}
	if fake.called("run ") || fake.called("block rename ") || fake.called("block close ") {
		t.Errorf("idle monitor launched or acknowledged: %q", fake.calls())
	}
}
