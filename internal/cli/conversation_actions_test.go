package cli

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/modulecollective/moe/internal/actionorigin"
	"github.com/modulecollective/moe/internal/conversation"
	"github.com/modulecollective/moe/internal/git/gittest"
	"github.com/modulecollective/moe/internal/input"
	"github.com/modulecollective/moe/internal/run"
	"github.com/modulecollective/moe/internal/runsock/runsocktest"
)

func TestConversationJournalActionReconciliationPrecedesQueuedTurn(t *testing.T) {
	for _, kind := range []string{"note_run", "answer_run", "open_idea", "no_effect"} {
		t.Run(kind, func(t *testing.T) {
			root := conversationContextFixture(t)
			opts := serveOptions(root, io.Discard)
			name, target := kind, "tele/work"
			args := map[string]string{"project": "tele", "run": "work", "text": "Keep the original API."}
			wantState, wantRef := "pending delivery", "tele/work#1"
			switch kind {
			case "answer_run":
				ping, err := input.Ask(root, "tele", "work", "tele/work", "Which API?", "")
				if err != nil || ping.ID != 1 {
					t.Fatalf("ping: %+v %v", ping, err)
				}
				args["question_id"] = "1"
			case "open_idea":
				target = "tele/original"
				args = map[string]string{"project": "tele", "slug": "original", "body": "# Original idea\n\nKeep the original API."}
				wantState, wantRef = "created", target
			case "no_effect":
				name, wantState, wantRef = "note_run", "interrupted before effect", ""
			}
			broken := slices.Clone(opts.ConversationCatalog)
			index := slices.IndexFunc(broken, func(t conversation.Tool) bool { return t.Definition.Name == name })
			ordinary := broken[index].Apply
			broken[index].Apply = func(ctx context.Context, a conversation.Action, origin *actionorigin.Origin) (conversation.ActionResult, error) {
				if kind != "no_effect" {
					if _, err := ordinary(ctx, a, origin); err != nil {
						return conversation.ActionResult{}, err
					}
				}
				return conversation.ActionResult{}, errors.New("worker lost after effect boundary before outcome receipt")
			}
			broken[index].Recover = func(context.Context, conversation.Action, *actionorigin.Origin) (conversation.ActionResult, error) {
				return conversation.ActionResult{}, errors.New("journal lookup unavailable until the restart under test")
			}
			entered := make(chan conversation.Execution, 1)
			first, err := conversation.NewCoordinator(root, conversation.CoordinatorOptions{
				Catalog: broken,
				Worker: func(ctx context.Context, x conversation.Execution, emit func(string, any) error) (conversation.WorkerResult, error) {
					if err := emit(conversation.Status, conversation.TurnStatus{State: "replying"}); err != nil {
						return conversation.WorkerResult{}, err
					}
					entered <- x
					<-ctx.Done()
					return conversation.WorkerResult{}, ctx.Err()
				},
			})
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { first.Close() })
			if err := first.Start(context.Background()); err != nil {
				t.Fatal(err)
			}
			turn, err := first.Submit("original-request", "Please record the original instructions.")
			if err != nil {
				t.Fatal(err)
			}
			var x conversation.Execution
			select {
			case x = <-entered:
			case <-time.After(10 * time.Second):
				t.Fatal("first worker did not enter")
			}
			queued, err := first.Submit("next-request", "What happened to that request?")
			if err != nil {
				t.Fatal(err)
			}
			var user conversation.OperatorMessage
			if err := json.Unmarshal(turn.Events[0].Payload, &user); err != nil {
				t.Fatal(err)
			}
			a := conversation.Action{ID: "original-action", MessageID: user.MessageID, Kind: name, Target: target, Arguments: contextRequest(t, args)}
			if _, err := first.Do(context.Background(), x.Generation, a); err == nil {
				t.Fatal("missing outcome did not stop mutations")
			}
			if err := first.Close(); err != nil {
				t.Fatal(err)
			}
			resumed := make(chan conversation.Execution, 1)
			second, err := conversation.NewCoordinator(root, conversation.CoordinatorOptions{
				Catalog: opts.ConversationCatalog,
				Worker: func(_ context.Context, x conversation.Execution, emit func(string, any) error) (conversation.WorkerResult, error) {
					resumed <- x
					return conversation.WorkerResult{}, emit(conversation.Assistant, conversation.Message{ID: "next-reply", Text: "The durable result is recorded."})
				},
			})
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { second.Close() })
			store := &conversation.Store{Root: root}
			original, err := store.Read(turn.Reference.ID)
			if err != nil || !original.Sealed() {
				t.Fatalf("original not sealed before queue: %+v %v", original, err)
			}
			for _, event := range original.Events {
				if event.Kind == conversation.ActionOutcome {
					t.Fatal("test missed lost-outcome window")
				}
			}
			state, err := store.Snapshot()
			if err != nil || len(state.Turns) != 3 {
				t.Fatalf("linked recovery missing: %+v %v", state, err)
			}
			link, err := store.Read(state.Turns[2].ID)
			if err != nil {
				t.Fatal(err)
			}
			var evidence conversation.RecoveryMessage
			if err := json.Unmarshal(link.Events[0].Payload, &evidence); err != nil {
				t.Fatal(err)
			}
			if link.Reference.Kind != conversation.Recovery || evidence.OriginTurn != turn.Reference.ID || evidence.Action.Outcome != wantState || evidence.Action.Reference != wantRef {
				t.Fatalf("wrong reconstruction: %+v", evidence)
			}
			if err := second.Start(context.Background()); err != nil {
				t.Fatal(err)
			}
			select {
			case next := <-resumed:
				if next.Turn.Reference.ID != queued.Reference.ID || len(next.Pending) != 0 {
					t.Fatalf("replayed spent turn or unresolved confirmed effect: %+v", next)
				}
			case <-time.After(10 * time.Second):
				t.Fatal("queued turn did not proceed after reconciliation")
			}
			if err := second.Close(); err != nil {
				t.Fatal(err)
			}
			f, err := input.Load(root, "tele", "work")
			if err != nil {
				t.Fatal(err)
			}
			wantNotes := 1
			if kind == "open_idea" || kind == "no_effect" {
				wantNotes = 0
			}
			if len(f.Notes) != wantNotes {
				t.Fatalf("effect missing/repeated: %+v", f)
			}
			if kind == "open_idea" {
				md, err := run.Load(root, "tele", "original")
				if err != nil || md.PromoteTo != "" || len(md.Documents) != 0 {
					t.Fatalf("creation implied execution: %+v %v", md, err)
				}
			}
			head := gittest.HeadSHA(t, root)
			third, err := conversation.NewCoordinator(root, conversation.CoordinatorOptions{Catalog: opts.ConversationCatalog, Worker: func(context.Context, conversation.Execution, func(string, any) error) (conversation.WorkerResult, error) {
				t.Error("unexpected execution")
				return conversation.WorkerResult{}, nil
			}})
			if err != nil {
				t.Fatal(err)
			}
			if err := third.Close(); err != nil {
				t.Fatal(err)
			}
			if gittest.HeadSHA(t, root) != head {
				t.Fatal("restart repeated recovery evidence")
			}
			if status := gittest.Output(t, root, "status", "--porcelain"); status != "" {
				t.Fatalf("dirty recovery: %s", status)
			}
		})
	}
}

func TestConversationIdeaScopeAndExactQuestionGuards(t *testing.T) {
	root := conversationContextFixture(t)
	opts := serveOptions(root, io.Discard)
	for _, scope := range []string{"plain"} {
		a := conversation.Action{Kind: "open_idea", Target: "tele/" + scope, Arguments: contextRequest(t, map[string]string{"project": "tele", "slug": scope, "body": "# Original body"})}
		origin := &actionorigin.Origin{Conversation: "conversation", Turn: "turn", Message: "message", Action: scope}
		result, err := testTool(opts.ConversationCatalog, a.Kind).Apply(context.Background(), a, origin)
		if err != nil || result.State != "created" {
			t.Fatalf("idea: %+v %v", result, err)
		}
		md, err := run.Load(root, "tele", scope)
		if err != nil || md.PromoteTo != "" || md.DesignOnly || len(md.Documents) != 0 {
			t.Fatalf("wrong scope: %+v %v", md, err)
		}
	}
	ping, err := input.Ask(root, "tele", "work", "tele/work", "Which API?", "")
	if err != nil || ping.ID != 1 {
		t.Fatalf("ping: %+v %v", ping, err)
	}
	for _, id := range []string{"", "0", "01", "2"} {
		a := conversation.Action{Kind: "answer_run", Target: "tele/work", Arguments: contextRequest(t, map[string]string{"project": "tele", "run": "work", "question_id": id, "text": "answer"})}
		result, err := testTool(opts.ConversationCatalog, a.Kind).Apply(context.Background(), a, &actionorigin.Origin{Conversation: "conversation", Turn: "turn", Message: "message", Action: "stale"})
		if err != nil || result.State != "refused" {
			t.Fatalf("stale answer %q: %+v %v", id, result, err)
		}
	}
	for _, target := range []string{"tele/..", "tele/other", "../work"} {
		a := conversation.Action{Kind: "note_run", Target: target, Arguments: contextRequest(t, map[string]string{"project": "tele", "run": "work", "text": "note"})}
		result, err := testTool(opts.ConversationCatalog, a.Kind).Apply(context.Background(), a, nil)
		if err != nil || result.State != "refused" || !strings.Contains(result.Detail, "identity") {
			t.Fatalf("wrong target: %+v %v", result, err)
		}
	}
}

func testTool(catalog conversation.Catalog, name string) conversation.Tool {
	tool, ok := catalog.Lookup(name)
	if !ok {
		panic("missing test tool " + name)
	}
	return tool
}

func openRegisteredToolTurn(t *testing.T, root, text string) (conversation.Client, string, string) {
	t.Helper()
	network := runsocktest.New()
	t.Cleanup(conversation.SetLocalTransport(network.Listen, network.Dial))
	entered := make(chan string, 1)
	c, err := conversation.NewCoordinator(root, conversation.CoordinatorOptions{
		Catalog: mustCommandCatalog(root),
		Worker: func(ctx context.Context, x conversation.Execution, emit func(string, any) error) (conversation.WorkerResult, error) {
			if err := emit(conversation.Status, conversation.TurnStatus{State: "replying"}); err != nil {
				return conversation.WorkerResult{}, err
			}
			entered <- x.Generation
			<-ctx.Done()
			return conversation.WorkerResult{}, ctx.Err()
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.Close() })
	if _, err := conversation.ListenEndpoint(c); err != nil {
		t.Fatal(err)
	}
	if err := c.Start(t.Context()); err != nil {
		t.Fatal(err)
	}
	turn, err := c.Submit("request", text)
	if err != nil {
		t.Fatal(err)
	}
	var message conversation.OperatorMessage
	if err := json.Unmarshal(turn.Events[0].Payload, &message); err != nil {
		t.Fatal(err)
	}
	select {
	case generation := <-entered:
		return conversation.Client{Root: root}, generation, message.MessageID
	case <-time.After(5 * time.Second):
		t.Fatal("conversation worker did not start")
	}
	return conversation.Client{}, "", ""
}
