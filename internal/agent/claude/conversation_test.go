//go:build unix

package claude

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/modulecollective/moe/internal/agent"
)

const conversationFixture = `{"type":"system","subtype":"init","session_id":"native-session","model":"observed-model"}
{"type":"stream_event","event":{"type":"message_start","message":{"id":"native-message"}}}
{"type":"stream_event","event":{"type":"content_block_start","index":0,"content_block":{"type":"thinking","thinking":""}}}
{"type":"assistant","session_id":"native-session","message":{"id":"native-message","model":"observed-model","content":[{"type":"thinking","thinking":"native only"}]}}
{"type":"stream_event","event":{"type":"content_block_stop","index":0}}
{"type":"stream_event","event":{"type":"content_block_start","index":1,"content_block":{"type":"text","text":""}}}
{"type":"stream_event","event":{"type":"content_block_delta","index":1,"delta":{"type":"text_delta","text":"Original λ "}}}
{"type":"stream_event","event":{"type":"content_block_delta","index":1,"delta":{"type":"text_delta","text":"reply."}}}
{"type":"assistant","session_id":"native-session","message":{"id":"native-message","model":"observed-model","content":[{"type":"text","text":"Original λ reply."},{"type":"tool_use","id":"native-call","name":"mcp__moe__read_state","input":{"project":"widget","full":{"x":1}}}]}}
{"type":"user","session_id":"native-session","message":{"content":[{"type":"tool_result","tool_use_id":"native-call","content":[{"type":"text","text":"full original output λ"}],"is_error":false}]}}
{"type":"system","subtype":"compact_boundary","session_id":"native-session","compact_metadata":{"trigger":"auto"}}
{"type":"result","subtype":"success","session_id":"native-session","is_error":false,"result":"Original λ reply."}
`

func TestConversationNativeStreamRetainsOriginalsAndUsesNamedPolicy(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("MOE_CONVERSATION_TEST_DIR", dir)
	t.Setenv("ANTHROPIC_API_KEY", "must-not-reach-child")
	script := "#!/bin/sh\nset -eu\nprintf '%s\\n' \"$@\" > \"$MOE_CONVERSATION_TEST_DIR/argv\"\ncat > \"$MOE_CONVERSATION_TEST_DIR/prompt\"\n[ -z \"${ANTHROPIC_API_KEY:-}\" ]\ncat <<'EVENTS'\n" + conversationFixture + "EVENTS\n"
	fakeClaudeOnPath(t, script)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	var events []agent.ConversationEvent
	request := agent.ConversationRequest{Cwd: dir, Model: "chosen-model", Instructions: "stable instructions", Prompt: "full current original\nλ", SessionID: "native-session", MCP: agent.MCPServer{Command: "moe", Args: []string{"conversation-mcp"}, Tools: []string{"read_state", "open_idea"}}}
	result, err := (Agent{}).ExecuteConversation(ctx, request, func(e agent.ConversationEvent) error { events = append(events, e); return nil })
	if err != nil || result.SessionID != "native-session" || result.Model != "observed-model" {
		t.Fatalf("result: %+v %v", result, err)
	}
	if len(events) != 7 || events[1].Event.Text != "Original λ " || !events[1].Partial || events[2].Event.Text != "reply." || events[3].Partial || events[3].Event.Text != "Original λ reply." || events[3].StreamID != "native-message-text-1" || events[3].StreamID != events[1].StreamID {
		t.Fatalf("original/partial events: %+v", events)
	}
	var args map[string]any
	if err := json.Unmarshal(events[4].Arguments, &args); err != nil || args["full"] == nil || !strings.Contains(string(events[5].Content), "full original output λ") || events[6].Kind != "compaction" {
		t.Fatalf("tool/boundary evidence: %+v %v", events, err)
	}
	argv, _ := os.ReadFile(filepath.Join(dir, "argv"))
	prompt, _ := os.ReadFile(filepath.Join(dir, "prompt"))
	if string(prompt) != request.Prompt {
		t.Fatal("current message changed on stdin")
	}
	for _, pair := range []string{"--tools\n\n", "--permission-mode\ndontAsk\n", "--setting-sources\n\n", "--strict-mcp-config\n", "--system-prompt-snapshot\noff\n", "--resume\nnative-session\n", "--allowedTools\nmcp__moe__read_state,mcp__moe__open_idea\n"} {
		if !strings.Contains(string(argv), pair) {
			t.Fatalf("missing policy %q in %s", pair, argv)
		}
	}
	if strings.Contains(string(argv), "bypassPermissions") || strings.Contains(string(argv), "--safe-mode") {
		t.Fatal("native policy disabled named MCP or bypassed approval")
	}
	if !strings.Contains(string(argv), `"sandbox":{"enabled":true}`) {
		t.Fatal("conversation lost its private-cwd sandbox")
	}
}

func TestConversationFailureKeepsPartialAndNeverClaimsCompletion(t *testing.T) {
	cases := []struct{ name, body, exit string }{
		{"backend-error", strings.Split(conversationFixture, `{"type":"result"`)[0] + `{"type":"result","subtype":"error_during_execution","session_id":"native-session","is_error":true,"errors":["native error"]}` + "\n", "0"},
		{"exit-after-success", conversationFixture, "7"},
		{"missing-result", strings.Split(conversationFixture, `{"type":"result"`)[0], "0"},
		{"foreign-resume", strings.ReplaceAll(conversationFixture, "native-session", "other-session"), "0"},
		{"malformed", "not-json\n", "0"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fakeClaudeOnPath(t, "#!/bin/sh\ncat >/dev/null\ncat <<'EVENTS'\n"+tc.body+"EVENTS\nexit "+tc.exit+"\n")
			var events []agent.ConversationEvent
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			_, err := (Agent{}).ExecuteConversation(ctx, agent.ConversationRequest{Cwd: t.TempDir(), SessionID: "native-session", MCP: agent.MCPServer{Command: "moe", Tools: []string{"read_state"}}}, func(e agent.ConversationEvent) error { events = append(events, e); return nil })
			if err == nil {
				t.Fatal("failed native stream became successful")
			}
			if (tc.name == "backend-error" || tc.name == "exit-after-success" || tc.name == "missing-result") && len(events) < 3 {
				t.Fatalf("failure discarded partial evidence: %+v", events)
			}
		})
	}
}

func TestConversationNativeCannotOutrunRefusedIdentityCheckpoint(t *testing.T) {
	fakeClaudeOnPath(t, "#!/bin/sh\ncat >/dev/null\nprintf '%s\\n' '{\"type\":\"system\",\"subtype\":\"init\",\"session_id\":\"native-session\"}'\nread unused\n")
	refused := errors.New("checkpoint refused")
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	_, err := (Agent{}).ExecuteConversation(ctx, agent.ConversationRequest{Cwd: t.TempDir(), MCP: agent.MCPServer{Command: "moe", Tools: []string{"read_state"}}}, func(agent.ConversationEvent) error { return refused })
	if !errors.Is(err, refused) {
		t.Fatalf("checkpoint rejection lost: %v", err)
	}
}
