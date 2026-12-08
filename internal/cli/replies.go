package cli

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"

	"github.com/modulecollective/moe/internal/input"
	"github.com/modulecollective/moe/internal/run"
	"github.com/modulecollective/moe/internal/session"
)

// replyItem is one open reply line: the comment's entry id and the reply.
type replyItem struct {
	lineIdx int
	id      int
	text    string
}

// parseReplies reads the reply file's checklist grammar: one
// `- [ ] `<entry id>` — reply` line per reply, an indented body
// continuing the reply, rewritten to `- [x]` once the reply is attached.
// A slug that is not an entry id is malformed.
func parseReplies(body []byte) ([]string, []replyItem, error) {
	lines, todo, err := parseChecklist(body)
	if err != nil {
		return nil, nil, err
	}
	items := make([]replyItem, 0, len(todo))
	for _, e := range todo {
		id, err := strconv.Atoi(e.slug)
		if err != nil || id < 1 {
			return nil, nil, fmt.Errorf("line %d: reply address %q is not a comment's entry id", e.lineIdx+1, e.slug)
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
	body, err := os.ReadFile(filepath.Join(checkout, run.RepliesPath(projectID, runID)))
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
	rel := run.RepliesPath(md.Project, md.ID)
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
		marked, ok := markHarvested(lines[it.lineIdx], strconv.Itoa(it.id))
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

// checklistEntry is one unchecked line of the reply file as written:
// its id, its title and its indented body.
type checklistEntry struct {
	lineIdx int
	slug    string
	title   string
	body    string
}

// atxHeadingRE matches a markdown ATX heading (`# ` … `###### `). A
// heading like "# Replies" is legitimate scaffolding the agent wrote,
// not lost content, so the stray-content guard below skips it.
var atxHeadingRE = regexp.MustCompile(`^#{1,6}\s`)

// parseChecklist scans the reply file into its raw lines plus the
// unchecked entries. Beyond the per-line validation
// (malformed checkbox, empty title, duplicate slug — each fatal with a
// 1-based line number), it carries a whole-file backstop: if the scan
// finds zero open entries but at least one *substantive* line — prose or
// plain bullets, the shape an agent reaches for when it forgets the
// `- [ ]` grammar — it fails loud instead of returning a clean empty
// result that would silently drop the content. Headings and a
// multi-line `<!-- … -->` comment are scaffolding, not content, so they
// don't trip the guard; an absent / header-only /
// heading-only / all-`[x]` file stays a clean no-op.
func parseChecklist(body []byte) (lines []string, todo []checklistEntry, err error) {
	lines = strings.Split(string(body), "\n")
	seen := map[string]int{}

	openIdx := -1
	var bodyLines []string

	// strayIdx remembers the first substantive line dropped without ever
	// attaching to a checkbox. inComment tracks an HTML comment block so
	// its lines are never counted as stray.
	strayIdx := -1
	inComment := false

	finalize := func() {
		if openIdx >= 0 {
			todo[openIdx].body = trimAndDedentBody(bodyLines)
			openIdx = -1
		}
		bodyLines = nil
	}

	for i, line := range lines {
		// Track the HTML comment block so its
		// lines don't read as stray content. Computed before the branches
		// below and consulted only by the stray check; a marker only ever
		// rides a non-blank line, but tracking every line keeps an
		// indented `<!--` from slipping through.
		lineInComment := inComment
		if !inComment && strings.Contains(line, "<!--") {
			lineInComment = true
			inComment = true
		}
		if inComment && strings.Contains(line, "-->") {
			inComment = false
		}

		if checklistCheckboxRE.MatchString(line) {
			finalize()
			if checklistDoneRE.MatchString(line) {
				continue
			}
			m := checklistOpenRE.FindStringSubmatch(line)
			if m == nil {
				return nil, nil, fmt.Errorf("line %d: malformed reply %q (expected: - [ ] `slug` — Title)", i+1, line)
			}
			slug := m[2]
			title := strings.TrimSpace(m[3])
			if title == "" {
				return nil, nil, fmt.Errorf("line %d: reply title is empty", i+1)
			}
			if prev, dup := seen[slug]; dup {
				return nil, nil, fmt.Errorf("line %d: comment id slug %q duplicates line %d", i+1, slug, prev+1)
			}
			seen[slug] = i
			todo = append(todo, checklistEntry{lineIdx: i, slug: slug, title: title})
			openIdx = len(todo) - 1
			continue
		}
		if line == "" || isIndentedBody(line) {
			if openIdx >= 0 {
				bodyLines = append(bodyLines, line)
			}
			continue
		}
		finalize()
		// A non-blank, non-indented, non-checkbox line dropped here.
		// Headings and HTML comments are scaffolding; anything
		// else is content written in the wrong shape — remember the first
		// one so the post-scan guard can fail loud if nothing valid
		// parsed.
		if strayIdx < 0 && !lineInComment && !atxHeadingRE.MatchString(line) {
			strayIdx = i
		}
	}
	finalize()
	if len(todo) == 0 && strayIdx >= 0 {
		return nil, nil, fmt.Errorf("has content but no `- [ ]` checklist entries — did the reply get written in the wrong format? (expected: - [ ] `slug` — Title)")
	}
	return lines, todo, nil
}

// checklistOpenRE matches an unchecked entry. Captures the indent + box
// prefix (group 1), the id (group 2, optionally `<prefix>/`-qualified),
// and the title (group 3 — may be empty after trim, in which case
// parseChecklist raises a more specific "title is empty" error). The em-dash separator (U+2014) is
// the required form; a hyphen or `--` would be ambiguous with the
// leading list marker.
var checklistOpenRE = regexp.MustCompile("^(\\s*-\\s+\\[\\s\\]\\s+)`((?:[a-z0-9][a-z0-9-]*(?:/[a-z0-9][a-z0-9-]*)?))`\\s+—\\s*(.*?)\\s*$")

// checklistCheckboxRE detects any list item that looks like a checkbox,
// open or done. Used to flag malformed unchecked entries that don't
// satisfy checklistOpenRE — silently skipping those would lose the
// operator's intent.
var checklistCheckboxRE = regexp.MustCompile(`^\s*-\s+\[[ xX]\]`)

// checklistDoneRE matches an already-checked entry. These are not
// validated; they only need recognising so they aren't rejected as
// malformed.
var checklistDoneRE = regexp.MustCompile(`^\s*-\s+\[[xX]\]`)

// isIndentedBody reports whether line qualifies as body content for the
// most recent item — two or more leading spaces. Tabs do not count;
// the reply file is editor-flavor markdown and the agent prompt teaches
// the two-space form explicitly.
func isIndentedBody(line string) bool {
	return len(line) >= 2 && line[0] == ' ' && line[1] == ' '
}

// trimAndDedentBody turns the raw body lines collected for one item
// into dedented markdown.
// Strips leading and trailing blank lines (the operator's blank-line
// gap between title and first paragraph isn't body content) and dedents
// every non-blank line by exactly two spaces (the bullet's content
// column). Returns "" when there's nothing to keep.
func trimAndDedentBody(body []string) string {
	for len(body) > 0 && strings.TrimSpace(body[0]) == "" {
		body = body[1:]
	}
	for len(body) > 0 && strings.TrimSpace(body[len(body)-1]) == "" {
		body = body[:len(body)-1]
	}
	if len(body) == 0 {
		return ""
	}
	out := make([]string, len(body))
	for i, line := range body {
		if line == "" {
			out[i] = ""
			continue
		}
		// isIndentedBody guaranteed ≥ 2 leading spaces for non-blanks
		// that reached this slice.
		out[i] = line[2:]
	}
	return strings.Join(out, "\n")
}

// markHarvested rewrites the `- [ ] `id“ prefix of an attached line
// into `- [x] `id“, canonicalising the box to the single-space form. It re-runs checklistOpenRE — the same regex parseChecklist used
// to accept the line — and splices, so any spacing the parser tolerated
// (extra spaces around the dash or box, a tab inside the box) is marked
// by construction rather than left visibly unchecked. Parse and mark
// share one grammar. The leading indent and everything after the slug's
// closing backtick (the ` — Title` tail) survive verbatim.
//
// ok is false when the line doesn't match, or matches a *different* id
// (an index-mapping guard). With this shared-regex rewrite
// in place, !ok is unreachable in normal operation — the identical line
// parsed moments earlier and only *other* indices get mutated in
// between — so the caller treats it as a loud invariant failure, not a
// recovery path.
func markHarvested(line, id string) (string, bool) {
	loc := checklistOpenRE.FindStringSubmatchIndex(line)
	if loc == nil {
		return "", false
	}
	if line[loc[4]:loc[5]] != id {
		return "", false
	}
	indentEnd := 0
	for indentEnd < len(line) && (line[indentEnd] == ' ' || line[indentEnd] == '\t') {
		indentEnd++
	}
	indent := line[:indentEnd]
	tail := line[loc[5]+1:] // everything after the slug's closing backtick
	return indent + "- [x] `" + id + "`" + tail, true
}
