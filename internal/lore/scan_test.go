package lore

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/modulecollective/moe/internal/git/gittest"
)

func TestScanAbsentDirIsClean(t *testing.T) {
	got, err := Scan(filepath.Join(t.TempDir(), "lore"))
	if err != nil || len(got) != 0 {
		t.Fatalf("Scan(absent) = %v, %v", got, err)
	}
}

func TestScanFindsMisshapenEntries(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "lore")
	good := "---\ntitle: Good\napplies-when: always\ndiscovered-in: tele/runs/x\n---\n\n# Good\n\nBody.\n"
	for name, body := range map[string]string{
		"good-entry.md":  good,
		"crlf-entry.md":  strings.ReplaceAll(good, "\n", "\r\n"),
		".draft.md":      "anything",
		"_parked.md":     "anything",
		"Bad_Name.md":    good,
		"no-applies.md":  "---\ntitle: T\n---\n\nBody.\n",
		"empty-title.md": "---\ntitle:\napplies-when: w\n---\n\nBody.\n",
		"no-body.md":     "---\ntitle: T\napplies-when: w\n---\n\n  \n",
		"no-front.md":    "# Title\n\nBody.\n",
		"open-front.md":  "---\ntitle: T\napplies-when: w\n",
		"notes.txt":      "plain",
		"sub/nested.md":  good,
	} {
		gittest.WriteFile(t, filepath.Join(dir, name), body)
	}
	got, err := Scan(dir)
	if err != nil {
		t.Fatal(err)
	}
	var lines []string
	for _, f := range got {
		lines = append(lines, f.Path+" — "+f.Problem)
	}
	want := []string{
		"lore/Bad_Name.md — filename is not a slug (lowercase letters, digits and dashes, then .md)",
		"lore/empty-title.md — frontmatter has no nonempty title:",
		"lore/no-applies.md — frontmatter has no nonempty applies-when:",
		"lore/no-body.md — body is empty",
		"lore/no-front.md — no frontmatter: open with a `---` fence carrying title: and applies-when:",
		"lore/notes.txt — lore/ holds only Markdown entries, one file each",
		"lore/open-front.md — frontmatter is never closed with a `---` fence",
		"lore/sub — lore/ holds only Markdown entries, one file each",
	}
	if strings.Join(lines, "\n") != strings.Join(want, "\n") {
		t.Fatalf("findings:\n%s\nwant:\n%s", strings.Join(lines, "\n"), strings.Join(want, "\n"))
	}
	r := Render(got)
	if !strings.HasPrefix(r, "## Lore findings\n\n- lore/Bad_Name.md — ") {
		t.Fatalf("Render = %q", r)
	}
	if Render(nil) != "" {
		t.Fatal("Render(nil) not empty")
	}
}

// TestScanAcceptsTheShippedLore: every entry in the bureaucracy this
// clone sits in passes, when the tree is reachable (a plain checkout of
// the project has no lore/ and skips).
func TestScanAcceptsTheShippedLore(t *testing.T) {
	dir := os.Getenv("MOE_TEST_LORE_DIR")
	if dir == "" {
		t.Skip("MOE_TEST_LORE_DIR not set")
	}
	got, err := Scan(dir)
	if err != nil || len(got) != 0 {
		t.Fatalf("Scan(%s) = %v, %v", dir, got, err)
	}
}
