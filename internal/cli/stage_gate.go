package cli

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"unicode/utf8"
)

var errNoStageGate = errors.New("no gate")

// stageGate contains the validated fields from one canvas's first Gate.
type stageGate struct {
	Status   string
	Ship     string
	Serves   string
	Chores   []string
	Escalate bool
	Reason   string
}

func parseStageGate(body, stage, file string) (stageGate, error) {
	section, present := parseTestCanvasSections(body)["Gate"]
	if !present {
		return stageGate{}, errNoStageGate
	}
	payload, ok := stageGateJSON(section)
	if !ok {
		return stageGate{}, errors.New("gate needs a nonempty, closed JSON fence")
	}
	if !utf8.Valid(payload) || !json.Valid(payload) {
		return stageGate{}, errors.New("invalid gate JSON")
	}
	dec := json.NewDecoder(bytes.NewReader(payload))
	token, err := dec.Token()
	if err != nil || token != json.Delim('{') {
		return stageGate{}, errors.New("gate must be a JSON object")
	}

	var gate stageGate
	seen := make(map[string]bool)
	for dec.More() {
		// The valid JSON object guarantees a string key here.
		token, _ := dec.Token()
		key := token.(string)
		if seen[key] {
			return stageGate{}, fmt.Errorf("duplicate gate field %q", key)
		}
		seen[key] = true
		switch {
		case key == "status":
			err = decodeGateValue(dec, &gate.Status)
		case key == "ship" && stage == "build" && file == "test.md":
			err = decodeGateValue(dec, &gate.Ship)
			if err == nil && gate.Ship != "none" {
				err = fmt.Errorf("invalid ship verdict %q", gate.Ship)
			}
		case key == "serves" && stage == "review":
			err = decodeGateValue(dec, &gate.Serves)
		case key == "chores" && stage == "review":
			var chores []*string
			err = decodeGateValue(dec, &chores)
			for _, name := range chores {
				if name == nil {
					err = errors.New("chore name cannot be null")
					break
				}
				gate.Chores = append(gate.Chores, *name)
			}
		case key == "escalate" && stage == "review":
			err = decodeGateValue(dec, &gate.Escalate)
		case key == "reason" && stage == "review":
			err = decodeGateValue(dec, &gate.Reason)
		default:
			return stageGate{}, fmt.Errorf("unknown gate field %q", key)
		}
		if err != nil {
			return stageGate{}, fmt.Errorf("gate field %q: %w", key, err)
		}
	}

	switch gate.Status {
	case "ready", "blocked", "close":
		return gate, nil
	default:
		return stageGate{}, fmt.Errorf("invalid gate status %q", gate.Status)
	}
}

func decodeGateValue[T any](dec *json.Decoder, dst *T) error {
	var value *T
	if err := dec.Decode(&value); err != nil {
		return err
	}
	if value == nil {
		return errors.New("cannot be null")
	}
	*dst = *value
	return nil
}

// stageGateJSON extracts the first closed JSON fence in the Gate section.
// The reset uses the fence's location regardless of what its JSON says.
func stageGateJSON(section string) ([]byte, bool) {
	inJSONFence := false
	var fenced strings.Builder
	for ln := range strings.SplitSeq(section, "\n") {
		s := strings.TrimSpace(ln)
		if !inJSONFence {
			if s == "```json" {
				inJSONFence = true
			}
			continue
		}
		if s == "```" {
			if strings.TrimSpace(fenced.String()) == "" {
				return nil, false
			}
			return []byte(fenced.String()), true
		}
		fenced.WriteString(ln)
		fenced.WriteByte('\n')
	}
	return nil, false
}
