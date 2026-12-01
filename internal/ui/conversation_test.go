package ui

import (
	"context"
	"errors"
	"slices"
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

func TestConversationExpandedToolsShowFailureWithPairedOutput(t *testing.T) {
	m := newModel(nil)
	m.resize(24, 80)
	m.chat = newChat(ConversationIO{}, nil)
	m.focus = paneMoE
	c := m.chat
	c.history, c.follow = true, false
	ref := conversation.Reference{ID: "turn", Sequence: 1}
	c.result(ConversationResult{Request: ConversationRequest{Kind: "read"}, Pages: []conversation.ViewPage{{
		Reference: ref,
		Events: []conversation.ViewEvent{
			{Sequence: 1, Kind: conversation.ToolCall, MessageID: "failed", Summary: "read_state", Detail: "first call"},
			{Sequence: 2, Kind: conversation.ToolCall, MessageID: "success", Summary: "read_state", Detail: "second call"},
			{Sequence: 3, Kind: conversation.ToolResult, MessageID: "success", Detail: "current board"},
			{Sequence: 4, Kind: conversation.ToolResult, MessageID: "failed", State: "failed", Detail: "board unavailable"},
		},
	}}})
	for _, tc := range []struct {
		sequence uint64
		want     []string
	}{
		{1, []string{"first call", "Tool failed", "board unavailable"}},
		{2, []string{"second call", "current board"}},
	} {
		m.view()
		c.top = slices.IndexFunc(c.rows, func(row chatLine) bool { return row.event == tc.sequence })
		if c.top < 0 {
			t.Fatalf("call %d is missing from history", tc.sequence)
		}
		m.key(Key{Code: KeyEnter})
		frame := m.view()
		var details []string
		for _, row := range c.rows {
			if row.event == tc.sequence && row.part > 0 {
				details = append(details, row.text)
			}
		}
		if !slices.Equal(details, tc.want) {
			t.Errorf("call %d expanded to %q, want %q", tc.sequence, details, tc.want)
		}
		for i, want := range tc.want {
			if got := strings.TrimSpace(frame.rows[3+i]); got != want {
				t.Errorf("call %d rendered row %d as %q, want %q", tc.sequence, i, got, want)
			}
		}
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

func TestConversationStopWhilePendingSaysWhy(t *testing.T) {
	const why = "Request in progress; stop not sent, retry shortly"
	q := make(chan ConversationRequest, 8)
	m := newModel(nil)
	m.resize(24, 80)
	m.chat = newChat(ConversationIO{}, q)
	m.focus = paneMoE
	c := m.chat
	m.key(Key{Code: KeyCtrlT})
	if len(q) != 0 || c.error != "" {
		t.Fatalf("idle stop with no turn: %d requests, error %q", len(q), c.error)
	}
	c.ed = newEditor("stop me", false)
	m.key(Key{Code: KeyCtrlS})
	send := <-q
	if send.Kind != "send" {
		t.Fatalf("Ctrl-S sent %q", send.Kind)
	}
	m.key(Key{Code: KeyCtrlT})
	if len(q) != 0 || c.error != why {
		t.Fatalf("stop during send: %d requests, error %q", len(q), c.error)
	}
	if !strings.Contains(strings.Join(m.view().rows, "\n"), why) {
		t.Fatal("hint not rendered")
	}
	c.result(ConversationResult{Request: send})
	if c.error != "" {
		t.Fatalf("hint outlived the send: %q", c.error)
	}
	c.status.TurnID = "turn"
	m.key(Key{Code: KeyCtrlT})
	if stop := <-q; stop.Kind != "stop" || stop.TurnID != "turn" {
		t.Fatalf("stop request %+v", stop)
	}
	m.key(Key{Code: KeyCtrlT})
	if len(q) != 0 || c.error != why {
		t.Fatalf("stop during stop: %d requests, error %q", len(q), c.error)
	}
}

func TestConversationSendWhilePendingSaysWhy(t *testing.T) {
	const why = "Request in progress; this Ctrl-S sent nothing, retry shortly"
	q := make(chan ConversationRequest, 8)
	m := newModel(nil)
	m.resize(24, 80)
	m.chat = newChat(ConversationIO{}, q)
	m.focus = paneMoE
	c := m.chat
	c.ed = newEditor("first", false)
	m.key(Key{Code: KeyCtrlS})
	send := <-q
	if send.Kind != "send" {
		t.Fatalf("Ctrl-S sent %q", send.Kind)
	}
	m.key(Key{Code: KeyCtrlS})
	if len(q) != 0 || c.error != why {
		t.Fatalf("send during send: %d requests, error %q", len(q), c.error)
	}
	if c.ed.String() != "first" {
		t.Fatalf("composer changed: %q", c.ed.String())
	}
	if !strings.Contains(strings.Join(m.view().rows, "\n"), why) {
		t.Fatal("hint not rendered")
	}
	c.result(ConversationResult{Request: send})
	if c.error != "" {
		t.Fatalf("hint outlived the send: %q", c.error)
	}
	c.acknowledge(conversation.Reference{RequestID: send.Send.RequestID})
	c.status.TurnID = "turn"
	m.key(Key{Code: KeyCtrlT})
	stop := <-q
	if stop.Kind != "stop" || stop.TurnID != "turn" {
		t.Fatalf("stop request %+v", stop)
	}
	c.ed = newEditor("second", false)
	m.key(Key{Code: KeyCtrlS})
	if len(q) != 0 || c.error != why {
		t.Fatalf("send during stop: %d requests, error %q", len(q), c.error)
	}
	if c.ed.String() != "second" {
		t.Fatalf("draft lost: %q", c.ed.String())
	}
	c.result(ConversationResult{Request: stop})
	m.key(Key{Code: KeyCtrlS})
	if retry := <-q; retry.Kind != "send" || retry.Send.Text != "second" {
		t.Fatalf("retry after stop %+v", retry)
	}
}

func TestConversationHistoryNavigationAfterRestart(t *testing.T) {
	previousZone := time.Local
	time.Local = time.FixedZone("local", -8*60*60)
	t.Cleanup(func() { time.Local = previousZone })

	q := make(chan ConversationRequest, 4)
	m := newModel(nil)
	m.resize(24, 80)
	ref := conversation.Reference{ID: "second", Sequence: 2, Day: "2026-11-30"}
	m.chat = newChat(ConversationIO{Draft: ConversationDraft{AnchorTurn: ref.ID, AnchorSequence: 2, AnchorEvent: 1, AnchorLine: 1}}, q)
	m.focus = paneMoE
	c := m.chat
	m.view() // Render the empty pane before the asynchronous read returns.
	c.poll(0)
	request := <-q
	if request.Before != 3 {
		t.Fatalf("lost restart cursor: %+v", request)
	}
	page := conversation.ViewPage{Reference: ref, Sealed: true, Events: []conversation.ViewEvent{
		{Sequence: 1, Kind: conversation.Accepted, Text: "original", At: time.Date(2026, 11, 30, 1, 0, 0, 0, time.UTC)},
		{Sequence: 2, Kind: conversation.Assistant, StreamID: "stream", Partial: true, Text: "part"},
		{Sequence: 3, Kind: conversation.Assistant, StreamID: "stream", Text: "part plus end"},
		{Sequence: 4, Kind: conversation.ToolCall, Summary: "read_state"},
	}}
	c.result(ConversationResult{Request: request, References: []conversation.Reference{ref}, Pages: []conversation.ViewPage{page}})
	m.view()
	if c.rows[c.top].text != "original" || c.rows[0].text != "2026-11-29" {
		t.Fatalf("restored %q with day %q", c.rows[c.top].text, c.rows[0].text)
	}
	c.history = true
	messageRow := -1
	for i := c.top; i < len(c.rows)-1; i++ {
		m.key(Key{Code: KeyDown})
		m.view()
		if c.top != i+1 {
			t.Fatalf("Down from %d moved to %d", i, c.top)
		}
		if c.rows[c.top].text == "part plus end" {
			messageRow = c.top
		}
	}
	m.key(Key{Code: KeyEnter})
	m.view()
	if !c.expanded["second4"] || messageRow < 0 {
		t.Fatal("message or final detail is unreachable")
	}
	for c.top > messageRow {
		m.key(Key{Code: KeyUp})
		m.view()
	}
	m.key(Key{Code: KeyRune, Rune: 'o'})
	if got := <-q; got.Event != 3 {
		t.Fatalf("folded original opened %+v", got)
	}
}

func TestConversationEarlierFindsGapAfterInactiveClient(t *testing.T) {
	requests := make(chan ConversationRequest, 1)
	c := newChat(ConversationIO{}, requests)
	for _, ref := range []conversation.Reference{{ID: "first", Sequence: 1}, {ID: "new", Sequence: 15}} {
		c.result(ConversationResult{Request: ConversationRequest{Kind: "read"}, References: []conversation.Reference{ref}, Pages: []conversation.ViewPage{{Reference: ref, Sealed: true}}})
	}
	if c.earlier != 15 {
		t.Fatalf("missing turns hidden, earlier cursor %d", c.earlier)
	}
	c.poll(c.earlier)
	req := <-requests
	if req.Before != 15 || !req.Cursors["first"].Sealed || !req.Cursors["new"].Sealed {
		t.Fatalf("refresh: %+v", req)
	}
}
