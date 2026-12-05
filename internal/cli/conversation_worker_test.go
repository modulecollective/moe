package cli

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/modulecollective/moe/internal/agent"
	"github.com/modulecollective/moe/internal/conversation"
	"github.com/modulecollective/moe/internal/git/gittest"
	"github.com/modulecollective/moe/internal/overrides"
	"github.com/modulecollective/moe/internal/project"
	"github.com/modulecollective/moe/internal/stylesheet"
	"github.com/modulecollective/moe/internal/transcript"
)

type conversationTestAgent struct {
	agent.Agent
	calls []agent.ConversationRequest
	found bool
	mints int
	fail  bool
}

func (a *conversationTestAgent) TranscriptExists(string, string) (bool, error) { return a.found, nil }
func (a *conversationTestAgent) ExecuteConversation(ctx context.Context, r agent.ConversationRequest, emit func(agent.ConversationEvent) error) (agent.ConversationResult, error) {
	a.calls = append(a.calls, r)
	id := r.SessionID
	if id == "" {
		a.mints++
		id = fmt.Sprintf("00000000-0000-4000-8000-%012d", a.mints)
	}
	model := r.Model
	if model == "" {
		model = "observed-default"
	}
	if err := emit(agent.ConversationEvent{Kind: "session", SessionID: id, Model: model}); err != nil {
		return agent.ConversationResult{}, err
	}
	if a.fail {
		if err := emit(agent.ConversationEvent{Kind: "message", ID: "native-partial", StreamID: "native-stream", Partial: true, Event: transcript.Event{Text: "retained partial λ"}}); err != nil {
			return agent.ConversationResult{}, err
		}
		return agent.ConversationResult{}, errors.New("native error after partial")
	}
	if err := emit(agent.ConversationEvent{Kind: "call", ID: "native-call", Event: transcript.Event{Tool: "mcp__moe__read_state"}, Arguments: json.RawMessage(`{"offset":0,"limit":20}`)}); err != nil {
		return agent.ConversationResult{}, err
	}
	if err := emit(agent.ConversationEvent{Kind: "result", ID: "native-call", Content: json.RawMessage(`{"current":"original observed state λ"}`)}); err != nil {
		return agent.ConversationResult{}, err
	}
	if err := emit(agent.ConversationEvent{Kind: "compaction", Event: transcript.Event{Text: "observed native compact boundary"}}); err != nil {
		return agent.ConversationResult{}, err
	}
	if err := emit(agent.ConversationEvent{Kind: "message", ID: "native-answer", StreamID: "native-stream", Event: transcript.Event{Text: "original reply λ"}}); err != nil {
		return agent.ConversationResult{}, err
	}
	return agent.ConversationResult{SessionID: id, Model: model}, ctx.Err()
}

func conversationWorkerFixture(t *testing.T) (*conversation.Store, *conversationTestAgent) {
	t.Helper()
	t.Setenv("MOE_FORCE_AGENT", "")
	root := gittest.InitSeeded(t)
	gittest.WriteAndCommit(t, root, stylesheet.FileName, `conversation.turn {agent:claude;model-claude:chosen-model;model-codex:chosen-model;}`, "conversation policy")
	f := &conversationTestAgent{found: true}
	oldAgent, oldQuota, oldNow := conversationAgent, readConversationQuota, conversationNow
	conversationAgent = func(string) (agent.Agent, error) { return f, nil }
	readConversationQuota = func(context.Context, string, string) (agent.Quota, error) {
		return agent.Quota{Windows: []agent.QuotaWindow{{ID: "fixture", UsedPercent: 10}}}, nil
	}
	t.Cleanup(func() { conversationAgent, readConversationQuota, conversationNow = oldAgent, oldQuota, oldNow })
	return &conversation.Store{Root: root}, f
}

func driveConversationWorker(t *testing.T, store *conversation.Store, request, text string) (conversation.Turn, conversation.WorkerResult, error) {
	t.Helper()
	turn, err := store.Accept(request, text, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	state, err := store.Snapshot()
	if err != nil {
		t.Fatal(err)
	}
	result, workErr := executeConversation(context.Background(), conversation.WorkerRequest{Version: conversation.Version, Root: store.Root, Execution: conversation.Execution{Turn: turn, Generation: "generation-" + request, Native: state.Native}}, func(kind string, payload any) error {
		event, err := conversation.NewEvent(turn.Reference.ID, uint64(len(turn.Events)+1), time.Now(), kind, payload)
		if err != nil {
			return err
		}
		turn.Events = append(turn.Events, event)
		return store.Checkpoint(turn.Reference.ID, turn.Events, nil)
	})
	status := conversation.TurnStatus{State: "completed"}
	if workErr != nil {
		status = conversation.TurnStatus{State: "failed", Detail: workErr.Error()}
	}
	if result.Wait == nil {
		event, err := conversation.NewEvent(turn.Reference.ID, uint64(len(turn.Events)+1), time.Now(), conversation.Terminal, status)
		if err != nil {
			t.Fatal(err)
		}
		turn.Events = append(turn.Events, event)
		if err := store.Checkpoint(turn.Reference.ID, turn.Events, result.Native); err != nil {
			t.Fatal(err)
		}
	}
	return turn, result, workErr
}

func TestConversationWorkerExactResumeAndBackendHandoffUseCurrentOriginals(t *testing.T) {
	store, f := conversationWorkerFixture(t)
	gittest.WriteAndCommit(t, store.Root, filepath.Join(project.Dir("tele"), stylesheet.FileName), `conversation.turn {agent:codex;}`, "invalid tele policy")
	first, result, err := driveConversationWorker(t, store, "first", "For tele, original token LANTERN-λ")
	if err != nil || result.Native == nil || f.calls[0].SessionID != "" {
		t.Fatalf("fresh: %+v %v", result, err)
	}
	firstNative := *result.Native
	if firstNative.Backend != "claude" || f.calls[0].Model != "chosen-model" {
		t.Fatalf("project policy reached shared conversation: %+v", firstNative)
	}
	_, result, err = driveConversationWorker(t, store, "second", "Read current status.")
	if err != nil || result.Native == nil || f.calls[1].SessionID != firstNative.SessionID || result.Native.Fingerprint != firstNative.Fingerprint {
		t.Fatalf("exact resume: %+v %v", result, err)
	}
	if strings.Contains(f.calls[1].Prompt, "original token LANTERN") || !strings.Contains(f.calls[1].Prompt, "Read current status.") {
		t.Fatal("compatible resume replayed old user text or lost current text")
	}
	gittest.WriteAndCommit(t, store.Root, stylesheet.FileName, `conversation.turn {agent:claude;model-claude:chosen-model;model-codex:chosen-model;} sdlc.build {model-codex:unrelated;}`, "unrelated policy edit")
	_, result, err = driveConversationWorker(t, store, "third", "Resume without a reset.")
	if err != nil || result.Native == nil || f.calls[2].SessionID != firstNative.SessionID {
		t.Fatalf("unrelated edit reset session: %+v %v", result, err)
	}
	gittest.WriteAndCommit(t, store.Root, stylesheet.FileName, `conversation.turn {agent:codex;model-codex:chosen-model;}`, "switch to codex")
	_, result, err = driveConversationWorker(t, store, "fourth", "Recall the original token, then re-read current state.")
	if err != nil || result.Native == nil || f.calls[3].SessionID != "" || !strings.Contains(f.calls[3].Prompt, "original token LANTERN") || !strings.Contains(f.calls[3].Prompt, first.Reference.ID) {
		t.Fatalf("Codex replacement missing original archive: %+v %v", result, err)
	}
	codexID := result.Native.SessionID
	gittest.WriteAndCommit(t, store.Root, stylesheet.FileName, `conversation.turn {agent:claude;model-claude:chosen-model;}`, "return to claude")
	_, result, err = driveConversationWorker(t, store, "fifth", "Account for the Codex exchange.")
	if err != nil || result.Native == nil || f.calls[4].SessionID != "" || result.Native.SessionID == firstNative.SessionID || result.Native.SessionID == codexID || !strings.Contains(f.calls[4].Prompt, "Recall the original token") {
		t.Fatalf("old Claude session reused across missed exchange: %+v %v", result, err)
	}
	for _, call := range f.calls {
		if !strings.HasPrefix(call.Instructions, "Start each turn with read_state") ||
			!strings.Contains(call.Instructions, "Before preparing project work, use read_context") || call.MCP.Env["MOE_CONVERSATION_ROOT"] != store.Root || call.MCP.Env["MOE_CONVERSATION_MESSAGE"] == "" || !slices.Equal(call.MCP.Tools, mustCommandCatalog(store.Root).Names()) {
			t.Fatalf("role/tool authority missing: %+v", call)
		}
	}
}

func TestConversationWorkerReplacesOldCodexPolicyAndResumesNewCheckpoint(t *testing.T) {
	for _, backend := range []string{"codex", "claude"} {
		t.Run(backend, func(t *testing.T) {
			store, f := conversationWorkerFixture(t)
			const model = "chosen-model"
			policy := fmt.Sprintf("conversation.turn {agent:%s;model-%s:%s;}", backend, backend, model)
			gittest.WriteAndCommit(t, store.Root, stylesheet.FileName, policy, "select backend")
			now := time.Now()
			original, err := store.Accept("old", "Old policy greeting.", now)
			if err != nil {
				t.Fatal(err)
			}
			answer, err := conversation.NewEvent(original.Reference.ID, 2, now, conversation.Assistant, conversation.Message{ID: "old-answer", Text: "Original archived reply."})
			if err != nil {
				t.Fatal(err)
			}
			done, err := conversation.NewEvent(original.Reference.ID, 3, now, conversation.Terminal, conversation.TurnStatus{State: "completed"})
			if err != nil {
				t.Fatal(err)
			}
			cwd := filepath.Join(store.Root, ".moe", "conversation", "agent")
			oldBody, err := json.Marshal([]any{"conversation-permissions-v2", store.Root, cwd, backend, model, conversationRole, mustCommandCatalog(store.Root).Definitions(), 20, 64 << 10})
			if err != nil {
				t.Fatal(err)
			}
			old := &conversation.NativeCheckpoint{Backend: backend, Model: model, SessionID: "00000000-0000-4000-8000-000000000042",
				Fingerprint: fmt.Sprintf("%x", sha256.Sum256(oldBody)), TurnID: original.Reference.ID}
			if err := store.Checkpoint(original.Reference.ID, append(original.Events, answer, done), old); err != nil {
				t.Fatal(err)
			}

			turn, result, err := driveConversationWorker(t, store, "upgrade", "Can you see the board?")
			if err != nil || result.Native == nil {
				t.Fatalf("first turn after upgrade: %+v %v", result, err)
			}
			next := *result.Native
			replaced := slices.ContainsFunc(turn.Events, func(e conversation.Event) bool { return e.Kind == conversation.SessionReplacement })
			if backend == "codex" {
				if !replaced || f.calls[0].SessionID != "" || next.Fingerprint == old.Fingerprint || next.SessionID == old.SessionID {
					t.Fatalf("Codex reused the old policy: %+v", next)
				}
				if !strings.Contains(f.calls[0].Prompt, original.Reference.ID) || !strings.Contains(f.calls[0].Prompt, "Original archived reply.") {
					t.Fatal("Codex replacement lost the original archived reply")
				}
			} else if replaced || f.calls[0].SessionID != old.SessionID || next.Fingerprint != old.Fingerprint {
				t.Fatalf("Claude replaced a compatible checkpoint: %+v", next)
			}

			_, result, err = driveConversationWorker(t, store, "next", "Read the board again.")
			if err != nil || result.Native == nil || f.calls[1].SessionID != next.SessionID || result.Native.Fingerprint != next.Fingerprint {
				t.Fatalf("next turn did not resume the compatible checkpoint: %+v %v", result, err)
			}
			if strings.Contains(f.calls[1].Prompt, "Original archived reply.") || !strings.Contains(f.calls[1].Prompt, "Read the board again.") {
				t.Fatal("compatible resume replayed an original or lost the new message")
			}
		})
	}
}

func TestConversationWorkerModelMissingHistoryAndFailureReplaceSafely(t *testing.T) {
	store, f := conversationWorkerFixture(t)
	_, _, err := driveConversationWorker(t, store, "first", "initial")
	if err != nil {
		t.Fatal(err)
	}
	gittest.WriteAndCommit(t, store.Root, stylesheet.FileName, `conversation.turn {agent:claude;model-claude:different-model;}`, "change effective model")
	_, result, err := driveConversationWorker(t, store, "model", "new model")
	if err != nil || result.Native == nil || f.calls[1].SessionID != "" {
		t.Fatalf("model mismatch resumed: %+v %v", result, err)
	}
	f.found = false
	_, result, err = driveConversationWorker(t, store, "missing", "native state vanished")
	if err != nil || result.Native != nil || f.calls[2].SessionID != "" {
		t.Fatalf("missing history resumed or checkpointed: %+v %v", result, err)
	}
	f.found = true
	f.fail = true
	failed, result, err := driveConversationWorker(t, store, "failed", "retain partial evidence")
	if err == nil || result.Native != nil || !strings.Contains(string(failed.Events[len(failed.Events)-2].Payload), "retained partial λ") {
		t.Fatalf("failed native evidence lost: %+v %v", result, err)
	}
	f.fail = false
	_, result, err = driveConversationWorker(t, store, "after-error", "new explicit request")
	if err != nil || result.Native == nil || f.calls[4].SessionID != "" {
		t.Fatalf("failed native checkpoint resumed: %+v %v", result, err)
	}
	gittest.WriteAndCommit(t, store.Root, stylesheet.FileName, `conversation.turn {agent:claude;}`, "use unresolved backend default")
	_, result, err = driveConversationWorker(t, store, "default", "whole current message")
	if err != nil || result.Native != nil {
		t.Fatalf("unresolved model silently made resumable: %+v %v", result, err)
	}
}

func TestConversationWorkerRefusedCheckpointStartsNoInference(t *testing.T) {
	store, f := conversationWorkerFixture(t)
	turn, err := store.Accept("request", "explicit request", time.Now())
	if err != nil {
		t.Fatal(err)
	}
	refused := errors.New("checkpoint refused")
	_, err = executeConversation(context.Background(), conversation.WorkerRequest{Root: store.Root, Execution: conversation.Execution{Turn: turn, Generation: "generation"}}, func(string, any) error { return refused })
	if !errors.Is(err, refused) || len(f.calls) != 0 {
		t.Fatalf("native outran checkpoint: %d %v", len(f.calls), err)
	}
}

func TestConversationQuotaWaitRechecksSelectionWithoutRepeatedProviderCalls(t *testing.T) {
	store, f := conversationWorkerFixture(t)
	now := time.Now().UTC()
	conversationNow = func() time.Time { return now }
	turn, err := store.Accept("waiting", "wait visibly for tele", now)
	if err != nil {
		t.Fatal(err)
	}
	calls := 0
	readConversationQuota = func(_ context.Context, name, model string) (agent.Quota, error) {
		calls++
		used := 10.0
		if name == "claude" {
			used = 96
		}
		return agent.Quota{Windows: []agent.QuotaWindow{{ID: "window", UsedPercent: used, ResetsAt: now.Add(time.Hour)}}}, nil
	}
	name, model, wait, err := conversationAdmission(context.Background(), store.Root, turn, now)
	if err != nil || wait == nil || name != "claude" || model != "chosen-model" || !wait.RetryAt.Equal(now.Add(time.Hour+cooldownResetSlack)) || !wait.WaitStarted.Equal(now) {
		t.Fatalf("quota wait: %+v %v", wait, err)
	}
	event, err := conversation.NewEvent(turn.Reference.ID, 2, now, conversation.Status, wait)
	if err != nil {
		t.Fatal(err)
	}
	turn.Events = append(turn.Events, event)
	if err := store.Checkpoint(turn.Reference.ID, turn.Events, nil); err != nil {
		t.Fatal(err)
	}
	now = now.Add(time.Minute)
	gittest.WriteAndCommit(t, store.Root, filepath.Join(project.Dir("tele"), stylesheet.FileName), `* {agent:codex;model-codex:project;}`, "change unrelated project policy during quota wait")
	_, _, again, err := conversationAdmission(context.Background(), store.Root, turn, now)
	if err != nil || again == nil || calls != 1 || len(f.calls) != 0 {
		t.Fatalf("unchanged wait spent a probe/model: reads %d %+v %v", calls, again, err)
	}
	t.Log("project policy changed during wait; shared conversation retained one Claude quota read")
	gittest.WriteAndCommit(t, store.Root, stylesheet.FileName, `conversation.turn {agent:codex;model-codex:new-selection;}`, "switch during quota wait")
	name, model, wait, err = conversationAdmission(context.Background(), store.Root, turn, now)
	if err != nil || wait != nil || name != "codex" || model != "new-selection" || calls != 2 {
		t.Fatalf("selection change ignored: %s %s %+v %v", name, model, wait, err)
	}
	t.Logf("root edit refreshed shared conversation quota for %s/%s", name, model)
	now = now.Add(6 * time.Hour)
	_, _, _, err = conversationAdmission(context.Background(), store.Root, turn, now)
	if err == nil || calls != 2 {
		t.Fatalf("wait cap renewed: reads %d %v", calls, err)
	}
}

func TestConversationDefaultChangeDuringReadCannotAdmitStaleBackend(t *testing.T) {
	store, _ := conversationWorkerFixture(t)
	now := time.Now().UTC()
	conversationNow = func() time.Time { return now }
	if _, err := overrides.SetAgent(store.Root, "codex", nil); err != nil {
		t.Fatal(err)
	}
	turn, err := store.Accept("request", "reselect before execution", now)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	readConversationQuota = func(_ context.Context, name, model string) (agent.Quota, error) {
		names = append(names, name)
		if len(names) == 1 {
			// The operator resets the default while the quota subprocess runs.
			if _, err := overrides.SetAgent(store.Root, "", nil); err != nil {
				t.Error(err)
			}
		}
		return agent.Quota{Windows: []agent.QuotaWindow{{ID: "window", UsedPercent: 10}}}, nil
	}
	name, _, wait, err := conversationAdmission(context.Background(), store.Root, turn, now)
	if err != nil || wait != nil || name != "claude" || strings.Join(names, ",") != "codex,claude" {
		t.Fatalf("stale selection admitted: %s %+v reads %+v %v", name, wait, names, err)
	}
}
