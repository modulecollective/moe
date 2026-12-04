package cli

import (
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"github.com/modulecollective/moe/internal/journal"
	"github.com/modulecollective/moe/internal/run"
)

// designStageGate requires an explicit ready judgment. The template's
// headings guide authorship; they are not a mandatory section schema.
func designStageGate(root string, md *run.Metadata) (bool, error) {
	body, err := os.ReadFile(filepath.Join(root, run.ContentPath(md.Project, md.ID, "design")))
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	status, ok := stageGateStatus(string(body))
	return ok && status == "ready", nil
}

// reviewStageGate checks the committed review canvas before advancing
// or withdrawing a spent-review question. It refuses when the canvas
// left the JSON gate anything but "ready", or — for canvases carrying
// the newer skeleton — left "## Followups filed" on its seeded
// placeholder. That section is the audit trail forcing every
// non-blocking finding to a deliberate disposition (filed, or an
// explicit "None"); leaving it unfilled is the omission failure this
// gate exists to catch.
//
// The heading-presence guard preserves legacy behavior: an in-flight
// run whose review canvas predates the section has no heading, so the
// check is skipped and only the ready-status test applies.
func reviewStageGate(root string, md *run.Metadata) (bool, error) {
	_, ready, err := committedReviewGate(root, md)
	return ready, err
}

func committedReviewGate(root string, md *run.Metadata) (reviewGateExtras, bool, error) {
	body, exists, err := journal.Read(root, run.ContentPath(md.Project, md.ID, "review"))
	if err != nil || !exists {
		return reviewGateExtras{}, false, err
	}
	canvas := string(body)
	status, ok := stageGateStatus(canvas)
	if !ok || status != "ready" {
		return reviewGateExtras{}, false, nil
	}
	sections := parseTestCanvasSections(canvas)
	if followups, present := sections["Followups filed"]; present && !testSectionFilled(followups) {
		return reviewGateExtras{}, false, nil
	}
	extras, problem := validatedReviewExtras(root, md, canvas)
	return extras, problem == "", nil
}

// testGateShipNone reports whether the run's build test.md declares, on
// a ready gate, that the run deliberately ships no project-repo change
// — `{"status":"ready","ship":"none"}`. Push reads it to route a
// bureaucracy-only run (a knowledge topic, canvas prose, twin feedback)
// into close instead of refusing "nothing to push".
//
// `ship` is orthogonal to `status`: it names the terminal action, not
// the verification verdict, so it's only honoured on a ready gate — a
// blocked gate keeps its existing meaning whatever else the fence
// carries. Absent, empty, or any other value means today's behaviour,
// and the status-only parsers ignore the field entirely.
//
// The declaration is read from test.md alone — the owning file, never a
// concatenation of the build canvases — after the layout check refuses
// an ambiguous document. The build entry reset drops `ship` with
// `ready`, so a stale declaration cannot outlive a resumed build.
//
// Every read failure — missing canvas, ambiguous layout, unparsable
// fence, malformed JSON — reports false. This is a permission to do
// something destructive (close deletes the sandbox clone), so absence
// of the signal must never read as presence.
func testGateShipNone(root string, md *run.Metadata) bool {
	if _, err := run.Canvases(root, md.Project, md.ID, "build"); err != nil {
		return false
	}
	body, err := os.ReadFile(filepath.Join(root, run.ContentFilePath(md.Project, md.ID, "build", "test.md")))
	if err != nil {
		return false
	}
	payload, ok := stageGateJSON(string(body))
	if !ok {
		return false
	}
	var p struct {
		Status string `json:"status"`
		Ship   string `json:"ship"`
	}
	if err := json.Unmarshal(payload, &p); err != nil {
		return false
	}
	return p.Status == "ready" && p.Ship == "none"
}

// parseTestCanvasSections splits a markdown canvas keyed by `## ` H2
// headings into title → body strings. Bodies retain their interior
// newlines but lose the heading line itself. Used by the review gate
// and the directory-form canvas gate; kept here so it's testable in
// isolation.
//
// First occurrence of a heading wins. The split has no fence
// awareness, so a canvas that quotes the seeded skeleton as captured
// evidence — a ```-fenced block carrying its own `## Gate` and
// {"status":"blocked"} — would otherwise have the quote override the
// real gate at the top and read as blocked. Both skeletons seed the
// load-bearing headings first and agents fill them in place, so the
// earliest occurrence is structurally the real one; quoted skeletons
// only ever appear inside later evidence bodies. The pulse skeleton
// is the one consumer that seeds `## Gate` last; a quoted heading
// ahead of it would bind the quote, but the skeleton's gate
// placeholder is unfenced, so a misbind reads as unfilled and pulse's
// auto-close fails closed — the run lingers. Fence grammar over
// agent-authored nested quoting was considered and rejected: neither
// strict CommonMark nor a naive toggle parses both the observed
// 3-inside-3-backtick evidence and well-formed 4-backtick quoting.
func parseTestCanvasSections(body string) map[string]string {
	out := map[string]string{}
	lines := strings.Split(body, "\n")
	currentTitle := ""
	var currentBody strings.Builder
	flush := func() {
		if _, seen := out[currentTitle]; currentTitle != "" && !seen {
			out[currentTitle] = currentBody.String()
		}
		currentBody.Reset()
	}
	for _, ln := range lines {
		trimmed := strings.TrimPrefix(ln, "## ")
		if trimmed != ln {
			flush()
			currentTitle = strings.TrimSpace(trimmed)
			continue
		}
		if currentTitle == "" {
			continue
		}
		currentBody.WriteString(ln)
		currentBody.WriteByte('\n')
	}
	flush()
	return out
}

// stageGateJSON extracts the raw JSON payload from a canvas's `## Gate`
// section's ```json fence. Returns (payload, true) when the fence is
// present and closed with non-blank content; (nil, false) otherwise.
// The section/fence grammar is shared across the review/test advance
// gates and review's chore and intent keys; each caller unmarshals the bytes
// into its own shape.
func stageGateJSON(body string) ([]byte, bool) {
	sections := parseTestCanvasSections(body)
	gate := sections["Gate"]
	lines := strings.Split(gate, "\n")
	inJSONFence := false
	var fenced strings.Builder
	for _, ln := range lines {
		s := strings.TrimSpace(ln)
		if !inJSONFence {
			if s == "```json" {
				inJSONFence = true
			}
			continue
		}
		if s == "```" {
			payload := fenced.String()
			if strings.TrimSpace(payload) == "" {
				return nil, false
			}
			return []byte(payload), true
		}
		fenced.WriteString(ln)
		fenced.WriteByte('\n')
	}
	return nil, false
}

// stripCloseGateSection drops the `## Gate` section from a canvas
// carrying a close nomination, returning every other canvas unchanged.
//
// It exists for one path: `moe sdlc reopen` seeds the successor run's
// design canvas from the prior run's. A *design* stage that nominated
// the run's close leaves that nomination sitting in exactly the bytes
// reopen carries forward — so the successor's design turn would inherit
// a canvas that already says "close me", and the operator's takeback
// would re-close itself on the spot. Reopening IS the disagreement with
// the nomination; carrying it forward is never what anyone meant.
//
// The section runs from its heading to the next `## ` heading or EOF,
// and first-heading-wins matches parseTestCanvasSections — so the
// section that gets stripped is the one the gate readers would have
// bound.
func stripCloseGateSection(body string) string {
	if status, ok := stageGateStatus(body); !ok || status != "close" {
		return body
	}
	lines := strings.Split(body, "\n")
	start := -1
	for i, ln := range lines {
		if strings.HasPrefix(ln, "## ") && strings.TrimSpace(strings.TrimPrefix(ln, "## ")) == "Gate" {
			start = i
			break
		}
	}
	if start < 0 {
		return body
	}
	end := len(lines)
	for i := start + 1; i < len(lines); i++ {
		if strings.HasPrefix(lines[i], "## ") {
			end = i
			break
		}
	}
	kept := append(append([]string{}, lines[:start]...), lines[end:]...)
	return strings.TrimRight(strings.Join(kept, "\n"), "\n") + "\n"
}

func stageGateStatus(body string) (string, bool) {
	payload, ok := stageGateJSON(body)
	if !ok {
		return "", false
	}
	var p struct {
		Status string `json:"status"`
	}
	if err := json.Unmarshal(payload, &p); err != nil {
		return "", false
	}
	return p.Status, p.Status != ""
}

// testSectionFilled returns true when section body has at least one
// substantive line — non-blank, not a parenthetical placeholder of the
// shape "(agent fills: …)" that the seeded skeleton ships with. Both
// fully-paren lines and lines whose first non-whitespace rune is `(`
// (i.e., a multi-line placeholder block) count as placeholders so a
// reformatted skeleton still reads as unfilled.
func testSectionFilled(body string) bool {
	for ln := range strings.SplitSeq(body, "\n") {
		s := strings.TrimSpace(ln)
		if s == "" {
			continue
		}
		if strings.HasPrefix(s, "(") {
			continue
		}
		return true
	}
	return false
}
