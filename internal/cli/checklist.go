package cli

import (
	"fmt"
	"regexp"
	"strings"
)

// The checklist grammar of feedback/replies.md, the agent's replies to
// operator comments (replies.go): one `- [ ] `+"`id`"+` — text` line per
// reply, rewritten to `- [x]` once the reply is attached. It is the one
// checklist file the harness still parses.

type checklistEntry struct {
	lineIdx int
	slug    string
	// tag is a parenthesised tag after the id, accepted by the grammar;
	// replies ignore it.
	tag   string
	title string
	body  string
}

// atxHeadingRE matches a markdown ATX heading (`# ` … `###### `). A
// heading like "# Replies" is legitimate scaffolding the agent wrote,
// not lost content, so the stray-content guard below skips it.
var atxHeadingRE = regexp.MustCompile(`^#{1,6}\s`)

// parseChecklist scans a checklist file into its raw lines plus the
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
func parseChecklist(body []byte, noun, slugNoun string) (lines []string, todo []checklistEntry, err error) {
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
				return nil, nil, fmt.Errorf("line %d: malformed %s %q (expected: - [ ] `slug` — Title)", i+1, noun, line)
			}
			slug := m[2]
			tag := m[3]
			title := strings.TrimSpace(m[4])
			if title == "" {
				return nil, nil, fmt.Errorf("line %d: %s title is empty", i+1, noun)
			}
			if prev, dup := seen[slug]; dup {
				return nil, nil, fmt.Errorf("line %d: %s slug %q duplicates line %d", i+1, slugNoun, slug, prev+1)
			}
			seen[slug] = i
			todo = append(todo, checklistEntry{lineIdx: i, slug: slug, tag: tag, title: title})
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
		return nil, nil, fmt.Errorf("has content but no `- [ ]` checklist entries — did the %s get written in the wrong format? (expected: - [ ] `slug` — Title)", noun)
	}
	return lines, todo, nil
}

// checklistOpenRE matches an unchecked entry. Captures the indent + box
// prefix (group 1), the id (group 2, optionally `<prefix>/`-qualified),
// the optional parenthesised tag (group 3), and the title (group 4 —
// may be empty after trim, in which case parseChecklist raises a more
// specific "title is empty" error). The em-dash separator (U+2014) is
// the required form; a hyphen or `--` would be ambiguous with the
// leading list marker.
var checklistOpenRE = regexp.MustCompile("^(\\s*-\\s+\\[\\s\\]\\s+)`((?:[a-z0-9][a-z0-9-]*(?:/[a-z0-9][a-z0-9-]*)?))`(?:\\s+\\(([a-z0-9][a-z0-9-]*)\\))?\\s+—\\s*(.*?)\\s*$")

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

// markHarvested rewrites the `- [ ] `slug“ prefix of an attached line
// into `- [x] `resolvedSlug“, canonicalising the box to the single-space
// form. It re-runs checklistOpenRE — the same regex parseChecklist used
// to accept the line — and splices, so any spacing the parser tolerated
// (extra spaces around the dash or box, a tab inside the box) is marked
// by construction rather than left visibly unchecked. Parse and mark
// share one grammar. The leading indent and everything after the slug's
// closing backtick (the ` — Title` tail) survive verbatim.
//
// ok is false when the line doesn't match, or matches a *different* slug
// than baseSlug (an index-mapping guard). With this shared-regex rewrite
// in place, !ok is unreachable in normal operation — the identical line
// parsed moments earlier and only *other* indices get mutated in
// between — so the caller treats it as a loud invariant failure, not a
// recovery path.
func markHarvested(line, baseSlug, resolvedSlug string) (string, bool) {
	loc := checklistOpenRE.FindStringSubmatchIndex(line)
	if loc == nil {
		return "", false
	}
	if line[loc[4]:loc[5]] != baseSlug {
		return "", false
	}
	indentEnd := 0
	for indentEnd < len(line) && (line[indentEnd] == ' ' || line[indentEnd] == '\t') {
		indentEnd++
	}
	indent := line[:indentEnd]
	tail := line[loc[5]+1:] // everything after the slug's closing backtick
	return indent + "- [x] `" + resolvedSlug + "`" + tail, true
}
