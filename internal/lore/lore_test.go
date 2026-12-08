package lore

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/modulecollective/moe/internal/git/gittest"
)

func TestLoreReferenceSectionEmptyWithoutDir(t *testing.T) {
	root := t.TempDir()
	if got := ReferenceSectionAt(root); got != "" {
		t.Errorf("expected empty for missing lore dir, got %q", got)
	}
}

func TestLoreReferenceSectionEmptyDir(t *testing.T) {
	root := t.TempDir()
	gittest.WriteFile(t, filepath.Join(root, "lore", ".gitkeep"), "")
	if got := ReferenceSectionAt(root); got != "" {
		t.Errorf("expected empty for lore dir with no .md entries, got %q", got)
	}
}

func TestLoreReferenceSectionRendersEntries(t *testing.T) {
	root := t.TempDir()
	gittest.WriteFile(t, filepath.Join(root, "lore", "compose-tailscale.md"),
		"---\ntitle: Reaching compose ports\napplies-when: fly + compose + tailscale\n---\n\nbody\n")
	gittest.WriteFile(t, filepath.Join(root, "lore", "codex-sandbox.md"),
		"---\ntitle: Interactive codex blocks .git/\napplies-when: codex under a submodule\n---\n\nbody\n")
	got := ReferenceSectionAt(root)
	for _, want := range []string{
		"## Lore (cross-project)",
		"- Reaching compose ports — compose-tailscale.md\n",
		"- Interactive codex blocks .git/ — codex-sandbox.md\n",
		"Add, amend, merge or delete entries in place there",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("lore reference missing %q in:\n%s", want, got)
		}
	}
	// The directory is named once; entries carry the leaf name only.
	if n := strings.Count(got, filepath.Join(root, "lore")); n != 1 {
		t.Errorf("lore dir named %d times, want once:\n%s", n, got)
	}
	// The applies-when hint and the body stay on disk.
	for _, banned := range []string{"fly + compose + tailscale", "codex under a submodule", "body", "applies"} {
		if strings.Contains(got, banned) {
			t.Errorf("lore reference carries %q:\n%s", banned, got)
		}
	}
}

// Entries are rendered in stable filename order so the section is
// deterministic across runs (and across test invocations on different
// filesystems whose ReadDir ordering may vary).
func TestLoreReferenceSectionOrderingByFilename(t *testing.T) {
	root := t.TempDir()
	gittest.WriteFile(t, filepath.Join(root, "lore", "zeta.md"),
		"---\ntitle: Zeta\napplies-when: z\n---\n")
	gittest.WriteFile(t, filepath.Join(root, "lore", "alpha.md"),
		"---\ntitle: Alpha\napplies-when: a\n---\n")
	gittest.WriteFile(t, filepath.Join(root, "lore", "mid.md"),
		"---\ntitle: Mid\napplies-when: m\n---\n")
	got := ReferenceSectionAt(root)
	ai := strings.Index(got, "alpha.md")
	mi := strings.Index(got, "mid.md")
	zi := strings.Index(got, "zeta.md")
	if ai < 0 || mi < 0 || zi < 0 {
		t.Fatalf("expected all three filenames in output, got:\n%s", got)
	}
	if !(ai < mi && mi < zi) {
		t.Errorf("expected alpha < mid < zeta in output, got positions %d/%d/%d:\n%s", ai, mi, zi, got)
	}
}

// Missing frontmatter falls back to the filename for the title —
// fail-soft, not fail-loud. A half-written entry shouldn't break every
// stage prompt.
func TestLoreReferenceSectionFallsBackForMissingFrontmatter(t *testing.T) {
	root := t.TempDir()
	gittest.WriteFile(t, filepath.Join(root, "lore", "no-frontmatter.md"),
		"# Plain markdown, no frontmatter at all\n\nbody\n")
	gittest.WriteFile(t, filepath.Join(root, "lore", "title-only.md"),
		"---\ntitle: Just A Title\n---\n\nbody\n")
	got := ReferenceSectionAt(root)
	for _, want := range []string{
		"- no-frontmatter — no-frontmatter.md",
		"- Just A Title — title-only.md",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("lore reference missing %q in:\n%s", want, got)
		}
	}
}

// Files starting with `.` or `_` are operator escape hatches for
// drafts and stashed entries — never injected into the catalog.
// Assertions check filename leaves and unique title sentinels rather
// than the words "Hidden"/"Draft" (which appear in the test name and
// therefore the tempdir path).
func TestLoreReferenceSectionSkipsHiddenAndDraftFiles(t *testing.T) {
	root := t.TempDir()
	gittest.WriteFile(t, filepath.Join(root, "lore", ".hidden.md"),
		"---\ntitle: SENTINEL-hidden-title\napplies-when: never\n---\n")
	gittest.WriteFile(t, filepath.Join(root, "lore", "_draft.md"),
		"---\ntitle: SENTINEL-draft-title\napplies-when: never\n---\n")
	gittest.WriteFile(t, filepath.Join(root, "lore", "real.md"),
		"---\ntitle: Real Entry\napplies-when: always\n---\n")
	got := ReferenceSectionAt(root)
	if !strings.Contains(got, "Real Entry") {
		t.Errorf("real entry missing in:\n%s", got)
	}
	for _, skipped := range []string{
		"SENTINEL-hidden-title",
		"SENTINEL-draft-title",
		"/.hidden.md",
		"/_draft.md",
	} {
		if strings.Contains(got, skipped) {
			t.Errorf("expected %q to be skipped, but found in:\n%s", skipped, got)
		}
	}
}

// Quoted frontmatter values get their quotes stripped — the catalog
// shouldn't render `"foo"` when the operator's YAML used quotes for
// safety.
func TestLoreReferenceSectionStripsQuotes(t *testing.T) {
	root := t.TempDir()
	gittest.WriteFile(t, filepath.Join(root, "lore", "quoted.md"),
		"---\ntitle: 'Quoted Title'\n---\n")
	got := ReferenceSectionAt(root)
	if !strings.Contains(got, "Quoted Title") || strings.Contains(got, "'Quoted Title'") {
		t.Errorf("expected unquoted title in output, got:\n%s", got)
	}
}

// TestFrontmatterReportsOverlongLine: a line past the 64 KiB cap ends the
// read early. The keys before it come back, but with an error, so a caller
// about to rewrite the entry doesn't take the partial map for the whole.
func TestFrontmatterReportsOverlongLine(t *testing.T) {
	path := filepath.Join(t.TempDir(), "entry.md")
	gittest.WriteFile(t, path, "---\ntitle: \"t\"\nnote: \""+strings.Repeat("x", 70<<10)+"\"\ndiscovered-in: \"p/runs/r\"\n---\nbody\n")
	fm, err := frontmatter(path)
	if err == nil || !strings.Contains(err.Error(), "token too long") {
		t.Fatalf("err = %v, want the overlong line reported", err)
	}
	if fm["title"] != "t" || fm["discovered-in"] != "" {
		t.Fatalf("partial map = %v", fm)
	}
	if title := readLoreTitle(path); title != "t" {
		t.Fatalf("catalog title = %q, want the best-effort read", title)
	}
}
