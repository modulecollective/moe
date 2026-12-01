package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/modulecollective/moe/internal/actionorigin"
	"github.com/modulecollective/moe/internal/conversation"
	"github.com/modulecollective/moe/internal/input"
	"github.com/modulecollective/moe/internal/project"
	"github.com/modulecollective/moe/internal/refusal"
	"github.com/modulecollective/moe/internal/run"
	"github.com/modulecollective/moe/internal/runcontrol"
	"github.com/modulecollective/moe/internal/runopen"
	"github.com/modulecollective/moe/internal/runsock/runsocktest"
)

func TestCommandCatalogClassifiesPublicLeaves(t *testing.T) {
	catalog, err := commandCatalog("")
	if err != nil {
		t.Fatal(err)
	}
	names := catalog.Names()
	if !slices.IsSorted(names) {
		t.Fatalf("unstable tool order: %v", names)
	}
	for _, name := range []string{"read_state", "read_context", "read_journal", "search_history", "read_history", "open_idea", "start_run", "note_run", "answer_run"} {
		testTool(catalog, name)
	}
	for _, name := range []string{"project_add", "project_remove", "sync", "conversation_worker", "sdlc_shell"} {
		if _, ok := catalog.Lookup(name); ok {
			t.Errorf("administrative command exposed: %s", name)
		}
	}
}

func TestCommandCatalogDrivesMCPListAndCalls(t *testing.T) {
	root := conversationContextFixture(t)
	Register(&Command{Name: "catalog-probe", Summary: "test registration", Run: func([]string, io.Writer, io.Writer) int { return 0 },
		Shared: []sharedOperation{sharedRead("", "Emit the test marker.", properties{}, nil, func(context.Context, string, struct{}) (string, error) {
			return "registration marker", nil
		})},
	})
	t.Cleanup(func() { delete(commands, "catalog-probe") })
	previous := mustCommandCatalog(root)
	oldFingerprint := conversationFingerprint(root, root, "codex", "fixture")
	network := runsocktest.New()
	t.Cleanup(conversation.SetLocalTransport(network.Listen, network.Dial))
	entered := make(chan conversation.Execution, 1)
	c, err := conversation.NewCoordinator(root, conversation.CoordinatorOptions{Catalog: previous,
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
	t.Cleanup(func() { c.Close() })
	endpoint, err := conversation.ListenEndpoint(c)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { endpoint.Close() })
	if err := c.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	turn, err := c.Submit("catalog-check", "Show the ship policy for tele and note on tele/work to keep compatibility.")
	if err != nil {
		t.Fatal(err)
	}
	var generation string
	select {
	case x := <-entered:
		generation = x.Generation
	case <-time.After(10 * time.Second):
		t.Fatal("conversation worker did not reach reply")
	}
	var user conversation.OperatorMessage
	if err := json.Unmarshal(turn.Events[0].Payload, &user); err != nil {
		t.Fatal(err)
	}
	md, err := project.Load(root, "tele")
	if err != nil {
		t.Fatal(err)
	}
	selected := project.ShipOf(md)
	probe := func(catalog conversation.Catalog) []json.RawMessage {
		t.Helper()
		in := strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-11-25","capabilities":{},"clientInfo":{"name":"test","version":"1"}}}
{"jsonrpc":"2.0","method":"notifications/initialized"}
{"jsonrpc":"2.0","id":2,"method":"tools/list"}
{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"catalog_probe","arguments":{}}}
{"jsonrpc":"2.0","id":4,"method":"tools/call","params":{"name":"project_ship","arguments":{"project":"tele"}}}
{"jsonrpc":"2.0","id":5,"method":"tools/call","params":{"name":"project_ship","arguments":{"project":"tele","ship":"merge"}}}
{"jsonrpc":"2.0","id":6,"method":"tools/call","params":{"name":"project_remove","arguments":{"project":"tele"}}}
` + fmt.Sprintf(`{"jsonrpc":"2.0","id":7,"method":"tools/call","params":{"name":"note_run","arguments":{"project":"tele","run":"work","text":"Keep compatibility.","action_id":"note-once","message_id":%q}}}
{"jsonrpc":"2.0","id":8,"method":"tools/call","params":{"name":"note_run","arguments":{"project":"tele","run":"work","text":"Keep compatibility.","action_id":"note-once","message_id":%q}}}
`, user.MessageID, user.MessageID))
		var out bytes.Buffer
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if err := conversation.ServeMCP(ctx, in, &out, conversation.BridgeOptions{Catalog: catalog, Client: conversation.Client{Root: root}, MessageID: user.MessageID, Generation: generation}); err != nil {
			t.Fatal(err)
		}
		var replies []json.RawMessage
		d := json.NewDecoder(&out)
		for d.More() {
			var one json.RawMessage
			if err := d.Decode(&one); err != nil {
				t.Fatal(err)
			}
			replies = append(replies, one)
		}
		if len(replies) != 8 {
			t.Fatalf("wrong reply count: %s", replies)
		}
		return replies
	}
	replies := probe(previous)
	const resumeInstruction = "Releasing a run hold requires its own explicit resume request."
	var initialized struct {
		Result struct {
			Instructions string `json:"instructions"`
		} `json:"result"`
	}
	if err := json.Unmarshal(replies[0], &initialized); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(initialized.Result.Instructions, resumeInstruction) || !strings.Contains(conversationRole, resumeInstruction) {
		t.Fatalf("initialize and worker must give the same hold-release rule: %q", initialized.Result.Instructions)
	}
	if !bytes.Contains(replies[1], []byte(`"name":"control_resume"`)) {
		t.Fatalf("initialize permits a resume that was not listed: %s", replies[1])
	}
	if !bytes.Contains(replies[1], []byte(`"name":"catalog_probe"`)) || !bytes.Contains(replies[2], []byte("registration marker")) {
		t.Fatalf("registered marker missing: %s", replies[1:3])
	}
	if !bytes.Contains(replies[3], []byte(selected)) || !bytes.Contains(replies[3], []byte(`"isError":false`)) {
		t.Fatalf("ship read did not report %s: %s", selected, replies[3])
	}
	for _, index := range []int{4, 5} {
		if !bytes.Contains(replies[index], []byte(`"code":-32602`)) {
			t.Fatalf("unshared write admitted: %s", replies[index])
		}
	}
	one := bytes.Replace(replies[6], []byte(`"id":7`), []byte(`"id":8`), 1)
	if !bytes.Contains(replies[6], []byte("pending delivery")) || !bytes.Equal(one, replies[7]) {
		t.Fatalf("registered note did not return the same outcome: %s", replies[6:])
	}
	inputs, err := input.Load(root, "tele", "work")
	if err != nil || len(inputs.Notes) != 1 || inputs.Notes[0].Text != "Keep compatibility." {
		t.Fatalf("registered note effect: %+v %v", inputs, err)
	}
	md, err = project.Load(root, "tele")
	if err != nil || project.ShipOf(md) != selected {
		t.Fatalf("ship policy changed: %+v %v", md, err)
	}

	delete(commands, "catalog-probe")
	current := mustCommandCatalog(root)
	if oldFingerprint == conversationFingerprint(root, root, "codex", "fixture") {
		t.Fatal("removing a native grant did not invalidate the resume fingerprint")
	}
	replies = probe(current)
	if slices.Contains(current.Names(), "catalog_probe") || bytes.Contains(replies[1], []byte("catalog_probe")) || !bytes.Contains(replies[2], []byte(`"code":-32602`)) {
		t.Fatalf("removed command still discoverable or callable: %s", replies[1:3])
	}
}

func TestSharedMutationRefusalClassification(t *testing.T) {
	cause := errors.New("test guard declined")
	typed := &json.SyntaxError{Offset: 123}
	marked := refusal.Mark(cause)
	if !errors.Is(marked, cause) || marked.Error() != cause.Error() {
		t.Fatalf("marked cause: %v", marked)
	}
	if got, ok := errors.AsType[*json.SyntaxError](refusal.Mark(typed)); !ok || got != typed {
		t.Fatalf("marked typed cause: %+v %t", got, ok)
	}
	for _, tc := range []struct {
		name   string
		err    error
		refuse bool
	}{
		{"unknown guard", marked, true},
		{"context", fmt.Errorf("during preflight: %w", marked), true},
		{"one cause after release", errors.Join(marked, nil), true},
		{"all marked", errors.Join(marked, refusal.Mark(typed)), true},
		{"identical wording", errors.New(cause.Error()), false},
		{"mixed with I/O failure", fmt.Errorf("releasing the owner: %w", errors.Join(marked, io.ErrUnexpectedEOF)), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tool := sharedMutation("probe", "probe", properties{}, nil, func(struct{}) (string, error) { return "target", nil },
				func(context.Context, string, struct{}, conversation.Action, *actionorigin.Origin, bool) (conversation.ActionResult, error) {
					return conversation.ActionResult{}, tc.err
				})("")
			a := conversation.Action{Target: "target", Arguments: json.RawMessage(`{}`)}
			for _, handle := range []conversation.ActionHandler{tool.Apply, conversation.ActionHandler(tool.Recover)} {
				got, err := handle(t.Context(), a, nil)
				if tc.refuse {
					if err != nil || got.State != "refused" || got.Detail != tc.err.Error() {
						t.Fatalf("marked error: %+v %v", got, err)
					}
				} else if err != tc.err || got.State != "" {
					t.Fatalf("ordinary error was translated: %+v %v", got, err)
				}
			}
		})
	}
}

func TestRegisteredDomainGuardsUseSharedRefusal(t *testing.T) {
	root := conversationContextFixture(t)
	for _, workflow := range []string{"idea", "intent"} {
		if _, err := runopen.Open(root, "tele", run.Options{ID: workflow, Workflow: workflow}); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := runcontrol.Submit(root, "tele", "work", runcontrol.Request{Kind: runcontrol.KindPause}); err != nil {
		t.Fatal(err)
	}
	catalog := mustCommandCatalog(root)
	for _, tc := range []struct {
		kind, target, reason string
		request              any
	}{
		{"run_advance", "tele/missing", run.ErrRunNotFound.Error(), canvasReadRequest{"tele", "missing", "design"}},
		{"answer_run", "tele/work", input.ErrNoOpenPing.Error(), runInputRequest{Project: "tele", Run: "work", QuestionID: "1", Text: "answer"}},
		{"chore_skip", "tele/missing", "tele/missing not found", choreTargetRequest{"tele", "missing"}},
		{"control_finish", "tele/work", runcontrol.ErrHeld.Error(), controlRequest{Project: "tele", Run: "work"}},
		{"idea_reopen", "tele/idea", runopen.ErrNotReopenableIdea.Error(), runTargetRequest{"tele", "idea"}},
		{"intent_reopen", "tele/intent", runopen.ErrNotReopenableIntent.Error(), runTargetRequest{"tele", "intent"}},
	} {
		t.Run(tc.kind, func(t *testing.T) {
			a := conversation.Action{Kind: tc.kind, Target: tc.target, Arguments: contextRequest(t, tc.request)}
			origin := &actionorigin.Origin{Conversation: "conv", Turn: "turn", Message: "msg", Action: tc.kind}
			tool := testTool(catalog, a.Kind)
			got, err := tool.Apply(t.Context(), a, origin)
			if err != nil || got.State != "refused" || !strings.Contains(got.Detail, tc.reason) {
				t.Fatalf("definite domain refusal: %+v %v", got, err)
			}
			got, err = tool.Recover(t.Context(), a, origin)
			if err != nil || got.State != "interrupted before effect" {
				t.Fatalf("missing recovery receipt: %+v %v", got, err)
			}
		})
	}
}

func TestCloseCleanupRefusalReportsTheTerminalEffect(t *testing.T) {
	root := conversationContextFixture(t)
	if _, err := runopen.Open(root, "tele", run.Options{ID: "idea", Workflow: "idea"}); err != nil {
		t.Fatal(err)
	}
	failure := refusal.Mark(errors.New("resources are still claimed"))
	tool := closeRunOperation("idea", "Close idea %s/%s", func(string, *run.Metadata) error { return failure })(root)
	a := conversation.Action{Target: "tele/idea", Arguments: contextRequest(t, runTargetRequest{"tele", "idea"})}
	origin := &actionorigin.Origin{Conversation: "conv", Turn: "turn", Message: "msg", Action: "close"}
	got, err := tool.Apply(t.Context(), a, origin)
	if err != nil || got.State != "closed" || got.Reference != a.Target || !strings.Contains(got.Detail, failure.Error()) {
		t.Fatalf("close with cleanup trouble: %+v %v", got, err)
	}
	if md := mustLoad(t, root, "tele", "idea"); md.Status != run.StatusClosed {
		t.Fatalf("close did not persist terminal state: %+v", md)
	}
	got, err = tool.Recover(t.Context(), a, origin)
	if err != nil || got.State != "closed" || got.Reference != a.Target {
		t.Fatalf("close receipt: %+v %v", got, err)
	}
}
