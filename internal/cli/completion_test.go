package cli

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/modulecollective/moe/internal/dash"
	"github.com/modulecollective/moe/internal/run"
	"github.com/modulecollective/moe/internal/workspace"
)

// seedRunJSON writes a minimal run.json directly so the run reader picks it
// up, without paying for run.New's clean-tree + project-registration
// preconditions. completeWords only reads Project / ID / Workflow /
// Status, so a hand-written metadata file is the cheapest fixture.
func seedRunJSON(t *testing.T, root, project, id, workflow, status string) {
	t.Helper()
	dir := filepath.Join(root, "projects", project, "runs", id)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	body, err := json.Marshal(run.Metadata{
		ID:        id,
		Project:   project,
		Workflow:  workflow,
		Status:    status,
		Documents: map[string]*run.Document{},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "run.json"), body, 0o644); err != nil {
		t.Fatal(err)
	}
}

// TestCompleteTopLevelVerbs: with the cursor on the first word,
// __complete emits registered top-level verb names, prefix-filtered,
// and never the hidden callback itself.
func TestCompleteTopLevelVerbs(t *testing.T) {
	got := completeWords("", []string{"sd"})
	if len(got) == 0 || got[0] != "sdlc" {
		t.Fatalf("expected sdlc among prefix=sd verbs, got %v", got)
	}
	for _, c := range got {
		if !strings.HasPrefix(c, "sd") {
			t.Fatalf("candidate %q does not match prefix sd: %v", c, got)
		}
	}

	// The hidden __complete callback must never be offered.
	all := completeWords("", []string{""})
	for _, c := range all {
		if c == "__complete" {
			t.Fatal("__complete (hidden) should not appear in verb completion")
		}
	}
	if !slices.Contains(all, "completion") {
		t.Fatalf("visible 'completion' verb missing from %v", all)
	}
}

// TestCompleteGroupSubcommands: word 0 is a group, so __complete walks
// the group's own dispatch table for the second word.
func TestCompleteGroupSubcommands(t *testing.T) {
	got := completeWords("", []string{"sdlc", ""})
	for _, want := range []string{"design", "build", "review", "push"} {
		if !slices.Contains(got, want) {
			t.Fatalf("sdlc subcommands missing %q: %v", want, got)
		}
	}
	// Removed stage verbs must be absent from completion.
	for _, retired := range []string{"code", "test"} {
		if slices.Contains(got, retired) {
			t.Fatalf("retired verb %q offered by completion: %v", retired, got)
		}
	}
	// Prefix filter applies to subcommands too.
	d := completeWords("", []string{"sdlc", "de"})
	if !slices.Contains(d, "design") || slices.Contains(d, "build") {
		t.Fatalf("prefix=de should match design only, got %v", d)
	}
}

// TestCompleteProjectRunValues: a leaf annotated argProjectRun draws
// `project/run` candidates from run.ScanPrefix, excluding idea-workflow runs,
// prefix-filtered on the partial.
func TestCompleteProjectRunValues(t *testing.T) {
	root := newTestBureaucracy(t)
	markBureaucracy(t, root)
	seedRunJSON(t, root, "tele", "fix-bug", "sdlc", run.StatusInProgress)
	seedRunJSON(t, root, "tele", "add-thing", "sdlc", run.StatusMerged)
	seedRunJSON(t, root, "other", "spike", "sdlc", run.StatusInProgress)
	seedRunJSON(t, root, "tele", "an-idea", dash.IdeaWorkflow, run.StatusInProgress)

	got := completeWords(root, []string{"sdlc", "build", ""})
	for _, want := range []string{"tele/fix-bug", "tele/add-thing", "other/spike"} {
		if !slices.Contains(got, want) {
			t.Fatalf("argProjectRun missing %q: %v", want, got)
		}
	}
	// Idea-workflow runs are a different token kind; never offered here.
	if slices.Contains(got, "tele/an-idea") {
		t.Fatalf("idea run leaked into project/run completion: %v", got)
	}

	// Prefix on the project half narrows the set.
	tele := completeWords(root, []string{"sdlc", "build", "tele/"})
	for _, c := range tele {
		if !strings.HasPrefix(c, "tele/") {
			t.Fatalf("prefix tele/ leaked %q: %v", c, tele)
		}
	}
	if slices.Contains(tele, "other/spike") {
		t.Fatalf("prefix tele/ should exclude other/spike: %v", tele)
	}
}

// TestCompleteSecondPositionalIsNotARun: `cat <project>/<run> <stage>`
// completes the run for the first positional only. Once a positional is
// present, the stage slot gets no run candidates (stage completion is
// out of scope for v1).
func TestCompleteSecondPositionalIsNotARun(t *testing.T) {
	root := newTestBureaucracy(t)
	markBureaucracy(t, root)
	seedRunJSON(t, root, "tele", "fix-bug", "sdlc", run.StatusInProgress)

	got := completeWords(root, []string{"sdlc", "cat", "tele/fix-bug", ""})
	if len(got) != 0 {
		t.Fatalf("second positional should offer nothing, got %v", got)
	}
}

// TestCompleteIntentValues: argIntent draws open intents only; an old
// open idea is neither an intent nor a run.
func TestCompleteIntentValues(t *testing.T) {
	root := newTestBureaucracy(t)
	markBureaucracy(t, root)
	seedRunJSON(t, root, "tele", "open-intent", dash.IntentWorkflow, run.StatusInProgress)
	seedRunJSON(t, root, "tele", "dead-intent", dash.IntentWorkflow, run.StatusClosed)
	seedRunJSON(t, root, "tele", "old-idea", dash.IdeaWorkflow, run.StatusInProgress)
	seedRunJSON(t, root, "tele", "a-run", "sdlc", run.StatusInProgress)

	got := completeWords(root, []string{"intent", "edit", ""})
	if !slices.Equal(got, []string{"tele/open-intent"}) {
		t.Fatalf("intent completion = %v, want only the open intent", got)
	}
}

// TestCompleteWorkspaceValues: argWorkspace draws `project/name` from
// the named-workspace set. Uses the real workspace fixture (a claimed
// workspace acquired against a seeded submodule) so the candidate path
// exercises workspace.List end-to-end.
func TestCompleteWorkspaceValues(t *testing.T) {
	root := newTestBureaucracy(t)
	markBureaucracy(t, root)
	seedProjectWithSubmodule(t, root, "tele")
	t.Setenv("MOE_HOME", root)
	t.Setenv("NO_COLOR", "1")

	if _, err := workspace.Acquire(root, "tele", "dev", "tele/run-a"); err != nil {
		t.Fatal(err)
	}

	got := completeWords(root, []string{"workspace", "shell", ""})
	if !slices.Contains(got, "tele/dev") {
		t.Fatalf("workspace completion missing tele/dev: %v", got)
	}
}

// TestCompleteWorkspaceFlagValue: --workspace's value completes as
// `project/name` in all three token shapes, and the token after the
// value is still the first positional (a run).
func TestCompleteWorkspaceFlagValue(t *testing.T) {
	root := newTestBureaucracy(t)
	markBureaucracy(t, root)
	seedProjectWithSubmodule(t, root, "tele")
	seedRunJSON(t, root, "tele", "fix-bug", "sdlc", run.StatusInProgress)
	t.Setenv("MOE_HOME", root)
	t.Setenv("NO_COLOR", "1")
	if _, err := workspace.Ensure(root, "tele", "dev"); err != nil {
		t.Fatal(err)
	}

	for _, verb := range []string{"new", "reopen", "build"} {
		space := completeWords(root, []string{"sdlc", verb, "--workspace", ""})
		if !slices.Equal(space, []string{"tele/dev"}) {
			t.Errorf("%s space form: %v", verb, space)
		}
	}
	single := completeWords(root, []string{"sdlc", "build", "--workspace=te"})
	if !slices.Equal(single, []string{"--workspace=tele/dev"}) {
		t.Errorf("single-token form: %v", single)
	}
	bash := completeWords(root, []string{"sdlc", "build", "--workspace", "=", "tele/"})
	if !slices.Equal(bash, []string{"tele/dev"}) {
		t.Errorf("bash split form: %v", bash)
	}
	after := completeWords(root, []string{"sdlc", "build", "--workspace", "tele/dev", ""})
	if !slices.Contains(after, "tele/fix-bug") || slices.Contains(after, "tele/dev") {
		t.Errorf("first positional after --workspace value should offer runs: %v", after)
	}
}

// TestCompleteValueFlagSuppressesPositional: a value-taking flag with no
// completion source (--agent) must not let its value slot fall through
// to positional run candidates.
func TestCompleteValueFlagSuppressesPositional(t *testing.T) {
	root := newTestBureaucracy(t)
	markBureaucracy(t, root)
	seedRunJSON(t, root, "tele", "fix-bug", "sdlc", run.StatusInProgress)

	got := completeWords(root, []string{"sdlc", "build", "--agent", ""})
	if len(got) != 0 {
		t.Fatalf("--agent value slot should not offer runs, got %v", got)
	}

	// And the run after the flag's value still completes as the first
	// positional (the value was consumed, not counted as positional).
	after := completeWords(root, []string{"sdlc", "build", "--agent", "codex", ""})
	if !slices.Contains(after, "tele/fix-bug") {
		t.Fatalf("first positional after a consumed flag value should offer runs: %v", after)
	}
}

// TestCompleteUnannotatedLeafIsTreeOnly: a leaf with no argKind (sdlc
// new takes a fresh, user-invented slug) offers no value candidates —
// the safe degrade-to-tree-only behaviour.
func TestCompleteUnannotatedLeafIsTreeOnly(t *testing.T) {
	root := newTestBureaucracy(t)
	markBureaucracy(t, root)
	seedRunJSON(t, root, "tele", "open-run", sdlcWorkflow, run.StatusInProgress)

	got := completeWords(root, []string{"sdlc", "new", ""})
	if len(got) != 0 {
		t.Fatalf("unannotated leaf should offer no value candidates, got %v", got)
	}
}

// TestCompleteOutsideBureaucracyStillCompletesTree: with root == "" the
// static tree still resolves; value sources just yield nothing. This is
// the never-error-loudly contract: completion degrades, it doesn't fail.
func TestCompleteOutsideBureaucracyStillCompletesTree(t *testing.T) {
	verbs := completeWords("", []string{""})
	if !slices.Contains(verbs, "sdlc") {
		t.Fatalf("tree completion should work outside a bureaucracy: %v", verbs)
	}
	values := completeWords("", []string{"sdlc", "build", ""})
	if len(values) != 0 {
		t.Fatalf("value completion outside a bureaucracy should be empty, got %v", values)
	}
}

// TestRunCompleteAlwaysExitsZero: the callback never errors loudly, even
// on garbage input — a nonzero exit or stderr write corrupts the shell.
func TestRunCompleteAlwaysExitsZero(t *testing.T) {
	cases := [][]string{
		nil,
		{""},
		{"totally-unknown-verb", "x"},
		{"sdlc", "build", "tele/x", "y", "z"},
		{"--", "--"},
	}
	for _, args := range cases {
		var out, errb bytes.Buffer
		if code := Run(append([]string{"__complete"}, args...), &out, &errb); code != 0 {
			t.Fatalf("__complete %v exited %d", args, code)
		}
		if errb.Len() != 0 {
			t.Fatalf("__complete %v wrote to stderr: %q", args, errb.String())
		}
	}
}

// TestCompletionSnippetPrintsShims: each supported shell prints a
// non-empty script that calls back into `moe __complete`; an unknown
// shell exits nonzero with usage.
func TestCompletionSnippetPrintsShims(t *testing.T) {
	for _, shell := range []string{"bash", "zsh", "fish"} {
		var out, errb bytes.Buffer
		if code := Run([]string{"completion", shell}, &out, &errb); code != 0 {
			t.Fatalf("completion %s exit=%d stderr=%q", shell, code, errb.String())
		}
		if !strings.Contains(out.String(), "moe __complete") {
			t.Fatalf("completion %s missing callback wiring: %q", shell, out.String())
		}
	}

	var out, errb bytes.Buffer
	if code := Run([]string{"completion", "tcsh"}, &out, &errb); code == 0 {
		t.Fatal("expected nonzero exit for unsupported shell")
	}
	if !strings.Contains(errb.String(), "usage: moe completion") {
		t.Fatalf("expected usage on bad shell, got stderr=%q", errb.String())
	}

	out.Reset()
	errb.Reset()
	if code := Run([]string{"completion"}, &out, &errb); code == 0 {
		t.Fatal("expected nonzero exit when no shell named")
	}
}

// Poisoned nonmatching metadata makes this a pruning check, not just an
// output filter check. Every value path must pass its own partial down.
func TestCompletePrunesRunMetadata(t *testing.T) {
	root := newTestBureaucracy(t)
	markBureaucracy(t, root)
	t.Setenv("MOE_HOME", root)
	seedRunJSON(t, root, "tele", "run", "sdlc", run.StatusMerged)
	seedRunJSON(t, root, "tele", "idea", dash.IdeaWorkflow, run.StatusInProgress)
	seedRunJSON(t, root, "tele", "intent", dash.IntentWorkflow, run.StatusInProgress)
	for _, project := range []string{"other", "tele"} {
		seedRunJSON(t, root, project, "poison", "sdlc", run.StatusClosed)
		if err := os.WriteFile(filepath.Join(root, "projects", project, "runs", "poison", "run.json"), []byte("{bad"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	for _, tt := range []struct {
		words []string
		want  []string
	}{
		{[]string{"sdlc", "build", "tele/r"}, []string{"tele/run"}},
		{[]string{"intent", "edit", "tele/i"}, []string{"tele/intent"}},
		{[]string{"sdlc", "build", "absent/"}, nil},
		{[]string{"sdlc", "build", "tele/poison"}, nil},
		{[]string{"sdlc", "build", "tele/"}, nil},
		{[]string{"sdlc", "build", ""}, nil},
		{[]string{"sd"}, []string{"sdlc"}},
	} {
		t.Run(strings.Join(tt.words, " "), func(t *testing.T) {
			if got := completeWords(root, tt.words); !slices.Equal(got, tt.want) {
				t.Fatalf("completeWords = %v, want %v", got, tt.want)
			}
			var stdout, stderr bytes.Buffer
			if code := Run(append([]string{"__complete"}, tt.words...), &stdout, &stderr); code != 0 || stderr.Len() != 0 {
				t.Fatalf("callback exit %d, stderr %q", code, stderr.String())
			}
			want := strings.Join(tt.want, "\n")
			if len(tt.want) > 0 {
				want += "\n"
			}
			if stdout.String() != want {
				t.Fatalf("callback stdout %q, want %q", stdout.String(), want)
			}
		})
	}
	// Repair then retry through the public callback, with no process cache reset.
	seedRunJSON(t, root, "tele", "poison", "sdlc", run.StatusClosed)
	var stdout, stderr bytes.Buffer
	if code := Run([]string{"__complete", "sdlc", "build", "tele/"}, &stdout, &stderr); code != 0 || stderr.Len() != 0 || stdout.String() != "tele/poison\ntele/run\n" {
		t.Fatalf("retry: exit %d, stdout %q, stderr %q", code, stdout.String(), stderr.String())
	}
}

func TestCompletePrefixPolicyAndFreshness(t *testing.T) {
	root := newTestBureaucracy(t)
	markBureaucracy(t, root)
	seedRunJSON(t, root, "tele", "shared", "sdlc", run.StatusClosed)
	seedRunJSON(t, root, "telemetry", "shared", "sdlc", run.StatusMerged)
	seedRunJSON(t, root, "tele", "z-run", "sdlc", run.StatusInProgress)
	for _, workflow := range []string{dash.IdeaWorkflow, dash.IntentWorkflow} {
		seedRunJSON(t, root, "tele", workflow+"-open", workflow, run.StatusInProgress)
		seedRunJSON(t, root, "tele", workflow+"-closed", workflow, run.StatusClosed)
		seedRunJSON(t, root, "tele", workflow+"-promoted", workflow, run.StatusPromoted)
	}
	for _, tt := range []struct {
		words []string
		want  []string
	}{
		{[]string{"sdlc", "build", ""}, []string{"tele/shared", "tele/z-run", "telemetry/shared"}},
		{[]string{"sdlc", "build", "tel"}, []string{"tele/shared", "tele/z-run", "telemetry/shared"}},
		{[]string{"sdlc", "build", "tele/"}, []string{"tele/shared", "tele/z-run"}},
		{[]string{"sdlc", "build", "tele/sh"}, []string{"tele/shared"}},
		{[]string{"sdlc", "build", "../"}, nil},
		{[]string{"sdlc", "build", "tele/../"}, nil},
		{[]string{"sdlc", "build", "tele/*"}, nil},
		{[]string{"intent", "edit", "tele/"}, []string{"tele/intent-open"}},
	} {
		if got := completeWords(root, tt.words); !slices.Equal(got, tt.want) {
			t.Errorf("%v: got %v, want %v", tt.words, got, tt.want)
		}
	}
	// A same-length workflow rewrite and a status rewrite must immediately
	// change which completion kind offers the run.
	seedRunJSON(t, root, "tele", "shared", dash.IntentWorkflow, run.StatusInProgress)
	if got := completeWords(root, []string{"intent", "edit", "tele/sh"}); !slices.Equal(got, []string{"tele/shared"}) {
		t.Fatalf("rewritten workflow: %v", got)
	}
	seedRunJSON(t, root, "tele", "shared", dash.IntentWorkflow, run.StatusClosed)
	if got := completeWords(root, []string{"intent", "edit", "tele/sh"}); len(got) != 0 {
		t.Fatalf("closed intent still offered: %v", got)
	}
}
