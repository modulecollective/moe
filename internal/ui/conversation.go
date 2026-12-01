package ui

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/modulecollective/moe/internal/cliout"
	"github.com/modulecollective/moe/internal/conversation"
)

// ConversationIO connects the terminal to the serve-owned conversation. Reads
// may use committed history offline; Send and Stop must reach the live owner.
type ConversationIO struct {
	Call  func(context.Context, ConversationRequest) ConversationResult
	Draft ConversationDraft
	Save  func(ConversationDraft) error
	Error string
}
type ConversationDraft struct {
	Text           string                      `json:"text"`
	Outbox         *conversation.SubmitRequest `json:"outbox,omitempty"`
	AnchorTurn     string                      `json:"anchor_turn,omitempty"`
	AnchorSequence uint64                      `json:"anchor_sequence,omitempty"`
	AnchorEvent    uint64                      `json:"anchor_event,omitempty"`
	AnchorLine     int                         `json:"anchor_line,omitempty"`
}
type ConversationCursor struct {
	After  uint64
	Sealed bool
}
type ConversationRequest struct {
	Kind    string
	Before  uint64
	Cursors map[string]ConversationCursor
	Targets []string
	Send    conversation.SubmitRequest
	TurnID  string
	Event   uint64
	Offset  int
}
type ConversationResult struct {
	Request    ConversationRequest
	Status     conversation.CoordinatorStatus
	References []conversation.Reference
	Pages      []conversation.ViewPage
	Accepted   *conversation.Reference
	Original   *conversation.EventPage
	Current    map[string]string
	Error      string
}
type chatTurn struct {
	ref    conversation.Reference
	events []conversation.ViewEvent
	after  uint64
	sealed bool
}
type chatLine struct {
	turn  string
	event uint64
	part  int
	text  string
}
type chatState struct {
	confirmDiscard               bool
	expanded                     map[string]bool
	io                           ConversationIO
	ed                           *editor
	draft                        ConversationDraft
	turns                        map[string]*chatTurn
	status                       conversation.CoordinatorStatus
	current                      map[string]string
	requests                     chan<- ConversationRequest
	pollPending, mutationPending bool
	error                        string
	history                      bool // keyboard focus; editor otherwise
	follow                       bool
	top                          int
	rows                         []chatLine
	unread                       bool
	earlier                      uint64
	restoreAnchor                bool
	archive                      bool
	original                     string
	originalPage                 *conversation.EventPage
	originalTurn                 string
	originalEvent                uint64
}

func newChat(io ConversationIO, requests chan<- ConversationRequest) *chatState {
	return &chatState{io: io, ed: newEditor(io.Draft.Text, false), draft: io.Draft, turns: map[string]*chatTurn{}, expanded: map[string]bool{}, requests: requests, follow: io.Draft.AnchorTurn == "", restoreAnchor: io.Draft.AnchorTurn != "", error: io.Error, current: map[string]string{}}
}
func (c *chatState) save() {
	c.draft.Text = c.ed.String()
	if c.io.Save != nil {
		if err := c.io.Save(c.draft); err != nil {
			c.error = "Draft could not be saved: " + err.Error()
		}
	}
}
func (c *chatState) request(r ConversationRequest) {
	if c.requests == nil {
		c.error = "Conversation connection unavailable"
		return
	}
	select {
	case c.requests <- r:
		if r.Kind == "send" || r.Kind == "stop" {
			c.mutationPending = true
		} else {
			c.pollPending = true
		}
	default:
		c.error = "Connection busy; retry shortly"
	}
}
func (c *chatState) poll(before uint64) {
	if c.pollPending || c.mutationPending {
		return
	}
	cursors := map[string]ConversationCursor{}
	for id, t := range c.turns {
		cursors[id] = ConversationCursor{After: t.after, Sealed: t.sealed}
	}
	if len(c.turns) == 0 && c.draft.AnchorSequence > 0 {
		before = c.draft.AnchorSequence + 1
	}
	targets := map[string]bool{}
	for _, t := range c.turns {
		for _, e := range t.events {
			if e.Reference != "" {
				targets[strings.Split(e.Reference, "#")[0]] = true
			}
		}
	}
	var names []string
	for name := range targets {
		names = append(names, name)
	}
	slices.Sort(names)
	if len(names) > 100 {
		names = names[:100]
	}
	c.request(ConversationRequest{Kind: "read", Before: before, Cursors: cursors, Targets: names})
}
func (c *chatState) send() {
	if c.mutationPending {
		c.error = "Request in progress; this Ctrl-S sent nothing, retry shortly"
		return
	}
	if c.draft.Outbox == nil {
		text := c.ed.String()
		if !utf8.ValidString(text) || strings.TrimSpace(text) == "" || len(text) > conversation.MaxMessageBytes {
			c.error = "Message must contain UTF-8 text, at most 64 KiB; nothing was sent"
			return
		}
		var id [16]byte
		if _, err := rand.Read(id[:]); err != nil {
			c.error = err.Error()
			return
		}
		c.draft.Outbox = &conversation.SubmitRequest{RequestID: hex.EncodeToString(id[:]), Text: text}
	}
	// Persist the retry identity before the first attempt. Failure must not spend
	// an identity that a restarted client cannot recover.
	c.draft.Text = c.ed.String()
	if c.io.Save != nil {
		if err := c.io.Save(c.draft); err != nil {
			c.error = "Draft could not be saved: " + err.Error()
			return
		}
	}
	c.request(ConversationRequest{Kind: "send", Send: *c.draft.Outbox})
}
func (c *chatState) acknowledge(ref conversation.Reference) {
	if c.draft.Outbox != nil && ref.RequestID == c.draft.Outbox.RequestID {
		if c.ed.String() == c.draft.Outbox.Text {
			c.ed = newEditor("", false)
		}
		c.draft.Outbox = nil
		c.error = ""
		c.save()
	}
}
func (c *chatState) result(r ConversationResult) {
	if r.Request.Kind == "send" || r.Request.Kind == "stop" {
		c.mutationPending = false
	} else {
		c.pollPending = false
	}
	if r.Error != "" || r.Request.Kind != "read" || c.draft.Outbox == nil {
		c.error = r.Error
	}
	if r.Request.Kind == "original" {
		if r.Original != nil {
			if c.originalPage == nil {
				c.rows = nil
				c.top = 0
			}
			c.original += r.Original.Data
			c.originalPage = r.Original
		}
		return
	}
	if r.Accepted != nil {
		c.acknowledge(*r.Accepted)
	}
	if r.Request.Kind != "read" {
		return
	}
	c.status = r.Status
	c.current = r.Current
	for _, ref := range r.References {
		c.acknowledge(ref)
		if c.turns[ref.ID] == nil {
			c.turns[ref.ID] = &chatTurn{ref: ref}
		}
	}
	for _, page := range r.Pages {
		t := c.turns[page.Reference.ID]
		if t == nil {
			t = &chatTurn{ref: page.Reference}
			c.turns[t.ref.ID] = t
		}
		for _, e := range page.Events {
			if e.Sequence > t.after {
				t.events = append(t.events, e)
				t.after = e.Sequence
				if !c.follow {
					c.unread = true
				}
			}
		}
		t.sealed = page.Sealed && !page.More
	}
	c.earlier = 0
	var previous uint64
	for _, t := range c.refs() {
		if t.ref.Sequence > previous+1 {
			c.earlier = t.ref.Sequence
		}
		previous = t.ref.Sequence
	}
}
func (c *chatState) refs() []*chatTurn {
	ts := make([]*chatTurn, 0, len(c.turns))
	for _, t := range c.turns {
		ts = append(ts, t)
	}
	slices.SortFunc(ts, func(a, b *chatTurn) int {
		if a.ref.Sequence < b.ref.Sequence {
			return -1
		}
		if a.ref.Sequence > b.ref.Sequence {
			return 1
		}
		return 0
	})
	return ts
}
func (c *chatState) lines(width int) []chatLine {
	var out []chatLine
	add := func(turn string, event uint64, text string) {
		part := 0
		if len(out) > 0 {
			last := out[len(out)-1]
			if last.turn == turn && last.event == event {
				part = last.part + 1
			}
		}
		for _, line := range strings.Split(text, "\n") {
			for _, row := range wrapRows(strings.ReplaceAll(line, "\t", "    "), width) {
				out = append(out, chatLine{turn, event, part, row})
				part++
			}
		}
	}
	if c.originalPage != nil || c.original != "" {
		add(c.originalTurn, c.originalEvent, c.original)
		add("", 0, "[original JSON · n next chunk · Esc back]")
		return out
	}
	day := ""
	for _, t := range c.refs() {
		if len(t.events) == 0 {
			continue
		}
		localDay := t.events[0].At.Local().Format("2006-01-02")
		if localDay != day {
			day = localDay
			add(t.ref.ID, 0, day+"\n")
		}
		type stream struct {
			first uint64
			text  string
			event conversation.ViewEvent
		}
		streams := map[string]stream{}
		for _, e := range t.events {
			if e.Kind == conversation.Assistant {
				key := e.StreamID
				if key == "" {
					key = e.MessageID
				}
				v := streams[key]
				if v.first == 0 {
					v.first = e.Sequence
				}
				if e.Partial {
					v.text += e.Text
				} else if !e.Excerpted || !strings.HasPrefix(v.text, e.Text) {
					v.text = e.Text
				}
				v.event = e
				streams[key] = v
			}
		}
		shown := map[string]bool{}
		for _, e := range t.events {
			if c.archive {
				add(t.ref.ID, e.Sequence, fmt.Sprintf("%d · %s", e.Sequence, e.Kind))
				continue
			}
			switch e.Kind {
			case conversation.Accepted:
				add(t.ref.ID, e.Sequence, "You")
				add(t.ref.ID, e.Sequence, e.Text)
				add(t.ref.ID, e.Sequence, "")
			case conversation.Assistant:
				key := e.StreamID
				if key == "" {
					key = e.MessageID
				}
				if shown[key] {
					continue
				}
				shown[key] = true
				v := streams[key]
				add(t.ref.ID, v.first, "MoE")
				add(t.ref.ID, v.first, v.text)
				if v.event.Excerpted {
					add(t.ref.ID, v.first, "[excerpt · o reads the original]")
				}
				add(t.ref.ID, v.first, "")
			case conversation.Selection:
				add(t.ref.ID, e.Sequence, strings.Join([]string{e.Backend, e.Model}, " · "))
			case conversation.ToolCall:
				add(t.ref.ID, e.Sequence, "Details ▸ "+e.Summary+" (Enter expands · o original)")
				if c.expanded[t.ref.ID+fmt.Sprint(e.Sequence)] {
					add(t.ref.ID, e.Sequence, e.Detail)
					for _, r := range t.events {
						if r.Kind == conversation.ToolResult && r.MessageID == e.MessageID {
							if r.State == "failed" {
								add(t.ref.ID, e.Sequence, "Tool failed")
							}
							add(t.ref.ID, e.Sequence, r.Detail)
						}
					}
				}
			case conversation.ToolResult, conversation.ActionIntent:
			case conversation.ActionOutcome, conversation.Recovery:
				add(t.ref.ID, e.Sequence, strings.Join([]string{e.Summary, e.State, e.Reference}, " · "))
				if s := c.current[strings.Split(e.Reference, "#")[0]]; s != "" {
					add(t.ref.ID, e.Sequence, "Current · "+s)
				}
			case conversation.Status, conversation.Terminal:
				if e.State != "completed" && e.State != "replying" {
					add(t.ref.ID, e.Sequence, e.State+" · "+e.Detail)
					if !e.RetryAt.IsZero() {
						add(t.ref.ID, e.Sequence, "Retry after "+e.RetryAt.Local().Format("Jan 2 15:04:05 MST"))
					}
				}
			case conversation.Compaction:
				add(t.ref.ID, e.Sequence, "Context compacted")
			case conversation.SessionReplacement:
				add(t.ref.ID, e.Sequence, "Session replaced · o details")
			}
		}
	}
	if len(out) == 0 {
		add("", 0, "What would you like to work on?")
	}
	if c.draft.Outbox != nil {
		add("", 0, "Unconfirmed send · ^S retries this original · ^X discards local retry")
		add("", 0, c.draft.Outbox.Text)
	}
	return out
}
func (c *chatState) keepAnchor() {
	if c.restoreAnchor {
		return
	}
	if c.follow {
		c.draft.AnchorTurn = ""
		c.draft.AnchorSequence = 0
		return
	}
	if c.top < len(c.rows) {
		r := c.rows[c.top]
		if t := c.turns[r.turn]; t != nil {
			c.draft.AnchorTurn = r.turn
			c.draft.AnchorSequence = t.ref.Sequence
			c.draft.AnchorEvent = r.event
			c.draft.AnchorLine = r.part
		}
	}
}
func (m *model) chatKey(k Key) effect {
	c := m.chat
	if c.confirmDiscard {
		if k.Code == KeyEsc || k.Code == KeyRune && (k.Rune == 'n' || k.Rune == 'N') {
			c.confirmDiscard = false
		} else if k.Code == KeyRune && (k.Rune == 'y' || k.Rune == 'Y') {
			c.confirmDiscard = false
			c.draft.Outbox = nil
			c.error = ""
			c.save()
		}
		return effNone
	}
	switch k.Code {
	case KeyEsc:
		if c.original != "" || c.originalPage != nil {
			c.original = ""
			c.originalPage = nil
			c.rows = nil
			c.top = 0
			return effNone
		}
		if c.archive {
			c.archive = false
			c.rows = nil
			c.top = 0
			return effNone
		}
		c.keepAnchor()
		c.save()
		m.focus = paneBoard
		return effNone
	case KeyCtrlC:
		c.keepAnchor()
		c.save()
		return effQuit // draft already persisted; leaving never cancels the reply
	case KeyTab, KeyBackTab:
		c.history = !c.history
		return effNone
	case KeyCtrlS:
		c.send()
		return effNone
	case KeyCtrlT:
		// Checked before TurnID: right after Ctrl-S the new turn's ID is not
		// known yet, because no read runs while a mutation is pending.
		if c.mutationPending {
			c.error = "Request in progress; stop not sent, retry shortly"
		} else if c.status.TurnID != "" {
			c.request(ConversationRequest{Kind: "stop", TurnID: c.status.TurnID})
		}
		return effNone
	case KeyCtrlX:
		if c.draft.Outbox != nil {
			c.confirmDiscard = true
			return effNone
		}
		if !c.history {
			c.ed = newEditor("", false)
			c.save()
		}
		return effNone
	}
	if c.history {
		page := max(m.high-12, 1)
		switch k.Code {
		case KeyEnter:
			if c.top < len(c.rows) {
				r := c.rows[c.top]
				key := r.turn + fmt.Sprint(r.event)
				c.expanded[key] = !c.expanded[key]
			}
		case KeyUp:
			c.top = max(c.top-1, 0)
			c.follow = false
		case KeyDown:
			c.top++
			c.follow = false
		case KeyPgUp:
			c.top = max(c.top-page, 0)
			c.follow = false
		case KeyPgDn:
			c.top += page
			c.follow = false
		case KeyHome:
			c.top = 0
			c.follow = false
		case KeyEnd:
			c.follow = true
			c.unread = false
		case KeyRune:
			switch k.Rune {
			case 'e':
				if c.pollPending {
					c.error = "History is loading; retry shortly"
				}
				if c.earlier != 0 && !c.pollPending {
					c.poll(c.earlier)
				}
			case 'd':
				c.archive = !c.archive
				c.rows = nil
				c.top = 0
				c.follow = false
			case 'o':
				if c.pollPending {
					c.error = "History is loading; retry shortly"
				}
				if c.top < len(c.rows) && !c.pollPending {
					r := c.rows[c.top]
					if r.event != 0 {
						c.original = ""
						c.originalPage = nil
						c.originalTurn = r.turn
						c.originalEvent = r.event
						if !c.archive {
							// A folded stream opens its completed message. The event
							// index still opens each partial at its original sequence.
							events := c.turns[r.turn].events
							selected := events[r.event-1]
							if selected.Partial && selected.StreamID != "" {
								for _, e := range events[r.event:] {
									if e.Kind == conversation.Assistant && !e.Partial && e.StreamID == selected.StreamID {
										c.originalEvent = e.Sequence
										break
									}
								}
							}
						}
						c.request(ConversationRequest{Kind: "original", TurnID: r.turn, Event: c.originalEvent})
						c.top = 0
						c.follow = false
					}
				}
			case 'n':
				if c.pollPending {
					c.error = "Original is loading; retry shortly"
				}
				if c.originalPage != nil && !c.originalPage.Done && !c.pollPending {
					c.request(ConversationRequest{Kind: "original", TurnID: c.originalTurn, Event: c.originalEvent, Offset: c.originalPage.Next})
				}
			}
		}
		c.keepAnchor()
		c.save()
		return effNone
	}
	if k.Truncated {
		c.error = "Paste exceeded the terminal limit; nothing inserted"
		return effNone
	}
	if k.Code == KeyShiftEnter {
		k.Code = KeyEnter
	}
	if c.ed.key(k) {
		c.save()
	}
	return effNone
}
func (m *model) chatView() frame {
	c := m.chat
	w := m.width - 1
	f := frame{rows: make([]string, m.high)}
	f.rows[0] = m.chatHeading("MoE · Esc board · Tab focus", true, w)
	parts := []string{c.status.Backend, c.status.Model, c.status.State, c.status.Detail}
	label := strings.Join(slices.DeleteFunc(parts, func(s string) bool { return s == "" }), " · ")
	if !c.status.RetryAt.IsZero() {
		label += " · retry after " + c.status.RetryAt.Local().Format("15:04:05 MST")
	}
	if c.status.State == "" {
		label = "Connecting…"
	}
	f.rows[1] = plain(label, w)
	edit, er, ec := c.ed.layout(max(w-2, 1))
	eh := min(max(len(edit), 2), max(m.high/3, 2))
	h := max(m.high-eh-6, 1)
	var held *chatLine
	if !c.follow && c.top < len(c.rows) {
		r := c.rows[c.top]
		held = &r
	}
	c.rows = c.lines(w - 2)
	if c.restoreAnchor {
		for i, r := range c.rows {
			if r.turn == c.draft.AnchorTurn && r.event == c.draft.AnchorEvent && r.part == c.draft.AnchorLine {
				c.top = i
				c.restoreAnchor = false
				break
			}
		}
	} else if held != nil {
		for i, r := range c.rows {
			if r.turn == held.turn && r.event == held.event && r.part == held.part {
				c.top = i
				break
			}
		}
	}
	if c.follow {
		c.top = max(len(c.rows)-h, 0)
	} else {
		// The top row is the keyboard selection. Even the final event must
		// be selectable when the whole exchange fits in one screen.
		c.top = min(c.top, max(len(c.rows)-1, 0))
	}
	for i := 0; i < h && c.top+i < len(c.rows); i++ {
		prefix := "  "
		if c.history && i == 0 {
			prefix = "> "
		}
		f.rows[2+i] = plain(prefix+c.rows[c.top+i].text, w)
	}
	note := "Message MoE · Enter newline"
	if c.history {
		note = "History · e earlier · d events · o original"
	}
	if c.unread {
		note += " · new output"
	}
	f.rows[2+h] = m.chatHeading(note, !c.history, w)
	etop := max(er-eh+1, 0)
	for i := 0; i < eh && etop+i < len(edit); i++ {
		f.rows[3+h+i] = plain("  "+edit[etop+i], w)
	}
	if !c.history {
		f.cursor = true
		f.curRow = 3 + h + er - etop
		f.curCol = ec + 2
	}
	f.rows[m.high-2] = plain(c.error, w)
	send := "^S send"
	if c.draft.Outbox != nil {
		send = "^S retry send"
	}
	f.rows[m.high-1] = plain(send+" · ^T stop reply", w)
	if c.confirmDiscard {
		f.rows[m.high-1] = plain("Discard local retry? y / Esc keeps it", w)
	}
	return f
}

// Keep words in the terminal's default foreground: the amber ramp is chrome,
// and its bright end is deliberately low-contrast on a light background.
func (m *model) chatHeading(label string, focused bool, w int) string {
	rule, color := "─", cliout.Dim
	if focused {
		rule, color = "━", cliout.Bright
	}
	text := plain(" "+label+" ", max(w-2, 0))
	tail := strings.Repeat(rule, max(w-2-textWidth(text), 0))
	if m.color {
		return color + strings.Repeat(rule, 2) + cliout.Reset + text + color + tail + cliout.Reset
	}
	return strings.Repeat(rule, 2) + text + tail
}
