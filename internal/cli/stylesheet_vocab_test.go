package cli

import (
	"slices"
	"strings"
	"testing"

	"github.com/modulecollective/moe/internal/stylesheet"
)

// TestStylesheetVocab pins that the vocabulary handed to Validate is
// built from the live registries: a rename or removal of a workflow,
// stage, or agent that this test names will fail here, flagging that the
// stylesheet's accepted vocabulary moved with it.
func TestStylesheetVocab(t *testing.T) {
	v := stylesheetVocab()

	sdlc, ok := v.Workflows["sdlc"]
	if !ok {
		t.Fatalf("vocab missing sdlc workflow; got %v", v.Workflows)
	}
	for _, stage := range []string{"design", "build", "review", "push"} {
		if !slices.Contains(sdlc, stage) {
			t.Errorf("sdlc vocab missing stage %q; got %v", stage, sdlc)
		}
	}
	// Retired stages are not selectable, but the vocab names their
	// replacement so a stale rule refuses with a pointer at build.
	for _, retired := range []string{"code", "test"} {
		if slices.Contains(sdlc, retired) {
			t.Errorf("retired stage %q still selectable: %v", retired, sdlc)
		}
		if got := v.Retired["sdlc"][retired]; got != "build" {
			t.Errorf("Retired[sdlc][%s] = %q, want build", retired, got)
		}
	}
	for _, rule := range []string{"sdlc.code { model-claude: x; }\n", ".test { model-claude: x; }\n"} {
		s, err := stylesheet.Parse([]byte(rule))
		if err != nil {
			t.Fatal(err)
		}
		if err := s.Validate(v); err == nil || !strings.Contains(err.Error(), "retired") || !strings.Contains(err.Error(), `use "build"`) {
			t.Errorf("rule %q: want a retired-stage refusal naming build, got %v", rule, err)
		}
	}
	// The pulse is retired: its closed runs still load, and no rule can
	// select a stage of it.
	if pulse, ok := v.Workflows["pulse"]; !ok || len(pulse) != 0 {
		t.Errorf("pulse workflow should load with no stages; got %v", pulse)
	}
	for _, a := range []string{"claude", "codex"} {
		if !slices.Contains(v.Agents, a) {
			t.Errorf("agent vocab missing %q; got %v", a, v.Agents)
		}
	}
}

// TestStylesheetVocabRejectsTypos pins the integration seam: a typo'd
// sheet validated against the registry-built vocab actually refuses, so
// the live vocabulary really rejects unknown names (not just a hand-made
// test vocab). The per-message detail is covered in the stylesheet
// package; here we assert only that each class errors.
func TestStylesheetVocabRejectsTypos(t *testing.T) {
	v := stylesheetVocab()
	bad := []string{
		"sldc.design { model-claude: fable; }", // unknown workflow
		"sdlc.pulse { model-claude: fable; }",  // stage not in that workflow
		"pulse.pulse { model-claude: fable; }", // retired workflow, no stages
		".reveiw { model-claude: fable; }",     // unknown stage
		"sdlc.design { modle: fable; }",        // unknown property
		"sdlc.design { agent: codxe; }",        // unknown agent
	}
	for _, src := range bad {
		s, err := stylesheet.Parse([]byte(src))
		if err != nil {
			t.Fatalf("parse %q: %v", src, err)
		}
		if err := s.Validate(v); err == nil {
			t.Errorf("expected %q to fail validation against live vocab", src)
		}
	}

	// The operator's live bindings still pass against the real vocab.
	good, err := stylesheet.Parse([]byte("sdlc.push { agent: claude; model-claude: sonnet; }\nsdlc.design { agent: claude; model-claude: fable; }\n"))
	if err != nil {
		t.Fatalf("parse operator bindings: %v", err)
	}
	if err := good.Validate(v); err != nil {
		t.Errorf("operator bindings rejected by live vocab: %v", err)
	}
}

// The run's full replacement stylesheet is also the dispatch acceptance fixture.
const backendModelsSheet = `* { agent: codex; model-codex: gpt-6.1-sol; }

sdlc.push { model-codex: gpt-5.6-terra; model-claude: sonnet; }
sdlc.design { model-codex: gpt-6-astra; model-claude: fable; }
sdlc.review { model-codex: gpt-6-astra; model-claude: fable; }
`

func TestBackendModelsStylesheet(t *testing.T) {
	s, err := stylesheet.Parse([]byte(backendModelsSheet))
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Validate(stylesheetVocab()); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ workflow, stage, codex, claude string }{
		{"sdlc", "design", "gpt-6-astra", "fable"},
		{"sdlc", "review", "gpt-6-astra", "fable"},
		{"sdlc", "push", "gpt-5.6-terra", "sonnet"},
		{"sdlc", "build", "gpt-6.1-sol", ""},
		{"chat", "chat", "gpt-6.1-sol", ""},
	} {
		for backend, want := range map[string]string{"codex": tc.codex, "claude": tc.claude} {
			if got := s.ModelForAgent(tc.workflow, tc.stage, backend); got != want {
				t.Errorf("%s.%s / %s = %q, want %q", tc.workflow, tc.stage, backend, got, want)
			}
		}
	}
}
