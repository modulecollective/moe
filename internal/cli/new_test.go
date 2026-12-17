package cli

import (
	"bytes"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/modulecollective/moe/internal/trailers/trailerstest"
)

// todayDateSuffix returns the current local date in YYYY-MM-DD form —
// the same suffix run.nextFreeDatedID appends on an IDBase collision.
func todayDateSuffix() string {
	return time.Now().Local().Format("2006-01-02")
}

// suppressNextStagePrompt redirects os.Stdin to a regular file so
// promptNextStage's stdinIsTerminal probe returns false and it just
// prints the next-stage hint instead of chaining into the next stage's
// command. Without this the test inherits the operator's terminal,
// promptNextStage sees a tty, and a default-yes design prompt fires
// runDesign — which tries to launch the real `claude` binary.
func suppressNextStagePrompt(t *testing.T) {
	t.Helper()
	f, err := os.CreateTemp(t.TempDir(), "stdin-*.txt")
	if err != nil {
		t.Fatal(err)
	}
	oldStdin := os.Stdin
	os.Stdin = f
	t.Cleanup(func() {
		os.Stdin = oldStdin
		f.Close()
	})
}

// After reorderFlags hoists every --foo to the front, stdlib `flag`
// rejects unknown ones outright rather than silently taking them as
// slugs. That's the belt-and-braces behavior the design called for.
func TestRunNewRejectsUnknownFlagLookalike(t *testing.T) {
	root := newTestBureaucracy(t)
	markBureaucracy(t, root)
	trailerstest.SeedProject(t, root, "tele")
	t.Setenv("MOE_HOME", root)
	t.Setenv("NO_COLOR", "1")

	var out, errb bytes.Buffer
	code := runNew("sdlc", []string{"--seed", "tele/some-slug", "--bogus"}, &out, &errb)
	if code != 2 {
		t.Fatalf("expected usage exit (2), got %d stderr=%q", code, errb.String())
	}
	if !strings.Contains(errb.String(), "bogus") {
		t.Fatalf("expected error naming --bogus, got: %q", errb.String())
	}
}

// The positional must be `<project>/<slug>`; a
// bare project token is the old shape and now rejected.
func TestRunNewRequiresSlugPositional(t *testing.T) {
	root := newTestBureaucracy(t)
	markBureaucracy(t, root)
	trailerstest.SeedProject(t, root, "tele")
	t.Setenv("MOE_HOME", root)
	t.Setenv("NO_COLOR", "1")

	var out, errb bytes.Buffer
	code := runNew("sdlc", []string{"--seed", "tele"}, &out, &errb)
	if code != 2 {
		t.Fatalf("expected usage exit (2), got %d stderr=%q", code, errb.String())
	}
	if !strings.Contains(errb.String(), "<project>/<run>") {
		t.Fatalf("expected slug-shape hint, got: %q", errb.String())
	}
}

// A non-canonical slug (uppercase, spaces, …) must be rejected at the
// verb boundary so silent slugify can't paper over operator typos.
func TestRunNewRejectsNonCanonicalSlug(t *testing.T) {
	root := newTestBureaucracy(t)
	markBureaucracy(t, root)
	trailerstest.SeedProject(t, root, "tele")
	t.Setenv("MOE_HOME", root)
	t.Setenv("NO_COLOR", "1")

	var out, errb bytes.Buffer
	code := runNew("sdlc", []string{"--seed", "tele/Foo_Bar"}, &out, &errb)
	if code != 2 {
		t.Fatalf("expected usage exit (2), got %d stderr=%q", code, errb.String())
	}
	if !strings.Contains(errb.String(), "lowercase kebab") {
		t.Fatalf("expected slug-shape error, got: %q", errb.String())
	}
}

// Collision on an operator-typed slug fails loud with a suggestion
// (no silent -2 auto-suffix).
func TestRunNewSlugCollisionFailsLoudWithSuggestion(t *testing.T) {
	root := newTestBureaucracy(t)
	markBureaucracy(t, root)
	trailerstest.SeedProject(t, root, "tele")
	t.Setenv("MOE_HOME", root)
	t.Setenv("NO_COLOR", "1")
	suppressNextStagePrompt(t)

	if code := runNew("sdlc", []string{"--seed", "tele/fix-the-thing"}, &bytes.Buffer{}, &bytes.Buffer{}); code != 0 {
		t.Fatal("first runNew failed")
	}
	var out, errb bytes.Buffer
	code := runNew("sdlc", []string{"--seed", "tele/fix-the-thing"}, &out, &errb)
	if code == 0 {
		t.Fatalf("expected non-zero on slug collision, got 0; stdout=%q", out.String())
	}
	msg := errb.String()
	for _, want := range []string{`"fix-the-thing"`, `"fix-the-thing-2"`} {
		if !strings.Contains(msg, want) {
			t.Errorf("error missing %q:\n%s", want, msg)
		}
	}
}

// writingEditor points EDITOR at a script that appends content to the
// file it's handed, so --seed's editor capture produces a body that
// differs from the stub (unlike stubEditor's no-op `true`).
func writingEditor(t *testing.T, content string) {
	t.Helper()
	script := filepath.Join(t.TempDir(), "seed-editor.sh")
	if err := os.WriteFile(script, []byte("#!/bin/sh\nprintf '"+content+"\\n' >> \"$1\"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("EDITOR", script)
	t.Setenv("VISUAL", "")
}

// --park opens the run and prints the next-stage hint without prompting.
// The assertion doubles as the "no chain prompt" check: the interactive
// prompt's "run now?" text must never appear.
func TestRunNewParkPrintsHintAndExits(t *testing.T) {
	root := newTestBureaucracy(t)
	markBureaucracy(t, root)
	trailerstest.SeedProject(t, root, "tele")
	t.Setenv("MOE_HOME", root)
	t.Setenv("NO_COLOR", "1")

	var out, errb bytes.Buffer
	code := runNew("sdlc", []string{"--seed", "--park", "tele/park-me"}, &out, &errb)
	if code != 0 {
		t.Fatalf("exit=%d stderr=%q", code, errb.String())
	}
	if !strings.Contains(out.String(), "opened run tele/park-me") {
		t.Fatalf("missing open confirmation: %q", out.String())
	}
	if !strings.Contains(out.String(), "next: moe sdlc design tele/park-me") {
		t.Fatalf("missing next-stage hint: %q", out.String())
	}
	if strings.Contains(out.String(), "run now?") {
		t.Fatalf("--park must not print the chain prompt: %q", out.String())
	}
}

// --seed pops the editor and opens the run with the edited body as its
// first-stage (design) seed — the same SeedDocs mechanism promote uses.
func TestRunNewSeedOpensWithEditedBody(t *testing.T) {
	root := newTestBureaucracy(t)
	markBureaucracy(t, root)
	trailerstest.SeedProject(t, root, "tele")
	t.Setenv("MOE_HOME", root)
	t.Setenv("NO_COLOR", "1")
	writingEditor(t, "Design the thing")
	suppressNextStagePrompt(t)

	var out, errb bytes.Buffer
	code := runNew("sdlc", []string{"--seed", "tele/seeded"}, &out, &errb)
	if code != 0 {
		t.Fatalf("exit=%d stderr=%q", code, errb.String())
	}
	if !strings.Contains(out.String(), "opened run tele/seeded") {
		t.Fatalf("missing open confirmation: %q", out.String())
	}
	body, err := os.ReadFile(filepath.Join(root, "projects", "tele", "runs", "seeded", "documents", "design", "content.md"))
	if err != nil {
		t.Fatalf("seeded design doc missing: %v", err)
	}
	if !strings.Contains(string(body), "Design the thing") {
		t.Fatalf("edited seed body not on the first-stage canvas: %q", body)
	}
	// The stub H1 (# slug) rides along above the operator's addition.
	if !strings.Contains(string(body), "# seeded") {
		t.Fatalf("stub heading missing from seeded canvas: %q", body)
	}
}

// --seed --park is the operator's stated common case: mint the run from
// an editor seed and walk away, no chain prompt.
func TestRunNewSeedParkComposition(t *testing.T) {
	root := newTestBureaucracy(t)
	markBureaucracy(t, root)
	trailerstest.SeedProject(t, root, "tele")
	t.Setenv("MOE_HOME", root)
	t.Setenv("NO_COLOR", "1")
	writingEditor(t, "walk away seed")

	var out, errb bytes.Buffer
	code := runNew("sdlc", []string{"--seed", "--park", "tele/seed-park"}, &out, &errb)
	if code != 0 {
		t.Fatalf("exit=%d stderr=%q", code, errb.String())
	}
	if !strings.Contains(out.String(), "next: moe sdlc design tele/seed-park") {
		t.Fatalf("missing next-stage hint: %q", out.String())
	}
	if strings.Contains(out.String(), "run now?") {
		t.Fatalf("--park must not print the chain prompt: %q", out.String())
	}
	body, err := os.ReadFile(filepath.Join(root, "projects", "tele", "runs", "seed-park", "documents", "design", "content.md"))
	if err != nil {
		t.Fatalf("seeded design doc missing: %v", err)
	}
	if !strings.Contains(string(body), "walk away seed") {
		t.Fatalf("edited seed body not on the first-stage canvas: %q", body)
	}
}

// An unchanged stub (editor is a no-op) mints nothing — an accidental
// sdlc run is a dashboard entry that needs an explicit close, so --seed
// aborts rather than capturing a bare heading.
func TestRunNewSeedAbortsOnUnchangedStub(t *testing.T) {
	root := newTestBureaucracy(t)
	markBureaucracy(t, root)
	trailerstest.SeedProject(t, root, "tele")
	t.Setenv("MOE_HOME", root)
	t.Setenv("NO_COLOR", "1")
	t.Setenv("EDITOR", "true") // leaves the stub untouched
	t.Setenv("VISUAL", "")

	var out, errb bytes.Buffer
	code := runNew("sdlc", []string{"--seed", "tele/untouched"}, &out, &errb)
	if code == 0 {
		t.Fatalf("expected non-zero on unchanged stub, got 0; stdout=%q", out.String())
	}
	if !strings.Contains(errb.String(), "seed blank or unchanged") {
		t.Fatalf("expected 'seed blank or unchanged' abort, got: %q", errb.String())
	}
	if _, err := os.Stat(filepath.Join(root, "projects", "tele", "runs", "untouched")); !os.IsNotExist(err) {
		t.Fatalf("aborted --seed must mint nothing; run dir exists (err=%v)", err)
	}
}

// --seed needs an editor; with neither $EDITOR nor $VISUAL set it fails
// before touching disk.
func TestRunNewSeedRequiresEditor(t *testing.T) {
	root := newTestBureaucracy(t)
	markBureaucracy(t, root)
	trailerstest.SeedProject(t, root, "tele")
	t.Setenv("MOE_HOME", root)
	t.Setenv("NO_COLOR", "1")
	noEditor(t)

	var out, errb bytes.Buffer
	code := runNew("sdlc", []string{"--seed", "tele/no-ed"}, &out, &errb)
	if code == 0 {
		t.Fatalf("expected non-zero with no editor, got 0; stdout=%q", out.String())
	}
	if !strings.Contains(errb.String(), "needs an editor") {
		t.Fatalf("expected editor-required error, got: %q", errb.String())
	}
}

// --seed pre-flights the slug before the editor pops: a collision fails
// fast and the editor never runs (so the operator never types into a
// tempfile we'd throw away). The fake editor bumps a counter; after the
// colliding second --seed it must still read zero.
func TestRunNewSeedSlugPreflightFiresBeforeEditor(t *testing.T) {
	root := newTestBureaucracy(t)
	markBureaucracy(t, root)
	trailerstest.SeedProject(t, root, "tele")
	t.Setenv("MOE_HOME", root)
	t.Setenv("NO_COLOR", "1")
	suppressNextStagePrompt(t)

	// First run takes the slug via a plain (non-seed) open.
	if code := runNew("sdlc", []string{"--seed", "tele/taken"}, &bytes.Buffer{}, &bytes.Buffer{}); code != 0 {
		t.Fatal("setup open failed")
	}

	editorDir := t.TempDir()
	marker := filepath.Join(editorDir, "ran")
	script := filepath.Join(editorDir, "counting-editor.sh")
	if err := os.WriteFile(script, []byte("#!/bin/sh\nprintf 'ran\\n' >> "+marker+"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("EDITOR", script)
	t.Setenv("VISUAL", "")

	var out, errb bytes.Buffer
	code := runNew("sdlc", []string{"--seed", "tele/taken"}, &out, &errb)
	if code == 0 {
		t.Fatalf("expected non-zero on slug collision, got 0; stdout=%q", out.String())
	}
	if !strings.Contains(errb.String(), "already used") {
		t.Fatalf("expected collision error, got: %q", errb.String())
	}
	if _, err := os.Stat(marker); !os.IsNotExist(err) {
		t.Fatalf("editor ran before the slug pre-flight (marker exists, err=%v)", err)
	}
}

// --ship opens the run and cascades every stage headless to the ship —
// the flag twin of typing `!!` at the chain prompt. Stub the stage
// dispatcher and the cascade push so the test asserts on what the
// cascade machinery received without standing up real sessions.
func TestRunNewShipCascadesToShip(t *testing.T) {
	root := newTestBureaucracy(t)
	markBureaucracy(t, root)
	trailerstest.SeedProject(t, root, "tele")
	t.Setenv("MOE_HOME", root)
	t.Setenv("NO_COLOR", "1")

	stages := stubOpenSdlcStage(t, nil)
	pushes := stubPushFromCascade(t, 0, nil)

	var out, errb bytes.Buffer
	code := runNew("sdlc", []string{"--seed", "--ship", "tele/ship-me"}, &out, &errb)
	if code != 0 {
		t.Fatalf("exit=%d stderr=%q stdout=%q", code, errb.String(), out.String())
	}
	if !strings.Contains(out.String(), "opened run tele/ship-me") {
		t.Fatalf("missing open confirmation: %q", out.String())
	}
	want := []string{"design", "build", "review"}
	if len(*stages) != len(want) {
		t.Fatalf("openSdlcStage invocations: got %d, want %d (%+v)", len(*stages), len(want), *stages)
	}
	for i, w := range want {
		inv := (*stages)[i]
		if inv.stage != w || inv.projectID != "tele" || inv.runID != "ship-me" || !inv.headless {
			t.Fatalf("openSdlcStage[%d] = %+v, want stage=%q tele/ship-me headless", i, inv, w)
		}
	}
	if len(*pushes) != 1 {
		t.Fatalf("pushFromCascade invocations = %d, want 1 (%+v)", len(*pushes), *pushes)
	}
	if !strings.Contains(out.String(), "— shipped") {
		t.Fatalf("cascade summary missing ship marker: %q", out.String())
	}
	if strings.Contains(out.String(), "run now?") {
		t.Fatalf("--ship must not print the chain prompt: %q", out.String())
	}
}

// The consent ladder on `new` is the same ladder the stage verbs
// carry: --ship maps to `!!`, and
// the mode each answer sets is what the stages actually run under. The
// stub records currentRideMode from inside the cascade, which is the
// seam that matters — a flag that opened the run and cascaded but
// carried no consent is exactly the failure this closes.
func TestRunNewCascadeLadderCarriesConsent(t *testing.T) {
	for _, tc := range []struct {
		flag string
		want rideMode
	}{
		{flag: "--ship", want: rideNone},
	} {
		t.Run(tc.flag, func(t *testing.T) {
			root := newTestBureaucracy(t)
			markBureaucracy(t, root)
			trailerstest.SeedProject(t, root, "tele")
			t.Setenv("MOE_HOME", root)
			t.Setenv("NO_COLOR", "1")

			stages := stubOpenSdlcStage(t, nil)
			stubPushFromCascade(t, 0, nil)
			var modes []rideMode
			prev := openSdlcStage
			openSdlcStage = func(stage, projectID, runID string, headless bool, so, se io.Writer) int {
				modes = append(modes, currentRideMode)
				return prev(stage, projectID, runID, headless, so, se)
			}
			t.Cleanup(func() { openSdlcStage = prev })

			var out, errb bytes.Buffer
			if code := runNew("sdlc", []string{"--seed", tc.flag, "tele/ladder"}, &out, &errb); code != 0 {
				t.Fatalf("exit=%d stderr=%q", code, errb.String())
			}
			if len(*stages) == 0 {
				t.Fatalf("%s cascaded nothing", tc.flag)
			}
			for i, got := range modes {
				if got != tc.want {
					t.Fatalf("stage %d ran under ride mode %v, want %v", i, got, tc.want)
				}
			}
			if strings.Contains(out.String(), "run now?") {
				t.Errorf("%s must not print the chain prompt: %q", tc.flag, out.String())
			}
		})
	}
}

// --park is the opposite tail to every rung, not just --ship, and the
// message names the rung the operator actually typed.
func TestRunNewParkExcludesEveryCascadeRung(t *testing.T) {
	for _, flag := range []string{"--ship"} {
		t.Run(flag, func(t *testing.T) {
			root := newTestBureaucracy(t)
			markBureaucracy(t, root)
			trailerstest.SeedProject(t, root, "tele")
			t.Setenv("MOE_HOME", root)
			t.Setenv("NO_COLOR", "1")

			var out, errb bytes.Buffer
			code := runNew("sdlc", []string{"--seed", flag, "--park", "tele/both"}, &out, &errb)
			if code != 2 {
				t.Fatalf("expected usage exit (2), got %d stderr=%q", code, errb.String())
			}
			if !strings.Contains(errb.String(), "opposite tails") || !strings.Contains(errb.String(), flag) {
				t.Errorf("expected an opposite-tails error naming %s, got: %q", flag, errb.String())
			}
		})
	}
}

// --ship and --park are opposite tails — reject the combination at the
// verb boundary, before any open commit.
func TestRunNewShipParkMutuallyExclusive(t *testing.T) {
	root := newTestBureaucracy(t)
	markBureaucracy(t, root)
	trailerstest.SeedProject(t, root, "tele")
	t.Setenv("MOE_HOME", root)
	t.Setenv("NO_COLOR", "1")

	var out, errb bytes.Buffer
	code := runNew("sdlc", []string{"--seed", "--ship", "--park", "tele/both"}, &out, &errb)
	if code != 2 {
		t.Fatalf("expected usage exit (2), got %d stderr=%q", code, errb.String())
	}
	if !strings.Contains(errb.String(), "opposite tails") {
		t.Fatalf("expected opposite-tails error, got: %q", errb.String())
	}
	if _, err := os.Stat(filepath.Join(root, "projects", "tele", "runs", "both")); !os.IsNotExist(err) {
		t.Fatalf("usage error must mint nothing; run dir exists (err=%v)", err)
	}
}

// A workflow with no registered cascade dispatcher can't cascade —
// --ship refuses at flag-parse time, before minting a run it couldn't
// ship. Every workflow ships with a dispatcher today, so simulate the
// gap by pulling twin's out of the registry for the duration of the test;
// the `new` facade is generic, so the preflight is what keeps a future
// dispatcher-less workflow from minting a run it can't walk.
func TestRunNewShipRefusedWithoutDispatcher(t *testing.T) {
	root := newTestBureaucracy(t)
	markBureaucracy(t, root)
	trailerstest.SeedProject(t, root, "tele")
	t.Setenv("MOE_HOME", root)
	t.Setenv("NO_COLOR", "1")

	prev := cascadeDispatchers[sdlcWorkflow]
	delete(cascadeDispatchers, sdlcWorkflow)
	t.Cleanup(func() { cascadeDispatchers[sdlcWorkflow] = prev })

	var out, errb bytes.Buffer
	code := runNew(sdlcWorkflow, []string{"--seed", "--ship", "tele/no-cascade"}, &out, &errb)
	if code != 2 {
		t.Fatalf("expected usage exit (2), got %d stderr=%q", code, errb.String())
	}
	if !strings.Contains(errb.String(), "no cascade") {
		t.Fatalf("expected no-cascade refusal, got: %q", errb.String())
	}
	if _, err := os.Stat(filepath.Join(root, "projects", "tele", "runs", "no-cascade")); !os.IsNotExist(err) {
		t.Fatalf("refused --ship must mint nothing; run dir exists (err=%v)", err)
	}
}

// --seed --ship composes: capture the editor seed, then cascade to the
// ship. The seed lands on the first-stage canvas and the cascade walks
// every stage headless.
func TestRunNewSeedShipComposition(t *testing.T) {
	root := newTestBureaucracy(t)
	markBureaucracy(t, root)
	trailerstest.SeedProject(t, root, "tele")
	t.Setenv("MOE_HOME", root)
	t.Setenv("NO_COLOR", "1")
	writingEditor(t, "ship this seed")

	stages := stubOpenSdlcStage(t, nil)
	pushes := stubPushFromCascade(t, 0, nil)

	var out, errb bytes.Buffer
	code := runNew("sdlc", []string{"--seed", "--ship", "tele/seed-ship"}, &out, &errb)
	if code != 0 {
		t.Fatalf("exit=%d stderr=%q stdout=%q", code, errb.String(), out.String())
	}
	body, err := os.ReadFile(filepath.Join(root, "projects", "tele", "runs", "seed-ship", "documents", "design", "content.md"))
	if err != nil {
		t.Fatalf("seeded design doc missing: %v", err)
	}
	if !strings.Contains(string(body), "ship this seed") {
		t.Fatalf("edited seed body not on the first-stage canvas: %q", body)
	}
	if len(*stages) != 3 {
		t.Fatalf("openSdlcStage invocations: got %d, want 3 (%+v)", len(*stages), *stages)
	}
	if len(*pushes) != 1 {
		t.Fatalf("pushFromCascade invocations = %d, want 1 (%+v)", len(*pushes), *pushes)
	}
	if !strings.Contains(out.String(), "— shipped") {
		t.Fatalf("cascade summary missing ship marker: %q", out.String())
	}
}

func TestRunNewAgentHelpNamesPersistenceBoundary(t *testing.T) {
	var out, errb bytes.Buffer
	code := runNew("sdlc", []string{"--seed", "--help"}, &out, &errb)
	if code != 2 {
		t.Fatalf("expected help exit (2), got %d stdout=%q stderr=%q", code, out.String(), errb.String())
	}
	got := errb.String()
	if !strings.Contains(got, "Explicit values persist to run.json; omitted values resolve at stage time") {
		t.Fatalf("help missing agent persistence boundary:\n%s", got)
	}
	if !strings.Contains(got, "model stylesheet, then claude") {
		t.Fatalf("help missing fallback step:\n%s", got)
	}
	if !strings.Contains(got, "$MOE_FORCE_AGENT overrides backend selection") {
		t.Fatalf("help missing process override:\n%s", got)
	}
}

func TestRunNewHelpMatchesWorkflowOptions(t *testing.T) {
	for _, workflow := range []string{"sdlc"} {
		t.Run(workflow, func(t *testing.T) {
			var out, errb bytes.Buffer
			if code := Run([]string{workflow, "new", "--help"}, &out, &errb); code != 2 || out.Len() != 0 {
				t.Fatalf("help: exit=%d stdout=%q stderr=%q", code, out.String(), errb.String())
			}
			got := errb.String()
			for _, name := range []string{"agent", "seed", "park"} {
				for _, spelling := range []string{"--" + name, "\n  -" + name} {
					if !strings.Contains(got, spelling) {
						t.Errorf("help missing %s:\n%s", spelling, got)
					}
				}
			}
			if strings.Contains(got, "idea") {
				t.Errorf("help still names ideas:\n%s", got)
			}
			for _, name := range []string{"workspace", "ship"} {
				description := "\n  -" + name
				if name != "workspace" {
					description += "\n"
				}
				for _, spelling := range []string{"--" + name, description} {
					if strings.Contains(got, spelling) != (workflow == "sdlc") {
						t.Errorf("%s help has incorrect %s visibility:\n%s", workflow, spelling, got)
					}
				}
			}
		})
	}
}

// briefTerminal stands in for an interactive terminal on `moe sdlc new`'s
// brief check.
func briefTerminal(t *testing.T, tty bool) {
	t.Helper()
	prev := newInputIsTerminal
	newInputIsTerminal = func() bool { return tty }
	t.Cleanup(func() { newInputIsTerminal = prev })
}

// countingEditor installs an editor that records each launch and leaves
// the file as it was; ran reports whether it ran.
func countingEditor(t *testing.T) (ran func() bool) {
	t.Helper()
	dir := t.TempDir()
	marker := filepath.Join(dir, "ran")
	script := filepath.Join(dir, "counting-editor.sh")
	if err := os.WriteFile(script, []byte("#!/bin/sh\nprintf 'ran\\n' >> "+marker+"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("EDITOR", script)
	t.Setenv("VISUAL", "")
	return func() bool { _, err := os.Stat(marker); return err == nil }
}

func newBriefRoot(t *testing.T) string {
	t.Helper()
	root := newTestBureaucracy(t)
	markBureaucracy(t, root)
	trailerstest.SeedProject(t, root, "tele")
	t.Setenv("MOE_HOME", root)
	t.Setenv("NO_COLOR", "1")
	return root
}

func assertNoRun(t *testing.T, root, slug string) {
	t.Helper()
	if _, err := os.Stat(filepath.Join(root, "projects", "tele", "runs", slug)); !os.IsNotExist(err) {
		t.Fatalf("run %s must not exist (err=%v)", slug, err)
	}
}

// At a terminal, `moe sdlc new` captures the brief whether or not --seed
// was passed, with either tail.
func TestSDLCNewAtTerminalCapturesBrief(t *testing.T) {
	for _, tc := range []struct {
		name string
		args []string
	}{
		{"bare", nil},
		{"park", []string{"--park"}},
		{"ship", []string{"--ship"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := newBriefRoot(t)
			suppressNextStagePrompt(t)
			briefTerminal(t, true)
			writingEditor(t, "Terminal brief")
			stages := stubOpenSdlcStage(t, nil)
			stubPushFromCascade(t, 0, nil)

			slug := "brief-" + tc.name
			var out, errb bytes.Buffer
			if code := runNew("sdlc", append(tc.args, "tele/"+slug), &out, &errb); code != 0 {
				t.Fatalf("exit=%d stderr=%q", code, errb.String())
			}
			body, err := os.ReadFile(filepath.Join(root, "projects", "tele", "runs", slug, "documents", "design", "content.md"))
			if err != nil || !strings.Contains(string(body), "Terminal brief") {
				t.Fatalf("design brief = %q, %v", body, err)
			}
			if got := len(*stages) > 0; got != (tc.name == "ship") {
				t.Fatalf("stage dispatches = %v; only --ship rides", *stages)
			}
		})
	}
}

// Without a terminal, `moe sdlc new` needs --seed: it refuses before the
// editor or the journal is touched, and says how to pass a brief.
func TestSDLCNewWithoutTerminalNeedsSeed(t *testing.T) {
	root := newBriefRoot(t)
	briefTerminal(t, false)
	ran := countingEditor(t)
	stages := stubOpenSdlcStage(t, nil)

	var out, errb bytes.Buffer
	code := runNew("sdlc", []string{"--ship", "tele/scripted"}, &out, &errb)
	if code != 2 {
		t.Fatalf("exit=%d want 2; stderr=%q", code, errb.String())
	}
	for _, want := range []string{"--seed", "$VISUAL", "$EDITOR"} {
		if !strings.Contains(errb.String(), want) {
			t.Errorf("guidance missing %q: %q", want, errb.String())
		}
	}
	if ran() || len(*stages) != 0 {
		t.Fatalf("editor ran=%v, stages=%v; refusal must touch nothing", ran(), *stages)
	}
	assertNoRun(t, root, "scripted")
}

// --seed=false is not a way past the brief, terminal or not.
func TestSDLCNewSeedFalseCannotSkipBrief(t *testing.T) {
	for _, tty := range []bool{true, false} {
		root := newBriefRoot(t)
		briefTerminal(t, tty)
		ran := countingEditor(t)

		var out, errb bytes.Buffer
		if code := runNew("sdlc", []string{"--seed=false", "--park", "tele/skip"}, &out, &errb); code != 2 {
			t.Fatalf("tty=%v exit=%d want 2; stderr=%q", tty, code, errb.String())
		}
		if !strings.Contains(errb.String(), "--seed=false cannot skip the brief") {
			t.Fatalf("tty=%v stderr=%q", tty, errb.String())
		}
		if ran() {
			t.Fatalf("tty=%v: editor ran", tty)
		}
		assertNoRun(t, root, "skip")
	}
}

// A blank brief, an unchanged stub, a missing editor or a failed editor
// opens nothing and dispatches nothing, at a terminal as with --seed.
func TestSDLCNewBriefFailuresCreateNothing(t *testing.T) {
	for _, tc := range []struct {
		name, editor, want string
	}{
		{"blank", "#!/bin/sh\n: > \"$1\"\n", "seed blank or unchanged"},
		{"stub", "#!/bin/sh\nprintf '  \\n' >> \"$1\"\n", "seed blank or unchanged"},
		{"abort", "#!/bin/sh\nprintf 'half a thought\\n' >> \"$1\"\nexit 1\n", "preserved at"},
		{"none", "", "needs an editor"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := newBriefRoot(t)
			briefTerminal(t, true)
			stages := stubOpenSdlcStage(t, nil)
			t.Setenv("VISUAL", "")
			t.Setenv("EDITOR", "")
			if tc.editor != "" {
				script := filepath.Join(t.TempDir(), "editor.sh")
				if err := os.WriteFile(script, []byte(tc.editor), 0o755); err != nil {
					t.Fatal(err)
				}
				t.Setenv("EDITOR", script)
			}
			var out, errb bytes.Buffer
			if code := runNew("sdlc", []string{"--ship", "tele/" + tc.name}, &out, &errb); code == 0 {
				t.Fatalf("exit 0; stdout=%q", out.String())
			}
			if !strings.Contains(errb.String(), tc.want) {
				t.Fatalf("stderr=%q want %q", errb.String(), tc.want)
			}
			if len(*stages) != 0 {
				t.Fatalf("stages dispatched: %v", *stages)
			}
			assertNoRun(t, root, tc.name)
		})
	}
}
