package cli

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/modulecollective/moe/internal/input"
	"github.com/modulecollective/moe/internal/run"
	"github.com/modulecollective/moe/internal/session"
)

// repliesRecipient names the agent's reply file under the run's feedback
// directory: feedback/replies.md, staged with every turn like the other
// feedback files.
const repliesRecipient = "replies"

// replyItem is one open reply line: the comment's entry id and the reply.
type replyItem struct {
	lineIdx int
	id      int
	text    string
}

// parseReplies reads the reply file with the checklist grammar the other
// feedback channels share: `- [ ] `<entry id>` — reply`, an indented body
// continuing the reply. A slug that is not an entry id is malformed.
func parseReplies(body []byte) ([]string, []replyItem, error) {
	lines, todo, err := parseChecklist(body, "reply", "comment id")
	if err != nil {
		return nil, nil, err
	}
	items := make([]replyItem, 0, len(todo))
	for _, e := range todo {
		id, err := strconv.Atoi(e.slug)
		if err != nil || id < 1 {
			return nil, nil, fmt.Errorf("line %d: reply address %q is not a comment's entry id", e.lineIdx+1, e.slug)
		}
		if e.tag != "" {
			return nil, nil, fmt.Errorf("line %d: reply %q carries a tag; replies take none", e.lineIdx+1, e.slug)
		}
		text := e.title
		if e.body != "" {
			text += "\n" + e.body
		}
		items = append(items, replyItem{lineIdx: e.lineIdx, id: id, text: text})
	}
	return lines, items, nil
}

// PendingReplies reads a reply file as it stands — a live session's
// worktree included — into entry id → reply, for the canvas page to
// show before the turn commits. A missing file is no replies; a
// malformed one is its parse error.
func PendingReplies(checkout, projectID, runID string) (map[int]string, error) {
	body, err := os.ReadFile(filepath.Join(checkout, run.FeedbackPath(projectID, runID, repliesRecipient)))
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	_, items, err := parseReplies(body)
	if err != nil {
		return nil, err
	}
	out := make(map[int]string, len(items))
	for _, it := range items {
		out[it.id] = it.text
	}
	return out, nil
}

// runPendingReplies is the run's open replies wherever its live session
// is: the reply file in that session's worktree, whatever its stage, over
// the one at the root. A code comment has no stage to read them through,
// and a canvas comment's reply can come from a later stage's session.
func runPendingReplies(root, projectID, runID string) (map[int]string, error) {
	out, err := PendingReplies(root, projectID, runID)
	if err != nil {
		return nil, err
	}
	md, err := run.Load(root, projectID, runID)
	if err != nil {
		return out, nil
	}
	for _, doc := range docsForRun(root, md) {
		worktree, err := session.CanvasWorktree(root, projectID, runID, doc)
		if err != nil || worktree == "" {
			continue
		}
		live, err := PendingReplies(worktree, projectID, runID)
		if err != nil {
			return nil, err
		}
		if out == nil {
			out = map[int]string{}
		}
		for id, text := range live {
			out[id] = text
		}
	}
	return out, nil
}

// harvestReplies attaches the open replies in the run's reply file to
// their comments and marks them harvested, as one journal commit. A reply
// to an address the run does not have, or a malformed line, refuses the
// harvest with the reason and writes nothing.
func harvestReplies(root string, md *run.Metadata) error {
	rel := run.FeedbackPath(md.Project, md.ID, repliesRecipient)
	body, err := os.ReadFile(filepath.Join(root, rel))
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("read %s: %w", rel, err)
	}
	lines, items, err := parseReplies(body)
	if err != nil {
		return fmt.Errorf("%s: %w", rel, err)
	}
	if len(items) == 0 {
		return nil
	}
	replies := make(map[int]string, len(items))
	for _, it := range items {
		replies[it.id] = it.text
		marked, ok := markHarvested(lines[it.lineIdx], strconv.Itoa(it.id), strconv.Itoa(it.id))
		if !ok {
			return fmt.Errorf("%s: could not mark line %d %q", rel, it.lineIdx+1, lines[it.lineIdx])
		}
		lines[it.lineIdx] = marked
	}
	marked := []byte(strings.Join(lines, "\n"))
	if err := input.SetReplies(root, md.Project, md.ID, replies, walkConsent(), map[string][]byte{rel: marked}); err != nil {
		return fmt.Errorf("%s: %w", rel, err)
	}
	return nil
}
