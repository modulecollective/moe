//go:build unix

package codex

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/modulecollective/moe/internal/agent"
)

const conversationSession = "019e28c3-feb5-7291-aafb-12a7071a8fdb"
const conversationFixture = `{"type":"thread.started","thread_id":"019e28c3-feb5-7291-aafb-12a7071a8fdb"}
{"type":"turn.started"}
{"type":"item.started","item":{"id":"item_1","type":"agent_message","text":""}}
{"type":"item.updated","item":{"id":"item_1","type":"agent_message","text":"Original λ "}}
{"type":"item.updated","item":{"id":"item_1","type":"agent_message","text":"Original λ reply."}}
{"type":"item.completed","item":{"id":"item_1","type":"agent_message","text":"Original λ reply."}}
{"type":"item.started","item":{"id":"item_2","type":"mcp_tool_call","server":"moe","tool":"read_state","arguments":{"project":"widget","full":{"x":1}},"result":null,"error":null,"status":"in_progress"}}
{"type":"item.completed","item":{"id":"item_2","type":"mcp_tool_call","server":"moe","tool":"read_state","arguments":{"project":"widget","full":{"x":1}},"result":{"content":[{"type":"text","text":"full original output λ"}],"structured_content":null},"error":null,"status":"completed"}}
{"type":"item.completed","item":{"id":"item_3","type":"agent_message","text":"Original answer after the tool."}}
{"type":"turn.completed","usage":{"input_tokens":10,"output_tokens":10}}
`

func TestConversationNativeStreamAndAppendedCompactionKeepOriginalEvidence(t *testing.T) {
	dir := t.TempDir()
	nativeHome := t.TempDir()
	t.Setenv("CODEX_HOME", nativeHome)
	path := filepath.Join(nativeHome, "sessions", "2026", "11", "29", "rollout-fixture-"+conversationSession+".jsonl")
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	old := `{"type":"session_meta","payload":{"id":"` + conversationSession + `"}}` + "\n" + `{"type":"compacted","payload":{"message":"old native summary is not chat history"}}` + "\n"
	if err := os.WriteFile(path, []byte(old), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("MOE_CONVERSATION_TEST_DIR", dir)
	t.Setenv("MOE_CONVERSATION_TEST_ROLLOUT", path)
	t.Setenv("OPENAI_API_KEY", "must-not-reach-child")
	fakeCodexOnPath(t, "#!/bin/sh\nset -eu\nprintf '%s\\n' \"$@\" > \"$MOE_CONVERSATION_TEST_DIR/argv\"\ncat > \"$MOE_CONVERSATION_TEST_DIR/prompt\"\n[ -z \"${OPENAI_API_KEY:-}\" ]\n[ \"$MOE_CONVERSATION_GENERATION\" = current-generation ]\ncat <<'EVENTS'\n"+conversationFixture+"EVENTS\ncat >>\"$MOE_CONVERSATION_TEST_ROLLOUT\" <<'NATIVE'\n"+`{"type":"turn_context","payload":{"model":"observed-model"}}
{"type":"compacted","payload":{"message":"new native summary must not replace originals"}}
`+"NATIVE\n")
	req := agent.ConversationRequest{Cwd: dir, Model: "chosen-model", Instructions: "stable instructions", Prompt: "full current original\nλ", SessionID: conversationSession, MCP: agent.MCPServer{Command: "moe", Args: []string{"conversation-mcp"}, Env: map[string]string{"MOE_CONVERSATION_GENERATION": "current-generation"}, Tools: []string{"read_state", "open_idea"}}}
	var events []agent.ConversationEvent
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	result, err := (Agent{}).ExecuteConversation(ctx, req, func(e agent.ConversationEvent) error { events = append(events, e); return nil })
	if err != nil || result.SessionID != conversationSession || result.Model != "observed-model" {
		t.Fatalf("result: %+v %v", result, err)
	}
	if len(events) != 9 || events[1].Event.Text != "Original λ " || !events[1].Partial || events[2].Event.Text != "reply." || events[3].Partial || events[3].Event.Text != "Original λ reply." || events[3].StreamID != events[1].StreamID {
		t.Fatalf("original partials/final: %+v", events)
	}
	if events[4].Kind != "call" || !strings.Contains(string(events[4].Arguments), `"full":{"x":1}`) || events[5].Kind != "result" || !strings.Contains(string(events[5].Content), "full original output λ") || events[6].Event.Text != "Original answer after the tool." || events[8].Kind != "compaction" {
		t.Fatalf("original tools/compaction: %+v", events)
	}
	for _, e := range events {
		if strings.Contains(e.Event.Text, "summary") || strings.Contains(string(e.Content), "summary") {
			t.Fatal("native summary replaced originals")
		}
	}
	argv, _ := os.ReadFile(filepath.Join(dir, "argv"))
	prompt, _ := os.ReadFile(filepath.Join(dir, "prompt"))
	if string(prompt) != req.Prompt {
		t.Fatal("current message changed on stdin")
	}
	for _, part := range []string{
		"--ignore-user-config\n", "--ignore-rules\n", "features.shell_tool=false\n",
		"features.apps=false\n", "features.plugins=false\n", "features.hooks=false\n",
		"features.multi_agent_v2=false\n", "features.code_mode_host=false\n",
		`mcp_servers.moe.omit_tools_from=["code_mode","deferred"]` + "\n",
		`mcp_servers.moe.enabled_tools=["read_state","open_idea"]` + "\n",
		`mcp_servers.moe.tools={"read_state"={approval_mode="approve"},"open_idea"={approval_mode="approve"}}`,
		`mcp_servers.moe.env_vars=["MOE_CONVERSATION_GENERATION"]`,
		"stable instructions\nCall the named tools in the mcp__moe namespace directly.",
		`mcp__moe.read_state({"offset":0,"limit":10})`,
		"resume\n" + conversationSession + "\n-\n", `":root"="read"`,
	} {
		if !strings.Contains(string(argv), part) {
			t.Fatalf("missing policy %q in %s", part, argv)
		}
	}
	if strings.Contains(string(argv), "dangerously-bypass") || strings.Contains(string(argv), "moe-workspace-git") || strings.Contains(string(argv), "current-generation") {
		t.Fatal("stage permissions or frozen generation leaked into resume config")
	}
}

func TestConversationNativeRejectsErrorsUnexpectedToolsAndChangedResume(t *testing.T) {
	cases := []struct{ name, body, exit string }{
		{"exit-after-success", conversationFixture, "7"},
		{"native-error", strings.Split(conversationFixture, `{"type":"turn.completed"`)[0] + `{"type":"turn.failed","error":{"message":"native failure"}}` + "\n", "0"},
		{"missing-result", strings.Split(conversationFixture, `{"type":"turn.completed"`)[0], "0"},
		{"foreign-resume", strings.ReplaceAll(conversationFixture, conversationSession, "119e28c3-feb5-7291-aafb-12a7071a8fdb"), "0"},
		{"malformed", "not-json\n", "0"},
		{"unexpected-shell", strings.ReplaceAll(conversationFixture, `"type":"mcp_tool_call"`, `"type":"command_execution"`), "0"},
		{"partial-mismatch", strings.Replace(conversationFixture, `"text":"Original λ reply."`, `"text":"rewritten partial"`, 1), "0"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("CODEX_HOME", t.TempDir())
			fakeCodexOnPath(t, "#!/bin/sh\ncat >/dev/null\ncat <<'EVENTS'\n"+tc.body+"EVENTS\nexit "+tc.exit+"\n")
			var events []agent.ConversationEvent
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			_, err := (Agent{}).ExecuteConversation(ctx, agent.ConversationRequest{Cwd: t.TempDir(), SessionID: conversationSession, MCP: agent.MCPServer{Command: "moe", Args: []string{}, Tools: []string{"read_state"}}}, func(e agent.ConversationEvent) error { events = append(events, e); return nil })
			if err == nil {
				t.Fatal("failed native execution became successful")
			}
			if (tc.name == "exit-after-success" || tc.name == "native-error" || tc.name == "missing-result") && len(events) < 3 {
				t.Fatalf("failed native execution lost partial text: %+v", events)
			}
		})
	}
}

func TestConversationCodexEmptyReplyKeepsProgressAndToolExchange(t *testing.T) {
	for _, withProgress := range []bool{false, true} {
		t.Run(fmt.Sprintf("progress=%t", withProgress), func(t *testing.T) {
			t.Setenv("CODEX_HOME", t.TempDir())
			lines := strings.Split(conversationFixture, "\n")
			start := lines[0] + "\n"
			if withProgress {
				start = strings.Split(conversationFixture, `{"type":"item.completed","item":{"id":"item_3"`)[0]
			}
			body := start + `{"type":"item.completed","item":{"id":"empty","type":"agent_message","text":""}}` + "\n" + `{"type":"turn.completed"}` + "\n"
			fakeCodexOnPath(t, "#!/bin/sh\ncat >/dev/null\ncat <<'EVENTS'\n"+body+"EVENTS\n")
			var events []agent.ConversationEvent
			result, err := (Agent{}).ExecuteConversation(t.Context(), agent.ConversationRequest{
				Cwd: t.TempDir(), MCP: agent.MCPServer{Command: "moe", Tools: []string{"read_state"}},
			}, func(e agent.ConversationEvent) error { events = append(events, e); return nil })
			if err == nil || !strings.Contains(err.Error(), "without an answer") || result.SessionID != conversationSession {
				t.Fatalf("empty turn result: %+v %v", result, err)
			}
			if withProgress && (len(events) != 6 || events[3].Event.Text != "Original λ reply." || events[4].Kind != "call" || events[5].Kind != "result") {
				t.Fatalf("earlier evidence lost: %+v", events)
			}
			if !withProgress && len(events) != 1 {
				t.Fatalf("empty message became visible: %+v", events)
			}
		})
	}
}
