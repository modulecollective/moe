// Package conversation owns the original MoE conversation and its journal
// checkpoints. It is independent of workflows and backend-native history.
package conversation

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"
)

const (
	Version            = 1
	MaxMessageBytes    = 64 << 10
	Accepted           = "accepted"
	Recovery           = "recovery"
	Selection          = "selection"
	Assistant          = "assistant"
	ToolCall           = "tool_call"
	ToolResult         = "tool_result"
	ActionIntent       = "action_intent"
	ActionOutcome      = "action_outcome"
	Compaction         = "compaction"
	SessionReplacement = "session_replacement"
	Status             = "status"
	Terminal           = "terminal"
)

var (
	ErrConflict       = errors.New("conversation: identity conflicts with recorded content")
	ErrSealed         = errors.New("conversation: turn is sealed")
	ErrNotFound       = errors.New("conversation: record not found")
	ErrInvalidInput   = errors.New("conversation: invalid input")
	ErrMalformed      = errors.New("conversation: malformed record")
	errIncompleteTurn = fmt.Errorf("%w: incomplete reply", ErrMalformed)
	idPattern         = regexp.MustCompile(`^[a-zA-Z0-9_-]{1,128}$`)
)

// Event sequence is dense and one-based within a turn. Time is evidence, not
// ordering authority. Payloads retain original messages and tool exchanges.
type Event struct {
	Version  int             `json:"version"`
	TurnID   string          `json:"turn_id"`
	Sequence uint64          `json:"sequence"`
	At       time.Time       `json:"at"`
	Kind     string          `json:"kind"`
	Payload  json.RawMessage `json:"payload"`
}

type OperatorMessage struct {
	RequestID  string `json:"request_id"`
	MessageID  string `json:"message_id"`
	Acceptance uint64 `json:"acceptance"`
	Text       string `json:"text"`
}

// RecoveryMessage is system evidence linked to a sealed original action. It
// never grants operator authority and is committed already sealed, not queued.
type RecoveryMessage struct {
	OperatorMessage
	OriginTurn string `json:"origin_turn"`
	Action     Action `json:"action"`
}

type AgentSelection struct {
	Backend   string `json:"backend"`
	Model     string `json:"model"`
	SessionID string `json:"session_id,omitempty"`
}

type Message struct {
	ID       string `json:"id"`
	Text     string `json:"text"`
	Partial  bool   `json:"partial,omitempty"`
	StreamID string `json:"stream_id,omitempty"`
}

type Call struct {
	ID        string          `json:"id"`
	Name      string          `json:"name"`
	Arguments json.RawMessage `json:"arguments"`
}

type Result struct {
	CallID  string          `json:"call_id"`
	Content json.RawMessage `json:"content"`
	Error   bool            `json:"error,omitempty"`
}

// Action payloads name the original user message explicitly. Arguments are
// validated by the selected domain writer before any effect is performed.
type Action struct {
	ID        string          `json:"id"`
	MessageID string          `json:"message_id"`
	Kind      string          `json:"kind"`
	Target    string          `json:"target"`
	Arguments json.RawMessage `json:"arguments"`
	Outcome   string          `json:"outcome,omitempty"`
	Reference string          `json:"reference,omitempty"`
	Detail    string          `json:"detail,omitempty"`
}

type Boundary struct {
	Reason    string `json:"reason"`
	SessionID string `json:"session_id,omitempty"`
}

type TurnStatus struct {
	State        string    `json:"state"`
	Detail       string    `json:"detail,omitempty"`
	RetryAt      time.Time `json:"retry_at,omitzero"`
	Backend      string    `json:"backend,omitempty"`
	Model        string    `json:"model,omitempty"`
	ReadFailures int       `json:"read_failures,omitempty"`
	WaitStarted  time.Time `json:"wait_started,omitzero"`
}

func decode(data []byte, dst any) error {
	if !utf8.Valid(data) {
		return fmt.Errorf("%w: JSON must be UTF-8", ErrInvalidInput)
	}
	d := json.NewDecoder(bytes.NewReader(data))
	d.DisallowUnknownFields()
	if err := d.Decode(dst); err != nil {
		return err
	}
	if err := d.Decode(new(any)); !errors.Is(err, io.EOF) {
		return fmt.Errorf("expected one JSON value")
	}
	return nil
}

func validateText(text string) error {
	if !utf8.ValidString(text) || strings.TrimSpace(text) == "" || len(text) > MaxMessageBytes {
		return fmt.Errorf("%w: message must contain UTF-8 text, at most %d bytes", ErrInvalidInput, MaxMessageBytes)
	}
	return nil
}

func (e Event) validate() error {
	if e.Version != Version || !idPattern.MatchString(e.TurnID) || e.Sequence == 0 || e.At.IsZero() || e.At.Location() != time.UTC {
		return fmt.Errorf("%w: event envelope", ErrMalformed)
	}
	var err error
	switch e.Kind {
	case Accepted:
		var p OperatorMessage
		err = decode(e.Payload, &p)
		if err == nil && (!idPattern.MatchString(p.RequestID) || !idPattern.MatchString(p.MessageID) || p.Acceptance == 0) {
			err = errors.New("operator identity")
		}
		if err == nil {
			err = validateText(p.Text)
		}
	case Recovery:
		var p RecoveryMessage
		err = decode(e.Payload, &p)
		if err == nil && (!idPattern.MatchString(p.RequestID) || !idPattern.MatchString(p.MessageID) || p.Acceptance == 0 || !idPattern.MatchString(p.OriginTurn) || p.OriginTurn == e.TurnID) {
			err = errors.New("recovery identity")
		}
		if err == nil {
			err = validateText(p.Text)
		}
		if err == nil {
			body, marshalErr := json.Marshal(p.Action)
			if marshalErr != nil {
				return marshalErr
			}
			action := e
			action.Kind, action.Payload = ActionOutcome, body
			err = action.validate()
		}
	case Selection:
		var p AgentSelection
		err = decode(e.Payload, &p)
		if err == nil && (p.Backend == "" || p.Model == "") {
			err = errors.New("agent selection")
		}
	case Assistant:
		var p Message
		err = decode(e.Payload, &p)
		if err == nil && (!idPattern.MatchString(p.ID) || !utf8.ValidString(p.Text) || (p.StreamID != "" && !idPattern.MatchString(p.StreamID))) {
			err = errors.New("assistant message")
		}
	case ToolCall:
		var p Call
		err = decode(e.Payload, &p)
		if err == nil && (!idPattern.MatchString(p.ID) || p.Name == "" || !json.Valid(p.Arguments)) {
			err = errors.New("tool call")
		}
	case ToolResult:
		var p Result
		err = decode(e.Payload, &p)
		if err == nil && (!idPattern.MatchString(p.CallID) || !json.Valid(p.Content)) {
			err = errors.New("tool result")
		}
	case ActionIntent, ActionOutcome:
		var p Action
		err = decode(e.Payload, &p)
		if err == nil && (!idPattern.MatchString(p.ID) || !idPattern.MatchString(p.MessageID) || p.Kind == "" || p.Target == "" || !json.Valid(p.Arguments)) {
			err = errors.New("action identity")
		}
		if err == nil && ((e.Kind == ActionIntent && (p.Outcome != "" || p.Reference != "" || p.Detail != "")) || (e.Kind == ActionOutcome && p.Outcome == "")) {
			err = errors.New("action outcome")
		}
	case Compaction, SessionReplacement:
		var p Boundary
		err = decode(e.Payload, &p)
		if err == nil && strings.TrimSpace(p.Reason) == "" {
			err = errors.New("session boundary")
		}
	case Status, Terminal:
		var p TurnStatus
		err = decode(e.Payload, &p)
		if err == nil && p.ReadFailures < 0 {
			err = errors.New("negative quota read failure count")
		}
		if err == nil {
			if e.Kind == Terminal {
				switch p.State {
				case "completed", "interrupted", "failed", "cancelled":
				default:
					err = errors.New("terminal status")
				}
			} else {
				switch p.State {
				case "waiting", "replying", "compacting":
				default:
					err = errors.New("live status")
				}
			}
		}
	default:
		err = errors.New("unknown event kind")
	}
	if err != nil {
		return fmt.Errorf("%w: %s: %v", ErrMalformed, e.Kind, err)
	}
	return nil
}

// NewEvent validates a complete boundary before it can enter the local spool.
func NewEvent(turnID string, sequence uint64, at time.Time, kind string, payload any) (Event, error) {
	body, err := json.Marshal(payload)
	if err != nil {
		return Event{}, err
	}
	e := Event{Version: Version, TurnID: turnID, Sequence: sequence, At: at.UTC(), Kind: kind, Payload: body}
	return e, e.validate()
}

func validateEvents(events []Event) error {
	if len(events) == 0 {
		return fmt.Errorf("%w: empty turn", ErrMalformed)
	}
	if events[0].Kind == Recovery && (len(events) != 2 || events[1].Kind != Terminal) {
		return fmt.Errorf("%w: recovery evidence must be sealed atomically", ErrMalformed)
	}
	var operator OperatorMessage
	calls := map[string]bool{}
	results := map[string]bool{}
	messages := map[string]bool{}
	streamText := map[string]string{}
	streamFinal := map[string]bool{}
	actions := map[string]Action{}
	outcomes := map[string]bool{}
	for i, e := range events {
		if err := e.validate(); err != nil {
			return err
		}
		if e.TurnID != events[0].TurnID || e.Sequence != uint64(i+1) || (e.Kind == Accepted || e.Kind == Recovery) != (i == 0) {
			return fmt.Errorf("%w: turn sequence", ErrMalformed)
		}
		if i > 0 && events[i-1].Kind == Terminal {
			return ErrSealed
		}
		switch e.Kind {
		case Accepted:
			_ = json.Unmarshal(e.Payload, &operator)
		case Assistant:
			var p Message
			_ = json.Unmarshal(e.Payload, &p)
			if messages[p.ID] {
				return fmt.Errorf("%w: repeated message %s", ErrConflict, p.ID)
			}
			messages[p.ID] = true
			if p.StreamID != "" {
				if streamFinal[p.StreamID] {
					return fmt.Errorf("%w: text after completed stream", ErrMalformed)
				}
				if p.Partial {
					streamText[p.StreamID] += p.Text
				} else {
					if !strings.HasPrefix(p.Text, streamText[p.StreamID]) {
						return fmt.Errorf("%w: completed text differs from retained partials", ErrMalformed)
					}
					streamFinal[p.StreamID] = true
				}
			}
		case ToolCall:
			var p Call
			_ = json.Unmarshal(e.Payload, &p)
			if calls[p.ID] {
				return fmt.Errorf("%w: repeated call %s", ErrConflict, p.ID)
			}
			calls[p.ID] = true
		case ToolResult:
			var p Result
			_ = json.Unmarshal(e.Payload, &p)
			if !calls[p.CallID] || results[p.CallID] {
				return fmt.Errorf("%w: unmatched result %s", ErrMalformed, p.CallID)
			}
			results[p.CallID] = true
		case ActionIntent, ActionOutcome:
			var p Action
			_ = json.Unmarshal(e.Payload, &p)
			if p.MessageID != operator.MessageID {
				return fmt.Errorf("%w: action origin", ErrMalformed)
			}
			if e.Kind == ActionIntent {
				if _, exists := actions[p.ID]; exists {
					return fmt.Errorf("%w: repeated action %s", ErrConflict, p.ID)
				}
				actions[p.ID] = p
			} else {
				prior, exists := actions[p.ID]
				original := p
				original.Outcome, original.Reference, original.Detail = "", "", ""
				if !exists || !sameJSON(prior, original) || outcomes[p.ID] {
					return fmt.Errorf("%w: unmatched outcome %s", ErrMalformed, p.ID)
				}
				outcomes[p.ID] = true
			}
		case Terminal:
			var p TurnStatus
			_ = json.Unmarshal(e.Payload, &p)
			if events[0].Kind == Recovery && p.State != "completed" {
				return fmt.Errorf("%w: linked recovery must be completed evidence", ErrMalformed)
			}
			if p.State == "completed" {
				if len(calls) != len(results) {
					return fmt.Errorf("%w: missing tool result", errIncompleteTurn)
				}
				for id := range streamText {
					if !streamFinal[id] {
						return fmt.Errorf("%w: unfinished text stream", errIncompleteTurn)
					}
				}
			}
		}
	}
	return nil
}

func sameJSON(a, b any) bool {
	left, le := json.Marshal(a)
	right, re := json.Marshal(b)
	return le == nil && re == nil && bytes.Equal(left, right)
}

// A waiting admission is not a spent turn. Native selection is recorded only
// after admission; any model/tool/action evidence means execution did begin.
func executionStarted(events []Event) bool {
	for _, e := range events {
		switch e.Kind {
		case Selection, Assistant, ToolCall, ToolResult, ActionIntent, ActionOutcome, Compaction, SessionReplacement:
			return true
		case Status:
			var p TurnStatus
			_ = json.Unmarshal(e.Payload, &p)
			if p.State != "waiting" {
				return true
			}
		}
	}
	return false
}
