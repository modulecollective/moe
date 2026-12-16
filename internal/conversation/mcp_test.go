package conversation

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/modulecollective/moe/internal/actionorigin"
	"github.com/modulecollective/moe/internal/git/gittest"
	"github.com/modulecollective/moe/internal/runsock/runsocktest"
)

func mcpFixture(t *testing.T) (*Coordinator, *Store, BridgeOptions, <-chan Execution, *int) {
	t.Helper()
	store := fixture(t)
	network := runsocktest.New()
	restore := SetLocalTransport(network.Listen, network.Dial)
	t.Cleanup(restore)
	started := make(chan Execution, 4)
	effects := 0
	catalog := Catalog{
		testStateTool(func(context.Context, json.RawMessage) (any, error) {
			return map[string]string{"status": "current canonical state"}, nil
		}),
		{
			Definition: NewToolDefinition("note_run", "Add a note.", map[string]ToolProperty{
				"run": {Type: "string"}, "text": {Type: "string"},
			}, []string{"run", "text"}, true),
			// The public run address becomes the operation's split fields.
			Target: func(raw json.RawMessage) (string, json.RawMessage, error) {
				var q struct{ Run, Text string }
				if err := json.Unmarshal(raw, &q); err != nil {
					return "", nil, err
				}
				p, r, _ := strings.Cut(q.Run, "/")
				operation, err := json.Marshal(map[string]string{"project": p, "run": r, "text": q.Text})
				return q.Run, operation, err
			},
			Apply: func(_ context.Context, a Action, o *actionorigin.Origin) (ActionResult, error) {
				turn, err := store.Read(o.Turn)
				if err != nil || turn.Events[len(turn.Events)-1].Kind != ActionIntent || o.Message != a.MessageID {
					return ActionResult{}, errors.New("effect outran its committed intent")
				}
				var intent Action
				if err := json.Unmarshal(turn.Events[len(turn.Events)-1].Payload, &intent); err != nil || string(intent.Arguments) != string(a.Arguments) || string(a.Arguments) != `{"project":"widget","run":"fix","text":"investigate the request"}` {
					return ActionResult{}, fmt.Errorf("apply and intent must carry the operation arguments: %s %s", intent.Arguments, a.Arguments)
				}
				effects++
				return ActionResult{State: "pending delivery", Reference: "widget/fix#input-1"}, nil
			},
			Recover: func(context.Context, Action, *actionorigin.Origin) (ActionResult, error) {
				return ActionResult{State: "unknown"}, nil
			},
		},
	}
	c, err := NewCoordinator(store.Root, CoordinatorOptions{
		Worker: func(ctx context.Context, x Execution, emit func(string, any) error) (WorkerResult, error) {
			if err := emit(Status, TurnStatus{State: "replying"}); err != nil {
				return WorkerResult{}, err
			}
			started <- x
			<-ctx.Done()
			return WorkerResult{}, ctx.Err()
		},
		Catalog: catalog,
	})
	if err != nil {
		t.Fatal(err)
	}
	endpoint, err := ListenEndpoint(c)
	if err != nil {
		c.Close()
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := endpoint.Close(); err != nil {
			t.Error(err)
		}
	})
	if err := c.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	if _, err := c.Submit("first-current-message", "Tell widget/fix to investigate the request."); err != nil {
		t.Fatal(err)
	}
	var x Execution
	select {
	case x = <-started:
	case <-time.After(10 * time.Second):
		t.Fatal("worker did not start")
	}
	var message OperatorMessage
	if err := json.Unmarshal(x.Turn.Events[0].Payload, &message); err != nil {
		t.Fatal(err)
	}
	return c, store, BridgeOptions{Catalog: catalog, Client: Client{Root: store.Root}, Generation: x.Generation, MessageID: message.MessageID}, started, &effects
}

func mcpRequests(t *testing.T, opts BridgeOptions, requests ...any) []map[string]any {
	t.Helper()
	var in, out bytes.Buffer
	enc := json.NewEncoder(&in)
	for _, r := range requests {
		if err := enc.Encode(r); err != nil {
			t.Fatal(err)
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := ServeMCP(ctx, &in, &out, opts); err != nil {
		t.Fatal(err)
	}
	var replies []map[string]any
	dec := json.NewDecoder(&out)
	for dec.More() {
		var reply map[string]any
		if err := dec.Decode(&reply); err != nil {
			t.Fatal(err)
		}
		replies = append(replies, reply)
	}
	return replies
}

func mcpInit() map[string]any {
	return map[string]any{"jsonrpc": "2.0", "id": 1, "method": "initialize", "params": map[string]any{"protocolVersion": "2025-11-25", "capabilities": map[string]any{}, "clientInfo": map[string]string{"name": "fixture", "version": "1"}}}
}
func mcpReady() map[string]any {
	return map[string]any{"jsonrpc": "2.0", "method": "notifications/initialized"}
}
func mcpCall(id int, name string, args any) map[string]any {
	return map[string]any{"jsonrpc": "2.0", "id": id, "method": "tools/call", "params": map[string]any{"name": name, "arguments": args}}
}

func TestMCPNamedSurfaceAndReceiptsUseCommittedIntent(t *testing.T) {
	_, _, opts, _, effects := mcpFixture(t)
	args := map[string]any{"action_id": "note-once", "message_id": opts.MessageID, "run": "widget/fix", "text": "investigate the request"}
	replies := mcpRequests(t, opts, mcpInit(), mcpReady(), map[string]any{"jsonrpc": "2.0", "id": 2, "method": "tools/list", "params": map[string]any{"_meta": map[string]any{"progressToken": 2}}}, mcpCall(3, "read_state", map[string]any{"offset": 0, "limit": 20}), mcpCall(4, "note_run", args), mcpCall(5, "note_run", args))
	if len(replies) != 5 || *effects != 1 {
		t.Fatalf("responses/effects: %d %d %+v", len(replies), *effects, replies)
	}
	tools := replies[1]["result"].(map[string]any)["tools"].([]any)
	if len(tools) != len(opts.Catalog) {
		t.Fatalf("tool count %d", len(tools))
	}
	for _, raw := range tools {
		tool := raw.(map[string]any)
		name := tool["name"].(string)
		hints := tool["annotations"].(map[string]any)
		mutates := name == "note_run"
		if hints["readOnlyHint"] != !mutates || hints["destructiveHint"] != mutates || hints["openWorldHint"] != mutates {
			t.Fatalf("dishonest annotations: %+v", tool)
		}
		if tool["inputSchema"].(map[string]any)["additionalProperties"] != false {
			t.Fatal("tool grammar is open")
		}
	}
	if !strings.Contains(fmt.Sprint(replies[2]), "current canonical state") || fmt.Sprint(replies[3]["result"]) != fmt.Sprint(replies[4]["result"]) || strings.Contains(fmt.Sprint(replies[3]), "isError:true") {
		t.Fatalf("tool results lost receipt or current state: %+v", replies)
	}
}

func TestMCPExpiredGenerationCannotBorrowLaterMessageAuthority(t *testing.T) {
	c, store, old, started, effects := mcpFixture(t)
	status := c.Status()
	if err := c.Cancel(status.TurnID); err != nil {
		t.Fatal(err)
	}
	awaitTerminal(t, c, status.TurnID, "cancelled")
	if _, err := c.Submit("second-current-message", "Read current state only."); err != nil {
		t.Fatal(err)
	}
	var current Execution
	select {
	case current = <-started:
	case <-time.After(10 * time.Second):
		t.Fatal("replacement worker did not start")
	}
	if current.Generation == old.Generation {
		t.Fatal("generation reused")
	}
	before := gittest.HeadSHA(t, store.Root)
	replies := mcpRequests(t, old, mcpInit(), mcpReady(), mcpCall(3, "read_state", map[string]any{"offset": 0, "limit": 20}), mcpCall(4, "note_run", map[string]any{"action_id": "stale-note", "message_id": old.MessageID, "run": "widget/fix", "text": "must not land"}))
	if len(replies) != 3 || *effects != 0 || gittest.HeadSHA(t, store.Root) != before {
		t.Fatalf("expired bridge changed journal: %+v effects %d", replies, *effects)
	}
	for _, reply := range replies[1:] {
		if !strings.Contains(fmt.Sprint(reply), "isError:true") || !strings.Contains(fmt.Sprint(reply), "no longer authorized") {
			t.Fatalf("scope refusal lost: %+v", reply)
		}
	}
	old.Generation = current.Generation // even stealing a live token cannot reuse the old origin
	replies = mcpRequests(t, old, mcpInit(), mcpReady(), mcpCall(3, "note_run", map[string]any{"action_id": "stale-origin", "message_id": old.MessageID, "run": "widget/fix", "text": "must not land"}))
	if *effects != 0 || !strings.Contains(fmt.Sprint(replies[1]), "isError:true") {
		t.Fatal("message authority was silently rebound")
	}
}

func TestMCPRejectsUnknownToolsGrammarAndHistoricalMessage(t *testing.T) {
	_, store, opts, _, effects := mcpFixture(t)
	before := gittest.HeadSHA(t, store.Root)
	cases := []map[string]any{
		mcpCall(3, "shell", map[string]any{"command": "touch durable-file"}),
		mcpCall(4, "note_run", map[string]any{"action_id": "wrong-origin", "message_id": "historical-message", "run": "widget/fix", "text": "must not land"}),
		mcpCall(5, "note_run", map[string]any{"action_id": "unknown-field", "message_id": opts.MessageID, "run": "widget/fix", "text": "must not land", "generation": "new-token"}),
		mcpCall(6, "read_state", map[string]any{"offset": -1, "limit": 20}),
		mcpCall(7, "read_state", map[string]any{"offset": 0, "limit": nil}),
		mcpCall(8, "read_state", map[string]any{"offset": 0, "limit": 1.5}),
	}
	requests := []any{mcpInit(), mcpReady()}
	for _, c := range cases {
		requests = append(requests, c)
	}
	replies := mcpRequests(t, opts, requests...)
	for _, reply := range replies[1:] {
		if reply["error"] == nil && !strings.Contains(fmt.Sprint(reply), "isError:true") {
			t.Fatalf("invalid call accepted: %+v", reply)
		}
	}
	if *effects != 0 || gittest.HeadSHA(t, store.Root) != before {
		t.Fatal("invalid bridge calls changed state")
	}
}

func TestMCPInitializationMalformedInputAndTransportBound(t *testing.T) {
	opts := BridgeOptions{Generation: "generation", MessageID: "message"}
	requests := []any{map[string]any{"jsonrpc": "2.0", "id": 1, "method": "tools/list"}, mcpInit(), mcpReady(), map[string]any{"jsonrpc": "2.0", "id": 3, "method": "not-a-method"}, map[string]any{"jsonrpc": "2.0", "id": map[string]string{"bad": "id"}, "method": "ping"}}
	replies := mcpRequests(t, opts, requests...)
	if len(replies) != 4 || replies[0]["error"] == nil || replies[2]["error"] == nil || replies[3]["error"] == nil {
		t.Fatalf("bad protocol accepted: %+v", replies)
	}
	var out bytes.Buffer
	if err := ServeMCP(context.Background(), strings.NewReader("not-json\n"), &out, opts); err != nil || !strings.Contains(out.String(), "-32700") {
		t.Fatalf("invalid JSON response: %s %v", out.String(), err)
	}
	out.Reset()
	if err := ServeMCP(context.Background(), strings.NewReader(strings.Repeat("x", maxLocalFrame+1)), &out, opts); err == nil {
		t.Fatal("unbounded request frame accepted")
	}
}

func testStateTool(read func(context.Context, json.RawMessage) (any, error)) Tool {
	return Tool{
		Definition: NewToolDefinition("read_state", "Read state.", map[string]ToolProperty{
			"offset": {Type: "integer"}, "limit": {Type: "integer", Minimum: 1, Maximum: 100},
		}, []string{"offset", "limit"}, false),
		Read: func(ctx context.Context, scope ReadScope, raw json.RawMessage) (any, error) {
			state, err := read(ctx, raw)
			return map[string]any{"state": state, "conversation": scope.Status()}, err
		},
	}
}

func testActionTool(name, target string, apply ActionHandler, recover ActionResolver) Tool {
	if apply == nil {
		apply = func(context.Context, Action, *actionorigin.Origin) (ActionResult, error) {
			return ActionResult{}, errors.New("test action replayed")
		}
	}
	if recover == nil {
		recover = func(context.Context, Action, *actionorigin.Origin) (ActionResult, error) {
			return ActionResult{State: "unknown"}, nil
		}
	}
	return Tool{
		Definition: NewToolDefinition(name, "Fixture action.", map[string]ToolProperty{"text": {Type: "string"}, "target": {Type: "string"}}, nil, true),
		Target: func(raw json.RawMessage) (string, json.RawMessage, error) {
			var q struct{ Target string }
			err := json.Unmarshal(raw, &q)
			if q.Target != "" {
				return q.Target, raw, err
			}
			return target, raw, err
		},
		Apply: apply, Recover: recover,
	}
}
