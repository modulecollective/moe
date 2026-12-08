package lore

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
)

// finding is one lore entry whose shape the hygiene gate refuses: the
// entry's path relative to the bureaucracy root and what is wrong.
type finding struct {
	Path    string
	Problem string
}

// slugFileRE is the filename a lore entry needs: a run-id shaped slug
// plus `.md`, so the catalog line and the board's /lore/<slug> agree.
var slugFileRE = regexp.MustCompile(`^[a-z0-9][a-z0-9-]*\.md$`)

// Scan checks every entry under dir (a bureaucracy's lore/) for the
// shape agents write in place: a slug-shaped `.md` filename, frontmatter
// with a nonempty `title:` and `applies-when:`, and a nonempty body.
// lore/ is a flat directory of Markdown files, so a subdirectory or a
// non-Markdown file is a finding too. Hidden and underscore-prefixed
// names are the operator's drafts, skipped here as the catalog skips
// them. An absent dir is clean.
func Scan(dir string) ([]finding, error) {
	raw, err := os.ReadDir(dir)
	if os.IsNotExist(err) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("lore: read %s: %w", dir, err)
	}
	var out []finding
	for _, e := range raw {
		name := e.Name()
		if strings.HasPrefix(name, ".") || strings.HasPrefix(name, "_") {
			continue
		}
		rel := filepath.ToSlash(filepath.Join(DirRel, name))
		if e.IsDir() || !strings.HasSuffix(name, ".md") {
			out = append(out, finding{rel, "lore/ holds only Markdown entries, one file each"})
			continue
		}
		if !slugFileRE.MatchString(name) {
			out = append(out, finding{rel, "filename is not a slug (lowercase letters, digits and dashes, then .md)"})
		}
		body, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil {
			return nil, fmt.Errorf("lore: read %s: %w", rel, err)
		}
		out = append(out, entryProblems(rel, string(body))...)
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].Path < out[j].Path })
	return out, nil
}

// entryProblems checks one entry's frontmatter and body.
func entryProblems(rel, body string) []finding {
	body = strings.ReplaceAll(body, "\r\n", "\n")
	head, rest, ok := strings.Cut(body, "\n")
	if !ok || strings.TrimSpace(head) != "---" {
		return []finding{{rel, "no frontmatter: open with a `---` fence carrying title: and applies-when:"}}
	}
	fields := map[string]string{}
	closed := false
	for {
		var line string
		line, rest, ok = strings.Cut(rest, "\n")
		if strings.TrimSpace(line) == "---" {
			closed = true
			break
		}
		if key, val, kv := splitFrontmatterLine(line); kv {
			fields[key] = val
		}
		if !ok {
			break
		}
	}
	if !closed {
		return []finding{{rel, "frontmatter is never closed with a `---` fence"}}
	}
	var out []finding
	for _, key := range []string{"title", "applies-when"} {
		if fields[key] == "" {
			out = append(out, finding{rel, fmt.Sprintf("frontmatter has no nonempty %s:", key)})
		}
	}
	if strings.TrimSpace(rest) == "" {
		out = append(out, finding{rel, "body is empty"})
	}
	return out
}

// Render formats findings for the hygiene gate's report and the fix
// turn's kickoff. Empty findings render as "".
func Render(findings []finding) string {
	if len(findings) == 0 {
		return ""
	}
	var b strings.Builder
	b.WriteString("## Lore findings\n\n")
	for _, f := range findings {
		fmt.Fprintf(&b, "- %s — %s\n", f.Path, f.Problem)
	}
	return b.String()
}
