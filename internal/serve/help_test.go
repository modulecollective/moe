package serve

import (
	"fmt"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/modulecollective/moe/internal/chore"
	"github.com/modulecollective/moe/internal/project"
)

var (
	openTagRE   = regexp.MustCompile(`<[a-zA-Z]+\s[^>]*>`)
	classAttrRE = regexp.MustCompile(`\sclass="([^"]*)"`)
)

// TestEveryActionChipHasATitle keeps "tooltips everywhere" true as slots
// are added: every control in a rendered action bar, across an idea, a
// staged run and a chore, carries a title, and a disabled one carries its
// reason.
func TestEveryActionChipHasATitle(t *testing.T) {
	root := t.TempDir()
	seedRun(t, root, "alpha", "fix-it", "sdlc")
	seedRun(t, root, "alpha", "my-idea", "idea")
	s := newTestServer(t, Options{Addr: "127.0.0.1:0", Root: root,
		RunControl: func(string, string) (RunControlView, bool, error) {
			return RunControlView{Revision: 1, Actions: []string{"pause", "hold-merge"}}, true, nil
		},
		GatherChore: func(_, _ string) (chore.State, bool, error) { return dueChoreState(), true, nil },
	})
	controls := 0
	for _, path := range []string{"/run/alpha/fix-it", "/run/alpha/my-idea", "/chore/alpha/readme-refresh"} {
		body := getBody(t, s, path)
		bar := htmlSection(t, body, `id="actions"`, "</header>")
		for _, tag := range openTagRE.FindAllString(bar, -1) {
			m := classAttrRE.FindStringSubmatch(tag)
			if m == nil || !slices.Contains(strings.Fields(m[1]), "btn") && !strings.HasPrefix(tag, "<button") {
				continue
			}
			if strings.Contains(tag, `type="submit"`) && strings.Contains(tag, "small") {
				continue // a text slot's submit, inside its titled summary
			}
			controls++
			if !strings.Contains(tag, ` title="`) || strings.Contains(tag, `title=""`) {
				t.Errorf("%s: control without a title: %s", path, tag)
			}
		}
	}
	if controls == 0 {
		t.Fatal("swept no controls; the matcher is broken")
	}
}

// TestTipCoversEveryFixedChip: every word a {{tip .}} site can render
// from a known list has a sentence. The control words reach serve as
// opaque strings (serve does not import runcontrol), so they are listed
// here by hand.
func TestTipCoversEveryFixedChip(t *testing.T) {
	words := []string{"pause", "handoff", "park", "finish", "resume", "answer"}
	for _, sh := range project.Ships {
		words = append(words, string(sh))
	}
	for _, w := range words {
		if tip(w) == "" {
			t.Errorf("tip(%q) is empty", w)
		}
	}
}

// assertTitled fails when body lacks any of the wanted title attributes
// or renders an empty one — an unknown control word or a runAction built
// without its Title.
func assertTitled(t *testing.T, body string, want ...string) {
	t.Helper()
	for _, w := range want {
		if !strings.Contains(body, `title="`+w) {
			t.Errorf("body missing title starting %q", w)
		}
	}
	if strings.Contains(body, `title=""`) {
		t.Errorf("body renders an empty title:\n%s", body)
	}
}

// Action tooltips describe what happens to a run in plain language.
func TestTooltipsAvoidInternalVocabulary(t *testing.T) {
	banned := []string{"!!", "boundary", "status block", "floor", "licen", "owner"}
	texts := map[string]string{
		"advanceTip":    advanceTip("build"),
		"advanceAnyTip": advanceAnyTip,
		"closeRun":      closeRunTip, "closeCapture": closeCaptureTip,
		"reopenIdea": reopenIdeaTip, "reopenIntent": reopenIntentTip,
		"edit": editTip, "docket": docketTip, "undocket": undocketTip,
	}
	for k, v := range tips {
		texts["tips["+k+"]"] = v
	}
	// The run page's own bar and input section, rendered.
	root := seedInputRoot(t)
	askOn(t, root, "fix-it", "Which policy?")
	s := newTestServer(t, Options{Addr: "127.0.0.1:0", Root: root,
		RunControl: func(string, string) (RunControlView, bool, error) {
			return RunControlView{Revision: 1, Actions: []string{"pause", "handoff", "park", "finish", "hold-merge"}}, true, nil
		},
	})
	for i, m := range regexp.MustCompile(`title="([^"]*)"`).FindAllStringSubmatch(getBody(t, s, "/run/alpha/fix-it"), -1) {
		texts[fmt.Sprintf("run page title %d", i)] = m[1]
	}
	for name, text := range texts {
		lower := strings.ToLower(text)
		for _, word := range banned {
			if strings.Contains(lower, word) {
				t.Errorf("%s says %q: %s", name, word, text)
			}
		}
	}
}
