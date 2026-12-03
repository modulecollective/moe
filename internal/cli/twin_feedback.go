package cli

import (
	"fmt"
	"strings"

	"github.com/modulecollective/moe/internal/run"
	"github.com/modulecollective/moe/internal/trailers"
)

// feedback/twin.md is the run-scoped scratch file for twin edits an
// agent can see but shouldn't make. It used to be a mailbox: notes
// accumulated until the next `moe twin reflect` pass read them as
// kickoff context. With the twin an ordinary sdlc write target, a note
// worth acting on is worth scheduling, so the channel harvests into
// ideas at terminal — the third pipeline beside followups and lore,
// built on the same grammar and the same parser.
//
//	- [ ] `architecture-owns-clone-gc` (sdlc) — architecture.md still says reflect owns clone gc
//
//	  operations.md §"Sandbox clones" moved gc to `moe clone gc` in
//	  2026-07; architecture's component list never caught up.
//
// Each unchecked entry becomes one idea whose canvas opens with a
// provenance line naming the source run and the dir acting on it would
// edit. A parenthesised workflow tag is accepted and discarded, as for
// followups; twin-ness lives in the idea's body.

// parsedTwinNote is one harvest candidate plucked from feedback/twin.md.
type parsedTwinNote struct {
	lineIdx int
	slug    string
	title   string
	body    string
}

// parseTwinFeedback scans body into raw lines plus the unchecked
// entries to harvest. Same contract as parseFollowups and parseLore:
// upfront, total validation with 1-based line numbers, and the shared
// stray-content backstop that fails loud on a file written in the wrong
// shape rather than silently dropping it.
//
// Narrower than followups in one respect: parseChecklist's shared regex
// permits a `<project>/` slug prefix for cross-project followup
// routing, and a twin note has nowhere to route — it is an observation
// about *this* project's twin, and the provenance line the harvest
// writes says so. Reject the prefix here rather than fork a parser.
func parseTwinFeedback(body []byte) (lines []string, todo []parsedTwinNote, err error) {
	lines, entries, err := parseChecklist(body, "twin observation", "twin observation")
	if err != nil {
		return nil, nil, err
	}
	for _, e := range entries {
		if strings.Contains(e.slug, "/") {
			return nil, nil, fmt.Errorf("line %d: twin observation slug must not contain '/' (a twin note is about this project's twin)", e.lineIdx+1)
		}
		todo = append(todo, parsedTwinNote{lineIdx: e.lineIdx, slug: e.slug, title: e.title, body: e.body})
	}
	return lines, todo, nil
}

// twinNoteProvenance is the line every harvested twin idea opens with.
// It is what carries twin-ness now that no tag can: an operator
// triaging the backlog, or a design stage picking the idea up weeks
// later, learns from the first line both where the observation came
// from and which tree acting on it edits.
func twinNoteProvenance(projectID, runID string) string {
	return fmt.Sprintf("Twin observation from run `%s/%s`. Acting on it edits `projects/%s/digital-twin/`.",
		projectID, runID, projectID)
}

// harvestTwinFeedback is the twin counterpart of harvestFollowups.
// Same flow, same idempotency, same destination (an idea run) — the
// only differences are the provenance line prepended to
// each seed canvas, and the narrower slug grammar.
func harvestTwinFeedback(root, projectID, runID, workflow string, progressed *bool) error {
	relPath := run.FeedbackPath(projectID, runID, "twin")
	openTrailers := trailers.Block{FromRun: projectID + "/" + runID, Consent: walkConsent()}

	spec := scratchHarvestSpec[parsedTwinNote]{
		relPath:         relPath,
		progressSubject: fmt.Sprintf("Harvest twin observations for %s/%s", projectID, runID),
		writeErrPrefix:  "create idea",
		parse: func(body []byte) ([]string, []scratchItem[parsedTwinNote], error) {
			lines, todo, err := parseTwinFeedback(body)
			if err != nil {
				return nil, nil, err
			}
			items := make([]scratchItem[parsedTwinNote], 0, len(todo))
			for _, n := range todo {
				items = append(items, scratchItem[parsedTwinNote]{lineIdx: n.lineIdx, slug: n.slug, entry: n})
			}
			return lines, items, nil
		},
		write: func(n parsedTwinNote) (string, error) {
			canvasBody := fmt.Sprintf("# %s\n\n%s\n", n.title, twinNoteProvenance(projectID, runID))
			if n.body != "" {
				canvasBody += "\n" + n.body + "\n"
			}
			md, err := createIdea(root, projectID, n.slug, canvasBody, openTrailers)
			if err != nil {
				return "", err
			}
			return md.ID, nil
		},
	}
	return harvestScratchTyped(root, projectID, runID, workflow, progressed, spec)
}
