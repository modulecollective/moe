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
	return s, &conversationJobs{server: s, active: map[string]bool{}, preSpawnFailures: map[string]string{}}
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
	if err := jobs.tick(context.Background()); err != nil {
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
		if err := jobs.tick(context.Background()); err != nil {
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
	if err := jobs.tick(context.Background()); err != nil {
		t.Fatal(err)
	}
	got := jobResult(t, store, l.ID, "launch failed")
	if !got.Settled() {
		t.Fatal("known no-spawn failure unresolved")
	}
	head := gittest.HeadSHA(t, store.Root)
	for range 2 {
		if err := jobs.tick(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
	if gittest.HeadSHA(t, store.Root) != head {
		t.Fatal("known failed launch retried")
	}
}

func TestConversationRexUnknownAdoptsSameLabelWithoutDispatchingAgain(t *testing.T) {
	store, l := conversationJobFixture(t)
	l = jobEvent(t, store, l, conversation.LaunchEvent{Kind: conversation.LaunchDispatching, Host: "rex"})
	bin, argv := argvRecorder(t, 0)
	s, jobs := conversationJobServer(t, store, bin)
	fake := newFakeRex(t)
	fake.reply("block-ls", "", 1)
	fake.reply("ls", "", 1)
	h := newRexHost(fake.bin, store.Root, io.Discard)
	h.session = "session:S"
	installTestRex(s.children, h)
	h.ready = false
	started, exited := s.children.onStart, s.children.onExit
	registrations, callbacks := 0, 0
	s.children.onStart = func(c *child) { registrations++; started(c) }
	s.children.onExit = func(id string, at time.Time, err error, tail string) {
		callbacks++
		exited(id, at, err, tail)
	}
	if err := jobs.tick(context.Background()); err != nil {
		t.Fatal(err)
	}
	jobResult(t, store, l.ID, "launch status unknown")
	if argv() != "" || fake.called("run ") {
		t.Fatal("unreachable recorded Rex host fell back or relaunched")
	}
	fake.reply("block-ls", `{"blocks":[{"block_id":"block:original","label":"`+conversationChildPrefix+l.ID+`"}]}`, 0)
	fake.reply("block-call", `{"last_exit":null}`, 0)
	fake.reply("wait", `{"exit_code":7}`, 1)
	fake.hold("wait")
	t.Cleanup(func() { fake.release("wait"); h.cancel(); waitRexWorkers(t, h) })
	owner, err := runsock.Listen(runsock.RuntimeDir(), runsock.Identity{Root: store.Root, Project: "alpha", Run: "target"}, runsock.Status{Origin: runsock.Origin{Host: "rex", ConversationLaunch: l.ID}})
	if err != nil {
		t.Fatal(err)
	}
	defer owner.Close()
	generation := owner.Snapshot().Generation
	l = jobEvent(t, store, l, conversation.LaunchEvent{Kind: conversation.LaunchClaimed, Owner: generation})
	l = jobEvent(t, store, l, conversation.LaunchEvent{Kind: conversation.LaunchAdmitted, Owner: generation, Stage: "design"})
	if err := jobs.tick(context.Background()); err != nil {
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
	if argv() != "" || fake.called("run ") {
		t.Fatal("adoption repeated execution")
	}
	// A different current owner cannot be mistaken for this launch.
	owner.Update(func(status *runsock.Status) { status.Origin.ConversationLaunch = "different-launch" })
	if err := jobs.tick(context.Background()); err != nil {
		t.Fatal(err)
	}
	jobResult(t, store, l.ID, "launch status unknown")
	fake.reply("block-call", `{"last_exit":{"exit_code":7}}`, 0)
	fake.release("wait")
	waitRexWorkers(t, h)
	jobResult(t, store, l.ID, "failed")
	acknowledgments := 0
	for _, call := range fake.calls() {
		if strings.HasPrefix(call, "block rename ") {
			acknowledgments++
		}
	}
	if callbacks != 1 || acknowledgments != 1 {
		t.Fatalf("recovered exit callbacks=%d acknowledgments=%d, want one each", callbacks, acknowledgments)
	}
}

func TestConversationRexExitWaitsForDurableReceiptBeforeAcknowledgment(t *testing.T) {
	store, l := conversationJobFixture(t)
	l = jobEvent(t, store, l, conversation.LaunchEvent{Kind: conversation.LaunchDispatching, Host: "rex"})
	s, _ := conversationJobServer(t, store, "unused-moe")
	fake := newFakeRex(t)
	fake.reply("block-ls", `{"blocks":[{"block_id":"block:original","label":"`+conversationChildPrefix+l.ID+`"}]}`, 0)
	fake.reply("wait", `{"exit_code":7}`, 1)
	fake.reply("block-call", `{"last_exit":{"exit_code":7}}`, 0)
	h := newRexHost(fake.bin, store.Root, io.Discard)
	h.session = "session:S"
	installTestRex(s.children, h)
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
	if got.Settled() || fake.called("block rename") || fake.called("block close") {
		t.Fatal("Rex evidence retired before durable exit")
	}
	if err := os.Remove(hook); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "durable actual failure", func() bool { got, err := store.ReadLaunch(l.ID); return err == nil && got.Settled() })
	waitRexWorkers(t, h)
	got = jobResult(t, store, l.ID, "failed")
	exit, _ := launchEvidence(got, conversation.LaunchExited)
	if exit.ExitCode == nil || *exit.ExitCode != 7 || !fake.called("block rename") {
		t.Fatalf("failure not acknowledged after recovery: %+v %q", got, fake.calls())
	}
	if fake.called("block close") {
		t.Fatal("failed Rex screen was not retained")
	}
}

func TestConversationPreparedStartupReconcilesHostBeforeQueuedModel(t *testing.T) {
	store, l := conversationJobFixture(t)
	l = jobEvent(t, store, l, conversation.LaunchEvent{Kind: conversation.LaunchDispatching, Host: "rex"})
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
	fake.reply("block-ls", `{"blocks":[{"block_id":"block:original","label":"`+conversationChildPrefix+l.ID+`"}]}`, 0)
	fake.reply("block-call", `{"last_exit":{"exit_code":9}}`, 0)
	fake.reply("wait", `{"exit_code":9}`, 1)
	h := newRexHost(fake.bin, store.Root, io.Discard)
	h.session = "session:S"
	installTestRex(s.children, h)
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
	l = jobEvent(t, store, l, conversation.LaunchEvent{Kind: conversation.LaunchDispatching, Host: "rex"})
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

func TestConversationRexLostLaunchAcknowledgmentIsAdoptedUnderSameID(t *testing.T) {
	store, l := conversationJobFixture(t)
	bin, argv := argvRecorder(t, 0)
	s, jobs := conversationJobServer(t, store, bin)
	fake := newFakeRex(t)
	fake.trackBlocks()
	fake.reply("run", `{"block_ids":["block:original"]}`, 1)
	fake.reply("ls", `{"sessions":[{"session_id":"session:S"}]}`, 0)
	fake.reply("block-ls", `{"blocks":[]}`, 0)
	fake.reply("block-call", `{"last_exit":null}`, 0)
	fake.reply("wait", "", 1)
	fake.hold("wait")
	if err := os.WriteFile(filepath.Join(fake.dir, "run-lost"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	// Rex creates its block but both the run reply and immediate label readback
	// are lost. The fake's persistent block state is what the later serve reads.
	body, err := os.ReadFile(fake.bin)
	if err != nil {
		t.Fatal(err)
	}
	old := "    block-ls)\n"
	replacement := "    block-ls)\n      if [ -e \"$D/blocks/block:original\" ] && [ ! -e \"$D/observations-restored\" ]; then exit 1; fi\n"
	if strings.Count(string(body), old) != 1 {
		t.Fatal("fake mutation did not match")
	}
	if err := os.WriteFile(fake.bin, []byte(strings.Replace(string(body), old, replacement, 1)), 0755); err != nil {
		t.Fatal(err)
	}
	h := newRexHost(fake.bin, store.Root, io.Discard)
	h.session = "session:S"
	installTestRex(s.children, h)
	t.Cleanup(func() { fake.release("wait"); h.cancel(); waitRexWorkers(t, h) })
	if err := jobs.tick(context.Background()); err != nil {
		t.Fatal(err)
	}
	jobResult(t, store, l.ID, "launch status unknown")
	if fake.count("run ") != 1 || fake.blockLabel("block:original") != conversationChildPrefix+l.ID || argv() != "" {
		t.Fatalf("lost RPC did not preserve exactly one job: %q", fake.calls())
	}
	if err := jobs.tick(context.Background()); err != nil {
		t.Fatal(err)
	}
	if fake.count("run ") != 1 {
		t.Fatal("unknown dispatch was retried")
	}
	if err := os.WriteFile(filepath.Join(fake.dir, "observations-restored"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	if err := jobs.tick(context.Background()); err != nil {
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
	if fake.count("run ") != 1 || argv() != "" {
		t.Fatal("adoption repeated coding launch")
	}
}

func TestConversationRexSessionLostAfterDispatchKeepsLaunchUnknown(t *testing.T) {
	store, l := conversationJobFixture(t)
	bin, argv := argvRecorder(t, 0)
	s, jobs := conversationJobServer(t, store, bin)
	fake := newFakeRex(t)
	fake.trackBlocks()
	fake.reply("run", `{"block_ids":["block:original"]}`, 1)
	fake.reply("new", `{"session_id":"session:NEW","initial_windows":[{"block_ids":["block:bootstrap"]}]}`, 0)
	fake.reply("run@session:NEW", `{"block_ids":["block:replacement"]}`, 0)
	fake.reply("wait", `{"exit_code":0}`, 0)
	if err := os.WriteFile(filepath.Join(fake.dir, "run-lost"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	// The first command creates its block but loses the reply. The session
	// disappears before the first observation can recover the block or exit.
	body, err := os.ReadFile(fake.bin)
	if err != nil {
		t.Fatal(err)
	}
	old := "if [ -d \"$D/blocks\" ]; then\n"
	disappear := `case "$k" in
  ls|block-ls)
    if [ -f "$D/blocks/block:original" ]; then
      mv "$D/blocks/block:original" "$D/removed-block-label"
    fi
    if [ -f "$D/removed-block-label" ]; then
      case "$k:$*" in
        ls:*) printf '{"sessions":[]}\n'; exit 0;;
        block-ls:*session:S*) exit 1;;
      esac
    fi;;
esac
`
	if strings.Count(string(body), old) != 1 {
		t.Fatal("fake mutation did not match")
	}
	if err := os.WriteFile(fake.bin, []byte(strings.Replace(string(body), old, disappear+old, 1)), 0755); err != nil {
		t.Fatal(err)
	}

	h := newRexHost(fake.bin, store.Root, io.Discard)
	h.session = "session:S"
	installTestRex(s.children, h)
	t.Cleanup(func() { h.cancel(); waitRexWorkers(t, h) })
	if err := jobs.tick(context.Background()); err != nil {
		t.Fatal(err)
	}
	label := conversationChildPrefix + l.ID
	removed, err := os.ReadFile(filepath.Join(fake.dir, "removed-block-label"))
	if err != nil || string(removed) != label {
		t.Fatalf("original Rex block did not carry %s before it disappeared: %q %v", label, removed, err)
	}
	if fake.count("run ") != 1 {
		t.Fatalf("lost original launched more than once: %q", fake.calls())
	}
	got := jobResult(t, store, l.ID, "launch status unknown")
	if _, hasReceipt := launchEvidence(got, conversation.LaunchHostReceipt); got.Settled() || hasReceipt {
		t.Fatalf("original's launch or exit was invented: %+v", got.Events)
	}

	h.cancel()
	waitRexWorkers(t, h)
	s.stopConversation()
	_, restarted := conversationJobServer(t, store, bin)
	newHost := newRexHost(fake.bin, store.Root, io.Discard)
	newHost.session = h.sessionID()
	installTestRex(restarted.server.children, newHost)
	t.Cleanup(func() { newHost.cancel(); waitRexWorkers(t, newHost) })
	if err := restarted.tick(context.Background()); err != nil {
		t.Fatal(err)
	}
	got = jobResult(t, store, l.ID, "launch status unknown")
	if got.Settled() || fake.count("run ") != 1 || fake.called("new ") || argv() != "" {
		t.Fatalf("restart dispatched or settled an unknown launch: %+v, calls=%q, local=%q", got.Events, fake.calls(), argv())
	}
}

func TestConversationRexSessionMissingBeforeDispatchUsesReplacement(t *testing.T) {
	store, l := conversationJobFixture(t)
	bin, _ := argvRecorder(t, 0)
	s, jobs := conversationJobServer(t, store, bin)
	fake := newFakeRex(t)
	fake.reply("block-ls@session:S", "", 1)
	fake.reply("ls", `{"sessions":[]}`, 0)
	fake.reply("new", `{"session_id":"session:NEW","initial_windows":[{"block_ids":["block:bootstrap"]}]}`, 0)
	fake.reply("run", "", 1)
	fake.reply("run@session:NEW", `{"block_ids":["block:replacement"]}`, 0)
	fake.reply("wait", `{"exit_code":0}`, 0)
	h := newRexHost(fake.bin, store.Root, io.Discard)
	h.session = "session:S"
	installTestRex(s.children, h)
	t.Cleanup(func() { h.cancel(); waitRexWorkers(t, h) })
	if err := jobs.tick(context.Background()); err != nil {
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
	if !known || receipt.Job != "block:replacement" || fake.count("run ") != 1 || !fake.called("run --json --focus=false --keep-open -s session:NEW ") {
		t.Fatalf("replacement was not established before dispatch: %+v, calls=%q", got.Events, fake.calls())
	}
}

func TestConversationRecordedRexLaunchPreventsLocalFallbackWithoutSessionFile(t *testing.T) {
	store, l := conversationJobFixture(t)
	jobEvent(t, store, l, conversation.LaunchEvent{Kind: conversation.LaunchDispatching, Host: "rex"})
	bin, argv := argvRecorder(t, 0)
	s, jobs := conversationJobServer(t, store, bin)
	s.selectHost()
	if testRex(s.children) == nil {
		t.Fatal("missing session file erased recorded Rex host ownership")
	}
	if err := jobs.tick(context.Background()); err != nil {
		t.Fatal(err)
	}
	jobResult(t, store, l.ID, "launch status unknown")
	if argv() != "" {
		t.Fatal("recorded Rex launch fell back locally")
	}
}

func TestConversationShutdownCancelsHostRPCBeforeJoiningDispatcher(t *testing.T) {
	store, l := conversationJobFixture(t)
	l = jobEvent(t, store, l, conversation.LaunchEvent{Kind: conversation.LaunchDispatching, Host: "rex"})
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
	fake.trackBlocks(rexBlock{ID: "block:original", Label: conversationChildPrefix + l.ID})
	fake.reply("block-call", `{"last_exit":null}`, 0)
	fake.reply("wait", "", 1)
	fake.hold("wait")
	h := newRexHost(fake.bin, store.Root, io.Discard)
	h.session = "session:S"
	installTestRex(s.children, h)
	if err := s.startPreparedConversation(context.Background()); err != nil {
		t.Fatal(err)
	}
	baseline := fake.count("block call")
	fake.hold("block-call")
	waitFor(t, "dispatcher awaiting host RPC", func() bool { return fake.count("block call") > baseline })
	done := make(chan struct{})
	go func() { s.stopConversation(); close(done) }()
	select {
	case <-done:
	case <-time.After(8 * time.Second):
		t.Fatal("shutdown joined dispatcher before cancelling its host RPC")
	}
	waitRexWorkers(t, h)
	if fake.called("block close") || fake.blockLabel("block:original") != conversationChildPrefix+l.ID {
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
	tickErr := jobs.tick(context.Background())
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
	if err := restarted.tick(context.Background()); err != nil {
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
	fake.trackBlocks()
	fake.reply("ls", `{"sessions":[{"session_id":"session:S"}]}`, 0)
	fake.reply("capture", "original terminal screen", 0)
	h := newRexHost(fake.bin, store.Root, io.Discard)
	h.session = "session:S"
	installTestRex(s.children, h)
	t.Cleanup(func() { h.cancel(); waitRexWorkers(t, h) })

	for i, code := range []int{7, 0, 0, 0} {
		if i != 0 {
			launch = prepareConversationJob(t, store, fmt.Sprintf("start-%d", i))
		}
		block := fmt.Sprintf("block:job-%d", i)
		fake.reply("run", fmt.Sprintf(`{"block_ids":[%q]}`, block), 0)
		fake.reply("wait", fmt.Sprintf(`{"exit_code":%d}`, code), code)
		fake.reply("block-call", fmt.Sprintf(`{"last_exit":{"exit_code":%d}}`, code), 0)
		if err := jobs.tick(context.Background()); err != nil {
			t.Fatal(err)
		}
		waitRexWorkers(t, h)
		got, err := store.ReadLaunch(launch.ID)
		exit, ok := launchEvidence(got, conversation.LaunchExited)
		if err != nil || !ok || exit.ExitCode == nil || *exit.ExitCode != code {
			t.Fatalf("job %d lost its exit: %+v %v", i, got, err)
		}
		if code == 0 && fake.blockLabel(block) != "" {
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
	for _, failure := range []string{"listing", "executable", "session bootstrap"} {
		t.Run(failure, func(t *testing.T) {
			store, launch := conversationJobFixture(t)
			bin, argv := argvRecorder(t, 0)
			s, jobs := conversationJobServer(t, store, bin)
			fake := newFakeRex(t)
			fake.trackBlocks()
			fake.reply("ls", `{"sessions":[{"session_id":"session:S"}]}`, 0)
			h := newRexHost(fake.bin, store.Root, io.Discard)
			h.ready = true // The listing under test is spawn preflight, after dispatch intent.
			if failure != "session bootstrap" {
				h.session = "session:S"
			}
			installTestRex(s.children, h)
			t.Cleanup(func() { h.cancel(); waitRexWorkers(t, h) })

			switch failure {
			case "listing":
				fake.reply("block-ls", "", 1)
			case "executable":
				s.opts.MoeBin = filepath.Join(t.TempDir(), "missing-moe")
			case "session bootstrap":
				fake.reply("new", "", 1)
			}
			if err := jobs.tick(context.Background()); err != nil {
				t.Fatal(err)
			}
			got := jobResult(t, store, launch.ID, "launch failed")
			if !got.Settled() || fake.count("run ") != 0 || argv() != "" {
				t.Fatalf("known preflight failure dispatched or stayed unresolved: %+v, calls %q", got, fake.calls())
			}

			fake.reply("block-ls", "", 0)
			s.opts.MoeBin = bin
			fake.reply("new", `{"session_id":"session:S","initial_windows":[{"block_ids":["block:boot"]}]}`, 0)
			fake.reply("run", `{"block_ids":["block:retry"]}`, 0)
			fake.reply("wait", `{"exit_code":7}`, 7)
			if err := jobs.tick(context.Background()); err != nil {
				t.Fatal(err)
			}
			if fake.count("run ") != 0 {
				t.Fatal("reconciliation retried a spent launch")
			}
			retry := prepareConversationJob(t, store, "fresh-request")
			if err := jobs.tick(context.Background()); err != nil {
				t.Fatal(err)
			}
			waitRexWorkers(t, h)
			jobResult(t, store, retry.ID, "failed")
			if fake.count("run ") != 1 || !fake.called("run --json --focus=false --keep-open -s session:S --label conversation:"+retry.ID) {
				t.Fatalf("fresh explicit request did not dispatch under its own ID: %q", fake.calls())
			}
		})
	}
}

func TestConversationRexRetriesAcknowledgedCleanup(t *testing.T) {
	for _, restart := range []bool{false, true} {
		t.Run(fmt.Sprintf("restart=%t", restart), func(t *testing.T) {
			store, failed := conversationJobFixture(t)
			bin, _ := argvRecorder(t, 0)
			s, jobs := conversationJobServer(t, store, bin)
			fake := newFakeRex(t)
			fake.trackBlocks()
			fake.reply("ls", `{"sessions":[{"session_id":"session:S"}]}`, 0)
			fake.reply("capture", "operator screen", 0)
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

			fake.reply("run", `{"block_ids":["block:failed"]}`, 0)
			fake.reply("wait", `{"exit_code":7}`, 7)
			if err := jobs.tick(context.Background()); err != nil {
				t.Fatal(err)
			}
			waitRexWorkers(t, h)
			jobResult(t, store, failed.ID, "failed")

			success := prepareConversationJob(t, store, "fresh-success")
			fake.reply("run", `{"block_ids":["block:successful"]}`, 0)
			fake.reply("wait", `{"exit_code":0}`, 0)
			fake.reply("block-close@block:successful", "", 1)
			if err := jobs.tick(context.Background()); err != nil {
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
			if err := os.Remove(filepath.Join(fake.dir, "block-close@block:successful.status")); err != nil {
				t.Fatal(err)
			}
			for range 2 {
				if err := jobs.tick(context.Background()); err != nil {
					t.Fatal(err)
				}
			}
			waitRexWorkers(t, h)
			if fake.blockLabel("block:successful") != "" || fake.count("block close block:successful") < 2 {
				t.Fatalf("successful block was not retired after the close failure: %q", fake.calls())
			}
			if fake.blockLabel("block:failed") != "done:conversation:"+failed.ID || fake.called("block close block:failed") {
				t.Fatalf("failed screen did not survive successful cleanup: %q", fake.calls())
			}
			if _, ok := s.children.get("conversation:" + success.ID); ok || len(h.jobs) > 1 {
				t.Fatal("successful job still occupies one of the host registries")
			}
			if fake.count("run ") != 2 || fake.count("block rename ") != 2 {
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
