package serve

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/modulecollective/moe/internal/actionorigin"
	"github.com/modulecollective/moe/internal/conversation"
	"github.com/modulecollective/moe/internal/git/gittest"
	"github.com/modulecollective/moe/internal/runsock"
	"github.com/modulecollective/moe/internal/runsock/runsocktest"
)

func conversationJobFixture(t *testing.T) (*conversation.Store, conversation.Launch) {
	t.Helper()
	root := newGitServeRoot(t)
	gittest.WriteAndCommit(t, root, "projects/alpha/runs/target/run.json", `{"id":"target","project":"alpha","workflow":"sdlc","status":"in_progress"}`, "Open target")
	store := &conversation.Store{Root: root}
	return store, prepareConversationJob(t, store, "explicit-start")
}

func prepareConversationJob(t *testing.T, store *conversation.Store, request string) conversation.Launch {
	t.Helper()
	at := time.Now().UTC()
	turn, err := store.Accept(request, "Start the requested build.", at)
	if err != nil {
		t.Fatal(err)
	}
	var user conversation.OperatorMessage
	if err := json.Unmarshal(turn.Events[0].Payload, &user); err != nil {
		t.Fatal(err)
	}
	a := conversation.Action{ID: "start", MessageID: user.MessageID, Kind: "start_run", Target: "alpha/target", Arguments: json.RawMessage(`{"project":"alpha","slug":"target","source":"run","scope":"build"}`)}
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

func conversationJobServer(t *testing.T, store *conversation.Store, bin string) (*server, *conversationJobs) {
	t.Helper()
	network := runsocktest.New()
	t.Cleanup(conversation.SetLocalTransport(network.Listen, network.Dial))
	t.Cleanup(runsock.SetTransport(network.Listen, network.Dial))
	s := newTestServer(t, Options{Root: store.Root, MoeBin: bin, ConversationWorker: func(context.Context, conversation.Execution, func(string, any) error) (conversation.WorkerResult, error) {
		t.Error("sealed launch request executed a model")
		return conversation.WorkerResult{}, nil
	}, ConversationCatalog: conversation.Catalog{testLaunchResolver(func(_ context.Context, _ conversation.Action, o *actionorigin.Origin) (conversation.ActionResult, error) {
		l, err := store.ReadLaunch(conversation.LaunchID(o))
		return l.Report(), err
	})}})
	if err := s.prepareConversation(); err != nil {
		t.Fatal(err)
	}
	if err := s.conversationService().Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.stopConversation)
	return s, newConversationJobs(s)
}

// dueTick runs a pass after every probe and refresh deadline has passed, for
// tests that expect each pass to recheck every unsettled job.
func dueTick(jobs *conversationJobs) error {
	previous := jobs.now
	jobs.now = func() time.Time { return previous().Add(conversationSafetyRefresh) }
	return jobs.tick(context.Background())
}

func jobEvent(t *testing.T, store *conversation.Store, l conversation.Launch, e conversation.LaunchEvent) conversation.Launch {
	t.Helper()
	e.At = time.Now().UTC()
	next, err := store.AppendLaunch(l.ID, e)
	if err != nil {
		t.Fatal(err)
	}
	return next
}
func jobResult(t *testing.T, store *conversation.Store, id, state string) conversation.Launch {
	t.Helper()
	l, err := store.ReadLaunch(id)
	if err != nil || l.Report().State != state {
		t.Fatalf("launch state %s: %+v %v", state, l.Report(), err)
	}
	return l
}

func TestConversationLocalHandoffRecordsActualExitWithoutClaimingAdmission(t *testing.T) {
	store, l := conversationJobFixture(t)
	bin, argv := argvRecorder(t, 7)
	s, jobs := conversationJobServer(t, store, bin)
	started := s.children.onStart
	var active *child
	var terminal *os.File
	s.children.onStart = func(c *child) {
		if conversationJob(c.id) != "" {
			active = c
			h := s.children.host.(*localHost)
			h.cs.mu.RLock()
			terminal = h.procs[c].pty.File()
			h.cs.mu.RUnlock()
		}
		started(c)
	}
	notified := make(chan string, 2)
	s.children.notify = func(id string, _ error) { notified <- id }
	if err := dueTick(jobs); err != nil {
		t.Fatal(err)
	}
	if active == nil || terminal == nil {
		t.Fatal("local host not reached")
	}
	select {
	case <-active.settled:
	case <-time.After(10 * time.Second):
		t.Fatal("local handoff did not settle")
	}
	if _, err := terminal.Stat(); !errors.Is(err, os.ErrClosed) {
		t.Fatalf("settled terminal still open: %v", err)
	}
	if _, known := s.children.get(active.id); known {
		t.Fatal("settled handoff remains registered")
	}
	s.children.mu.RLock()
	remaining := len(s.children.host.(*localHost).procs)
	s.children.mu.RUnlock()
	if remaining != 0 {
		t.Fatalf("settled child still owns %d local processes", remaining)
	}
	select {
	case id := <-notified:
		t.Fatalf("explicit handoff reached ride webhook: %s", id)
	default:
	}
	got := jobResult(t, store, l.ID, "failed")
	exit, ok := launchEvidence(got, conversation.LaunchExited)
	if !ok || exit.ExitCode == nil || *exit.ExitCode != 7 {
		t.Fatalf("actual host exit lost: %+v", got)
	}
	if _, ok := launchEvidence(got, conversation.LaunchAdmitted); ok {
		t.Fatal("host birth claimed child admission")
	}
	if got := strings.TrimSpace(argv()); got != "conversation-launch "+l.ID {
		t.Fatalf("wrong command: %q", got)
	}
	for range 3 {
		if err := dueTick(jobs); err != nil {
			t.Fatal(err)
		}
	}
	if lines := strings.Split(strings.TrimSpace(argv()), "\n"); len(lines) != 1 {
		t.Fatalf("spent launch respawned: %q", argv())
	}
}

func TestConversationLocalKnownSpawnFailureDoesNotBecomeUnknownOrRetry(t *testing.T) {
	store, l := conversationJobFixture(t)
	_, jobs := conversationJobServer(t, store, filepath.Join(t.TempDir(), "missing-moe"))
	if err := dueTick(jobs); err != nil {
		t.Fatal(err)
	}
	got := jobResult(t, store, l.ID, "launch failed")
	if !got.Settled() {
		t.Fatal("known no-spawn failure unresolved")
	}
	head := gittest.HeadSHA(t, store.Root)
	for range 2 {
		if err := dueTick(jobs); err != nil {
			t.Fatal(err)
		}
	}
	if gittest.HeadSHA(t, store.Root) != head {
		t.Fatal("known failed launch retried")
	}
}

// rexDispatch records a Rex dispatch bound to the fake's first server
// instance and session, as serve commits it before launching.
func rexDispatch(t *testing.T, store *conversation.Store, l conversation.Launch) conversation.Launch {
	t.Helper()
	return jobEvent(t, store, l, conversation.LaunchEvent{Kind: conversation.LaunchDispatching, Host: "rex", Instance: "I1", Session: "session:S"})
}

// conversationRex installs a ready Rex host on the fake's session:S.
func conversationRex(t *testing.T, s *server, fake *fakeRex) *rexHost {
	t.Helper()
	h := newRexHost(fake.bin, s.opts.Root, io.Discard)
	h.session = "session:S"
	installTestRex(s.children, h)
	t.Cleanup(func() { h.cancel(); waitRexWorkers(t, h) })
	return h
}

func TestConversationRexUnknownAdoptsSameLabelWithoutDispatchingAgain(t *testing.T) {
	store, l := conversationJobFixture(t)
	l = rexDispatch(t, store, l)
	bin, argv := argvRecorder(t, 0)
	s, jobs := conversationJobServer(t, store, bin)
	fake := newFakeRex(t)
	fake.fail("do-list", 1)
	h := conversationRex(t, s, fake)
	h.ready = false
	started, exited := s.children.onStart, s.children.onExit
	registrations, callbacks := 0, 0
	s.children.onStart = func(c *child) { registrations++; started(c) }
	s.children.onExit = func(id string, at time.Time, err error, tail string) {
		callbacks++
		exited(id, at, err, tail)
	}
	if err := dueTick(jobs); err != nil {
		t.Fatal(err)
	}
	jobResult(t, store, l.ID, "launch status unknown")
	if argv() != "" || fake.did("launch") {
		t.Fatal("unreachable recorded Rex host fell back or relaunched")
	}
	fake.fail("do-list", 0)
	fake.addBlock("session:S", "block:original", conversationChildPrefix+l.ID, nil)
	fake.hold("wait")
	t.Cleanup(func() { fake.release("wait") })
	owner, err := runsock.Listen(runsock.RuntimeDir(), runsock.Identity{Root: store.Root, Project: "alpha", Run: "target"}, runsock.Status{Origin: runsock.Origin{Host: "rex", ConversationLaunch: l.ID}})
	if err != nil {
		t.Fatal(err)
	}
	defer owner.Close()
	generation := owner.Snapshot().Generation
	l = jobEvent(t, store, l, conversation.LaunchEvent{Kind: conversation.LaunchClaimed, Owner: generation})
	l = jobEvent(t, store, l, conversation.LaunchEvent{Kind: conversation.LaunchAdmitted, Owner: generation, Stage: "design"})
	if err := dueTick(jobs); err != nil {
		t.Fatal(err)
	}
	if registrations != 1 {
		t.Fatalf("recovery registered the same block %d times", registrations)
	}
	got := jobResult(t, store, l.ID, "started")
	receipt, ok := launchEvidence(got, conversation.LaunchHostReceipt)
	if !ok || receipt.Job != "block:original" {
		t.Fatalf("did not adopt recorded job: %+v", got)
	}
	if argv() != "" || fake.did("launch") {
		t.Fatal("adoption repeated execution")
	}
	// A different current owner cannot be mistaken for this launch.
	owner.Update(func(status *runsock.Status) { status.Origin.ConversationLaunch = "different-launch" })
	if err := dueTick(jobs); err != nil {
		t.Fatal(err)
	}
	jobResult(t, store, l.ID, "launch status unknown")
	fake.exit("block:original", 7)
	fake.release("wait")
	waitRexWorkers(t, h)
	jobResult(t, store, l.ID, "failed")
	if n := fake.count("do rename"); callbacks != 1 || n != 1 {
		t.Fatalf("recovered exit callbacks=%d acknowledgments=%d, want one each", callbacks, n)
	}
}

func TestConversationRexExitWaitsForDurableReceiptBeforeAcknowledgment(t *testing.T) {
	store, l := conversationJobFixture(t)
	l = rexDispatch(t, store, l)
	s, _ := conversationJobServer(t, store, "unused-moe")
	fake := newFakeRex(t)
	fake.addBlock("session:S", "block:original", conversationChildPrefix+l.ID, intp(7))
	h := conversationRex(t, s, fake)
	hooks := t.TempDir()
	hook := filepath.Join(hooks, "commit-msg")
	rejected := filepath.Join(hooks, "rejected")
	script := "#!/bin/sh\nIFS= read -r subject < \"$1\"\ncase \"$subject\" in 'Record conversation launch exited '*) : > '" + rejected + "'; exit 1;; esac\n"
	if err := os.WriteFile(hook, []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	gittest.Run(t, store.Root, "config", "core.hooksPath", hooks)
	h.ready = false
	if err := h.reconcile(); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "refused host exit receipt", func() bool { _, err := os.Stat(rejected); return err == nil })
	got, err := store.ReadLaunch(l.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.Settled() || fake.did("rename") || fake.did("close") {
		t.Fatal("Rex evidence retired before durable exit")
	}
	if err := os.Remove(hook); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "durable actual failure", func() bool { got, err := store.ReadLaunch(l.ID); return err == nil && got.Settled() })
	waitRexWorkers(t, h)
	got = jobResult(t, store, l.ID, "failed")
	exit, _ := launchEvidence(got, conversation.LaunchExited)
	if exit.ExitCode == nil || *exit.ExitCode != 7 || !fake.did("rename") {
		t.Fatalf("failure not acknowledged after recovery: %+v %q", got, fake.calls())
	}
	if fake.did("close") {
		t.Fatal("failed Rex screen was not retained")
	}
}

func TestConversationPreparedStartupReconcilesHostBeforeQueuedModel(t *testing.T) {
	store, l := conversationJobFixture(t)
	l = rexDispatch(t, store, l)
	queued, err := store.Accept("queued", "What happened to that launch?", time.Now().UTC())
	if err != nil {
		t.Fatal(err)
	}
	network := runsocktest.New()
	t.Cleanup(conversation.SetLocalTransport(network.Listen, network.Dial))
	entered := make(chan conversation.Execution, 1)
	s := newTestServer(t, Options{Root: store.Root, ConversationWorker: func(_ context.Context, x conversation.Execution, emit func(string, any) error) (conversation.WorkerResult, error) {
		got, err := store.ReadLaunch(l.ID)
		if err != nil || got.Report().State != "failed" {
			t.Error("queued model ran before host reconciliation", got.Report(), err)
		}
		if len(x.Pending) != 0 {
			t.Error("known host exit still pending", x.Pending)
		}
		entered <- x
		return conversation.WorkerResult{}, emit(conversation.Assistant, conversation.Message{ID: "reply", Text: "The host confirmed failure."})
	}, ConversationCatalog: conversation.Catalog{testLaunchResolver(func(_ context.Context, _ conversation.Action, _ *actionorigin.Origin) (conversation.ActionResult, error) {
		got, err := store.ReadLaunch(l.ID)
		return got.Report(), err
	})}})
	if err := s.prepareConversation(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.stopConversation)
	fake := newFakeRex(t)
	fake.addBlock("session:S", "block:original", conversationChildPrefix+l.ID, intp(9))
	conversationRex(t, s, fake)
	if err := s.startPreparedConversation(context.Background()); err != nil {
		t.Fatal(err)
	}
	select {
	case x := <-entered:
		if x.Turn.Reference.ID != queued.Reference.ID {
			t.Fatal("spent launch request replayed")
		}
	case <-time.After(10 * time.Second):
		t.Fatal("queued model never admitted")
	}
}

func TestConversationRexLabelsRequireCommittedMatchingHostBeforeAdoption(t *testing.T) {
	store, l := conversationJobFixture(t)
	for _, blocks := range [][]rexBlock{
		{{ID: "block:a", Label: conversationChildPrefix + l.ID}},
		{{ID: "block:a", Label: "conversation:launch-bad"}},
		{{ID: "block:a", Label: conversationChildPrefix + "launch-" + strings.Repeat("a", 64)}},
	} {
		if err := validateOwnedBlocks(blocks); err == nil {
			if err := validateConversationBlocks(store.Root, blocks); err == nil {
				t.Fatalf("uncommitted host authority accepted: %+v", blocks)
			}
		}
	}
	l = rexDispatch(t, store, l)
	valid := []rexBlock{{ID: "block:a", Label: conversationChildPrefix + l.ID}}
	if err := validateOwnedBlocks(valid); err != nil {
		t.Fatal(err)
	}
	if err := validateConversationBlocks(store.Root, valid); err != nil {
		t.Fatal(err)
	}
	if err := validateOwnedBlocks(append(valid, valid[0])); err == nil {
		t.Fatal("duplicate explicit label accepted")
	}
	l = jobEvent(t, store, l, conversation.LaunchEvent{Kind: conversation.LaunchHostReceipt, Job: "block:other"})
	if err := validateConversationBlocks(store.Root, valid); err == nil {
		t.Fatal("different recorded job adopted")
	}
}

// lostLaunch makes the next launch create its block but lose its reply,
// and makes listings fail from just before that launch, so the immediate
// label readback is lost too.
func lostLaunch(s *server, fake *fakeRex, block string) {
	fake.nextBlocks(block)
	fake.lost("do-launch")
	fake.fail("do-launch", 1)
	before := s.children.beforeLaunch
	s.children.beforeLaunch = func(id string) {
		fake.fail("do-list", 1)
		if before != nil {
			before(id)
		}
	}
}

func TestConversationRexLostLaunchAcknowledgmentIsAdoptedUnderSameID(t *testing.T) {
	store, l := conversationJobFixture(t)
	bin, argv := argvRecorder(t, 0)
	s, jobs := conversationJobServer(t, store, bin)
	fake := newFakeRex(t)
	conversationRex(t, s, fake)
	lostLaunch(s, fake, "block:original")
	if err := dueTick(jobs); err != nil {
		t.Fatal(err)
	}
	jobResult(t, store, l.ID, "launch status unknown")
	if fake.count("do launch") != 1 || fake.blockLabel("block:original") != conversationChildPrefix+l.ID || argv() != "" {
		t.Fatalf("lost RPC did not preserve exactly one job: %q", fake.calls())
	}
	if err := dueTick(jobs); err != nil {
		t.Fatal(err)
	}
	if fake.count("do launch") != 1 {
		t.Fatal("unknown dispatch was retried")
	}
	fake.fail("do-list", 0)
	if err := dueTick(jobs); err != nil {
		t.Fatal(err)
	}
	child, ok := s.children.get(conversationChildPrefix + l.ID)
	if !ok || child.job != "block:original" {
		t.Fatalf("same job not adopted: %+v", child)
	}
	got, err := store.ReadLaunch(l.ID)
	if err != nil {
		t.Fatal(err)
	}
	if receipt, ok := launchEvidence(got, conversation.LaunchHostReceipt); !ok || receipt.Job != "block:original" {
		t.Fatal("adopted host receipt missing")
	}
	if fake.count("do launch") != 1 || argv() != "" {
		t.Fatal("adoption repeated coding launch")
	}
}

func TestConversationRexSessionLostAfterDispatchKeepsLaunchUnknown(t *testing.T) {
	store, l := conversationJobFixture(t)
	bin, argv := argvRecorder(t, 0)
	s, jobs := conversationJobServer(t, store, bin)
	fake := newFakeRex(t)
	h := conversationRex(t, s, fake)
	lostLaunch(s, fake, "block:original")
	if err := dueTick(jobs); err != nil {
		t.Fatal(err)
	}
	label := conversationChildPrefix + l.ID
	if fake.blockLabel("block:original") != label || fake.count("do launch") != 1 {
		t.Fatalf("original Rex block did not carry %s before it disappeared: %q", label, fake.calls())
	}
	// The session disappears before any observation recovers the block
	// or its exit; its own instance now proves it absent.
	fake.dropSession("session:S")
	fake.fail("do-list", 0)
	if err := dueTick(jobs); err != nil {
		t.Fatal(err)
	}
	got := jobResult(t, store, l.ID, "launch status unknown")
	if _, hasReceipt := launchEvidence(got, conversation.LaunchHostReceipt); got.Settled() || hasReceipt {
		t.Fatalf("original's launch or exit was invented: %+v", got.Events)
	}

	h.cancel()
	waitRexWorkers(t, h)
	s.stopConversation()
	restarted, restartedJobs := conversationJobServer(t, store, bin)
	newHost := conversationRex(t, restarted, fake)
	newHost.session = h.sessionID()
	if err := dueTick(restartedJobs); err != nil {
		t.Fatal(err)
	}
	got = jobResult(t, store, l.ID, "launch status unknown")
	if got.Settled() || fake.count("do launch") != 1 || fake.did("create") || argv() != "" {
		t.Fatalf("restart dispatched or settled an unknown launch: %+v, calls=%q, local=%q", got.Events, fake.calls(), argv())
	}
}

func TestConversationRexSessionMissingBeforeDispatchUsesReplacement(t *testing.T) {
	store, l := conversationJobFixture(t)
	bin, _ := argvRecorder(t, 0)
	s, jobs := conversationJobServer(t, store, bin)
	fake := newFakeRex(t)
	fake.dropSession("session:S")
	fake.nextSessions("session:NEW")
	fake.nextBlocks("block:replacement")
	fake.autoExit(0)
	conversationRex(t, s, fake)
	if err := dueTick(jobs); err != nil {
		t.Fatal(err)
	}
	child, ok := s.children.get(conversationChildPrefix + l.ID)
	if ok {
		select {
		case <-child.settled:
		case <-time.After(5 * time.Second):
			t.Fatal("replacement job did not settle")
		}
	}
	got := jobResult(t, store, l.ID, "not started")
	receipt, known := launchEvidence(got, conversation.LaunchHostReceipt)
	dispatch, _ := launchEvidence(got, conversation.LaunchDispatching)
	if !known || receipt.Job != "block:replacement" || fake.count("do launch") != 1 || !fake.called("do launch session:NEW "+conversationChildPrefix+l.ID) {
		t.Fatalf("replacement was not established before dispatch: %+v, calls=%q", got.Events, fake.calls())
	}
	if dispatch.Instance != "I1" || dispatch.Session != "session:NEW" {
		t.Fatalf("dispatch not bound to the replacement: %+v", dispatch)
	}
}

func TestConversationRecordedRexLaunchPreventsLocalFallbackWithoutSessionFile(t *testing.T) {
	for _, legacy := range []bool{false, true} {
		t.Run(fmt.Sprintf("legacy=%t", legacy), func(t *testing.T) {
			store, l := conversationJobFixture(t)
			if legacy {
				jobEvent(t, store, l, conversation.LaunchEvent{Kind: conversation.LaunchDispatching, Host: "rex"})
			} else {
				rexDispatch(t, store, l)
			}
			bin, argv := argvRecorder(t, 0)
			s, jobs := conversationJobServer(t, store, bin)
			s.selectHost()
			if testRex(s.children) == nil {
				t.Fatal("missing session file erased recorded Rex host ownership")
			}
			if err := dueTick(jobs); err != nil {
				t.Fatal(err)
			}
			jobResult(t, store, l.ID, "launch status unknown")
			if argv() != "" {
				t.Fatal("recorded Rex launch fell back locally")
			}
		})
	}
}

func TestConversationShutdownCancelsHostRPCBeforeJoiningDispatcher(t *testing.T) {
	store, l := conversationJobFixture(t)
	l = rexDispatch(t, store, l)
	network := runsocktest.New()
	t.Cleanup(conversation.SetLocalTransport(network.Listen, network.Dial))
	s := newTestServer(t, Options{Root: store.Root, ConversationWorker: func(context.Context, conversation.Execution, func(string, any) error) (conversation.WorkerResult, error) {
		t.Error("sealed message replayed")
		return conversation.WorkerResult{}, nil
	}})
	if err := s.prepareConversation(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.stopConversation)
	fake := newFakeRex(t)
	fake.addBlock("session:S", "block:original", conversationChildPrefix+l.ID, nil)
	fake.hold("wait")
	t.Cleanup(func() { fake.release("wait") })
	h := conversationRex(t, s, fake)
	if err := s.startPreparedConversation(context.Background()); err != nil {
		t.Fatal(err)
	}
	// The pre-start pass adopted the block; hold the monitor's next read.
	waitFor(t, "watcher in wait", func() bool { return fake.called("wait ") })
	baseline := fake.count("do inspect")
	fake.hold("do-inspect")
	t.Cleanup(func() { fake.release("do-inspect") })
	waitFor(t, "dispatcher awaiting host RPC", func() bool { return fake.count("do inspect") > baseline })
	done := make(chan struct{})
	go func() { s.stopConversation(); close(done) }()
	select {
	case <-done:
	case <-time.After(8 * time.Second):
		t.Fatal("shutdown joined dispatcher before cancelling its host RPC")
	}
	h.cancel()
	waitRexWorkers(t, h)
	if fake.did("close") || fake.blockLabel("block:original") != conversationChildPrefix+l.ID {
		t.Fatal("stopping observation cancelled the independent Rex job")
	}
}

func TestConversationUnarmedStartupBannerDisclosesExplicitStarts(t *testing.T) {
	root := newGitServeRoot(t)
	network := runsocktest.New()
	t.Cleanup(conversation.SetLocalTransport(network.Listen, network.Dial))
	var log syncBuf
	s := newTestServer(t, Options{Root: root, Addr: "127.0.0.1:0", Logger: &log, ConversationWorker: func(context.Context, conversation.Execution, func(string, any) error) (conversation.WorkerResult, error) {
		t.Error("startup spent a model")
		return conversation.WorkerResult{}, nil
	}})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() { settle(func() bool { return strings.Contains(log.String(), "security:") }); cancel() }()
	if err := s.ListenAndServe(ctx); err != nil {
		t.Fatal(err)
	}
	text := log.String()
	if !strings.Contains(text, "explicit MoE requests can start guarded work") || strings.Contains(text, "no request here executes code") || strings.Contains(text, "DYNAMIC: armed") {
		t.Fatalf("unarmed conversation consent was misstated: %s", text)
	}
}

func TestConversationShutdownDrainsLocalExitReceipt(t *testing.T) {
	store, launch := conversationJobFixture(t)
	bin, argv := argvRecorder(t, 7)
	s, jobs := conversationJobServer(t, store, bin)
	hooks := t.TempDir()
	failed := filepath.Join(hooks, "failed-first-exit")
	script := `#!/bin/sh
IFS= read -r subject < "$1"
case "$subject" in
  'Record conversation launch exited '*)
    if [ ! -e "${0%/*}/failed-first-exit" ]; then
      touch "${0%/*}/failed-first-exit"
      exit 1
    fi;;
esac
`
	if err := os.WriteFile(filepath.Join(hooks, "commit-msg"), []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	gittest.Run(t, store.Root, "config", "core.hooksPath", hooks)
	// Complete the dispatch tick before injecting an asynchronous exit
	// failure. The tick itself checks coordinator health on its way out.
	dispatched := make(chan struct{})
	beforeExit := s.children.beforeExit
	s.children.beforeExit = func(c *child, err error) error {
		<-dispatched
		return beforeExit(c, err)
	}
	tickErr := dueTick(jobs)
	close(dispatched)
	if tickErr != nil {
		t.Fatal(tickErr)
	}
	waitFor(t, "first exit commit refused", func() bool { _, err := os.Stat(failed); return err == nil })
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	s.children.shutdown(ctx, io.Discard)
	s.stopConversation()

	_, restarted := conversationJobServer(t, store, bin)
	if err := dueTick(restarted); err != nil {
		t.Fatal(err)
	}
	got := jobResult(t, store, launch.ID, "failed")
	exit, ok := launchEvidence(got, conversation.LaunchExited)
	if !ok || exit.ExitCode == nil || *exit.ExitCode != 7 || !got.Settled() {
		t.Fatalf("restart lost reaped exit: %+v", got)
	}
	if next := prepareConversationJob(t, store, "explicit-retry"); next.ID == launch.ID {
		t.Fatal("new request reused the spent launch")
	}
	if got := strings.TrimSpace(argv()); got != "conversation-launch "+launch.ID {
		t.Fatalf("restart dispatched a spent launch: %q", got)
	}
}

func TestConversationRexRetiresSuccessfulUniqueJobs(t *testing.T) {
	store, launch := conversationJobFixture(t)
	bin, _ := argvRecorder(t, 0)
	s, jobs := conversationJobServer(t, store, bin)
	fake := newFakeRex(t)
	fake.setScreen("original terminal screen")
	h := conversationRex(t, s, fake)

	for i, code := range []int{7, 0, 0, 0} {
		if i != 0 {
			launch = prepareConversationJob(t, store, fmt.Sprintf("start-%d", i))
		}
		block := fmt.Sprintf("block:job-%d", i)
		fake.nextBlocks(block)
		fake.autoExit(code)
		if err := dueTick(jobs); err != nil {
			t.Fatal(err)
		}
		waitRexWorkers(t, h)
		got, err := store.ReadLaunch(launch.ID)
		exit, ok := launchEvidence(got, conversation.LaunchExited)
		if err != nil || !ok || exit.ExitCode == nil || *exit.ExitCode != code {
			t.Fatalf("job %d lost its exit: %+v %v", i, got, err)
		}
		if _, open := fake.block(block); code == 0 && open {
			t.Fatalf("successful block %s remained open", block)
		}
		if label := fake.blockLabel("block:job-0"); !strings.HasPrefix(label, "done:"+conversationChildPrefix) {
			t.Fatalf("failed Rex screen was discarded or left unacknowledged: %q", label)
		}
		if len(s.children.all) != 1 || len(h.jobs) != 1 {
			t.Fatalf("after %d jobs shared registry=%d, Rex registry=%d, want only the failed job", i+1, len(s.children.all), len(h.jobs))
		}
		if code == 0 {
			if _, ok := s.children.get(conversationChildPrefix + launch.ID); ok {
				t.Fatal("successful child and its captured tail remain registered")
			}
		}
	}
}

func TestConversationRexPreflightFailureSettlesWithoutDispatch(t *testing.T) {
	for _, failure := range []string{"listing", "executable"} {
		t.Run(failure, func(t *testing.T) {
			store, launch := conversationJobFixture(t)
			bin, argv := argvRecorder(t, 0)
			s, jobs := conversationJobServer(t, store, bin)
			fake := newFakeRex(t)
			h := conversationRex(t, s, fake)
			switch failure {
			case "listing":
				fake.fail("do-list", 1)
			case "executable":
				s.opts.MoeBin = filepath.Join(t.TempDir(), "missing-moe")
			}
			if err := dueTick(jobs); err != nil {
				t.Fatal(err)
			}
			got := jobResult(t, store, launch.ID, "launch failed")
			if !got.Settled() || fake.did("launch") || argv() != "" {
				t.Fatalf("known preflight failure dispatched or stayed unresolved: %+v, calls %q", got, fake.calls())
			}

			fake.fail("do-list", 0)
			s.opts.MoeBin = bin
			fake.nextBlocks("block:retry")
			fake.autoExit(7)
			if err := dueTick(jobs); err != nil {
				t.Fatal(err)
			}
			if fake.did("launch") {
				t.Fatal("reconciliation retried a spent launch")
			}
			retry := prepareConversationJob(t, store, "fresh-request")
			if err := dueTick(jobs); err != nil {
				t.Fatal(err)
			}
			waitRexWorkers(t, h)
			jobResult(t, store, retry.ID, "failed")
			if fake.count("do launch") != 1 || !fake.called("do launch session:S conversation:"+retry.ID) {
				t.Fatalf("fresh explicit request did not dispatch under its own ID: %q", fake.calls())
			}
		})
	}
}

// A session that cannot be established is a failure before dispatch: no
// dispatch is recorded, nothing runs, and the same launch dispatches
// once the session can be created.
func TestConversationRexSessionCreateFailureHoldsDispatch(t *testing.T) {
	store, launch := conversationJobFixture(t)
	bin, argv := argvRecorder(t, 0)
	s, jobs := conversationJobServer(t, store, bin)
	fake := newFakeRex(t)
	fake.dropSession("session:S")
	h := conversationRex(t, s, fake)
	h.session = ""
	fake.fail("do-create", 1)
	if err := dueTick(jobs); err != nil {
		t.Fatal(err)
	}
	got := jobResult(t, store, launch.ID, "launch status unknown")
	if _, dispatched := launchEvidence(got, conversation.LaunchDispatching); dispatched || fake.did("launch") || argv() != "" {
		t.Fatalf("failed session preflight dispatched: %+v, calls %q", got.Events, fake.calls())
	}
	fake.fail("do-create", 0)
	fake.nextSessions("session:NEW")
	fake.nextBlocks("block:first")
	fake.autoExit(7)
	if err := dueTick(jobs); err != nil {
		t.Fatal(err)
	}
	waitRexWorkers(t, h)
	got = jobResult(t, store, launch.ID, "failed")
	dispatch, _ := launchEvidence(got, conversation.LaunchDispatching)
	if dispatch.Instance != "I1" || dispatch.Session != "session:NEW" || fake.count("do launch") != 1 {
		t.Fatalf("held launch did not dispatch once on the new session: %+v %q", dispatch, fake.calls())
	}
}

func TestConversationRexRetriesAcknowledgedCleanup(t *testing.T) {
	for _, restart := range []bool{false, true} {
		t.Run(fmt.Sprintf("restart=%t", restart), func(t *testing.T) {
			store, failed := conversationJobFixture(t)
			bin, _ := argvRecorder(t, 0)
			s, jobs := conversationJobServer(t, store, bin)
			fake := newFakeRex(t)
			fake.setScreen("operator screen")
			var log syncBuf
			h := newRexHost(fake.bin, store.Root, &log)
			h.session = "session:S"
			installTestRex(s.children, h)
			delay := rexRetryDelay
			rexRetryDelay = 300 * time.Millisecond
			t.Cleanup(func() {
				h.cancel()
				waitRexWorkers(t, h)
				rexRetryDelay = delay
			})

			fake.nextBlocks("block:failed")
			fake.autoExit(7)
			if err := dueTick(jobs); err != nil {
				t.Fatal(err)
			}
			waitRexWorkers(t, h)
			jobResult(t, store, failed.ID, "failed")

			success := prepareConversationJob(t, store, "fresh-success")
			fake.nextBlocks("block:successful")
			fake.autoExit(0)
			fake.fail("do-close@block:successful", 1)
			if err := dueTick(jobs); err != nil {
				t.Fatal(err)
			}
			waitFor(t, "first close failure of the acknowledged successful block", func() bool {
				return strings.Contains(log.String(), "close block block:successful:")
			})
			if got := fake.blockLabel("block:successful"); got != "done:conversation:"+success.ID {
				t.Fatalf("failed close lost the acknowledged block: %q", got)
			}
			succeeded := jobResult(t, store, success.ID, "not started")
			exit, ok := launchEvidence(succeeded, conversation.LaunchExited)
			if !ok || *exit.ExitCode != 0 {
				t.Fatal("successful host exit was not durable before close")
			}
			if restart {
				h.cancel()
				waitRexWorkers(t, h)
				s.stopConversation()
				replacement, nextJobs := conversationJobServer(t, store, bin)
				nextHost := newRexHost(fake.bin, store.Root, io.Discard)
				nextHost.session = "session:S"
				installTestRex(replacement.children, nextHost)
				nextHost.ready = false
				t.Cleanup(func() { nextHost.cancel(); waitRexWorkers(t, nextHost) })
				// Start with the acknowledged block still present.
				if err := replacement.reconcileHost(); err != nil {
					t.Fatal(err)
				}
				s, jobs, h = replacement, nextJobs, nextHost
			}
			fake.fail("do-close@block:successful", 0)
			for range 2 {
				if err := dueTick(jobs); err != nil {
					t.Fatal(err)
				}
			}
			waitRexWorkers(t, h)
			if _, open := fake.block("block:successful"); open || fake.count("do close block:successful") < 2 {
				t.Fatalf("successful block was not retired after the close failure: %q", fake.calls())
			}
			if fake.blockLabel("block:failed") != "done:conversation:"+failed.ID || fake.called("do close block:failed") {
				t.Fatalf("failed screen did not survive successful cleanup: %q", fake.calls())
			}
			if _, ok := s.children.get("conversation:" + success.ID); ok || len(h.jobs) > 1 {
				t.Fatal("successful job still occupies one of the host registries")
			}
			if fake.count("do launch") != 2 || fake.count("do rename") != 2 {
				t.Fatalf("cleanup replayed launch or acknowledgment: %q", fake.calls())
			}
		})
	}
}

func testLaunchResolver(resolve conversation.ActionResolver) conversation.Tool {
	return conversation.Tool{
		Definition: conversation.NewToolDefinition("start_run", "Fixture launch.", map[string]conversation.ToolProperty{}, nil, true),
		Target: func(json.RawMessage) (string, json.RawMessage, error) {
			return "", nil, errors.New("fixture has no live launch admission")
		},
		Apply: func(context.Context, conversation.Action, *actionorigin.Origin) (conversation.ActionResult, error) {
			return conversation.ActionResult{}, errors.New("fixture launch replayed")
		},
		Recover: resolve,
	}
}
