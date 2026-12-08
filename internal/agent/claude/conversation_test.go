//go:build unix

package claude

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/modulecollective/moe/internal/agent"
	"github.com/modulecollective/moe/internal/agent/agenttest"
)

const conversationFixture = `{"type":"system","subtype":"init","session_id":"native-session","model":"observed-model"}
{"type":"stream_event","event":{"type":"message_start","message":{"id":"native-message"}}}
{"type":"stream_event","event":{"type":"content_block_start","index":0,"content_block":{"type":"thinking","thinking":""}}}
{"type":"assistant","session_id":"native-session","message":{"id":"native-message","model":"observed-model","content":[{"type":"thinking","thinking":"native only"}]}}
{"type":"stream_event","event":{"type":"content_block_stop","index":0}}
{"type":"stream_event","event":{"type":"content_block_start","index":1,"content_block":{"type":"text","text":""}}}
{"type":"stream_event","event":{"type":"content_block_delta","index":1,"delta":{"type":"text_delta","text":"Original λ "}}}
{"type":"stream_event","event":{"type":"content_block_delta","index":1,"delta":{"type":"text_delta","text":""}}}
{"type":"stream_event","event":{"type":"content_block_delta","index":1,"delta":{"type":"text_delta","text":"reply."}}}
{"type":"stream_event","event":{"type":"content_block_delta","index":2,"delta":{"type":"text_delta","text":"第二"}}}
{"type":"assistant","session_id":"native-session","message":{"id":"native-message","model":"observed-model","content":[{"type":"text","text":"Original λ reply. ✓"}]}}
{"type":"assistant","session_id":"native-session","message":{"id":"native-message","model":"observed-model","content":[{"type":"text","text":"第二"},{"type":"tool_use","id":"native-call","name":"mcp__moe__read_state","input":{"project":"widget","full":{"x":1}}}]}}
{"type":"user","session_id":"native-session","message":{"content":[{"type":"tool_result","tool_use_id":"native-call","content":[{"type":"text","text":"full original output λ"}],"is_error":false}]}}
{"type":"system","subtype":"compact_boundary","session_id":"native-session","compact_metadata":{"trigger":"auto"}}
{"type":"assistant","session_id":"native-session","message":{"id":"final-only","model":"observed-model","content":[{"type":"thinking","thinking":"native only"},{"type":"text","text":"Final-only 😃"}]}}
{"type":"result","subtype":"success","session_id":"native-session","is_error":false,"result":"Final-only 😃"}
`

func TestConversationNativeStreamRetainsOriginalsAndUsesNamedPolicy(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("MOE_CONVERSATION_TEST_DIR", dir)
	t.Setenv("ANTHROPIC_API_KEY", "must-not-reach-child")
	script := "#!/bin/sh\nset -eu\nprintf '%s\\n' \"$@\" > \"$MOE_CONVERSATION_TEST_DIR/argv\"\ncat > \"$MOE_CONVERSATION_TEST_DIR/prompt\"\n[ -z \"${ANTHROPIC_API_KEY:-}\" ]\ncat <<'EVENTS'\n" + conversationFixture + "EVENTS\n"
	agenttest.FakeOnPath(t, "claude", script)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	var events []agent.ConversationEvent
	request := agent.ConversationRequest{Cwd: dir, Model: "chosen-model", Instructions: "stable instructions", Prompt: "full current original\nλ", SessionID: "native-session", MCP: agent.MCPServer{Command: "moe", Args: []string{"conversation-mcp"}, Tools: []string{"read_state", "open_idea"}}}
	result, err := (Agent{}).ExecuteConversation(ctx, request, func(e agent.ConversationEvent) error { events = append(events, e); return nil })
	if err != nil || result.SessionID != "native-session" || result.Model != "observed-model" {
		t.Fatalf("result: %+v %v", result, err)
	}
	wantKinds := []string{"session", "message", "message", "message", "message", "message", "call", "result", "compaction", "message"}
	if len(events) != len(wantKinds) {
		t.Fatalf("got %d events, want %d: %+v", len(events), len(wantKinds), events)
	}
	for i, want := range wantKinds {
		if events[i].Kind != want {
			t.Fatalf("event %d kind = %q, want %q", i, events[i].Kind, want)
		}
	}
	for _, want := range []struct {
		index              int
		id, streamID, text string
		partial            bool
	}{
		{1, "native-message-part-1", "native-message-text-1", "Original λ ", true},
		{2, "native-message-part-2", "native-message-text-1", "reply.", true},
		{3, "native-message-part-3", "native-message-text-2", "第二", true},
		{4, "native-message-text-1", "native-message-text-1", "Original λ reply. ✓", false},
		{5, "native-message-text-2", "native-message-text-2", "第二", false},
		{9, "final-only-text-1", "final-only-text-1", "Final-only 😃", false},
	} {
		got := events[want.index]
		if got.ID != want.id || got.StreamID != want.streamID || got.Event.Text != want.text || got.Partial != want.partial {
			t.Fatalf("message %d = %+v, want %+v", want.index, got, want)
		}
	}
	var args map[string]any
	if err := json.Unmarshal(events[6].Arguments, &args); err != nil || args["full"] == nil || !strings.Contains(string(events[7].Content), "full original output λ") {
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
			agenttest.FakeOnPath(t, "claude", "#!/bin/sh\ncat >/dev/null\ncat <<'EVENTS'\n"+tc.body+"EVENTS\nexit "+tc.exit+"\n")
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

func TestConversationNativeTextCompletion(t *testing.T) {
	const messageStart = `{"type":"stream_event","event":{"type":"message_start","message":{"id":"native-message"}}}
`
	const partial = `{"type":"stream_event","event":{"type":"content_block_start","index":1,"content_block":{"type":"text","text":"λ text"}}}
`
	const empty = `{"type":"stream_event","event":{"type":"content_block_start","index":1,"content_block":{"type":"text","text":""}}}
`
	const delta = `{"type":"stream_event","event":{"type":"content_block_delta","index":1,"delta":{"type":"text_delta","text":"later"}}}
`
	const final = `{"type":"assistant","message":{"id":"native-message","content":[{"type":"text","text":"λ text"}]}}
`
	const success = `{"type":"result","subtype":"success","session_id":"native-session","is_error":false}
`
	cases := []struct {
		name, body, wantError string
		wantText              []string
	}{
		{"changed-final", partial + strings.Replace(final, "λ text", "λ next", 1), "inconsistent completed text", []string{"λ text"}},
		{"shorter-final", partial + strings.Replace(final, "λ text", "λ", 1), "inconsistent completed text", []string{"λ text"}},
		{"duplicate-final", partial + final + final, "completed text lacks a matching native block", []string{"λ text", "λ text"}},
		{"late-delta", partial + final + delta, "partial text after completed message", []string{"λ text", "λ text"}},
		{"late-delta-after-empty-final", empty + strings.Replace(final, "λ text", "", 1) + delta, "partial text after completed message", nil},
		{"unfinished-text", partial + success, "terminal result left partial text incomplete", []string{"λ text"}},
		{"unfinished-empty", empty + success, "", nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			agenttest.FakeOnPath(t, "claude", "#!/bin/sh\ncat >/dev/null\ncat <<'EVENTS'\n"+messageStart+tc.body+"EVENTS\n")
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			var gotText []string
			result, err := (Agent{}).ExecuteConversation(ctx, agent.ConversationRequest{Cwd: t.TempDir(), MCP: agent.MCPServer{Command: "moe", Tools: []string{"read_state"}}}, func(e agent.ConversationEvent) error {
				if e.Kind == "message" {
					gotText = append(gotText, e.Event.Text)
				}
				return nil
			})
			if tc.wantError == "" {
				if err != nil || result.SessionID != "native-session" {
					t.Fatalf("result: %+v %v", result, err)
				}
			} else if err == nil || !strings.Contains(err.Error(), tc.wantError) {
				t.Fatalf("error = %v, want %q", err, tc.wantError)
			}
			if !slices.Equal(gotText, tc.wantText) {
				t.Fatalf("emitted text = %q, want %q", gotText, tc.wantText)
			}
		})
	}
}

func BenchmarkClaudeConversationStreamConsume(b *testing.B) {
	const bytesPerDelta = 64
	fragment := strings.Repeat("x", bytesPerDelta)
	for _, count := range []int{500, 1000} {
		b.Run(fmt.Sprintf("deltas=%d", count), func(b *testing.B) {
			lines := make([][]byte, 0, count+3)
			lines = append(lines,
				[]byte(`{"type":"stream_event","event":{"type":"message_start","message":{"id":"native-message"}}}`),
				[]byte(`{"type":"stream_event","event":{"type":"content_block_start","index":1,"content_block":{"type":"text","text":""}}}`),
			)
			delta := fmt.Appendf(nil, `{"type":"stream_event","event":{"type":"content_block_delta","index":1,"delta":{"type":"text_delta","text":%q}}}`, fragment)
			for range count {
				lines = append(lines, delta)
			}
			lines = append(lines, fmt.Appendf(nil, `{"type":"assistant","message":{"id":"native-message","content":[{"type":"text","text":%q}]}}`, strings.Repeat(fragment, count)))
			b.ReportAllocs()
			for b.Loop() {
				emitted := 0
				s := claudeConversationStream{
					emit: func(agent.ConversationEvent) error {
						emitted++
						return nil
					},
					pendingText: map[string][]int{},
					partial:     map[string]*strings.Builder{},
					final:       map[string]bool{},
				}
				for _, line := range lines {
					if err := s.consume(line); err != nil {
						b.Fatal(err)
					}
				}
				if emitted != count+1 {
					b.Fatalf("emitted %d events, want %d", emitted, count+1)
				}
			}
		})
	}
}

func TestConversationNativeCannotOutrunRefusedIdentityCheckpoint(t *testing.T) {
	agenttest.FakeOnPath(t, "claude", "#!/bin/sh\ncat >/dev/null\nprintf '%s\\n' '{\"type\":\"system\",\"subtype\":\"init\",\"session_id\":\"native-session\"}'\nread unused\n")
	refused := errors.New("checkpoint refused")
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	_, err := (Agent{}).ExecuteConversation(ctx, agent.ConversationRequest{Cwd: t.TempDir(), MCP: agent.MCPServer{Command: "moe", Tools: []string{"read_state"}}}, func(agent.ConversationEvent) error { return refused })
	if !errors.Is(err, refused) {
		t.Fatalf("checkpoint rejection lost: %v", err)
	}
}
