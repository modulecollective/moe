package cli

import (
	"strings"
	"testing"

	"github.com/modulecollective/moe/internal/git"
	"github.com/modulecollective/moe/internal/input"
	"github.com/modulecollective/moe/internal/run"
	"github.com/modulecollective/moe/internal/rundiff"
	"github.com/modulecollective/moe/internal/rundiff/rundifftest"
)

// TestOperatorInputRendersCodeComments: sent code comments on each side,
// and on a whole file, render in the Operator input block as the design
// gives them, beside a canvas comment, with the reply sentence naming the
// run's code; the live hand-over carries the same block.
func TestOperatorInputRendersCodeComments(t *testing.T) {
	root := newTestBureaucracy(t)
	markBureaucracy(t, root)
	seedSdlcOneShotProject(t, root, "tele")
	t.Setenv("MOE_HOME", root)
	seedCommentRun(t, root)
	src := rundifftest.Repo(t)
	for spec, text := range map[string]string{
		"code:mod.go:20": "Why this?",
		"base:mod.go:35": "Why drop it?",
		"code:logo.png":  "New logo?",
	} {
		at, err := input.ParseAt(spec)
		if err != nil {
			t.Fatal(err)
		}
		at.Source = func() (rundiff.Source, error) { return src, nil }
		if _, err := input.AddWithOrigin(root, "tele", "cache", text, nil, &at); err != nil {
			t.Fatalf("%s: %v", spec, err)
		}
	}
	if _, err := input.Send(root, "tele", "cache"); err != nil {
		t.Fatal(err)
	}
	md, err := run.Load(root, "tele", "cache")
	if err != nil {
		t.Fatal(err)
	}
	f, err := input.Load(root, "tele", "cache")
	if err != nil {
		t.Fatal(err)
	}
	blob := func(spec string) string {
		for _, e := range f.Notes {
			if e.Anchor != nil && e.Anchor.Address() == spec {
				return git.ShortSHA(e.Anchor.Blob)
			}
		}
		t.Fatalf("no entry at %s", spec)
		return ""
	}
	section, _ := operatorInputSection(root, md)
	runLines := rundifftest.RunModLines()
	for _, want := range []string{
		"- #1 design `documents/design/content.md` L3 at blob ",
		"code `mod.go` L20 at blob " + blob("code:mod.go:20") + ":\n  > " + strings.TrimSpace(runLines[19]) + "\n  Why this?\n",
		"code (base) `mod.go` L35 at blob " + blob("base:mod.go:35") + ":\n  > " + strings.TrimSpace(rundifftest.ModLines()[34]) + "\n  Why drop it?\n",
		"code `logo.png` (whole file) at blob " + blob("code:logo.png") + ":\n  New logo?\n",
		"comments on a passage of a canvas or of the\nrun's code",
	} {
		if !strings.Contains(section, want) {
			t.Errorf("block missing %q\n%s", want, section)
		}
	}

	w := &inputWaiter{root: root, workRoot: root, md: md}
	live, _, err := w.pending()
	if err != nil {
		t.Fatal(err)
	}
	_, block, _ := strings.Cut(section, "## Operator input\n\n")
	_, handed, _ := strings.Cut(live, "while your session was open.\n\n")
	if !strings.HasPrefix(block, handed[:strings.Index(handed, "feedback/replies.md")]) {
		t.Errorf("the live hand-over differs from the stage prompt's block\nprompt:\n%s\nlive:\n%s", block, live)
	}
}
