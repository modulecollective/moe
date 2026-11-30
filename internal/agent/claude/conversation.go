package claude

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os/exec"
	"strings"

	"github.com/modulecollective/moe/internal/agent"
	"github.com/modulecollective/moe/internal/transcript"
)

func conversationArgs(r agent.ConversationRequest) ([]string, error) {
	mcp, err := json.Marshal(map[string]any{"mcpServers": map[string]any{"moe": r.MCP}})
	if err != nil {
		return nil, err
	}
	args := []string{"-p", "--output-format", "stream-json", "--verbose", "--include-partial-messages",
		"--tools", "", "--permission-mode", "dontAsk", "--setting-sources", "",
		"--strict-mcp-config", "--mcp-config", string(mcp), "--disable-slash-commands",
		"--settings", `{"disableAllHooks":true,"enabledPlugins":{},"sandbox":{"enabled":true}}`,
		"--system-prompt-snapshot", "off", "--system-prompt", r.Instructions}
	var allowed []string
	for _, name := range r.MCP.Tools {
		allowed = append(allowed, "mcp__moe__"+name)
	}
	if len(allowed) == 0 {
		return nil, errors.New("claude conversation: named MCP tools required")
	}
	args = append(args, "--allowedTools", strings.Join(allowed, ","))
	if r.Model != "" {
		args = append(args, "--model", r.Model)
	}
	if r.SessionID != "" {
		args = append(args, "--resume", r.SessionID)
	}
	return args, nil
}

func (Agent) ExecuteConversation(ctx context.Context, r agent.ConversationRequest, emit func(agent.ConversationEvent) error) (agent.ConversationResult, error) {
	bin, err := exec.LookPath("claude")
	if err != nil {
		return agent.ConversationResult{}, err
	}
	args, err := conversationArgs(r)
	if err != nil {
		return agent.ConversationResult{}, err
	}
	s := claudeConversationStream{emit: emit, resume: r.SessionID, partial: map[string]*strings.Builder{}, final: map[string]bool{}, pendingText: map[string][]int{}}
	err = agent.RunConversationCommand(ctx, bin, args, filteredEnv(r.ExtraEnv), r.Cwd, r.Prompt, s.consume)
	if err == nil && (!s.completed || s.result.SessionID == "") {
		err = errors.New("claude conversation: missing successful terminal/session evidence")
	}
	if err == nil {
		for _, partial := range s.partial {
			if partial.Len() != 0 {
				err = errors.New("claude conversation: terminal result left partial text incomplete")
				break
			}
		}
	}
	return s.result, err
}

type claudeConversationStream struct {
	emit      func(agent.ConversationEvent) error
	resume    string
	result    agent.ConversationResult
	completed bool
	messageID string
	// Claude can emit each finalized block in its own assistant envelope.
	// Stream order, within a native message ID, supplies the text indices.
	pendingText map[string][]int
	partial     map[string]*strings.Builder
	final       map[string]bool
	part        uint64
}

func (s *claudeConversationStream) identity(id, model string) error {
	if id == "" || (s.resume != "" && id != s.resume) || (s.result.SessionID != "" && s.result.SessionID != id) {
		return errors.New("claude conversation: conflicting or missing session identity")
	}
	if model == "" {
		model = s.result.Model
	}
	if s.result.SessionID == id && s.result.Model == model {
		return nil
	}
	s.result = agent.ConversationResult{SessionID: id, Model: model}
	return s.emit(agent.ConversationEvent{Kind: "session", SessionID: id, Model: model})
}

func (s *claudeConversationStream) consume(line []byte) error {
	var e struct {
		Type      string          `json:"type"`
		Subtype   string          `json:"subtype"`
		SessionID string          `json:"session_id"`
		Model     string          `json:"model"`
		Message   json.RawMessage `json:"message"`
		Event     json.RawMessage `json:"event"`
		IsError   bool            `json:"is_error"`
		Errors    []string        `json:"errors"`
		Result    string          `json:"result"`
	}
	if err := json.Unmarshal(line, &e); err != nil {
		return err
	}
	if s.completed {
		// Rate-limit bookkeeping may follow a result, but no second reply/tool.
		if e.Type != "rate_limit_event" {
			return errors.New("claude conversation: content after terminal result")
		}
		return nil
	}
	switch e.Type {
	case "system":
		switch e.Subtype {
		case "init":
			return s.identity(e.SessionID, e.Model)
		case "compact_boundary":
			return s.emit(agent.ConversationEvent{Kind: "compaction", Event: transcript.Event{Text: "Claude reported a native compact boundary"}})
		}
	case "stream_event":
		return s.stream(e.Event)
	case "assistant", "user":
		var m struct {
			ID      string          `json:"id"`
			Model   string          `json:"model"`
			Content json.RawMessage `json:"content"`
		}
		if err := json.Unmarshal(e.Message, &m); err != nil {
			return err
		}
		if e.Type == "assistant" && m.Model != "" && m.Model != "<synthetic>" {
			if err := s.identity(e.SessionID, m.Model); err != nil {
				return err
			}
		}
		if e.Type == "user" && len(m.Content) > 0 && m.Content[0] == '"' {
			return nil // native user echo; acceptance is owned by the coordinator
		}
		var blocks []struct {
			Type      string          `json:"type"`
			Text      string          `json:"text"`
			ID        string          `json:"id"`
			Name      string          `json:"name"`
			Input     json.RawMessage `json:"input"`
			ToolUseID string          `json:"tool_use_id"`
			Content   json.RawMessage `json:"content"`
			IsError   bool            `json:"is_error"`
		}
		if err := json.Unmarshal(m.Content, &blocks); err != nil {
			return err
		}
		normalized, err := transcript.Parse("claude", bytes.NewReader(line))
		if err != nil {
			return err
		}
		byCall := map[string]transcript.Event{}
		var texts []transcript.Event
		for _, n := range normalized {
			if n.CallID != "" {
				byCall[n.CallID] = n
			}
			if n.Kind == transcript.KindAssistantText {
				texts = append(texts, n)
			}
		}
		for i, b := range blocks {
			switch b.Type {
			case "text":
				if e.Type != "assistant" {
					continue
				}
				if m.ID == "" {
					return errors.New("claude conversation: assistant lacks message ID")
				}
				index := i
				if pending, streamed := s.pendingText[m.ID]; streamed {
					if len(pending) == 0 {
						return errors.New("claude conversation: completed text lacks a matching native block")
					}
					index = pending[0]
					s.pendingText[m.ID] = pending[1:]
				}
				id := fmt.Sprintf("%s-text-%d", m.ID, index)
				partial := s.partial[id]
				if s.final[id] || (partial != nil && !strings.HasPrefix(b.Text, partial.String())) {
					return errors.New("claude conversation: inconsistent completed text")
				}
				s.final[id] = true
				delete(s.partial, id)
				if b.Text == "" {
					continue
				}
				if len(texts) == 0 || texts[0].Text != b.Text {
					return errors.New("claude conversation: text normalization mismatch")
				}
				n := texts[0]
				texts = texts[1:]
				if err := s.emit(agent.ConversationEvent{Kind: "message", ID: id, StreamID: id, Event: n}); err != nil {
					return err
				}
			case "tool_use":
				if b.ID == "" || b.Name == "" || !json.Valid(b.Input) {
					return errors.New("claude conversation: malformed tool call")
				}
				if err := s.emit(agent.ConversationEvent{Kind: "call", ID: b.ID, Event: byCall[b.ID], Arguments: b.Input}); err != nil {
					return err
				}
			case "tool_result":
				if b.ToolUseID == "" || !json.Valid(b.Content) {
					return errors.New("claude conversation: malformed tool result")
				}
				if err := s.emit(agent.ConversationEvent{Kind: "result", ID: b.ToolUseID, Event: byCall[b.ToolUseID], Content: b.Content}); err != nil {
					return err
				}
			}
		}
	case "result":
		if err := s.identity(e.SessionID, ""); err != nil {
			return err
		}
		if e.IsError || e.Subtype != "success" {
			return fmt.Errorf("claude conversation: %s: %s", e.Subtype, strings.Join(append(e.Errors, e.Result), "; "))
		}
		s.completed = true
	case "error":
		return fmt.Errorf("claude conversation: native error: %s", line)
	}
	return nil
}

func (s *claudeConversationStream) stream(raw json.RawMessage) error {
	var e struct {
		Type    string `json:"type"`
		Index   int    `json:"index"`
		Message struct {
			ID string `json:"id"`
		} `json:"message"`
		Content struct {
			Type string `json:"type"`
			Text string `json:"text"`
		} `json:"content_block"`
		Delta struct {
			Type string `json:"type"`
			Text string `json:"text"`
		} `json:"delta"`
	}
	if err := json.Unmarshal(raw, &e); err != nil {
		return err
	}
	if e.Type == "message_start" {
		if e.Message.ID == "" {
			return errors.New("claude conversation: streaming message lacks ID")
		}
		s.messageID = e.Message.ID
		return nil
	}
	var text string
	start := e.Type == "content_block_start" && e.Content.Type == "text"
	switch {
	case start:
		text = e.Content.Text
	case e.Type == "content_block_delta" && e.Delta.Type == "text_delta":
		text = e.Delta.Text
	default:
		return nil
	}
	if s.messageID == "" || e.Index < 0 {
		return errors.New("claude conversation: text delta lacks message identity")
	}
	id := fmt.Sprintf("%s-text-%d", s.messageID, e.Index)
	if s.final[id] {
		return errors.New("claude conversation: partial text after completed message")
	}
	partial := s.partial[id]
	if partial == nil {
		s.pendingText[s.messageID] = append(s.pendingText[s.messageID], e.Index)
		partial = new(strings.Builder)
		s.partial[id] = partial
	}
	if text == "" {
		return nil
	}
	partial.WriteString(text)
	s.part++
	return s.emit(agent.ConversationEvent{Kind: "message", ID: fmt.Sprintf("%s-part-%d", s.messageID, s.part), StreamID: id, Partial: true, Event: transcript.Event{Kind: transcript.KindAssistantText, Text: text}})
}
