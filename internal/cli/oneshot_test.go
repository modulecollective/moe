package cli

import (
	"bytes"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/modulecollective/moe/internal/agent/agenttest"
	"github.com/modulecollective/moe/internal/dash"
	"github.com/modulecollective/moe/internal/git/gittest"
	"github.com/modulecollective/moe/internal/run"
	"github.com/modulecollective/moe/internal/runopen"
)

// seedSdlcOneShotProject sets up a registered project with a real
// submodule on disk so the build-stage sandbox.EnsureRetained call can clone it.
// Mirrors newPushFixture's submodule wiring without the run / branch
// scaffolding push tests need — one-shot starts from a fresh title and
// builds the run as it goes.
func seedSdlcOneShotProject(t *testing.T, root, projectID string) {
	t.Helper()
	origin := filepath.Join(t.TempDir(), projectID+".git")
	gittest.Run(t, "", "init", "--bare", "-b", "main", origin)
	seed := t.TempDir()
	gittest.Run(t, "", "init", "-b", "main", seed)
	gittest.WriteFile(t, filepath.Join(seed, "README.md"), "seed\n")
	gittest.Run(t, seed, "add", "README.md")
	gittest.Run(t, seed, "commit", "-m", "seed")
	gittest.Run(t, seed, "remote", "add", "origin", origin)
	gittest.Run(t, seed, "push", "origin", "main")

	subPath := filepath.Join("projects", projectID, "src")
	gittest.Run(t, root, "-c", "protocol.file.allow=always",
		"submodule", "add", "-b", "main", origin, subPath)
	gittest.WriteFile(t, filepath.Join(root, "projects", projectID, "project.json"),
		`{"id":"`+projectID+`","submodule":"`+subPath+`","remote":"`+origin+`","default_branch":"main"}`+"\n")
	// `git add -A` so bureaucracy.conf (laid down by markBureaucracy
	// before this helper runs) and any other pending files come along
	// — runNew refuses on a dirty tree, and `submodule add` plus the
	// markBureaucracy file together leave several pending paths.
	gittest.Run(t, root, "add", "-A")
	gittest.Run(t, root, "commit", "-m", "Register project "+projectID)
}

// fakeOneShotClaude installs a `claude` stub that, on every -p
// invocation, parses --append-system-prompt to find the canvas path
// (the line under "Your canvas for this document is the single
// file:") and appends a tagged line to it. Appending — not overwriting
// — lets the from-idea test verify the seed survives the agent turn.
//
// failOn lets a test inject a deterministic failure for a specific
// docID's stage call: if the canvas path matches `*/<failOn>/content.md`,
// the script writes nothing and exits with the supplied code (use 0
// to silently refuse instead of crashing). Empty failOn never fails.
func fakeOneShotClaude(t *testing.T, failOn string, failExit int, marker string) {
	t.Helper()
	script := `#!/bin/sh
prompt=
next=0
for a in "$@"; do
  if [ "$next" = "1" ]; then prompt=$a; next=0; fi
  case "$a" in --append-system-prompt) next=1 ;; esac
done
canvas=$(printf '%s' "$prompt" | awk '/Your canvas for this document is the single file:/ {getline; gsub(/^ +| +$/, ""); print; exit}')
` + failOnSnippet(failOn, failExit) + `
if [ -n "$canvas" ]; then printf '` + marker + `\n' >> "$canvas"; fi
` + fakeBuildCanvasesSnippet(marker) + `
exit 0
`
	agenttest.FakeOnPath(t, "claude", script)
}

// failOnSnippet emits the shell case that exits early when the canvas
// is the failed stage's. Empty failOn returns "" so the script just
// always writes and exits 0.
func failOnSnippet(failOn string, failExit int) string {
	if failOn == "" {
		return ""
	}
	// A directory-form stage (build) has no single canvas line; its own
	// prompt is the only one that lists paths under its content/ dir.
	return `case "$canvas" in
  */documents/` + failOn + `/content.md) exit ` + strconv.Itoa(failExit) + ` ;;
esac
case "$prompt" in
  */documents/` + failOn + `/content/*) exit ` + strconv.Itoa(failExit) + ` ;;
esac
`
}

// Headless design (via openSdlcDesign) lands the canvas without an
// interactive turn. The run title flows through as the user prompt
// (not the interactive kickoff string), so the agent gets the same
// context the cascade driver (`!` / `!<stage>` / `!!` / `!!!`) produces.
func TestRunDesignOneShot(t *testing.T) {
	root := newTestBureaucracy(t)
	markBureaucracy(t, root)
	seedSdlcOneShotProject(t, root, "tele")
	t.Setenv("MOE_HOME", root)
	t.Setenv("NO_COLOR", "1")
	stubEditor(t)
	suppressNextStagePrompt(t)

	argvFile := filepath.Join(t.TempDir(), "argv.txt")
	t.Setenv("MOE_TEST_ARGV_DUMP", argvFile)
	agenttest.FakeOnPath(t, "claude", `#!/bin/sh
prompt=
next=0
for a in "$@"; do
  printf '%s\n' "$a" >> "$MOE_TEST_ARGV_DUMP"
  if [ "$next" = "1" ]; then prompt=$a; next=0; fi
  case "$a" in --append-system-prompt) next=1 ;; esac
done
printf -- '--END-ARGV--\n' >> "$MOE_TEST_ARGV_DUMP"
canvas=$(printf '%s' "$prompt" | awk '/Your canvas for this document is the single file:/ {getline; gsub(/^ +| +$/, ""); print; exit}')
if [ -n "$canvas" ]; then printf 'design via per-stage one-shot\n' >> "$canvas"; fi
exit 0
`)

	var out, errb bytes.Buffer
	if code := runNew("sdlc", []string{"--seed", "tele/per-stage-design"}, &out, &errb); code != 0 {
		t.Fatalf("runNew exit=%d stderr=%q", code, errb.String())
	}
	out.Reset()
	errb.Reset()
	if code := openSdlcDesign("tele", "per-stage-design", true, "", &out, &errb); code != 0 {
		t.Fatalf("openSdlcDesign headless exit=%d stderr=%q stdout=%q", code, errb.String(), out.String())
	}

	body, err := os.ReadFile(filepath.Join(root, "projects", "tele", "runs", "per-stage-design", "documents", "design", "content.md"))
	if err != nil {
		t.Fatalf("design canvas missing: %v", err)
	}
	if !strings.Contains(string(body), "design via per-stage one-shot") {
		t.Fatalf("design canvas missing fake-claude marker: %q", body)
	}

	dump, err := os.ReadFile(argvFile)
	if err != nil {
		t.Fatalf("argv dump missing: %v", err)
	}
	args := string(dump)
	if !strings.Contains(args, "the `!` / `!<stage>` / `!!` cascade driver") || strings.Contains(args, "!!!") {
		t.Fatalf("headless prompt must advertise the current cascade vocabulary, got argv:\n%s", args)
	}
	// Run slug is the user prompt under -p; the interactive kickoff
	// must not leak in.
	if !strings.Contains(args, "per-stage-design") {
		t.Fatalf("expected run slug as user prompt, got argv:\n%s", args)
	}
	if strings.Contains(args, "greet the operator") {
		t.Fatalf("interactive kickoff string leaked into headless argv:\n%s", args)
	}
	if !strings.Contains(args, "-p\n") {
		t.Fatalf("expected -p invocation, got argv:\n%s", args)
	}
}

// Headless build (via openSdlcBuild) runs under the sandbox clone with
// the design canvas pre-seeded. Both build canvases land; the design
// canvas keeps the content the design turn wrote.
func TestRunBuildOneShot(t *testing.T) {
	root := newTestBureaucracy(t)
	markBureaucracy(t, root)
	seedSdlcOneShotProject(t, root, "tele")
	t.Setenv("MOE_HOME", root)
	t.Setenv("NO_COLOR", "1")
	stubEditor(t)
	suppressNextStagePrompt(t)
	fakeOneShotClaude(t, "", 0, "written by fake claude")

	var out, errb bytes.Buffer
	if code := runNew("sdlc", []string{"--seed", "tele/per-stage-code"}, &out, &errb); code != 0 {
		t.Fatalf("runNew exit=%d stderr=%q", code, errb.String())
	}
	// Land the design canvas first so the precheck passes and build has
	// something to work against.
	out.Reset()
	errb.Reset()
	if code := openSdlcDesign("tele", "per-stage-code", true, "", &out, &errb); code != 0 {
		t.Fatalf("openSdlcDesign headless exit=%d stderr=%q", code, errb.String())
	}
	designCanvas := filepath.Join(root, "projects", "tele", "runs", "per-stage-code", "documents", "design", "content.md")
	beforeDesign, err := os.ReadFile(designCanvas)
	if err != nil {
		t.Fatalf("design canvas missing after design stage: %v", err)
	}

	out.Reset()
	errb.Reset()
	if code := openSdlcBuild("tele", "per-stage-code", true, "", &out, &errb); code != 0 {
		t.Fatalf("openSdlcBuild headless exit=%d stderr=%q stdout=%q", code, errb.String(), out.String())
	}

	for _, name := range []string{"code.md", "test.md"} {
		body, err := os.ReadFile(filepath.Join(root, "projects", "tele", "runs", "per-stage-code", "documents", "build", "content", name))
		if err != nil {
			t.Fatalf("build %s missing: %v", name, err)
		}
		if !strings.Contains(string(body), "written by fake claude") {
			t.Fatalf("build %s missing fake-claude marker: %q", name, body)
		}
	}
	if _, err := os.Stat(filepath.Join(root, "projects", "tele", "runs", "per-stage-code", "documents", "build", "content.md")); !os.IsNotExist(err) {
		t.Fatalf("build must not grow a content.md: stat err=%v", err)
	}

	// Design canvas is unchanged by the build stage.
	afterDesign, err := os.ReadFile(designCanvas)
	if err != nil {
		t.Fatalf("design canvas missing after build stage: %v", err)
	}
	if string(beforeDesign) != string(afterDesign) {
		t.Fatalf("build stage mutated design canvas:\nbefore: %q\nafter: %q", beforeDesign, afterDesign)
	}

	log := gitLog(t, root, "--format=%s%n%b", "--grep=^Update build for ")
	for _, want := range []string{
		"Update build for ",
		"MoE-Document: build",
		"MoE-Run: per-stage-code",
		"MoE-Workflow: sdlc",
	} {
		if !strings.Contains(log, want) {
			t.Fatalf("commit log missing %q:\n%s", want, log)
		}
	}
}

// runBuild refuses — both interactive and headless — when the run has
// no design canvas yet. The precheck fires before any session work, so
// the run dir gets no build/ subdirectory and no `work: update build`
// commit lands.
func TestRunBuildRefusesWithoutDesignCanvas(t *testing.T) {
	root := newTestBureaucracy(t)
	markBureaucracy(t, root)
	seedSdlcOneShotProject(t, root, "tele")
	t.Setenv("MOE_HOME", root)
	t.Setenv("NO_COLOR", "1")
	stubEditor(t)
	suppressNextStagePrompt(t)

	var out, errb bytes.Buffer
	// A run opened before every run carried a brief has no design canvas;
	// opened directly, since `moe sdlc new` now always captures one.
	if _, err := runopen.Open(root, "tele", run.Options{ID: "no-design", Workflow: sdlcWorkflow}); err != nil {
		t.Fatalf("open: %v", err)
	}

	type codeCall struct {
		label string
		run   func(*bytes.Buffer, *bytes.Buffer) int
	}
	for _, call := range []codeCall{
		{
			label: "runBuild interactive",
			run: func(o, e *bytes.Buffer) int {
				return runBuild([]string{"tele/no-design"}, o, e)
			},
		},
		{
			label: "openSdlcBuild headless",
			run: func(o, e *bytes.Buffer) int {
				return openSdlcBuild("tele", "no-design", true, "", o, e)
			},
		},
	} {
		out.Reset()
		errb.Reset()
		if code := call.run(&out, &errb); code == 0 {
			t.Fatalf("expected refusal exit for %s, got 0; stdout=%q stderr=%q", call.label, out.String(), errb.String())
		}
		if !strings.Contains(errb.String(), "design canvas missing") {
			t.Fatalf("expected design-canvas error for %s, got stderr=%q", call.label, errb.String())
		}
		if !strings.Contains(errb.String(), "moe sdlc design tele/no-design") {
			t.Fatalf("expected guidance to run design first for %s, got stderr=%q", call.label, errb.String())
		}
	}

	if _, err := os.Stat(filepath.Join(root, "projects", "tele", "runs", "no-design", "documents", "build")); !os.IsNotExist(err) {
		t.Fatalf("build dir should not exist after refusals: err=%v", err)
	}
	if log := gitLog(t, root, "--format=%s", "--grep=^Update build for "); strings.TrimSpace(log) != "" {
		t.Fatalf("no build commit should land on refusal; got:\n%s", log)
	}
}

// promptStageNextStage carries [Y/n/!] for workflows with a headless
// dispatcher and [Y/n] for those without. Bare `!` at an sdlc gate
// dispatches the next stage headless via openSdlcStage (one cascade
// step; headless skips the post-turn prompt). Workflows without a dispatcher — idea
// today — treat `!` as a typo: the option is absent from the bracket
// and the prefix-match falls through to the decline arm.
func TestPromptNextStageBangAdvancesOne(t *testing.T) {
	cases := []struct {
		name      string
		workflow  string
		input     string
		wantLabel string
		// wantArgs records the interactive next.Run args. wantHeadless
		// names the stage openSdlcStage should fire for; empty means
		// the headless path must not be invoked.
		wantArgs     []string
		wantHeadless string
	}{
		{name: "sdlc-bang-runs-headless", workflow: "sdlc", input: "!\n", wantLabel: "[Y/n/a/!]", wantHeadless: "build"},
		{name: "sdlc-default-runs-interactive", workflow: "sdlc", input: "\n", wantLabel: "[Y/n/a/!]", wantArgs: []string{"tele/fix-it"}},
		{name: "sdlc-y-runs-interactive", workflow: "sdlc", input: "y\n", wantLabel: "[Y/n/a/!]", wantArgs: []string{"tele/fix-it"}},
		{name: "sdlc-n-declines", workflow: "sdlc", input: "n\n", wantLabel: "[Y/n/a/!]"},
		{name: "idea-no-bang-option", workflow: dash.IdeaWorkflow, input: "!\n", wantLabel: "[Y/n]"},
		{name: "idea-default-runs", workflow: dash.IdeaWorkflow, input: "\n", wantLabel: "[Y/n]", wantArgs: []string{"tele/fix-it"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			headless := stubOpenSdlcStage(t, nil)
			rec := &promptDispatchRecord{}
			next := &command{
				Name: "build",
				Run: func(args []string, _, _ io.Writer) int {
					rec.ran = true
					rec.args = append([]string(nil), args...)
					return 0
				},
			}
			md := &run.Metadata{ID: "fix-it", Project: "tele", Workflow: tc.workflow, Status: run.StatusInProgress}

			r, w, err := os.Pipe()
			if err != nil {
				t.Fatal(err)
			}
			defer r.Close()
			if _, err := io.WriteString(w, tc.input); err != nil {
				t.Fatal(err)
			}
			w.Close()
			oldStdin := os.Stdin
			os.Stdin = r
			t.Cleanup(func() { os.Stdin = oldStdin })

			var stdout, stderr bytes.Buffer
			if code := promptStageNextStage(next, nil, nil, cascadeFixtureRoot(t, md), md, "moe "+tc.workflow+" code tele fix-it", &stdout, &stderr); code != 0 {
				t.Fatalf("promptStageNextStage exit=%d stderr=%q", code, stderr.String())
			}
			if !strings.Contains(stdout.String(), tc.wantLabel) {
				t.Fatalf("expected label %q in prompt, got: %q", tc.wantLabel, stdout.String())
			}
			if tc.wantHeadless != "" {
				if len(*headless) != 1 || (*headless)[0].stage != tc.wantHeadless || (*headless)[0].projectID != "tele" || (*headless)[0].runID != "fix-it" || !(*headless)[0].headless {
					t.Fatalf("openSdlcStage want one call for stage %q with (tele, fix-it, headless=true), got: %+v", tc.wantHeadless, *headless)
				}
				if rec.ran {
					t.Fatalf("interactive next.Run must not fire on `!`; got args=%v", rec.args)
				}
				return
			}
			if len(*headless) != 0 {
				t.Fatalf("openSdlcStage must not fire for %q, got: %+v", tc.name, *headless)
			}
			if tc.wantArgs == nil {
				if rec.ran {
					t.Fatalf("expected no dispatch, got args=%v", rec.args)
				}
				return
			}
			if !rec.ran {
				t.Fatalf("expected dispatch with args=%v, got none", tc.wantArgs)
			}
			if got, want := strings.Join(rec.args, " "), strings.Join(tc.wantArgs, " "); got != want {
				t.Fatalf("dispatched args = %q, want %q", got, want)
			}
		})
	}
}
