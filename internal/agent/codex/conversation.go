package codex

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"

	"github.com/modulecollective/moe/internal/agent"
	"github.com/modulecollective/moe/internal/transcript"
)

const conversationToolInstructions = `Call the named tools in the mcp__moe namespace directly.
For the first page of the whole board, call mcp__moe.read_state({"offset":0,"limit":10}). Omit project to read across projects.`

func conversationArgs(r agent.ConversationRequest) ([]string, []string, error) {
	if len(r.MCP.Tools) == 0 {
		return nil, nil, errors.New("codex conversation: named MCP tools required")
	}
	quote := func(v any) string { b, _ := json.Marshal(v); return string(b) }
	args := []string{"exec", "--json", "--skip-git-repo-check", "--ignore-user-config", "--ignore-rules",
		"-c", "approval_policy=\"never\"",
		"-c", "developer_instructions=" + tomlMultilineBasic(r.Instructions+"\n"+conversationToolInstructions),
		"-c", `permissions.moe-conversation.filesystem={ ":root"="read", ` + quote(r.Cwd) + `="write" }`,
		"-c", "permissions.moe-conversation.network.enabled=false",
		"-c", "default_permissions=\"moe-conversation\"",
		"-c", "features.shell_tool=false", "-c", "features.apps=false",
		"-c", "features.plugins=false", "-c", "features.hooks=false",
		"-c", "features.multi_agent=false", "-c", "features.multi_agent_v2=false",
		"-c", "features.goals=false", "-c", "features.code_mode_host=false",
		"-c", "web_search=\"disabled\"",
		"-c", "mcp_servers.moe.command=" + quote(r.MCP.Command),
		"-c", "mcp_servers.moe.args=" + quote(r.MCP.Args),
		// Expose named tools directly even when the model defaults to code mode.
		"-c", `mcp_servers.moe.omit_tools_from=["code_mode","deferred"]`,
		"-c", "mcp_servers.moe.enabled_tools=" + quote(r.MCP.Tools)}
	var env []string
	var envNames []string
	for name, value := range r.MCP.Env {
		env = append(env, name+"="+value)
		envNames = append(envNames, name)
	}
	slices.Sort(envNames)
	// Pass current worker values, rather than freezing a generation's secrets in
	// a resumable native server config. The bridge captures them once at startup.
	if len(envNames) > 0 {
		args = append(args, "-c", "mcp_servers.moe.env_vars="+quote(envNames))
	}
	var approvals []string
	for _, name := range r.MCP.Tools {
		approvals = append(approvals, quote(name)+`={approval_mode="approve"}`)
	}
	// Codex splits -c key paths on dots and retains quotes in path segments.
	// Put the named keys in the TOML value, where they are decoded as keys.
	args = append(args, "-c", "mcp_servers.moe.tools={"+strings.Join(approvals, ",")+"}")
	if r.Model != "" {
		args = append(args, "--model", r.Model)
	}
	if r.SessionID != "" {
		args = append(args, "resume", r.SessionID)
	}
	return append(args, "-"), append(r.ExtraEnv, env...), nil
}

func (Agent) ExecuteConversation(ctx context.Context, r agent.ConversationRequest, emit func(agent.ConversationEvent) error) (agent.ConversationResult, error) {
	bin, err := exec.LookPath("codex")
	if err != nil {
		return agent.ConversationResult{}, err
	}
	args, env, err := conversationArgs(r)
	if err != nil {
		return agent.ConversationResult{}, err
	}
	var offset int64
	if r.SessionID != "" {
		path, err := conversationRolloutPath(r.SessionID)
		if err != nil {
			return agent.ConversationResult{}, err
		}
		if path != "" {
			info, err := os.Stat(path)
			if err != nil {
				return agent.ConversationResult{}, err
			}
			offset = info.Size()
		}
	}
	s := codexConversationStream{emit: emit, resume: r.SessionID, partial: map[string]string{}, final: map[string]bool{}, calls: map[string]bool{}, result: agent.ConversationResult{Model: r.Model}}
	err = agent.RunConversationCommand(ctx, bin, args, filteredEnv(env), r.Cwd, r.Prompt, s.consume)
	if err == nil && (!s.completed || s.result.SessionID == "") {
		err = errors.New("codex conversation: missing successful terminal/session evidence")
	}
	if err == nil {
		for id := range s.partial {
			if !s.final[id] {
				err = errors.New("codex conversation: terminal result left partial text incomplete")
				break
			}
		}
	}
	// Native compaction is not reliably part of exec's stdout vocabulary. Read
	// only this invocation's appended native boundaries; never import its summary.
	if err == nil {
		err = s.nativeBoundaries(offset)
	}
	if err == nil && !s.hasAnswer {
		err = errors.New("codex conversation: turn ended without an answer")
	}
	return s.result, err
}

type codexConversationStream struct {
	emit      func(agent.ConversationEvent) error
	resume    string
	result    agent.ConversationResult
	completed bool
	hasAnswer bool
	partial   map[string]string
	final     map[string]bool
	calls     map[string]bool
	part      uint64
}

func (s *codexConversationStream) consume(line []byte) error {
	var e struct {
		Type     string          `json:"type"`
		ThreadID string          `json:"thread_id"`
		Item     json.RawMessage `json:"item"`
		Error    json.RawMessage `json:"error"`
		Message  string          `json:"message"`
	}
	if err := json.Unmarshal(line, &e); err != nil {
		return err
	}
	if s.completed {
		return errors.New("codex conversation: content after terminal result")
	}
	switch e.Type {
	case "thread.started":
		if !validSessionID(e.ThreadID) || (s.resume != "" && s.resume != e.ThreadID) || s.result.SessionID != "" {
			return errors.New("codex conversation: conflicting or missing session identity")
		}
		s.result.SessionID = e.ThreadID
		return s.emit(agent.ConversationEvent{Kind: "session", SessionID: e.ThreadID, Model: s.result.Model})
	case "item.started", "item.updated", "item.completed":
		if s.result.SessionID == "" {
			return errors.New("codex conversation: item before session identity")
		}
		var item struct {
			ID        string          `json:"id"`
			Type      string          `json:"type"`
			Status    string          `json:"status"`
			Text      string          `json:"text"`
			Server    string          `json:"server"`
			Tool      string          `json:"tool"`
			Arguments json.RawMessage `json:"arguments"`
			Result    json.RawMessage `json:"result"`
			Error     json.RawMessage `json:"error"`
		}
		if err := json.Unmarshal(e.Item, &item); err != nil {
			return err
		}
		switch item.Type {
		case "agent_message":
			if item.ID == "" || s.final[item.ID] || !strings.HasPrefix(item.Text, s.partial[item.ID]) {
				return errors.New("codex conversation: inconsistent message identity/text")
			}
			if e.Type == "item.completed" {
				s.final[item.ID] = true
				s.hasAnswer = strings.TrimSpace(item.Text) != ""
			}
			if strings.TrimSpace(item.Text) == "" {
				return nil
			}
			n, err := codexConversationNormalize(map[string]any{"type": "message", "role": "assistant", "content": []map[string]string{{"type": "output_text", "text": item.Text}}})
			if err != nil {
				return err
			}
			if e.Type == "item.completed" {
				return s.emit(agent.ConversationEvent{Kind: "message", ID: item.ID, StreamID: item.ID, Event: n})
			}
			delta := strings.TrimPrefix(item.Text, s.partial[item.ID])
			if delta == "" {
				return nil
			}
			s.partial[item.ID] = item.Text
			s.part++
			n.Text = delta
			return s.emit(agent.ConversationEvent{Kind: "message", ID: fmt.Sprintf("%s-part-%d", item.ID, s.part), StreamID: item.ID, Partial: true, Event: n})
		case "mcp_tool_call":
			s.hasAnswer = false
			if item.ID == "" || item.Server != "moe" || item.Tool == "" || !json.Valid(item.Arguments) {
				return errors.New("codex conversation: malformed or unexpected tool call")
			}
			if !s.calls[item.ID] {
				n, err := codexConversationNormalize(map[string]any{"type": "function_call", "call_id": item.ID, "name": "mcp__moe__" + item.Tool, "arguments": string(item.Arguments)})
				if err != nil {
					return err
				}
				if err := s.emit(agent.ConversationEvent{Kind: "call", ID: item.ID, Event: n, Arguments: item.Arguments}); err != nil {
					return err
				}
				s.calls[item.ID] = true
			}
			if e.Type == "item.completed" {
				content, err := json.Marshal(map[string]json.RawMessage{"result": item.Result, "error": item.Error})
				if err != nil {
					return err
				}
				n, err := codexConversationNormalize(map[string]any{"type": "function_call_output", "call_id": item.ID, "output": string(content)})
				if err != nil {
					return err
				}
				n.Error = item.Status == "failed" || (len(item.Error) > 0 && string(item.Error) != "null")
				return s.emit(agent.ConversationEvent{Kind: "result", ID: item.ID, Event: n, Content: content})
			}
		case "command_execution", "file_change", "web_search":
			return fmt.Errorf("codex conversation: unexpected native tool %s", item.Type)
		}
	case "turn.completed":
		if s.result.SessionID == "" {
			return errors.New("codex conversation: terminal result lacks session")
		}
		s.completed = true
	case "turn.failed", "error":
		return fmt.Errorf("codex conversation: %s: %s %s", e.Type, e.Message, e.Error)
	}
	return nil
}

func codexConversationNormalize(payload map[string]any) (transcript.Event, error) {
	body, err := json.Marshal(map[string]any{"type": "response_item", "payload": payload})
	if err != nil {
		return transcript.Event{}, err
	}
	events, err := transcript.Parse("codex", bytes.NewReader(body))
	if err != nil {
		return transcript.Event{}, err
	}
	if len(events) != 1 {
		return transcript.Event{}, errors.New("codex conversation: unexpected normalized content")
	}
	return events[0], nil
}

func (s *codexConversationStream) nativeBoundaries(offset int64) error {
	if s.result.SessionID == "" {
		return nil
	}
	path, err := conversationRolloutPath(s.result.SessionID)
	if err != nil || path == "" {
		return err // no native state means the worker cannot checkpoint a resume
	}
	file, err := os.Open(path)
	if err != nil {
		return err
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil {
		return err
	}
	if info.Size() < offset {
		return errors.New("codex conversation: native checkpoint shrank during execution")
	}
	if _, err := file.Seek(offset, io.SeekStart); err != nil {
		return err
	}
	reader := bufio.NewReader(file)
	for {
		line, readErr := reader.ReadBytes('\n')
		if len(line) > 0 {
			var record struct {
				Type    string `json:"type"`
				Payload struct {
					Model string `json:"model"`
				} `json:"payload"`
			}
			if err := json.Unmarshal(line, &record); err != nil {
				return fmt.Errorf("codex conversation: uncertain native checkpoint: %w", err)
			}
			switch record.Type {
			case "turn_context":
				if record.Payload.Model != "" && record.Payload.Model != s.result.Model {
					s.result.Model = record.Payload.Model
					if err := s.emit(agent.ConversationEvent{Kind: "session", SessionID: s.result.SessionID, Model: s.result.Model}); err != nil {
						return err
					}
				}
			case "compacted":
				if err := s.emit(agent.ConversationEvent{Kind: "compaction", Event: transcript.Event{Text: "Codex recorded a native compact boundary"}}); err != nil {
					return err
				}
			}
		}
		if readErr != nil {
			if errors.Is(readErr, io.EOF) {
				return nil
			}
			return readErr
		}
	}
}

func conversationRolloutPath(sessionID string) (string, error) {
	if !validSessionID(sessionID) {
		return "", errors.New("codex conversation: invalid native session identity")
	}
	if sessionsDir() == "" {
		return "", nil
	}
	matches, err := filepath.Glob(filepath.Join(sessionsDir(), "*", "*", "*", "rollout-*-"+sessionID+".jsonl"))
	if err != nil {
		return "", err
	}
	if len(matches) > 1 {
		return "", errors.New("codex conversation: ambiguous native session files")
	}
	if len(matches) == 0 {
		return "", nil
	}
	return matches[0], nil
}
