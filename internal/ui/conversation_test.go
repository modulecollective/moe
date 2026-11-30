package ui

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/modulecollective/moe/internal/conversation"
)

func TestConversationDraftRetryAndConcurrentTyping(t *testing.T) {
	requests := make(chan ConversationRequest, 8)
	var saved ConversationDraft
	c := newChat(ConversationIO{Save: func(d ConversationDraft) error { saved = d; return nil }}, requests)
	c.ed = newEditor("original λ\nmessage", false)
	c.send()
	first := <-requests
	if first.Send.RequestID == "" || saved.Outbox == nil || saved.Outbox.RequestID != first.Send.RequestID {
		t.Fatal("sent without persisted identity")
	}
	c.result(ConversationResult{Request: first, Error: "lost ACK"})
	c.ed = newEditor("next draft", false)
	c.send()
	retry := <-requests
	if retry.Send != first.Send {
		t.Fatal("retry changed original request")
	}
	c.result(ConversationResult{Request: retry, Accepted: &conversation.Reference{RequestID: first.Send.RequestID}})
	if c.ed.String() != "next draft" || c.draft.Outbox != nil || saved.Text != "next draft" {
		t.Fatal("ACK destroyed concurrent draft")
	}
	c.send()
	next := <-requests
	if next.Send.RequestID == first.Send.RequestID || next.Send.Text != "next draft" {
		t.Fatal("new message reused identity")
	}
}
func TestConversationDoesNotSendUnsavedOrTruncatedDraft(t *testing.T) {
	requests := make(chan ConversationRequest, 8)
	c := newChat(ConversationIO{Save: func(ConversationDraft) error { return errors.New("disk full") }}, requests)
	c.ed = newEditor("keep me", false)
	c.send()
	if len(requests) != 0 || c.ed.String() != "keep me" || c.draft.Outbox == nil || !strings.Contains(c.error, "disk full") {
		t.Fatal("save refusal lost or sent draft")
	}
	c = newChat(ConversationIO{}, requests)
	c.ed = newEditor(strings.Repeat("λ", 32769), false)
	c.send()
	if len(requests) != 0 || c.draft.Outbox != nil {
		t.Fatal("overlong draft sent")
	}
	m := newModel(nil)
	m.chat = c
	m.focus = paneMoE
	before := c.ed.String()
	m.key(Key{Code: KeyPaste, Text: "partial", Truncated: true})
	if c.ed.String() != before {
		t.Fatal("truncated paste inserted")
	}
}
func TestConversationHistoryAnchorsAndControlBytes(t *testing.T) {
	m := newModel(nil)
	m.resize(24, 80)
	m.chat = newChat(ConversationIO{}, make(chan ConversationRequest, 8))
	m.focus = paneMoE
	c := m.chat
	ref := conversation.Reference{ID: "turn", Sequence: 2, Day: "2026-11-29"}
	c.result(ConversationResult{Request: ConversationRequest{Kind: "read"}, References: []conversation.Reference{ref}, Pages: []conversation.ViewPage{{Reference: ref, Events: []conversation.ViewEvent{{Sequence: 1, Kind: conversation.Accepted, Text: strings.Repeat("older original paragraph\n", 20)}, {Sequence: 2, Kind: conversation.Assistant, StreamID: "reply", Partial: true, Text: "live original"}}}}})
	m.view()
	c.history = true
	c.follow = false
	c.top = 3
	m.view()
	held := c.rows[c.top]
	older := conversation.Reference{ID: "older", Sequence: 1, Day: "2026-11-28"}
	c.result(ConversationResult{Request: ConversationRequest{Kind: "read"}, References: []conversation.Reference{older}, Pages: []conversation.ViewPage{{Reference: older, Events: []conversation.ViewEvent{{Sequence: 1, Kind: conversation.Accepted, Text: strings.Repeat("prepended history\n", 30)}}}}})
	m.view()
	if c.rows[c.top] != held {
		t.Fatal("earlier history shifted reading anchor")
	}
	c.result(ConversationResult{Request: ConversationRequest{Kind: "read"}, Pages: []conversation.ViewPage{{Reference: ref, Events: []conversation.ViewEvent{{Sequence: 3, Kind: conversation.ToolCall, Summary: "read_state"}, {Sequence: 4, Kind: conversation.Assistant, StreamID: "reply", Partial: true, Text: "\x1b[2Jmore"}, {Sequence: 5, Kind: conversation.Terminal, State: "cancelled"}}}}})
	f := m.view()
	if c.rows[c.top] != held || !c.unread {
		t.Fatal("stream shifted anchor or lost unread indicator")
	}
	all := ""
	for _, r := range c.lines(77) {
		all += r.text + "\n"
	}
	if strings.ContainsRune(all, '\x1b') || !strings.Contains(all, "^[[2J") || !strings.Contains(all, "Details ▸ read_state") {
		t.Fatal("stream folding removed tool evidence or interpreted controls")
	}
	for _, line := range f.rows {
		if strings.ContainsRune(line, '\x1b') {
			t.Fatal("plain fixture emitted terminal controls")
		}
	}
	c.archive = true
	if !strings.Contains(strings.Join(func() []string {
		var s []string
		for _, r := range c.lines(77) {
			s = append(s, r.text)
		}
		return s
	}(), "\n"), "4 · assistant") {
		t.Fatal("folded original event inaccessible")
	}
	if m.key(Key{Code: KeyEsc}) != effNone || m.focus != paneMoE {
		t.Fatal("archive Esc left conversation")
	}
	m.key(Key{Code: KeyEsc})
	if m.focus != paneBoard {
		t.Fatal("Esc did not return to board")
	}
}
func TestConversationLoopRemainsResponsiveDuringRead(t *testing.T) {
	input := make(chan []byte)
	out := &syncBuf{}
	entered := make(chan struct{})
	done := make(chan error, 1)
	cfg := Config{Conversation: &ConversationIO{Call: func(ctx context.Context, q ConversationRequest) ConversationResult {
		close(entered)
		<-ctx.Done()
		return ConversationResult{Error: ctx.Err().Error()}
	}}}
	go func() {
		_, err := runLoop(context.Background(), cfg, loopIO{out: out, input: input, size: func() (int, int, error) { return 24, 80, nil }}, nil, nil)
		done <- err
	}()
	input <- []byte(":moe\r")
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("no asynchronous read")
	}
	input <- []byte("kept while reading")
	input <- []byte("\x03")
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("slow read blocked keyboard/exit")
	}
	if !strings.Contains(out.String(), "kept while reading") {
		t.Fatal("composer failed to paint during read")
	}
}

func TestRetiredPulseInputHasNoKeyOrCommand(t *testing.T) {
	m, q := testModel(t)
	keyboard(m, "p")
	keyboard(m, ":pulse-note\r")
	if len(q) != 0 || len(m.drafts) != 0 || m.active != nil {
		t.Fatal("retired key/command opened input")
	}
	for _, word := range commandMatches(newEditor("", true)).matches {
		if word == "pulse-note" {
			t.Fatal("retired command completion")
		}
	}
}

func TestConversationUnconfirmedOriginalIsReachableAndDiscardIsExplicit(t *testing.T) {
	m := newModel(nil)
	m.resize(24, 80)
	m.chat = newChat(ConversationIO{}, make(chan ConversationRequest, 8))
	m.focus = paneMoE
	c := m.chat
	c.draft.Outbox = &conversation.SubmitRequest{RequestID: "original", Text: "Retain the previous uncertain original."}
	c.ed = newEditor("new draft", false)
	f := m.view()
	if !strings.Contains(strings.Join(f.rows, "\n"), "previous uncertain original") {
		t.Fatal("uncertain original retained but unreachable")
	}
	m.key(Key{Code: KeyCtrlX})
	if !c.confirmDiscard || c.draft.Outbox == nil {
		t.Fatal("retry discarded without explicit choice")
	}
	m.key(Key{Code: KeyEsc})
	if c.confirmDiscard || c.draft.Outbox == nil || m.focus != paneMoE {
		t.Fatal("cancel changed retry or navigation")
	}
	m.key(Key{Code: KeyCtrlX})
	m.key(Key{Code: KeyRune, Rune: 'y'})
	if c.draft.Outbox != nil || c.ed.String() != "new draft" {
		t.Fatal("discard destroyed next draft")
	}
}
