package conversation

import (
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"
	"unicode/utf8"
)

type SearchRequest struct {
	Before    uint64 `json:"before"`
	Limit     int    `json:"limit"`
	Day       string `json:"day,omitempty"`
	TurnID    string `json:"turn_id,omitempty"`
	MessageID string `json:"message_id,omitempty"`
	Text      string `json:"text,omitempty"`
}

type SearchHit struct {
	Reference  Reference `json:"reference"`
	Sequence   uint64    `json:"sequence"`
	Kind       string    `json:"kind"`
	Excerpt    string    `json:"excerpt"`
	Excerpted  bool      `json:"excerpted"`
	EventCount int       `json:"event_count"`
}

type SearchPage struct {
	Hits   []SearchHit `json:"hits"`
	Before uint64      `json:"before"` // exclusive cursor for the next older scan
}

// Search returns one hit per matching turn, pointing to its first matching
// original event. It scans at most 100 chunks per call and exposes the unscanned
// suffix through Before, including pages with no hits. IDs/sequences, not dates,
// order results. Search normalizes whitespace only for comparison, never storage.
func (s *Store) Search(q SearchRequest) (SearchPage, error) {
	if q.Limit < 1 || q.Limit > 100 {
		return SearchPage{}, fmt.Errorf("%w: search page size must be 1..100", ErrInvalidInput)
	}
	if q.Day != "" {
		if _, err := time.Parse("2006-01-02", q.Day); err != nil {
			return SearchPage{}, fmt.Errorf("%w: search day must be UTC YYYY-MM-DD", ErrInvalidInput)
		}
	}
	head, state, err := s.snapshot()
	if err != nil {
		return SearchPage{}, err
	}
	end := len(state.Turns)
	if q.Before != 0 && q.Before <= uint64(end) {
		end = int(q.Before - 1)
	}
	result := SearchPage{Hits: []SearchHit{}}
	needle := searchText(q.Text)
	scanned := 0
	for i := end - 1; i >= 0; i-- {
		ref := state.Turns[i]
		if i > 0 {
			result.Before = ref.Sequence
		} else {
			result.Before = 0
		}
		if (q.Day != "" && ref.Day != q.Day) || (q.TurnID != "" && ref.ID != q.TurnID) {
			continue
		}
		turn, err := readTurn(s.Root, head, ref)
		if err != nil {
			return SearchPage{}, err
		}
		scanned++
		for _, e := range turn.Events {
			var value any
			if err := json.Unmarshal(e.Payload, &value); err != nil {
				return SearchPage{}, err
			}
			values := jsonStrings(value)
			if q.MessageID != "" {
				matched := false
				for _, id := range eventIDs(e) {
					if id == q.MessageID {
						matched = true
						break
					}
				}
				if !matched {
					continue
				}
			}
			text := strings.Join(values, "\n")
			if !strings.Contains(searchText(text), needle) {
				continue
			}
			excerpt := utf8Prefix(text, 512)
			result.Hits = append(result.Hits, SearchHit{Reference: ref, Sequence: e.Sequence, Kind: e.Kind, Excerpt: excerpt, Excerpted: len(excerpt) < len(text), EventCount: len(turn.Events)})
			break
		}
		if len(result.Hits) >= q.Limit || scanned >= 100 {
			return result, nil
		}
	}
	result.Before = 0
	return result, nil
}

func searchText(text string) string { return strings.ToLower(strings.Join(strings.Fields(text), " ")) }

func jsonStrings(value any) []string {
	switch v := value.(type) {
	case string:
		return []string{v}
	case []any:
		var out []string
		for _, item := range v {
			out = append(out, jsonStrings(item)...)
		}
		return out
	case map[string]any:
		keys := make([]string, 0, len(v))
		for key := range v {
			keys = append(keys, key)
		}
		sort.Strings(keys)
		var out []string
		for _, key := range keys {
			out = append(out, jsonStrings(v[key])...)
		}
		return out
	}
	return nil
}

func utf8Prefix(text string, limit int) string {
	if len(text) <= limit {
		return text
	}
	end := limit
	for end > 0 && !utf8.RuneStart(text[end]) {
		end--
	}
	return text[:end]
}

type Bootstrap struct {
	Current       OperatorMessage `json:"current"`
	History       string          `json:"history"`
	Turns         int             `json:"turns"`
	OmittedEvents int             `json:"omitted_events"`
	References    []string        `json:"references"`
}

// Bootstrap uses original event payloads, never a rolling summary or translated
// native history. The recent history budget is 64 KiB for at most 20 completed
// turns; the current message is separate and is always supplied whole. Excerpts
// explicitly name the original turn/event so tools can recover the omitted bytes.
func (s *Store) Bootstrap(currentID string) (Bootstrap, error) {
	head, state, err := s.snapshot()
	if err != nil {
		return Bootstrap{}, err
	}
	currentIndex := -1
	for i, r := range state.Turns {
		if r.ID == currentID {
			currentIndex = i
			break
		}
	}
	if currentIndex < 0 {
		return Bootstrap{}, ErrNotFound
	}
	current, err := readTurn(s.Root, head, state.Turns[currentIndex])
	if err != nil {
		return Bootstrap{}, err
	}
	var result Bootstrap
	if err := json.Unmarshal(current.Events[0].Payload, &result.Current); err != nil {
		return Bootstrap{}, err
	}
	var turns []Turn
	sequences := map[string]uint64{}
	for _, ref := range state.Turns {
		sequences[ref.ID] = ref.Sequence
	}
	for i := len(state.Turns) - 1; i >= 0 && len(turns) < 20; i-- {
		ref := state.Turns[i]
		if i == currentIndex || (i > currentIndex && ref.Kind != Recovery) {
			continue
		}
		turn, err := readTurn(s.Root, head, state.Turns[i])
		if err != nil {
			return Bootstrap{}, err
		}
		if !turn.Sealed() {
			continue
		}
		if ref.Kind == Recovery {
			var link RecoveryMessage
			_ = json.Unmarshal(turn.Events[0].Payload, &link)
			// Recovery may be appended after an already-queued user message.
			// Include evidence about its predecessors, never a future request.
			if sequences[link.OriginTurn] == 0 || sequences[link.OriginTurn] >= current.Reference.Sequence {
				continue
			}
		}
		var status TurnStatus
		if err := json.Unmarshal(turn.Events[len(turn.Events)-1].Payload, &status); err != nil {
			return Bootstrap{}, err
		}
		if status.State == "completed" {
			turns = append(turns, turn)
		}
	}
	const budget = 64 << 10
	var blocks []string
	used := 0
	// Spend the window newest-first, then restore chronological event order.
	for _, turn := range turns {
		var block []string
		for i := len(turn.Events) - 1; i >= 0; i-- {
			e := turn.Events[i]
			header := fmt.Sprintf("[Original turn %s event %d kind %s; read by turn/event reference]\n", turn.Reference.ID, e.Sequence, e.Kind)
			line := header + string(e.Payload) + "\n"
			if len(line) > budget-used {
				header = fmt.Sprintf("[EXCERPT original turn %s event %d kind %s; full original %d bytes; read by turn/event reference]\n", turn.Reference.ID, e.Sequence, e.Kind, len(e.Payload))
				room := min(2048, budget-used-len(header)-1)
				if room <= 0 {
					result.OmittedEvents++
					continue
				}
				line = header + utf8Prefix(string(e.Payload), room) + "\n"
			}
			if len(line) > budget-used {
				return Bootstrap{}, errors.New("conversation: bootstrap budget accounting")
			}
			block = append(block, line)
			used += len(line)
		}
		if len(block) > 0 {
			var ordered strings.Builder
			for i := len(block) - 1; i >= 0; i-- {
				ordered.WriteString(block[i])
			}
			blocks = append(blocks, ordered.String())
		}
	}
	var history strings.Builder
	for i := len(blocks) - 1; i >= 0; i-- {
		history.WriteString(blocks[i])
	}
	result.History, result.Turns = history.String(), len(turns)
	for i := len(turns) - 1; i >= 0; i-- {
		result.References = append(result.References, turns[i].Reference.ID)
	}
	return result, nil
}

func eventIDs(e Event) []string {
	switch e.Kind {
	case Accepted:
		var p OperatorMessage
		_ = json.Unmarshal(e.Payload, &p)
		return []string{p.MessageID, p.RequestID}
	case Recovery:
		var p RecoveryMessage
		_ = json.Unmarshal(e.Payload, &p)
		return []string{p.MessageID, p.RequestID, p.OriginTurn, p.Action.ID, p.Action.MessageID}
	case Assistant:
		var p Message
		_ = json.Unmarshal(e.Payload, &p)
		return []string{p.ID}
	case ToolCall:
		var p Call
		_ = json.Unmarshal(e.Payload, &p)
		return []string{p.ID}
	case ToolResult:
		var p Result
		_ = json.Unmarshal(e.Payload, &p)
		return []string{p.CallID}
	case ActionIntent, ActionOutcome:
		var p Action
		_ = json.Unmarshal(e.Payload, &p)
		return []string{p.ID, p.MessageID}
	}
	return nil
}
