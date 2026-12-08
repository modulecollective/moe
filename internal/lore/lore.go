// Package lore holds the path helpers and the prompt-side catalog for
// the bureaucracy's cross-project lore/ tree: portable, hard-won facts
// discovered in one project and true in many.
//
// It lived in internal/wiki while the digital twin was an engine,
// because the two shared a reference-section shape and nothing else.
// The engine is gone; the shape is still shared, and now so is nothing
// else, so lore stands on its own.
package lore

import (
	"bufio"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

// DirRel is the bureaucracy-root-relative path where cross-project
// "lore" lives: portable, hard-won operational facts that don't belong
// to any one project. Sibling of projects/ and .moe/.
const DirRel = "lore"

// Dir returns the absolute path to the bureaucracy's lore/ dir.
func Dir(root string) string {
	return filepath.Join(root, DirRel)
}

// loreEntry is one parsed entry from lore/. Title comes from YAML
// frontmatter; Filename is the leaf name relative to lore/.
type loreEntry struct {
	Filename string
	Title    string
}

// ReferenceSectionAt emits a system-prompt block that catalogs the
// bureaucracy's lore/ entries: the absolute lore/ path once, then one
// line per entry with its title and filename. A lore title states the
// fact, so the title is the summary; the applies-when hint and the body
// stay on disk. Stating the path once rather than per entry, and
// dropping the hint, cut the section to about a quarter of its earlier
// size with no entry removed from view.
//
// Returns "" when lore/ doesn't exist or has zero entries, so the empty
// case slots cleanly into the section join in buildSystemPrompt.
func ReferenceSectionAt(root string) string {
	if root == "" {
		return ""
	}
	dir := Dir(root)
	info, err := os.Stat(dir)
	if err != nil || !info.IsDir() {
		return ""
	}
	raw, err := os.ReadDir(dir)
	if err != nil {
		return ""
	}
	var entries []loreEntry
	for _, e := range raw {
		if e.IsDir() {
			continue
		}
		name := e.Name()
		if !strings.HasSuffix(name, ".md") {
			continue
		}
		// Hidden / underscore-prefixed files are escape hatches for
		// drafts and stash entries — skip them so the operator can
		// stage a file without it landing in every prompt.
		if strings.HasPrefix(name, ".") || strings.HasPrefix(name, "_") {
			continue
		}
		title := readLoreTitle(filepath.Join(dir, name))
		if title == "" {
			title = strings.TrimSuffix(name, ".md")
		}
		entries = append(entries, loreEntry{Filename: name, Title: title})
	}
	if len(entries) == 0 {
		return ""
	}
	sort.Slice(entries, func(i, j int) bool {
		return entries[i].Filename < entries[j].Filename
	})

	var b strings.Builder
	b.WriteString("## Lore (cross-project)\n\n")
	fmt.Fprintf(&b, "Portable facts found in one project and true in many, one file each in\n  %s\n\n", dir)
	for _, e := range entries {
		fmt.Fprintf(&b, "- %s — %s\n", e.Title, e.Filename)
	}
	b.WriteString("\nAdd, amend, merge or delete entries in place there; the turn's commit\ncarries them (file shape in the `moe-bureaucracy` skill).\n")
	return b.String()
}

// frontmatter reads a lore entry's YAML frontmatter into a
// key→value map. The map is always non-nil and holds whatever was read
// before any failure, so a caller that only wants placeholders can
// ignore the error — a half-written entry shouldn't break every stage
// prompt. A missing opening fence is not an error (a hand-authored entry
// has none); a failed open or read, including a line past the 64 KiB cap,
// is, and a caller about to rewrite the entry must not treat that partial
// map as the whole frontmatter.
//
// Stdlib only: we read just enough lines to clear the second `---`
// fence, collect every `key: value` pair, and stop. No YAML parser
// needed for the flat, quoted-scalar schema lore entries carry.
func frontmatter(path string) (map[string]string, error) {
	out := map[string]string{}
	f, err := os.Open(path)
	if err != nil {
		return out, err
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	// Cap line length so a misshapen file doesn't blow the buffer.
	sc.Buffer(make([]byte, 0, 64*1024), 64*1024)

	if sc.Scan() && strings.TrimSpace(sc.Text()) == "---" {
		for sc.Scan() {
			line := sc.Text()
			if strings.TrimSpace(line) == "---" {
				break
			}
			if key, val, ok := splitFrontmatterLine(line); ok {
				out[key] = val
			}
		}
	}
	if err := sc.Err(); err != nil {
		return out, fmt.Errorf("lore: read %s: %w", path, err)
	}
	return out, nil
}

// readLoreTitle pulls `title:` out of a lore entry's frontmatter, or ""
// so the catalog can fall back to the filename. Thin wrapper over
// frontmatter; the catalog is best effort, so a read error just means
// the fallback.
func readLoreTitle(path string) string {
	fm, _ := frontmatter(path)
	return fm["title"]
}

// splitFrontmatterLine splits "key: value" into (key, value, true).
// Strips surrounding whitespace and matched quotes around the value.
// Returns ok=false for lines that don't look like a key/value pair.
func splitFrontmatterLine(line string) (key, value string, ok bool) {
	before, after, ok := strings.Cut(line, ":")
	if !ok {
		return "", "", false
	}
	key = strings.TrimSpace(before)
	value = strings.TrimSpace(after)
	if key == "" {
		return "", "", false
	}
	if len(value) >= 2 {
		first, last := value[0], value[len(value)-1]
		if (first == '"' && last == '"') || (first == '\'' && last == '\'') {
			value = value[1 : len(value)-1]
		}
	}
	return key, value, true
}
