package stylesheet

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestResolve pins the selector/specificity/cascade semantics the
// design fixes: highest specificity wins per property, equal specificity
// breaks to last-rule-in-file, and the two properties cascade
// independently.
func TestResolve(t *testing.T) {
	const src = `
* { model-claude: opus; }
sdlc { agent: claude; }
.review { model-claude: gpt-5-codex; agent: codex; }
sdlc.design { model-claude: claude-fable-5; }
`
	s, err := Parse([]byte(src))
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	cases := []struct {
		workflow, stage    string
		wantAgent, wantMod string
	}{
		// sdlc.design (spec 2) beats * (spec 0) for model; agent comes
		// from sdlc (the only agent rule that matches design).
		{"sdlc", "design", "claude", "claude-fable-5"},
		// review: model from .review (spec 1 > * spec 0); agent is a tie
		// between sdlc and .review at spec 1 — last-in-file (.review)
		// wins.
		{"sdlc", "review", "codex", "gpt-5-codex"},
		// A workflow that matches only `*`: opus model, no agent rule.
		{"chores", "code", "", "opus"},
		// .review in a different workflow still matches the stage rule.
		{"kb", "review", "codex", "gpt-5-codex"},
	}
	for _, c := range cases {
		gotAgent, gotMod := resolve(s, c.workflow, c.stage)
		if gotAgent != c.wantAgent || gotMod != c.wantMod {
			t.Errorf("Resolve(%q,%q) = (%q,%q), want (%q,%q)",
				c.workflow, c.stage, gotAgent, gotMod, c.wantAgent, c.wantMod)
		}
	}
}

// TestResolveEmptyAndNil covers the no-rules paths: an empty sheet and a
// nil *Sheet both resolve to ("", "") without panicking.
func TestResolveEmptyAndNil(t *testing.T) {
	empty, err := Parse(nil)
	if err != nil {
		t.Fatalf("parse empty: %v", err)
	}
	if a, m := resolve(empty, "sdlc", "design"); a != "" || m != "" {
		t.Errorf("empty sheet: got (%q,%q), want empty", a, m)
	}
	var nilSheet *Sheet
	if a, m := resolve(nilSheet, "sdlc", "design"); a != "" || m != "" {
		t.Errorf("nil sheet: got (%q,%q), want empty", a, m)
	}
}

// TestResolveLastWinsSameSelector pins that a property repeated across
// two rules of identical specificity takes the later rule's value.
func TestResolveLastWinsSameSelector(t *testing.T) {
	s, err := Parse([]byte("sdlc.design { model-claude: a; }\nsdlc.design { model-claude: b; }\n"))
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if _, m := resolve(s, "sdlc", "design"); m != "b" {
		t.Errorf("last-wins: got %q, want b", m)
	}
}

// TestParseOperatorFile is the design's first acceptance case: the
// operator's own checked-in file must parse and resolve, comments and
// all.
func TestParseOperatorFile(t *testing.T) {
	const src = `/* Model stylesheet — see projects/moe/runs/model-stylesheets.
   Stages not matched here keep the vendor CLI's own default model.
   ` + "`fable`" + ` is claude's floating latest-in-family alias. */

sdlc.design { model-claude: fable; }
sdlc.review { model-claude: fable; }
`
	s, err := Parse([]byte(src))
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if a, m := resolve(s, "sdlc", "design"); a != "" || m != "fable" {
		t.Errorf("design: got (%q,%q), want ('','fable')", a, m)
	}
	if a, m := resolve(s, "sdlc", "code"); a != "" || m != "" {
		t.Errorf("unmatched code stage should keep vendor default: got (%q,%q)", a, m)
	}
}

// TestParseUnknownPropertyIgnored pins that a property Resolve never
// reads is legal (valid CSS a browser ignores), not a parse error.
func TestParseUnknownPropertyIgnored(t *testing.T) {
	s, err := Parse([]byte("* { color: red; model-claude: opus; }"))
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if _, m := resolve(s, "sdlc", "design"); m != "opus" {
		t.Errorf("got model %q, want opus", m)
	}
}

// TestParseErrors pins that structural malformation refuses loudly, with
// a line number in the message.
func TestParseErrors(t *testing.T) {
	cases := []struct {
		name, src, wantSub string
	}{
		{"no brace", "sdlc.design model: opus;", "no '{'"},
		{"no close", "sdlc.design { model-claude: opus;", "no '}'"},
		{"no colon", "sdlc.design { model opus; }", "missing ':'"},
		{"empty value", "sdlc.design { model-claude: ; }", "empty value"},
		{"empty selector", "{ model-claude: opus; }", "empty selector"},
		{"bad selector", "sd lc { model-claude: opus; }", "invalid"},
		{"unterminated comment", "/* nope", "unterminated comment"},
		{"stray brace", "sdlc { model-claude: opus; ", "no '}'"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			_, err := Parse([]byte(c.src))
			if err == nil {
				t.Fatalf("expected error, got nil")
			}
			if !strings.Contains(err.Error(), c.wantSub) {
				t.Errorf("error %q does not contain %q", err.Error(), c.wantSub)
			}
		})
	}
}

// TestParseLineNumbers pins that the line number in a parse error tracks
// through a multi-line comment (stripComments preserves newline count).
func TestParseLineNumbers(t *testing.T) {
	src := "/* one\ntwo\nthree */\nsdlc.design { model opus; }\n"
	_, err := Parse([]byte(src))
	if err == nil {
		t.Fatal("expected error")
	}
	if !strings.Contains(err.Error(), "line 4") {
		t.Errorf("want line 4 in %q", err.Error())
	}
}

func TestLoadProjectCascade(t *testing.T) {
	const projectDir = "projects/widget"
	const rootPolicy = "* { agent: claude; model-claude: shared-claude; model-codex: shared-codex; }\nsdlc.review { model-codex: strict-review; }\n"
	const projectPolicy = "* { agent: codex; model-codex: local-build; }\n"
	for _, tc := range []struct {
		name, root, project              string
		wantAgent, build, review, claude string
	}{
		{name: "both missing"},
		{name: "both empty"},
		{"root only", rootPolicy, "", "claude", "shared-codex", "strict-review", "shared-claude"},
		{"project only", "", projectPolicy, "codex", "local-build", "local-build", ""},
		{"both", rootPolicy, projectPolicy, "codex", "local-build", "strict-review", "shared-claude"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			projectPath := filepath.Join(root, projectDir, FileName)
			if tc.name != "both missing" {
				if err := os.MkdirAll(filepath.Dir(projectPath), 0o755); err != nil {
					t.Fatal(err)
				}
				for path, body := range map[string]string{filepath.Join(root, FileName): tc.root, projectPath: tc.project} {
					if body != "" || tc.name == "both empty" {
						if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
							t.Fatal(err)
						}
					}
				}
			}
			s, err := Load(root, projectDir, testVocab())
			if err != nil {
				t.Fatal(err)
			}
			if got := s.Agent("sdlc", "build"); got != tc.wantAgent {
				t.Errorf("build agent = %q, want %q", got, tc.wantAgent)
			}
			for _, turn := range []struct{ stage, backend, want string }{
				{"build", "codex", tc.build}, {"review", "codex", tc.review}, {"build", "claude", tc.claude},
			} {
				if got := s.ModelForAgent("sdlc", turn.stage, turn.backend); got != turn.want {
					t.Errorf("%s/%s model = %q, want %q", turn.stage, turn.backend, got, turn.want)
				}
			}
		})
	}
}

func TestLoadNamesUnreadableStylesheet(t *testing.T) {
	for _, dir := range []string{"", "projects/widget"} {
		t.Run(dir, func(t *testing.T) {
			root := t.TempDir()
			path := filepath.Join(root, dir, FileName)
			if err := os.MkdirAll(path, 0o755); err != nil {
				t.Fatal(err)
			}
			if _, err := Load(root, dir, testVocab()); err == nil ||
				!strings.Contains(err.Error(), "read "+path) {
				t.Fatalf("load error = %v, want read error naming %s", err, path)
			}
		})
	}
}

// testVocab mirrors a slice of moe's live registry big enough to
// exercise every Validate branch: a multi-stage workflow (sdlc), a
// single-stage one (pulse) whose stage name doubles as a cross-workflow
// probe, and two agent backends.
func testVocab() Vocab {
	return Vocab{
		Workflows: map[string][]string{
			"sdlc":  {"design", "build", "code", "test", "review", "push"},
			"pulse": {"pulse"},
		},
		Agents: []string{"claude", "codex"},
	}
}

// TestValidateErrors pins that each typo class refuses with a message
// carrying the offending line number, the offender, and the known set.
func TestValidateErrors(t *testing.T) {
	cases := []struct {
		name string
		src  string
		subs []string
	}{
		{"unknown workflow (wf.stage)", "sldc.design { model-claude: opus; }", []string{"line 1", "unknown workflow", `"sldc"`, "sdlc", "pulse"}},
		{"unknown workflow (bare)", "sldc { model-claude: opus; }", []string{"unknown workflow", `"sldc"`}},
		{"cross-workflow stage", "sdlc.pulse { model-claude: opus; }", []string{"unknown stage", `"pulse"`, "in workflow", `"sdlc"`, "design"}},
		{"unknown stage (bare)", ".reveiw { model-claude: opus; }", []string{"unknown stage", `"reveiw"`, "review"}},
		{"unknown property", "sdlc.design { modle: opus; }", []string{"unknown property", `"modle"`, "agent, model-claude, model-codex"}},
		{"unknown agent", "sdlc.design { agent: codxe; }", []string{"unknown agent", `"codxe"`, "claude, codex"}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			s, err := Parse([]byte(c.src))
			if err != nil {
				t.Fatalf("parse: %v", err)
			}
			err = s.Validate(testVocab())
			if err == nil {
				t.Fatalf("expected validation error, got nil")
			}
			for _, sub := range c.subs {
				if !strings.Contains(err.Error(), sub) {
					t.Errorf("error %q missing %q", err.Error(), sub)
				}
			}
		})
	}
}

// TestValidateErrorLine pins that the reported line tracks the rule's
// position, not always line 1.
func TestValidateErrorLine(t *testing.T) {
	s, err := Parse([]byte("sdlc.design { model-claude: fable; }\n\nsldc.review { model-claude: fable; }\n"))
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if err := s.Validate(testVocab()); err == nil || !strings.Contains(err.Error(), "line 3") {
		t.Fatalf("want line 3 violation, got %v", err)
	}
}

// TestValidatePasses pins the legible sheets: nil/empty, a `*`-only
// sheet (properties checked, selector unconstrained), each valid
// selector shape, and a verbatim copy of the operator's live file.
func TestValidatePasses(t *testing.T) {
	if err := (*Sheet)(nil).Validate(testVocab()); err != nil {
		t.Errorf("nil sheet: %v", err)
	}
	if err := (&Sheet{}).Validate(testVocab()); err != nil {
		t.Errorf("empty sheet: %v", err)
	}
	good := []string{
		"* { model-claude: fable; agent: claude; }",
		"sdlc { agent: codex; }",
		".review { model-claude: fable; }",
		"sdlc.code { agent: claude; model-claude: opus; }",
		"pulse.pulse { agent: claude; model-claude: sonnet; }",
	}
	for _, src := range good {
		s, err := Parse([]byte(src))
		if err != nil {
			t.Fatalf("parse %q: %v", src, err)
		}
		if err := s.Validate(testVocab()); err != nil {
			t.Errorf("valid sheet %q rejected: %v", src, err)
		}
	}
}

// TestValidateOperatorFile pins that the checked-in live stylesheet
// (pulse.pulse / sdlc.design / sdlc.review, agent claude) validates
// cleanly against the vocabulary — the acceptance case.
func TestValidateOperatorFile(t *testing.T) {
	const src = `/* Model stylesheet — see projects/moe/runs/model-stylesheets.
   Stages not matched here keep the vendor CLI's own default model.
   ` + "`fable`" + ` is claude's floating latest-in-family alias. */

pulse.pulse { agent: claude; model-claude: sonnet; }
sdlc.design { agent: claude; model-claude: fable; }
sdlc.review { agent: claude; model-claude: fable; }
`
	s, err := Parse([]byte(src))
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if err := s.Validate(testVocab()); err != nil {
		t.Errorf("operator file rejected: %v", err)
	}
}

// TestValidateModelUnchecked pins the one deliberate hole: a model value
// with no catalog behind it floats through Validate untouched.
func TestValidateModelUnchecked(t *testing.T) {
	s, err := Parse([]byte("sdlc.design { model-claude: no-such-model-9000; }"))
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if err := s.Validate(testVocab()); err != nil {
		t.Errorf("model value should not be validated: %v", err)
	}
}

func TestModelForAgentCascade(t *testing.T) {
	s, err := Parse([]byte(`
* { model-codex: base; model-claude: claude-base; }
sdlc { model-codex: workflow; model-claude: claude-workflow; }
.review { model-codex: stage; }
sdlc.design { model-codex: exact; model-codex: duplicate; }
sdlc.design { model-claude: claude-exact; }
sdlc.design { model-codex: last; }
* { model-codex: late-base; }
`))
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ workflow, stage, codex, claude string }{
		{"sdlc", "design", "last", "claude-exact"},
		{"sdlc", "review", "stage", "claude-workflow"},
		{"sdlc", "code", "workflow", "claude-workflow"},
		{"pulse", "pulse", "late-base", "claude-base"},
		{"pulse", "review", "stage", "claude-base"},
	} {
		for backend, want := range map[string]string{"codex": tc.codex, "claude": tc.claude} {
			if got := s.ModelForAgent(tc.workflow, tc.stage, backend); got != want {
				t.Errorf("ModelForAgent(%q, %q, %q) = %q, want %q", tc.workflow, tc.stage, backend, got, want)
			}
		}
		if a := s.Agent(tc.workflow, tc.stage); a != "" {
			t.Errorf("model choices selected agent %q", a)
		}
	}
	if got := s.ModelForAgent("sdlc", "design", "other"); got != "" {
		t.Errorf("borrowed another backend's model: %q", got)
	}
	for _, sheet := range []*Sheet{nil, {}, s} {
		if got := sheet.ModelForAgent("sdlc", "design", "missing"); got != "" {
			t.Errorf("missing model = %q", got)
		}
	}
	duplicate, err := Parse([]byte("* { model-codex: first; model-codex: last; }"))
	if err != nil {
		t.Fatal(err)
	}
	if got := duplicate.ModelForAgent("sdlc", "design", "codex"); got != "last" {
		t.Errorf("duplicate declaration = %q, want last", got)
	}
}

func TestValidateBackendModelProperties(t *testing.T) {
	for _, prop := range []string{"model-codxe", "model-other", "model-", "models"} {
		s, err := Parse([]byte("* { model-codex: arbitrary-model; }\n\npulse.pulse { " + prop + ": value; }"))
		if err != nil {
			t.Fatal(err)
		}
		err = s.Validate(testVocab())
		for _, want := range []string{"line 3", prop, "known: agent, model-claude, model-codex"} {
			if err == nil || !strings.Contains(err.Error(), want) {
				t.Errorf("Validate error = %v, want %q", err, want)
			}
		}
	}
	for _, backend := range []string{"claude", "codex"} {
		if _, err := Parse([]byte("* { model-" + backend + ": ; }")); err == nil || !strings.Contains(err.Error(), "empty value") {
			t.Errorf("empty model-%s value: %v", backend, err)
		}
	}
	s, err := Parse([]byte("* { model-claude: arbitrary; model-codex: arbitrary-too; model-future: vendor-model; }"))
	if err != nil {
		t.Fatal(err)
	}
	v := testVocab()
	v.Agents = append(v.Agents, "future")
	if err := s.Validate(v); err != nil {
		t.Errorf("registered backend model property rejected: %v", err)
	}
}

// resolve reads the agent and the claude model a turn gets — the pair the
// cascade tests pin.
func resolve(s *Sheet, workflow, stage string) (string, string) {
	return s.Agent(workflow, stage), s.ModelForAgent(workflow, stage, "claude")
}

// TestValidateRefusesBareModel pins the removal of the backend-agnostic
// `model` property: a sheet that still carries one refuses with its line,
// rather than handing one backend's model id to whichever runs.
func TestValidateRefusesBareModel(t *testing.T) {
	s, err := Parse([]byte("sdlc.design { agent: claude; }\n\nsdlc.review { model: x; }\n"))
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	err = s.Validate(testVocab())
	if err == nil {
		t.Fatal("bare model property validated")
	}
	for _, want := range []string{"line 3", "unknown property", `"model"`} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error %q missing %q", err, want)
		}
	}
}
