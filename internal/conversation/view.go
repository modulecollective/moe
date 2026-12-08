package conversation

import (
	"bytes"
	"encoding/json"
	"errors"
	"strings"
	"time"
	"unicode"
)

// viewEvent is a bounded presentation of one original event, never a replacement
// for it. Excerpted text names its original sequence for EventChunk retrieval.
// It carries no executable markup or terminal control bytes.
type viewEvent struct {
	Sequence      uint64    `json:"sequence"`
	At            time.Time `json:"at"`
	Kind          string    `json:"kind"`
	MessageID     string    `json:"message_id,omitempty"`
	StreamID      string    `json:"stream_id,omitempty"`
	Partial       bool      `json:"partial,omitempty"`
	Text          string    `json:"text,omitempty"`
	Summary       string    `json:"summary,omitempty"`
	Detail        string    `json:"detail,omitempty"`
	Reference     string    `json:"reference,omitempty"`
	State         string    `json:"state,omitempty"`
	Backend       string    `json:"backend,omitempty"`
	Model         string    `json:"model,omitempty"`
	RetryAt       time.Time `json:"retry_at,omitzero"`
	OriginalBytes int       `json:"original_bytes"`
	Excerpted     bool      `json:"excerpted,omitempty"`
}
type ViewPage struct {
	Reference  Reference   `json:"reference"`
	Events     []viewEvent `json:"events"`
	More       bool        `json:"more"`
	Sealed     bool        `json:"sealed"`
	EventCount int         `json:"event_count"`
	// OpenStreams holds, for each assistant stream still open after this
	// page's last event, its text so far (control bytes made visible). A
	// stream past the text excerpt limit is left out; its reader keeps the
	// plain deltas. Empty once every stream in the page has completed.
	OpenStreams map[string]string `json:"open_streams,omitempty"`
}

// visibleText makes control bytes visible while retaining line breaks and tabs.
// The archive retains the original bytes; neither view may interpret them.
func visibleText(text string) string {
	var b strings.Builder
	for _, r := range text {
		switch {
		case r == '\n' || r == '\t':
			b.WriteRune(r)
		case r < 0x20:
			b.WriteByte('^')
			b.WriteRune(r + '@')
		case r == 0x7f:
			b.WriteString("^?")
		case unicode.IsControl(r):
			b.WriteRune('\uFFFD')
		default:
			b.WriteRune(r)
		}
	}
	return b.String()
}

func presentEvent(e Event) viewEvent {
	raw, _ := json.Marshal(e)
	v := viewEvent{Sequence: e.Sequence, At: e.At, Kind: e.Kind, OriginalBytes: len(raw)}
	var detail bytes.Buffer
	if len(e.Payload) <= 8<<10 && json.Indent(&detail, e.Payload, "", "  ") == nil {
		v.Detail = detail.String()
	} else {
		v.Detail = string(e.Payload)
	}
	switch e.Kind {
	case Accepted:
		var p OperatorMessage
		_ = json.Unmarshal(e.Payload, &p)
		v.Text, v.MessageID, v.Detail = p.Text, p.MessageID, ""
	case Assistant:
		var p Message
		_ = json.Unmarshal(e.Payload, &p)
		v.Text, v.MessageID, v.StreamID, v.Partial, v.Detail = p.Text, p.ID, p.StreamID, p.Partial, ""
	case Recovery:
		var p RecoveryMessage
		_ = json.Unmarshal(e.Payload, &p)
		v.Summary, v.Reference, v.State = p.Action.Kind, p.Action.Reference, p.Action.Outcome
	case Selection:
		var p AgentSelection
		_ = json.Unmarshal(e.Payload, &p)
		v.Backend, v.Model, v.Detail = p.Backend, p.Model, ""
	case Status, Terminal:
		var p TurnStatus
		_ = json.Unmarshal(e.Payload, &p)
		v.State, v.Detail, v.Backend, v.Model, v.RetryAt = p.State, p.Detail, p.Backend, p.Model, p.RetryAt
	case ActionIntent, ActionOutcome:
		var p Action
		_ = json.Unmarshal(e.Payload, &p)
		v.Summary, v.State, v.Reference = p.Kind, p.Outcome, p.Reference
		if v.Reference == "" {
			v.Reference = p.Target
		}
	case ToolCall:
		var p Call
		_ = json.Unmarshal(e.Payload, &p)
		v.MessageID, v.Summary = p.ID, p.Name
	case ToolResult:
		var p Result
		_ = json.Unmarshal(e.Payload, &p)
		v.MessageID, v.Summary = p.CallID, "Tool output"
		if p.Error {
			v.State = "failed"
		}
	case Compaction:
		v.Summary = "Context compacted"
	case SessionReplacement:
		v.Summary = "Session replaced"
	}
	for _, field := range []*string{&v.Text, &v.Detail, &v.Summary, &v.Reference, &v.Backend, &v.Model} {
		limit := 1024
		if field == &v.Text {
			limit = 48 << 10
		}
		if field == &v.Detail {
			limit = 8 << 10
		}
		visible := visibleText(*field)
		prefix := utf8Prefix(visible, limit)
		if len(prefix) != len(visible) {
			v.Excerpted = true
		}
		*field = prefix
	}
	return v
}

func viewEvents(turn Turn, q EventsRequest) (ViewPage, error) {
	if q.Limit < 1 || q.Limit > 100 {
		return ViewPage{}, errors.New("conversation: view page size must be 1..100")
	}
	if q.After > uint64(len(turn.Events)) {
		return ViewPage{}, ErrConflict
	}
	page := ViewPage{Reference: turn.Reference, Events: []viewEvent{}, Sealed: turn.Sealed(), EventCount: len(turn.Events)}
	size := 0
	for i := int(q.After); i < len(turn.Events) && len(page.Events) < q.Limit; i++ {
		v := presentEvent(turn.Events[i])
		n := len(v.Text) + len(v.Detail) + len(v.Summary) + len(v.Reference) + len(v.Backend) + len(v.Model)
		if size+n > 64<<10 && len(page.Events) > 0 {
			break
		}
		size += n
		page.Events = append(page.Events, v)
	}
	page.More = int(q.After)+len(page.Events) < len(turn.Events)
	page.OpenStreams = openStreams(turn.Events[:int(q.After)+len(page.Events)])
	return page, nil
}

// openStreams folds the partial deltas of every stream that has not
// completed within events into its text so far.
func openStreams(events []Event) map[string]string {
	var open map[string]*strings.Builder
	closed := map[string]bool{}
	for _, e := range events {
		if e.Kind != Assistant {
			continue
		}
		var p Message
		if json.Unmarshal(e.Payload, &p) != nil || p.StreamID == "" {
			continue
		}
		if !p.Partial {
			closed[p.StreamID] = true
			delete(open, p.StreamID)
			continue
		}
		if closed[p.StreamID] {
			continue
		}
		if open == nil {
			open = map[string]*strings.Builder{}
		}
		b := open[p.StreamID]
		if b == nil {
			b = &strings.Builder{}
			open[p.StreamID] = b
		}
		b.WriteString(p.Text)
	}
	var out map[string]string
	for id, b := range open {
		if b.Len() > 48<<10 {
			continue
		}
		if out == nil {
			out = map[string]string{}
		}
		out[id] = visibleText(b.String())
	}
	return out
}

func (s *Store) View(q EventsRequest) (ViewPage, error) {
	turn, err := s.Read(q.TurnID)
	if err != nil {
		return ViewPage{}, err
	}
	return viewEvents(turn, q)
}
func (c *Coordinator) View(q EventsRequest) (ViewPage, error) {
	turn, err := c.Read(q.TurnID)
	if err != nil {
		return ViewPage{}, err
	}
	return viewEvents(turn, q)
}
