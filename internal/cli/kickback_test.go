package cli

import (
	"bytes"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/modulecollective/moe/internal/agent/agenttest"
	"github.com/modulecollective/moe/internal/git/gittest"
	"github.com/modulecollective/moe/internal/run"
	"github.com/modulecollective/moe/internal/sandbox"
)

const blockedReviewCanvas = `# Review

## Gate

` + "```json" + `
{"status":"blocked"}
` + "```" + `

## Findings

The retry loop in foo.go:42 never resets the counter — it spins forever.

## Evidence Reviewed

diff of foo.go; ran go test ./internal/foo.
`

// stubKickback swaps openKickbackSession for a recorder and restores it
// on cleanup. Returns pointers the caller asserts against after driving
// the prompt.
func stubKickback(t *testing.T) (ran *bool, doc *string) {
	t.Helper()
	var fired bool
	var gotDoc string
	old := openKickbackSession
	openKickbackSession = func(_ *run.Metadata, document, _, _ string, _ bool, _, _ io.Writer) int {
		fired = true
		gotDoc = document
		return 0
	}
	t.Cleanup(func() { openKickbackSession = old })
	return &fired, &gotDoc
}

func sdlcGroup(t *testing.T) *commandGroup {
	t.Helper()
	g, err := lookupGroup("sdlc")
	if err != nil {
		t.Fatal(err)
	}
	return g
}

// The same kickoff serves a design or build recovery.
func TestBuildKickbackKickoff(t *testing.T) {
	got := buildKickbackKickoff("sdlc", "review", blockedReviewCanvas)
	for _, want := range []string{
		"`moe sdlc review` returned a blocked gate",
		blockedReviewCanvas,
		"disposition and verification for each blocking finding",
		"In design, address findings on the canvas with the source tree read-only",
		"In build, cover every site in the diff with the same defect",
		"list the sites you swept",
		"the harness offers or retries `moe sdlc review`",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("kickoff missing %q:\n%s", want, got)
		}
	}
}

// TestPromptKickbackDefaultsToBuild: blank (reflex Enter) and an explicit
// `y` both kick back to build — the common "the reviewer is right, go fix
// it" path is a single keystroke.
func TestPromptKickbackDefaultsToBuild(t *testing.T) {
	for _, tc := range []struct{ name, input string }{
		{name: "blank", input: ""},
		{name: "explicit-y", input: "y"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ran, doc := stubKickback(t)
			feedStdin(t, tc.input)
			md := &run.Metadata{ID: "fix-it", Project: "tele", Workflow: "sdlc", Status: run.StatusInProgress}
			var stdout, stderr bytes.Buffer
			if code := promptKickback(sdlcGroup(t), nil, t.TempDir(), md, "review", blockedReviewCanvas, &stdout, &stderr); code != 0 {
				t.Fatalf("exit=%d stderr=%s", code, stderr.String())
			}
			if !*ran {
				t.Fatalf("expected a kickback dispatch, got none (stdout=%q)", stdout.String())
			}
			if *doc != "build" {
				t.Fatalf("kickback document = %q, want build", *doc)
			}
		})
	}
}

// TestPromptKickbackDToDesign: `d` routes the kickback to design instead
// of build — the escape hatch for "this is a design miss, not an impl bug."
func TestPromptKickbackDToDesign(t *testing.T) {
	ran, doc := stubKickback(t)
	feedStdin(t, "d")
	md := &run.Metadata{ID: "fix-it", Project: "tele", Workflow: "sdlc", Status: run.StatusInProgress}
	var stdout, stderr bytes.Buffer
	if code := promptKickback(sdlcGroup(t), nil, t.TempDir(), md, "review", blockedReviewCanvas, &stdout, &stderr); code != 0 {
		t.Fatalf("exit=%d stderr=%s", code, stderr.String())
	}
	if !*ran || *doc != "design" {
		t.Fatalf("expected kickback to design, ran=%v doc=%q", *ran, *doc)
	}
}

func TestReviewKickbackSandboxBoundary(t *testing.T) {
	const marker = "The retry counter resets before the next attempt."
	const readOnly = "Your project's source tree is exposed read-only as an additional"
	const writable = "Your project's source tree is exposed as an additional writable"
	for _, tc := range []struct {
		name, stage, key, action string
		headless                 bool
		wantPrompt, wantError    string
		wantStatus               string
	}{
		{
			name: "design-tracked-edit", stage: "design", key: "d", action: "edit",
			wantPrompt: readOnly, wantError: "sandbox has uncommitted tracked-file changes (design must not modify the project repo)",
			wantStatus: "M README.md",
		},
		{
			name: "design-commit", stage: "design", key: "d", action: "commit",
			wantPrompt: readOnly, wantError: "sandbox HEAD advanced during design",
		},
		{
			name: "design-untracked-scratch", stage: "design", key: "d", action: "scratch",
			wantPrompt: readOnly, wantStatus: "?? scratch.txt",
		},
		{
			name: "build-commit", stage: "build", key: "y", action: "commit", wantPrompt: writable,
		},
		{
			name: "headless-design-commit", stage: "design", headless: true, action: "commit",
			wantPrompt: readOnly, wantError: "sandbox HEAD advanced during design",
		},
		{
			name: "headless-build-commit", stage: "build", headless: true, action: "commit", wantPrompt: writable,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			const projectID, runID = "tele", "kickback-boundary"
			root := newTestBureaucracy(t)
			markBureaucracy(t, root)
			seedSdlcOneShotProject(t, root, projectID)
			t.Setenv("MOE_HOME", root)
			t.Setenv("MOE_FORCE_AGENT", "claude")
			t.Setenv("MOE_SERVE_AGENT", "")
			t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
			t.Setenv("NO_COLOR", "1")
			stubEditor(t)
			var stdout, stderr bytes.Buffer
			if code := runNew("sdlc", []string{"--seed", "--park", projectID + "/" + runID}, &stdout, &stderr); code != 0 {
				t.Fatalf("open run: exit=%d stderr=%q", code, &stderr)
			}
			md, err := run.Load(root, projectID, runID)
			if err != nil {
				t.Fatal(err)
			}
			writeStageCanvas(t, root, md, "design", readyDesign)
			writeStampedBuild(t, root, md)
			writeStageCanvas(t, root, md, "review", blockedReviewCanvas)
			gittest.Commit(t, root, "seed blocked review")
			originalHEAD := gittest.Output(t, filepath.Join(root, "projects", projectID, "src"), "rev-parse", "HEAD")

			observedPrompt := filepath.Join(t.TempDir(), "prompt")
			t.Setenv("MOE_TEST_KICKBACK_PROMPT", observedPrompt)
			t.Setenv("MOE_TEST_KICKBACK_ACTION", tc.action)
			agenttest.FakeOnPath(t, "claude", `#!/bin/sh
set -eu
while [ "$1" != --append-system-prompt ]; do shift; done
prompt=$2
printf '%s\n' "$prompt" > "$MOE_TEST_KICKBACK_PROMPT"
canvas=$(printf '%s\n' "$prompt" | awk '/Your canvas for this document is the single file:/ {getline; sub(/^ +/, ""); print; exit}')
if [ -n "$canvas" ]; then
  printf '# Design\n\n## Gate\n\n`+"\x60\x60\x60"+`json\n{"status":"ready"}\n`+"\x60\x60\x60"+`\n\n## Design review\n\n%s\n' '`+marker+`' > "$canvas"
else
`+fakeBuildCanvasesSnippet(marker)+`fi
clone=$(printf '%s\n' "$prompt" | awk '/^Your project.s source tree is exposed/ {getline; getline; sub(/^ +/, ""); print; exit}')
cd "$clone"
case "$MOE_TEST_KICKBACK_ACTION" in
  edit) printf 'tracked edit\n' >> README.md ;;
  commit)
    printf 'tracked edit\n' >> README.md
    git commit -am 'Reset the retry counter'
    ;;
  scratch) printf 'scratch notes\n' > scratch.txt ;;
esac
`)
			stdout.Reset()
			stderr.Reset()
			var code int
			if tc.headless {
				code = runKickbackSession(md, tc.stage, "review", blockedReviewCanvas, true, &stdout, &stderr)
			} else {
				feedStdin(t, tc.key)
				code = promptKickback(sdlcGroup(t), nil, root, md, "review", blockedReviewCanvas, &stdout, &stderr)
			}

			refused := tc.wantError != ""
			if (code != 0) != refused || (refused && !strings.Contains(stderr.String(), tc.wantError)) {
				t.Fatalf("exit=%d, want refusal %q; stdout=%q stderr=%q", code, tc.wantError, &stdout, &stderr)
			}
			if tc.action == "edit" && !strings.Contains(stderr.String(), "README.md") {
				t.Errorf("tracked-edit refusal did not name README.md: %s", &stderr)
			}
			next := "next: moe sdlc review " + projectID + "/" + runID
			if got, want := strings.Contains(stdout.String(), next), !refused && !tc.headless; got != want {
				t.Errorf("review offer present=%t, want %t; stdout=%q", got, want, &stdout)
			}
			prompt, err := os.ReadFile(observedPrompt)
			if err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(string(prompt), tc.wantPrompt) {
				t.Errorf("agent prompt missing %q", tc.wantPrompt)
			}
			// The run-history contract rides build's Committing section
			// into both kickback routes; design stays read-only without it.
			if got, want := strings.Contains(string(prompt), integrateDefaultContract), tc.stage == "build"; got != want {
				t.Errorf("%s prompt carries the integrate-default contract = %t, want %t", tc.stage, got, want)
			}

			wf, err := lookupWorkflow(md.Workflow)
			if err != nil {
				t.Fatal(err)
			}
			if ok, err := wf.CheckStageGate(root, md, tc.stage); err != nil || !ok {
				t.Fatalf("%s canvas gate: ready=%t err=%v", tc.stage, ok, err)
			}
			canvases := []string{run.ContentPath(projectID, runID, "design")}
			if tc.stage == "build" {
				canvases = []string{
					run.ContentFilePath(projectID, runID, "build", "code.md"),
					run.ContentFilePath(projectID, runID, "build", "test.md"),
				}
			}
			for _, path := range canvases {
				if got := gittest.Output(t, root, "show", "main:"+path); !strings.Contains(got, marker) {
					t.Errorf("%s on main missing the recovery result: %q", path, got)
				}
			}

			clone := sandbox.Path(root, projectID, runID)
			if got := gittest.Output(t, clone, "status", "--porcelain"); got != tc.wantStatus {
				t.Errorf("source status=%q, want %q", got, tc.wantStatus)
			}
			branch := "refs/heads/moe/" + runID
			if tc.action == "commit" {
				if got := gittest.Output(t, clone, "log", "-1", "--format=%P %s", branch); got != originalHEAD+" Reset the retry counter" {
					t.Errorf("source branch lost the recovery commit: %q", got)
				}
			} else if got := gittest.Output(t, clone, "rev-parse", "HEAD"); got != originalHEAD {
				t.Errorf("source HEAD=%s, want %s", got, originalHEAD)
			}
			t.Logf("exit=%d, refusal=%q, review offer=%t, source status=%q; %s prompt and ready canvas on main verified",
				code, tc.wantError, strings.Contains(stdout.String(), next), tc.wantStatus, tc.stage)
		})
	}
}

// integrateDefaultContract is the build Committing sentence on run
// history, as rendered into the stage prompt.
const integrateDefaultContract = "When you integrate the default branch, leave the run commits rebased onto\nit, with no merge commits of their own."

// TestPromptKickbackNParks: `n` declines without dispatching — the run
// stays parked at the blocked stage for the operator to return to.
func TestPromptKickbackNParks(t *testing.T) {
	ran, _ := stubKickback(t)
	feedStdin(t, "n")
	md := &run.Metadata{ID: "fix-it", Project: "tele", Workflow: "sdlc", Status: run.StatusInProgress}
	var stdout, stderr bytes.Buffer
	if code := promptKickback(sdlcGroup(t), nil, t.TempDir(), md, "review", blockedReviewCanvas, &stdout, &stderr); code != 0 {
		t.Fatalf("exit=%d stderr=%s", code, stderr.String())
	}
	if *ran {
		t.Fatalf("`n` must not dispatch a kickback")
	}
}

// TestPromptKickbackScuttle: `x` dispatches the scuttle (close) command
// with [project/run] and never fires a kickback.
func TestPromptKickbackScuttle(t *testing.T) {
	ran, _ := stubKickback(t)
	var scuttleRan bool
	var scuttleArgs []string
	scuttle := &command{
		Name: "close",
		Run: func(args []string, _, _ io.Writer) int {
			scuttleRan = true
			scuttleArgs = append([]string(nil), args...)
			return 0
		},
	}
	feedStdin(t, "x")
	md := &run.Metadata{ID: "fix-it", Project: "tele", Workflow: "sdlc", Status: run.StatusInProgress}
	var stdout, stderr bytes.Buffer
	if code := promptKickback(sdlcGroup(t), scuttle, t.TempDir(), md, "review", blockedReviewCanvas, &stdout, &stderr); code != 0 {
		t.Fatalf("exit=%d stderr=%s", code, stderr.String())
	}
	if *ran {
		t.Fatalf("`x` must not dispatch a kickback")
	}
	if !scuttleRan {
		t.Fatalf("expected scuttle to dispatch on `x`")
	}
	if got, want := strings.Join(scuttleArgs, " "), "tele/fix-it"; got != want {
		t.Fatalf("scuttle args = %q, want %q", got, want)
	}
}

// TestPromptKickbackPrintsCanvasAndLabel: the blocked canvas is printed
// verbatim above the [Y/n/d/x] menu so the operator reads the findings
// before choosing, and the legend names every option.
func TestPromptKickbackPrintsCanvasAndLabel(t *testing.T) {
	stubKickback(t)
	feedStdin(t, "n")
	md := &run.Metadata{ID: "fix-it", Project: "tele", Workflow: "sdlc", Status: run.StatusInProgress}
	scuttle := &command{Name: "close", Run: func(_ []string, _, _ io.Writer) int { return 0 }}
	var stdout, stderr bytes.Buffer
	if code := promptKickback(sdlcGroup(t), scuttle, t.TempDir(), md, "review", blockedReviewCanvas, &stdout, &stderr); code != 0 {
		t.Fatalf("exit=%d stderr=%s", code, stderr.String())
	}
	got := stdout.String()
	if !strings.Contains(got, blockedReviewCanvas) {
		t.Errorf("canvas not printed verbatim:\n%s", got)
	}
	if !strings.Contains(got, "review blocked — kick back to fix? [Y/n/d/x]") {
		t.Errorf("expected kickback label, got:\n%s", got)
	}
	if !strings.Contains(got, "Y = kick back to build · n = decline (park) · d = kick back to design · x = scuttle (close)") {
		t.Errorf("expected full legend, got:\n%s", got)
	}
	if i, j := strings.Index(got, blockedReviewCanvas), strings.Index(got, "[Y/n/d/x]"); i < 0 || j < 0 || i >= j {
		t.Errorf("canvas should appear above the prompt; canvas=%d prompt=%d", i, j)
	}
}

// TestPromptKickbackNoDesignDropsD: a workflow group without a design
// command drops `d` from the label, and typing `d` collapses to a
// decline (no dispatch). Pins the design feature-gate so the menu stays
// honest for a future sdlc-shaped workflow without a design stage.
func TestPromptKickbackNoDesignDropsD(t *testing.T) {
	ran, _ := stubKickback(t)
	g := newCommandGroup("sdlc-nodesign", "")
	g.Register(&command{Name: "build", Run: func(_ []string, _, _ io.Writer) int { return 0 }})
	feedStdin(t, "d")
	md := &run.Metadata{ID: "fix-it", Project: "tele", Workflow: "sdlc", Status: run.StatusInProgress}
	var stdout, stderr bytes.Buffer
	if code := promptKickback(g, nil, t.TempDir(), md, "review", blockedReviewCanvas, &stdout, &stderr); code != 0 {
		t.Fatalf("exit=%d stderr=%s", code, stderr.String())
	}
	got := stdout.String()
	if !strings.Contains(got, "[Y/n]") {
		t.Errorf("expected [Y/n] label without /d or /x, got:\n%s", got)
	}
	if strings.Contains(got, "/d") {
		t.Errorf("design-less group must not offer /d, got:\n%s", got)
	}
	if *ran {
		t.Errorf("`d` with no design command must decline, not dispatch")
	}
}

// TestPromptNextStageOverrideKickbackRouting drives the routing decision
// at the chain-prompt entry point. Against non-terminal stdin the
// blocked branch prints a back-pointing nudge (`next: moe sdlc build …`),
// while a ready gate keeps today's forward nudge (`next: moe sdlc
// push …`). This is the guard that the kickback reshaping only fires on
// `blocked`, and that the non-TTY caller never auto-walks forward past a
// block.
func TestPromptNextStageOverrideKickbackRouting(t *testing.T) {
	cases := []struct {
		name   string
		status string
		want   string
	}{
		{name: "blocked kicks back", status: "blocked", want: "next: moe sdlc build tele/fix-it (review blocked — kick back to fix)"},
		{name: "ready walks forward", status: "ready", want: "next: moe sdlc push tele/fix-it"},
	}

	devnull, err := os.Open(os.DevNull)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { devnull.Close() })
	oldStdin := os.Stdin
	os.Stdin = devnull
	t.Cleanup(func() { os.Stdin = oldStdin })

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			root := newTestBureaucracy(t)
			body := "# Review\n\n## Gate\n\n```json\n{\"status\":\"" + tc.status + "\"}\n```\n\n## Findings\n\nx\n"
			md := &run.Metadata{ID: "fix-it", Project: "tele", Workflow: "sdlc", Status: run.StatusInProgress}
			commitReviewCanvas(t, root, md, body)
			var stdout, stderr bytes.Buffer
			if code := promptNextStageOverride(root, md, "review", "", false, &stdout, &stderr); code != 0 {
				t.Fatalf("exit=%d stderr=%s", code, stderr.String())
			}
			if !strings.Contains(stdout.String(), tc.want) {
				t.Fatalf("want %q, got: %q", tc.want, stdout.String())
			}
		})
	}
}

// TestPromptNextStageOverrideRecoveryReoffersGate pins the no-double-
// kickback contract directly. A kickback opens build/design with
// NextStageOverride set to the blocked stage; when that recovery turn
// closes, the chain re-enters promptNextStageOverride with
// justFinished="build" and override="review". Even with the blocked
// review canvas still on disk, the prompt must re-offer the review gate
// (`next: moe sdlc review …`) — NOT reshape into another kickback. This
// guards the override-set / justFinished-not-review path that stops
// the post-fix loop from recursing into a second kickback offer.
func TestPromptNextStageOverrideRecoveryReoffersGate(t *testing.T) {
	devnull, err := os.Open(os.DevNull)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { devnull.Close() })
	oldStdin := os.Stdin
	os.Stdin = devnull
	t.Cleanup(func() { os.Stdin = oldStdin })

	root := t.TempDir()
	// The blocked review canvas is still on disk from the gate that
	// kicked back — if the guard regressed, the prompt would re-read it
	// and re-offer a kickback instead of the gate.
	canvas := filepath.Join(root, run.ContentPath("tele", "fix-it", "review"))
	if err := os.MkdirAll(filepath.Dir(canvas), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(canvas, []byte(blockedReviewCanvas), 0o644); err != nil {
		t.Fatal(err)
	}
	md := &run.Metadata{ID: "fix-it", Project: "tele", Workflow: "sdlc", Status: run.StatusInProgress}
	var stdout, stderr bytes.Buffer
	// Recovery turn: justFinished="build", override="review". The build
	// is stamped, so the readiness check lets the override through.
	writeStampedBuild(t, root, md)
	if code := promptNextStageOverride(root, md, "build", "review", false, &stdout, &stderr); code != 0 {
		t.Fatalf("exit=%d stderr=%s", code, stderr.String())
	}
	got := stdout.String()
	if want := "next: moe sdlc review tele/fix-it"; !strings.Contains(got, want) {
		t.Fatalf("recovery turn must re-offer the review gate; want %q, got: %q", want, got)
	}
	if strings.Contains(got, "kick back to fix") {
		t.Fatalf("recovery turn must not reshape into a kickback, got: %q", got)
	}
}

// TestPromptKickbackEOFParks: a bare Ctrl-D parks the run, same as `n`
// — the Y default (kick back to build) must not be reachable by an
// abort key. Sibling of TestPromptKickbackNParks; withStdinLine("")
// rather than feedStdin because feedStdin's appended newline would
// make this a reflex Enter instead.
func TestPromptKickbackEOFParks(t *testing.T) {
	ran, _ := stubKickback(t)
	withStdinLine(t, "")
	md := &run.Metadata{ID: "fix-it", Project: "tele", Workflow: "sdlc", Status: run.StatusInProgress}
	var stdout, stderr bytes.Buffer
	if code := promptKickback(sdlcGroup(t), nil, t.TempDir(), md, "review", blockedReviewCanvas, &stdout, &stderr); code != 0 {
		t.Fatalf("exit=%d stderr=%s", code, stderr.String())
	}
	if *ran {
		t.Fatalf("bare Ctrl-D must not dispatch a kickback (stdout=%q)", stdout.String())
	}
}
