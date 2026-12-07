package serve

import (
	"regexp"
	"strings"
	"unicode/utf8"

	"github.com/modulecollective/moe/internal/input"
	"github.com/modulecollective/moe/internal/run"
)

// canvasFileSummary is one canvas file on a run page card: its name (empty
// for a file-form canvas) and its gate status ("" when it has none).
type canvasFileSummary struct {
	Name string
	Gate string
	// URL is the file's own view.
	URL string
}

// Label is the file's view as the card names it, the label of its tab on
// the stage page: Canvas for a file-form canvas, else its file's label.
func (f canvasFileSummary) Label() string {
	if f.Name == "" {
		return "Canvas"
	}
	return run.CanvasLabel(f.Name)
}

// commentCounts is a stage's comments as a run page card counts them.
type commentCounts struct {
	Total, Held, Waiting int
}

// stageComments counts the run's comments by stage: all of them, as the
// canvas page's rail lists and counts them (withdrawn included), then
// those saved and not sent, and those sent and not yet read. Code
// comments count under the empty stage, as the Diff card shows them.
func stageComments(f input.File) map[string]commentCounts {
	out := map[string]commentCounts{}
	for _, e := range f.Notes {
		if !e.IsComment() {
			continue
		}
		c := out[e.Anchor.Stage]
		c.Total++
		switch {
		case e.Withdrawn:
		case e.Held:
			c.Held++
		case e.Pending():
			c.Waiting++
		}
		out[e.Anchor.Stage] = c
	}
	return out
}

// maxLede bounds a card's lede.
const maxLede = 280

// imageLineRe is a line that is only image syntax, which a card skips
// rather than open with.
var imageLineRe = regexp.MustCompile(`^!\[[^\]]*\]\([^)]*\)$`)

// canvasLede is a canvas's opening prose for a run page card: the first
// paragraph or list item outside the title, the gate section, code fences,
// tables, image-only lines and unfilled placeholders, as plain text, cut at
// a word near maxLede.
func canvasLede(body string) string {
	var para []string
	inGate, inFence := false, false
	for _, line := range strings.Split(body, "\n") {
		t := strings.TrimSpace(line)
		if strings.HasPrefix(t, "```") || strings.HasPrefix(t, "~~~") {
			inFence = !inFence
			if len(para) > 0 {
				break
			}
			continue
		}
		if inFence {
			continue
		}
		if strings.HasPrefix(t, "#") {
			if len(para) > 0 {
				break
			}
			inGate = strings.EqualFold(strings.TrimSpace(strings.TrimLeft(t, "#")), "Gate")
			continue
		}
		if t == "" {
			if len(para) > 0 {
				break
			}
			continue
		}
		if inGate || strings.HasPrefix(t, "|") || strings.HasPrefix(t, "(agent fills") || strings.HasPrefix(t, "<!--") || imageLineRe.MatchString(t) {
			continue
		}
		if len(para) > 0 && (strings.HasPrefix(t, "- ") || strings.HasPrefix(t, "* ")) {
			break // one list item, not the list
		}
		para = append(para, strings.TrimLeft(t, "-*> "))
	}
	text := strings.Join(para, " ")
	text = strings.NewReplacer("**", "", "__", "", "`", "").Replace(text)
	if utf8.RuneCountInString(text) <= maxLede {
		return text
	}
	cut := 0
	for i := range text {
		if utf8.RuneCountInString(text[:i]) > maxLede {
			break
		}
		cut = i
	}
	if sp := strings.LastIndexByte(text[:cut], ' '); sp > maxLede/2 {
		cut = sp
	}
	return strings.TrimRight(text[:cut], " ,;:.") + "…"
}
