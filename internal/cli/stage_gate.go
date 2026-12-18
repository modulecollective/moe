package cli

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/modulecollective/moe/internal/rundiff"
)

var errNoStageGate = errors.New("no gate")

// stageGate contains the validated fields from one canvas's first Gate.
type stageGate struct {
	Status      string
	Ship        string
	Serves      string
	Chores      []string
	Escalate    bool
	Reason      string
	ReviewFiles []rundiff.ReviewFile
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
		case key == "review_files" && (stage == "design" && file == "" || stage == "build" && file == "code.md" || stage == "review" && file == ""):
			var entries []json.RawMessage
			err = decodeGateValue(dec, &entries)
			gate.ReviewFiles = make([]rundiff.ReviewFile, 0, len(entries))
			for _, entry := range entries {
				if err != nil {
					break
				}
				var f rundiff.ReviewFile
				f, err = parseReviewFile(entry)
				gate.ReviewFiles = append(gate.ReviewFiles, f)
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

func parseReviewFile(raw json.RawMessage) (rundiff.ReviewFile, error) {
	var f rundiff.ReviewFile
	dec := json.NewDecoder(bytes.NewReader(raw))
	if token, err := dec.Token(); err != nil || token != json.Delim('{') {
		return f, errors.New("review file must be an object")
	}
	seen := map[string]bool{}
	for dec.More() {
		token, _ := dec.Token()
		key := token.(string)
		if seen[key] {
			return f, fmt.Errorf("duplicate review file field %q", key)
		}
		seen[key] = true
		var field *string
		switch key {
		case "path":
			field = &f.Path
		case "reason":
			field = &f.Reason
		default:
			return f, fmt.Errorf("unknown review file field %q", key)
		}
		if err := decodeGateValue(dec, field); err != nil {
			return f, fmt.Errorf("review file %s: %w", key, err)
		}
	}
	if strings.TrimSpace(f.Path) == "" || !rundiff.ValidPath(f.Path) {
		return f, errors.New("review file path must be a repository-relative filename")
	}
	if strings.TrimSpace(f.Reason) == "" || utf8.RuneCountInString(f.Reason) > 240 ||
		strings.ContainsFunc(f.Reason, func(r rune) bool { return unicode.IsControl(r) || r == 0x2028 || r == 0x2029 }) {
		return f, errors.New("review file reason must be one nonblank line of at most 240 characters")
	}
	return f, nil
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
	payload, _, _, ok := stageGateFence(section)
	return payload, ok
}

// stageGateFence is stageGateJSON with the fence's place: the zero-based
// lines of its opening and closing markers within section.
func stageGateFence(section string) (payload []byte, open, end int, ok bool) {
	inJSONFence := false
	var fenced strings.Builder
	i := -1
	for ln := range strings.SplitSeq(section, "\n") {
		i++
		s := strings.TrimSpace(ln)
		if !inJSONFence {
			if s == "```json" {
				inJSONFence = true
				open = i
			}
			continue
		}
		if s == "```" {
			if strings.TrimSpace(fenced.String()) == "" {
				return nil, 0, 0, false
			}
			return []byte(fenced.String()), open, i, true
		}
		fenced.WriteString(ln)
		fenced.WriteByte('\n')
	}
	return nil, 0, 0, false
}

// stageGateLines is the 1-based inclusive source range of the gate fence
// parseStageGate reads in a canvas body: the first `## Gate` section's
// first closed JSON fence, markers included, as the canvas renders that
// block's data-lines. ok is false when there is none.
func stageGateLines(body string) (start, end int, ok bool) {
	lines := strings.Split(body, "\n")
	for i, ln := range lines {
		title, heading := strings.CutPrefix(ln, "## ")
		if !heading || strings.TrimSpace(title) != "Gate" {
			continue
		}
		// The section runs to the next `## ` line, as
		// parseTestCanvasSections reads it.
		rest := lines[i+1:]
		for j, l := range rest {
			if strings.HasPrefix(l, "## ") {
				rest = rest[:j]
				break
			}
		}
		_, open, close, found := stageGateFence(strings.Join(rest, "\n"))
		if !found {
			return 0, 0, false
		}
		return i + 2 + open, i + 2 + close, true
	}
	return 0, 0, false
}
