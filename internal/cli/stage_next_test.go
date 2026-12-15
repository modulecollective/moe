package cli

import (
	"bytes"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/modulecollective/moe/internal/dash"
	"github.com/modulecollective/moe/internal/git/gittest"
	"github.com/modulecollective/moe/internal/run"
	"github.com/modulecollective/moe/internal/trailers/trailerstest"
)

func TestBackTargetsIncludesJustFinished(t *testing.T) {
	wf, err := lookupWorkflow("sdlc")
	if err != nil {
		t.Fatal(err)
	}
	g, err := lookupGroup("sdlc")
	if err != nil {
		t.Fatal(err)
	}

	cases := []struct {
		name         string
		justFinished string
		want         []string
	}{
		{name: "fresh gate", justFinished: "", want: nil},
		{name: "post design", justFinished: "design", want: []string{"design"}},
		{name: "post build", justFinished: "build", want: []string{"design", "build"}},
		{name: "post review", justFinished: "review", want: []string{"design", "build", "review"}},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			gotCmds := backTargets(wf, g, tc.justFinished)
			got := make([]string, 0, len(gotCmds))
			for _, cmd := range gotCmds {
				got = append(got, cmd.Name)
			}
			if len(got) == 0 {
				got = nil
			}
			if !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("backTargets(%q) = %v, want %v", tc.justFinished, got, tc.want)
			}
		})
	}
}

// TestPromptNextStageOverrideOffersStage pins the recovery contract:
// promptNextStageOverride("push") offers the push retry, not build's
// ordinary successor (review). An empty override falls through to the
// successor lookup unchanged — the guard that every non-recovery caller
// is byte-for-byte the old behaviour.
//
// Driven against non-terminal stdin so the prompt takes its print-only
// branch (`next: <hint>`); the hint is what the operator would see and
// is enough to distinguish push from review. Build is stamped first: an
// unready build parks on every exit, override or not (see
// TestPromptNextStageUnreadyBuildParksEveryExit).
func TestPromptNextStageOverrideOffersStage(t *testing.T) {
	cases := []struct {
		name     string
		override string
		want     string
	}{
		{name: "override push", override: "push", want: "moe sdlc push tele/fix-it"},
		{name: "no override uses successor", override: "", want: "moe sdlc review tele/fix-it"},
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
			md := &run.Metadata{ID: "fix-it", Project: "tele", Workflow: "sdlc", Status: run.StatusInProgress}
			var stdout, stderr bytes.Buffer
			root := t.TempDir()
			writeStampedBuild(t, root, md)
			if code := promptNextStageOverride(root, md, "build", tc.override, false, &stdout, &stderr); code != 0 {
				t.Fatalf("exit=%d stderr=%q", code, stderr.String())
			}
			if !strings.Contains(stdout.String(), "next: "+tc.want) {
				t.Fatalf("want offered stage %q, got: %q", tc.want, stdout.String())
			}
		})
	}
}

// TestPromptNextStageUnreadyBuildParksEveryExit: a build whose canvases
// are not all stamped parks with each file's reason named — on the
// ordinary exit and on a recovery override alike, so a push retry or a
// re-review never runs over unverified work. It never kicks back to
// build itself.
func TestPromptNextStageUnreadyBuildParksEveryExit(t *testing.T) {
	devnull, err := os.Open(os.DevNull)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { devnull.Close() })
	oldStdin := os.Stdin
	os.Stdin = devnull
	t.Cleanup(func() { os.Stdin = oldStdin })

	for _, override := range []string{"", "push", "review"} {
		t.Run("override="+override, func(t *testing.T) {
			md := &run.Metadata{ID: "fix-it", Project: "tele", Workflow: "sdlc", Status: run.StatusInProgress}
			root := t.TempDir()
			writeBuildCanvas(t, root, md, "code.md", stampedBuildCanvas)
			writeBuildCanvas(t, root, md, "test.md", buildTestSkeleton)
			var stdout, stderr bytes.Buffer
			if code := promptNextStageOverride(root, md, "build", override, false, &stdout, &stderr); code != 0 {
				t.Fatalf("exit=%d stderr=%q", code, stderr.String())
			}
			got := stdout.String()
			for _, want := range []string{"build not ready — parked at build:", "test.md: gate blocked", "next: moe sdlc build tele/fix-it"} {
				if !strings.Contains(got, want) {
					t.Fatalf("missing %q in:\n%s", want, got)
				}
			}
			if strings.Contains(got, "code.md:") {
				t.Fatalf("a stamped file must not be named: %s", got)
			}
			if strings.Contains(got, "next: moe sdlc push") || strings.Contains(got, "next: moe sdlc review") {
				t.Fatalf("an unready build must not offer its destination: %s", got)
			}
		})
	}
}

// TestPromptStageNextStagePrintsDesignCanvas: when the next stage is
// build and a design canvas exists on disk, its bytes appear above the
// [Y/n/a/!] prompt verbatim (no header, no decoration). This is the
// operator's one chance to read the canvas at the design→build gate
// before authorising the next stage.
func TestPromptStageNextStagePrintsDesignCanvas(t *testing.T) {
	rec := &promptDispatchRecord{}
	next := &command{
		Name: "build",
		Run: func(args []string, _, _ io.Writer) int {
			rec.ran = true
			return 0
		},
	}
	md := &run.Metadata{ID: "fix-it", Project: "tele", Workflow: "sdlc", Status: run.StatusInProgress}

	root := t.TempDir()
	canvas := filepath.Join(root, run.ContentPath("tele", "fix-it", "design"))
	if err := os.MkdirAll(filepath.Dir(canvas), 0o755); err != nil {
		t.Fatal(err)
	}
	const body = "## Shape\n\nThread root through promptStageNextStage.\n"
	if err := os.WriteFile(canvas, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}

	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	if _, err := io.WriteString(w, "n\n"); err != nil {
		t.Fatal(err)
	}
	w.Close()
	oldStdin := os.Stdin
	os.Stdin = r
	t.Cleanup(func() { os.Stdin = oldStdin })

	var stdout, stderr bytes.Buffer
	if code := promptStageNextStage(next, nil, nil, root, md, "moe sdlc build tele/fix-it", &stdout, &stderr); code != 0 {
		t.Fatalf("exit=%d stderr=%s", code, stderr.String())
	}
	got := stdout.String()
	if !strings.Contains(got, body) {
		t.Errorf("canvas body not printed verbatim:\n%s", got)
	}
	if i, j := strings.Index(got, body), strings.Index(got, "[Y/n/a/!]"); i < 0 || j < 0 || i >= j {
		t.Errorf("canvas should appear above the prompt label; canvas=%d prompt=%d", i, j)
	}
}

// TestPromptStageNextStageMissingDesignCanvasFallsThrough: a missing
// design canvas is silent — no header, no error, just the bare prompt.
// Robust against the sdlc resume path where the operator opens the
// chain prompt without a design session having committed.
func TestPromptStageNextStageMissingDesignCanvasFallsThrough(t *testing.T) {
	rec := &promptDispatchRecord{}
	next := &command{
		Name: "build",
		Run: func(args []string, _, _ io.Writer) int {
			rec.ran = true
			return 0
		},
	}
	md := &run.Metadata{ID: "fix-it", Project: "tele", Workflow: "sdlc", Status: run.StatusInProgress}

	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	if _, err := io.WriteString(w, "n\n"); err != nil {
		t.Fatal(err)
	}
	w.Close()
	oldStdin := os.Stdin
	os.Stdin = r
	t.Cleanup(func() { os.Stdin = oldStdin })

	var stdout, stderr bytes.Buffer
	if code := promptStageNextStage(next, nil, nil, t.TempDir(), md, "moe sdlc build tele/fix-it", &stdout, &stderr); code != 0 {
		t.Fatalf("exit=%d stderr=%s", code, stderr.String())
	}
	got := stdout.String()
	if !strings.HasPrefix(strings.TrimLeft(got, "\n"), "next: ") {
		t.Errorf("expected the bare prompt to be the only output; got:\n%s", got)
	}
}

// TestPromptStageNextStageWhitespaceDesignCanvasFallsThrough: a canvas
// with only whitespace is treated the same as missing — the agent
// didn't say anything worth surfacing, so don't decorate the prompt
// with blank lines.
func TestPromptStageNextStageWhitespaceDesignCanvasFallsThrough(t *testing.T) {
	rec := &promptDispatchRecord{}
	next := &command{
		Name: "build",
		Run: func(args []string, _, _ io.Writer) int {
			rec.ran = true
			return 0
		},
	}
	md := &run.Metadata{ID: "fix-it", Project: "tele", Workflow: "sdlc", Status: run.StatusInProgress}

	root := t.TempDir()
	canvas := filepath.Join(root, run.ContentPath("tele", "fix-it", "design"))
	if err := os.MkdirAll(filepath.Dir(canvas), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(canvas, []byte("\n\n   \n"), 0o644); err != nil {
		t.Fatal(err)
	}

	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	if _, err := io.WriteString(w, "n\n"); err != nil {
		t.Fatal(err)
	}
	w.Close()
	oldStdin := os.Stdin
	os.Stdin = r
	t.Cleanup(func() { os.Stdin = oldStdin })

	var stdout, stderr bytes.Buffer
	if code := promptStageNextStage(next, nil, nil, root, md, "moe sdlc build tele/fix-it", &stdout, &stderr); code != 0 {
		t.Fatalf("exit=%d stderr=%s", code, stderr.String())
	}
	got := stdout.String()
	if strings.HasPrefix(got, "\n") {
		t.Errorf("whitespace canvas should not pad the prompt with blank lines; got:\n%q", got)
	}
}

// TestPromptStageNextStageNoPrereqSkipsCanvas: a next stage with no
// prereq (design) reads and prints no canvas, even if a same-named file
// happens to exist. Pins the prereq-edge trigger: only build (design's
// canvas) and review (build's) print one — generalising would mean
// threading justFinished, and that's deliberately out of scope.
func TestPromptStageNextStageNoPrereqSkipsCanvas(t *testing.T) {
	rec := &promptDispatchRecord{}
	next := &command{
		Name: "design",
		Run: func(args []string, _, _ io.Writer) int {
			rec.ran = true
			return 0
		},
	}
	md := &run.Metadata{ID: "fix-it", Project: "tele", Workflow: "sdlc", Status: run.StatusInProgress}

	root := t.TempDir()
	canvas := filepath.Join(root, run.ContentPath("tele", "fix-it", "design"))
	if err := os.MkdirAll(filepath.Dir(canvas), 0o755); err != nil {
		t.Fatal(err)
	}
	const body = "## Shape\n\nShould not appear above a design prompt.\n"
	if err := os.WriteFile(canvas, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}

	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	if _, err := io.WriteString(w, "n\n"); err != nil {
		t.Fatal(err)
	}
	w.Close()
	oldStdin := os.Stdin
	os.Stdin = r
	t.Cleanup(func() { os.Stdin = oldStdin })

	var stdout, stderr bytes.Buffer
	if code := promptStageNextStage(next, nil, nil, root, md, "moe sdlc design tele fix-it", &stdout, &stderr); code != 0 {
		t.Fatalf("exit=%d stderr=%s", code, stderr.String())
	}
	if strings.Contains(stdout.String(), body) {
		t.Errorf("canvas should not print for a stage with no prereq; got:\n%s", stdout.String())
	}
}

// TestPromptStageNextStageOffersBackWhenJustFinished: passing a non-nil
// back command produces the [Y/n/a/b/!] label plus a legend that names
// the back target, and `b\n` on stdin dispatches back.Run with
// [project, run] (no --one-shot — back is an interactive correction).
func TestPromptStageNextStageOffersBackWhenJustFinished(t *testing.T) {
	rec := &promptDispatchRecord{}
	next := &command{
		Name: "build",
		Run: func(args []string, _, _ io.Writer) int {
			rec.ran = true
			rec.args = append([]string(nil), args...)
			return 0
		},
	}
	var backRan bool
	var backArgs []string
	back := &command{
		Name: "design",
		Run: func(args []string, _, _ io.Writer) int {
			backRan = true
			backArgs = append([]string(nil), args...)
			return 0
		},
	}
	md := &run.Metadata{ID: "fix-it", Project: "tele", Workflow: "sdlc", Status: run.StatusInProgress}

	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	if _, err := io.WriteString(w, "b\n"); err != nil {
		t.Fatal(err)
	}
	w.Close()
	oldStdin := os.Stdin
	os.Stdin = r
	t.Cleanup(func() { os.Stdin = oldStdin })

	var stdout, stderr bytes.Buffer
	if code := promptStageNextStage(next, []*command{back}, nil, t.TempDir(), md, "moe sdlc build tele/fix-it", &stdout, &stderr); code != 0 {
		t.Fatalf("exit=%d stderr=%s", code, stderr.String())
	}
	got := stdout.String()
	if !strings.Contains(got, "[Y/n/a/b/!]") {
		t.Fatalf("expected [Y/n/a/b/!] label in prompt, got: %q", got)
	}
	if !strings.Contains(got, "Y = run · n = decline · a = decline, advance to build · b = back to design · ! = cascade one stage") {
		t.Fatalf("expected legend with back target in prompt, got: %q", got)
	}
	if rec.ran {
		t.Errorf("`b` must not dispatch next: rec.args=%v", rec.args)
	}
	if !backRan {
		t.Fatalf("expected back to be dispatched, but it was not")
	}
	if got, want := strings.Join(backArgs, " "), "tele/fix-it"; got != want {
		t.Fatalf("back args = %q, want %q", got, want)
	}
}

// TestPromptStageNextStageNoBackWhenNil: a nil back collapses the
// label back to [Y/n/a/!] (no /b) and the legend omits the b row. Pins
// the empty-justFinished path — fresh-run callers must not see a
// back option that would dispatch nil.
func TestPromptStageNextStageNoBackWhenNil(t *testing.T) {
	rec := &promptDispatchRecord{}
	next := &command{
		Name: "build",
		Run: func(args []string, _, _ io.Writer) int {
			rec.ran = true
			return 0
		},
	}
	md := &run.Metadata{ID: "fix-it", Project: "tele", Workflow: "sdlc", Status: run.StatusInProgress}

	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	if _, err := io.WriteString(w, "n\n"); err != nil {
		t.Fatal(err)
	}
	w.Close()
	oldStdin := os.Stdin
	os.Stdin = r
	t.Cleanup(func() { os.Stdin = oldStdin })

	var stdout, stderr bytes.Buffer
	if code := promptStageNextStage(next, nil, nil, t.TempDir(), md, "moe sdlc build tele/fix-it", &stdout, &stderr); code != 0 {
		t.Fatalf("exit=%d stderr=%s", code, stderr.String())
	}
	got := stdout.String()
	if !strings.Contains(got, "[Y/n/a/!]") {
		t.Fatalf("expected [Y/n/a/!] label without /b, got: %q", got)
	}
	if strings.Contains(got, "/b") {
		t.Fatalf("expected no /b in label, got: %q", got)
	}
	if strings.Contains(got, "b = back") {
		t.Fatalf("expected legend without back entry, got: %q", got)
	}
}

// TestPromptStageNextStageBackForWorkflowWithoutDispatcher: a workflow
// with no registered headless dispatcher produces [Y/n/b] (no /!) and
// the legend omits the cascade entry. Idea is the only such workflow
// today — every other workflow registered a dispatcher when the
// terminal-close prompt design landed — so the assertion is in
// practice "the prompt drops /! when lookupHeadlessDispatcher returns
// nil." Use idea to test the genuine no-dispatcher case.
func TestPromptStageNextStageBackForWorkflowWithoutDispatcher(t *testing.T) {
	next := &command{
		Name: dash.IdeaDocID,
		Run:  func(_ []string, _, _ io.Writer) int { return 0 },
	}
	var backRan bool
	back := &command{
		Name: "outline",
		Run: func(_ []string, _, _ io.Writer) int {
			backRan = true
			return 0
		},
	}
	md := &run.Metadata{ID: "lingering-workflows", Project: "moe", Workflow: dash.IdeaWorkflow, Status: run.StatusInProgress}

	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	if _, err := io.WriteString(w, "b\n"); err != nil {
		t.Fatal(err)
	}
	w.Close()
	oldStdin := os.Stdin
	os.Stdin = r
	t.Cleanup(func() { os.Stdin = oldStdin })

	var stdout, stderr bytes.Buffer
	if code := promptStageNextStage(next, []*command{back}, nil, t.TempDir(), md, "moe idea outline moe lingering-workflows", &stdout, &stderr); code != 0 {
		t.Fatalf("exit=%d stderr=%s", code, stderr.String())
	}
	got := stdout.String()
	if !strings.Contains(got, "[Y/n/b]") {
		t.Fatalf("expected [Y/n/b] label, got: %q", got)
	}
	if strings.Contains(got, "! = cascade") {
		t.Fatalf("workflow without dispatcher must not advertise cascade legend, got: %q", got)
	}
	if strings.Contains(got, "/!") {
		t.Fatalf("workflow without dispatcher must not put ! in the bracket, got: %q", got)
	}
	if !strings.Contains(got, "b = back to outline") {
		t.Fatalf("expected legend naming back target, got: %q", got)
	}
	if !backRan {
		t.Fatalf("expected back to dispatch on `b`")
	}
}

// TestPromptStageNextStageAdvanceMarksAndDeclines drives the click-forward
// key end-to-end: at the design→build gate, typing `a` declines running
// build (next.Run must not fire) but writes an `advance: design` marker.
// The proof is behavioural — after the marker lands, workflowDef.Next reports
// build instead of re-opening the parked design stage, which is exactly the
// re-run the feature exists to avoid.
func TestPromptStageNextStageAdvanceMarksAndDeclines(t *testing.T) {
	root := newTestBureaucracy(t)
	// A design work-turn exists; without a build turn the run is parked at
	// design (the re-run pain). t0 is in the past so the live-clock advance
	// marker is newer than it.
	t0 := time.Date(2026, 4, 14, 12, 0, 0, 0, time.UTC)
	trailerstest.CommitWorkTurnAt(t, root, "tele", "fix-it", "sdlc", "design", t0)

	rec := &promptDispatchRecord{}
	next := &command{
		Name: "build",
		Run: func(args []string, _, _ io.Writer) int {
			rec.ran = true
			rec.args = append([]string(nil), args...)
			return 0
		},
	}
	md := &run.Metadata{ID: "fix-it", Project: "tele", Workflow: "sdlc", Status: run.StatusInProgress}
	writeReadyDesign(t, root, md)
	if err := run.Save(root, md); err != nil {
		t.Fatal(err)
	}
	gittest.Commit(t, root, "persist run")

	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	if _, err := io.WriteString(w, "a\n"); err != nil {
		t.Fatal(err)
	}
	w.Close()
	oldStdin := os.Stdin
	os.Stdin = r
	t.Cleanup(func() { os.Stdin = oldStdin })

	var stdout, stderr bytes.Buffer
	if code := promptStageNextStage(next, nil, nil, root, md, "moe sdlc build tele/fix-it", &stdout, &stderr); code != 0 {
		t.Fatalf("exit=%d stderr=%s", code, stderr.String())
	}
	if rec.ran {
		t.Fatalf("`a` must not dispatch the next stage; got args=%v", rec.args)
	}
	got := stdout.String()
	if !strings.Contains(got, "[Y/n/a/!]") {
		t.Fatalf("expected [Y/n/a/!] label, got: %q", got)
	}
	if !strings.Contains(got, "advanced past design") {
		t.Fatalf("expected advance confirmation in stdout, got: %q", got)
	}
	// Behavioural proof: the marker satisfies design, so Next steps to build.
	wf, err := lookupWorkflow("sdlc")
	if err != nil {
		t.Fatal(err)
	}
	stage, kind, err := wf.Next(root, md)
	if err != nil {
		t.Fatal(err)
	}
	if kind != nextKindStage || stage != "build" {
		t.Fatalf("after advance: Next should return build, got kind=%v stage=%q", kind, stage)
	}
}

// TestPromptStageNextStageAdvanceCommitsMarkerLocally: the advance
// marker is written after the session has already closed, in its own
// lock window, and lands on local main like every other journal commit.
// Serve's pusher takes it to origin within seconds — soon enough that a
// reader of origin does not re-run the agent `a` just declined. Sibling
// of TestCloseCommitsToLocalMainWithoutPushing.
func TestPromptStageNextStageAdvanceCommitsMarkerLocally(t *testing.T) {
	root := newTestBureaucracy(t)
	t0 := time.Date(2026, 4, 14, 12, 0, 0, 0, time.UTC)
	trailerstest.CommitWorkTurnAt(t, root, "tele", "fix-it", "sdlc", "design", t0)
	origin := gittest.InitBare(t)
	gittest.Run(t, root, "remote", "add", "origin", origin)
	gittest.Run(t, root, "push", "-u", "origin", "main")
	originBefore := gittest.HeadSHA(t, origin)

	next := &command{Name: "build", Run: func(_ []string, _, _ io.Writer) int { return 0 }}
	md := &run.Metadata{ID: "fix-it", Project: "tele", Workflow: "sdlc", Status: run.StatusInProgress}
	writeReadyDesign(t, root, md)
	if err := run.Save(root, md); err != nil {
		t.Fatal(err)
	}
	gittest.Commit(t, root, "persist run")
	feedStdin(t, "a\n")

	var stdout, stderr bytes.Buffer
	if code := promptStageNextStage(next, nil, nil, root, md, "moe sdlc build tele/fix-it", &stdout, &stderr); code != 0 {
		t.Fatalf("exit=%d stderr=%s", code, stderr.String())
	}
	if got := gittest.HeadSHA(t, origin); got != originBefore {
		t.Fatalf("origin main advanced to %s (was %s); the pusher owns that leg", got, originBefore)
	}
	subject := strings.TrimSpace(gittest.Output(t, root, "log", "-1", "--format=%s"))
	if subject != "Advance design for tele/fix-it" {
		t.Fatalf("local tip subject = %q, want %q", subject, "Advance design for tele/fix-it")
	}
}

// TestPromptStageNextStageNoAdvanceForNonSdlcWorkflow: a non-sdlc workflow
// must not offer `a`. The click-forward key is gated to sdlc's design→build
// and build→review gates, where priorCanvas names the stage to mark; the twin
// ladder and idea keep the plain decline. Mirrors the skip-test gating
// guard.
func TestPromptStageNextStageNoAdvanceForNonSdlcWorkflow(t *testing.T) {
	next := &command{
		Name: "architecture",
		Run:  func(_ []string, _, _ io.Writer) int { return 0 },
	}
	md := &run.Metadata{ID: "groom", Project: "tele", Workflow: "chat", Status: run.StatusInProgress}

	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	if _, err := io.WriteString(w, "n\n"); err != nil {
		t.Fatal(err)
	}
	w.Close()
	oldStdin := os.Stdin
	os.Stdin = r
	t.Cleanup(func() { os.Stdin = oldStdin })

	var stdout, stderr bytes.Buffer
	if code := promptStageNextStage(next, nil, nil, t.TempDir(), md, "moe chat chat tele groom", &stdout, &stderr); code != 0 {
		t.Fatalf("exit=%d stderr=%s", code, stderr.String())
	}
	got := stdout.String()
	if strings.Contains(got, "/a/") || strings.Contains(got, "/a]") {
		t.Fatalf("non-sdlc prompt must not offer /a, got: %q", got)
	}
	if strings.Contains(got, "a = decline, advance") {
		t.Fatalf("non-sdlc legend must not name the advance key, got: %q", got)
	}
}

// TestPromptStageNextStageOffersScuttleWhenRegistered: a non-nil scuttle
// command extends the [Y/n/a/!] label to [Y/n/x/a/!] (scuttle adjacent to
// the decline key — both are "no" answers), the legend names "scuttle
// (close)", and typing `x\n` dispatches scuttle.Run([project, run]).
// The next stage and back command must not fire on the scuttle path.
func TestPromptStageNextStageOffersScuttleWhenRegistered(t *testing.T) {
	next := &command{
		Name: "build",
		Run:  func(_ []string, _, _ io.Writer) int { return 0 },
	}
	var nextRan bool
	next.Run = func(_ []string, _, _ io.Writer) int {
		nextRan = true
		return 0
	}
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
	md := &run.Metadata{ID: "fix-it", Project: "tele", Workflow: "sdlc", Status: run.StatusInProgress}

	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	if _, err := io.WriteString(w, "x\n"); err != nil {
		t.Fatal(err)
	}
	w.Close()
	oldStdin := os.Stdin
	os.Stdin = r
	t.Cleanup(func() { os.Stdin = oldStdin })

	var stdout, stderr bytes.Buffer
	if code := promptStageNextStage(next, nil, scuttle, t.TempDir(), md, "moe sdlc build tele/fix-it", &stdout, &stderr); code != 0 {
		t.Fatalf("exit=%d stderr=%s", code, stderr.String())
	}
	got := stdout.String()
	if !strings.Contains(got, "[Y/n/x/a/!]") {
		t.Fatalf("expected [Y/n/x/a/!] label, got: %q", got)
	}
	if !strings.Contains(got, "x = scuttle (close)") {
		t.Fatalf("expected legend entry for scuttle, got: %q", got)
	}
	if nextRan {
		t.Errorf("`x` must not dispatch next")
	}
	if !scuttleRan {
		t.Fatalf("expected scuttle to dispatch on `x`")
	}
	if got, want := strings.Join(scuttleArgs, " "), "tele/fix-it"; got != want {
		t.Fatalf("scuttle args = %q, want %q", got, want)
	}
}

// TestPromptStageNextStageScuttleWithBack: scuttle and back both
// registered produce [Y/n/x/a/b/!] — scuttle adjacent to n, back before
// the bang tail — and the legend lists all four. Pins the option
// ordering against future drift; the order is the operator's muscle
// memory.
func TestPromptStageNextStageScuttleWithBack(t *testing.T) {
	next := &command{
		Name: "build",
		Run:  func(_ []string, _, _ io.Writer) int { return 0 },
	}
	back := &command{
		Name: "design",
		Run:  func(_ []string, _, _ io.Writer) int { return 0 },
	}
	scuttle := &command{
		Name: "close",
		Run:  func(_ []string, _, _ io.Writer) int { return 0 },
	}
	md := &run.Metadata{ID: "fix-it", Project: "tele", Workflow: "sdlc", Status: run.StatusInProgress}

	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	if _, err := io.WriteString(w, "n\n"); err != nil {
		t.Fatal(err)
	}
	w.Close()
	oldStdin := os.Stdin
	os.Stdin = r
	t.Cleanup(func() { os.Stdin = oldStdin })

	var stdout, stderr bytes.Buffer
	if code := promptStageNextStage(next, []*command{back}, scuttle, t.TempDir(), md, "moe sdlc build tele/fix-it", &stdout, &stderr); code != 0 {
		t.Fatalf("exit=%d stderr=%s", code, stderr.String())
	}
	got := stdout.String()
	if !strings.Contains(got, "[Y/n/x/a/b/!]") {
		t.Fatalf("expected [Y/n/x/a/b/!] label, got: %q", got)
	}
	if !strings.Contains(got, "Y = run · n = decline · x = scuttle (close) · a = decline, advance to build · b = back to design · ! = cascade one stage") {
		t.Fatalf("expected full legend with scuttle adjacent to decline, got: %q", got)
	}
}

// TestPromptStageNextStageNoScuttleWhenNil: a nil scuttle keeps the
// label at [Y/n/a/!] and the legend free of any `x =` entry. Pins the
// "workflow doesn't register close → no scuttle option" path so a
// future workflow without close stays honest.
func TestPromptStageNextStageNoScuttleWhenNil(t *testing.T) {
	next := &command{
		Name: "build",
		Run:  func(_ []string, _, _ io.Writer) int { return 0 },
	}
	md := &run.Metadata{ID: "fix-it", Project: "tele", Workflow: "sdlc", Status: run.StatusInProgress}

	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	if _, err := io.WriteString(w, "x\n"); err != nil {
		t.Fatal(err)
	}
	w.Close()
	oldStdin := os.Stdin
	os.Stdin = r
	t.Cleanup(func() { os.Stdin = oldStdin })

	var stdout, stderr bytes.Buffer
	if code := promptStageNextStage(next, nil, nil, t.TempDir(), md, "moe sdlc build tele/fix-it", &stdout, &stderr); code != 0 {
		t.Fatalf("exit=%d stderr=%s", code, stderr.String())
	}
	got := stdout.String()
	if !strings.Contains(got, "[Y/n/a/!]") {
		t.Fatalf("expected [Y/n/a/!] label without /x, got: %q", got)
	}
	if strings.Contains(got, "/x") {
		t.Fatalf("expected no /x in label, got: %q", got)
	}
	if strings.Contains(got, "x = scuttle") {
		t.Fatalf("expected legend without scuttle entry, got: %q", got)
	}
}

// TestPromptStageNextStageOffersNoSkip: build owns verification, so
// there is no separate stage to step over — the post-build gate offers
// no `s` key, and typing `s` declines like any other typo rather than
// jumping to review.
func TestPromptStageNextStageOffersNoSkip(t *testing.T) {
	var ran bool
	next := &command{
		Name: "review",
		Run:  func(_ []string, _, _ io.Writer) int { ran = true; return 0 },
	}
	md := &run.Metadata{ID: "fix-it", Project: "tele", Workflow: "sdlc"}

	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	if _, err := io.WriteString(w, "s\n"); err != nil {
		t.Fatal(err)
	}
	w.Close()
	oldStdin := os.Stdin
	os.Stdin = r
	t.Cleanup(func() { os.Stdin = oldStdin })

	var stdout, stderr bytes.Buffer
	if code := promptStageNextStage(next, nil, nil, t.TempDir(), md, "moe sdlc review tele/fix-it", &stdout, &stderr); code != 0 {
		t.Fatalf("exit=%d stderr=%q", code, stderr.String())
	}
	if got := stdout.String(); strings.Contains(got, "skip") || strings.Contains(got, "/s/") {
		t.Fatalf("post-build gate must not offer a skip, got: %q", got)
	}
	if ran {
		t.Fatal("`s` must decline, not dispatch")
	}
}

// TestPromptStageNextStageMultipleBackOffersSubPrompt: when there's
// more than one back target, the chain prompt's `b` no longer names
// a specific target — the legend reads "back to stage", and
// typing `b` opens a sub-prompt that lets the operator pick which
// stage to re-open.
func TestPromptStageNextStageMultipleBackOffersSubPrompt(t *testing.T) {
	next := &command{
		Name: "review",
		Run:  func(_ []string, _, _ io.Writer) int { return 0 },
	}
	var designRan bool
	design := &command{
		Name: "design",
		Run: func(_ []string, _, _ io.Writer) int {
			designRan = true
			return 0
		},
	}
	var buildRan bool
	build := &command{
		Name: "build",
		Run: func(_ []string, _, _ io.Writer) int {
			buildRan = true
			return 0
		},
	}
	md := &run.Metadata{ID: "fix-it", Project: "tele", Workflow: "sdlc", Status: run.StatusInProgress}

	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	// `b` opens the sub-prompt; `d` picks design.
	if _, err := io.WriteString(w, "b\nd\n"); err != nil {
		t.Fatal(err)
	}
	w.Close()
	oldStdin := os.Stdin
	os.Stdin = r
	t.Cleanup(func() { os.Stdin = oldStdin })

	var stdout, stderr bytes.Buffer
	if exitCode := promptStageNextStage(next, []*command{design, build}, nil, t.TempDir(), md, "moe sdlc review tele/fix-it", &stdout, &stderr); exitCode != 0 {
		t.Fatalf("exit=%d stderr=%s", exitCode, stderr.String())
	}
	got := stdout.String()
	if !strings.Contains(got, "b = back to stage") {
		t.Fatalf("expected legend with 'back to stage' for multi-back, got: %q", got)
	}
	if !strings.Contains(got, "back to:") {
		t.Fatalf("expected sub-prompt 'back to:' line, got: %q", got)
	}
	if !strings.Contains(got, "d=design") || !strings.Contains(got, "b=build") {
		t.Fatalf("expected sub-prompt to list both stage keys, got: %q", got)
	}
	if !designRan {
		t.Fatalf("expected design to fire after `b` then `d`")
	}
	if buildRan {
		t.Errorf("build should not fire when the operator picks `d` for design")
	}
}

// TestPromptStageNextStageMultipleBackSubPromptDeclines: blank input
// at the sub-prompt collapses to "declined" — same shape the top-
// level prompt uses for unrecognized input. No back target fires,
// the call returns 0.
func TestPromptStageNextStageMultipleBackSubPromptDeclines(t *testing.T) {
	next := &command{
		Name: "review",
		Run:  func(_ []string, _, _ io.Writer) int { return 0 },
	}
	var anyRan bool
	mark := func(_ []string, _, _ io.Writer) int { anyRan = true; return 0 }
	design := &command{Name: "design", Run: mark}
	build := &command{Name: "build", Run: mark}
	md := &run.Metadata{ID: "fix-it", Project: "tele", Workflow: "sdlc", Status: run.StatusInProgress}

	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	// `b` opens the sub-prompt; blank declines.
	if _, err := io.WriteString(w, "b\n\n"); err != nil {
		t.Fatal(err)
	}
	w.Close()
	oldStdin := os.Stdin
	os.Stdin = r
	t.Cleanup(func() { os.Stdin = oldStdin })

	var stdout, stderr bytes.Buffer
	if exitCode := promptStageNextStage(next, []*command{design, build}, nil, t.TempDir(), md, "moe sdlc review tele/fix-it", &stdout, &stderr); exitCode != 0 {
		t.Fatalf("exit=%d stderr=%s", exitCode, stderr.String())
	}
	if anyRan {
		t.Fatalf("expected no back target to fire on blank sub-prompt answer")
	}
}

// TestPromptPushNextStageMultipleBackOffersSubPrompt: same shape at
// the [N/m/p] gate — multiple prior stages produce a generic
// "back to stage" legend entry plus a sub-prompt that fans
// the choice out. Pins the parallel behaviour between the two
// chain prompts.
func TestPromptPushNextStageMultipleBackOffersSubPrompt(t *testing.T) {
	next := &command{
		Name: "push",
		Run:  func(_ []string, _, _ io.Writer) int { return 0 },
	}
	var reviewRan bool
	review := &command{
		Name: "review",
		Run: func(_ []string, _, _ io.Writer) int {
			reviewRan = true
			return 0
		},
	}
	design := &command{Name: "design", Run: func(_ []string, _, _ io.Writer) int { return 0 }}
	build := &command{Name: "build", Run: func(_ []string, _, _ io.Writer) int { return 0 }}
	md := &run.Metadata{ID: "fix-it", Project: "tele", Workflow: "sdlc", Status: run.StatusInProgress}

	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	if _, err := io.WriteString(w, "b\nr\n"); err != nil {
		t.Fatal(err)
	}
	w.Close()
	oldStdin := os.Stdin
	os.Stdin = r
	t.Cleanup(func() { os.Stdin = oldStdin })

	var stdout, stderr bytes.Buffer
	if exitCode := promptPushNextStage(next, []*command{design, build, review}, nil, t.TempDir(), md, "moe sdlc push tele/fix-it", &stdout, &stderr); exitCode != 0 {
		t.Fatalf("exit=%d stderr=%s", exitCode, stderr.String())
	}
	got := stdout.String()
	if !strings.Contains(got, "b = back to stage") {
		t.Fatalf("expected legend with 'back to stage' for multi-back, got: %q", got)
	}
	if !strings.Contains(got, "back to:") {
		t.Fatalf("expected sub-prompt 'back to:' line, got: %q", got)
	}
	if !reviewRan {
		t.Fatalf("expected review to fire after `b` then `r`")
	}
}

// TestPromptStageNextStageEOFDeclines: a bare Ctrl-D at the chain's
// [Y/n/…] prompt declines despite the Y default — an abort key must
// never dispatch the next stage. withStdinLine("") is the exact shape:
// a closed pipe with zero bytes, so the read returns io.EOF with an
// empty line. (feedStdin is wrong here — it appends a newline, which
// makes the row a real Enter.)
func TestPromptStageNextStageEOFDeclines(t *testing.T) {
	var ran bool
	next := &command{
		Name: "build",
		Run: func(_ []string, _, _ io.Writer) int {
			ran = true
			return 0
		},
	}
	md := &run.Metadata{ID: "fix-it", Project: "tele", Workflow: "sdlc", Status: run.StatusInProgress}
	withStdinLine(t, "")

	var stdout, stderr bytes.Buffer
	if code := promptStageNextStage(next, nil, nil, t.TempDir(), md, "moe sdlc build tele/fix-it", &stdout, &stderr); code != 0 {
		t.Fatalf("exit=%d stderr=%s", code, stderr.String())
	}
	if ran {
		t.Fatalf("bare Ctrl-D must not dispatch the next stage (stdout=%q)", stdout.String())
	}
}
