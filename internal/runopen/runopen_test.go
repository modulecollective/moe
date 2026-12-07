package runopen

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/modulecollective/moe/internal/dash"
	"github.com/modulecollective/moe/internal/git/gittest"
	"github.com/modulecollective/moe/internal/run"
)

// designFirst is the FirstStage the CLI and serve pass for an unstarted
// sdlc run: the design canvas.
func designFirst(*run.Metadata) (string, error) { return "design", nil }

// designEdit is an edit of an sdlc run's brief.
func designEdit(revision, body string) Edit {
	return Edit{Workflow: "sdlc", Revision: revision, Body: body, FirstStage: designFirst}
}

// An edit of a parked run's brief overwrites the design canvas and
// commits with run, project, workflow and document trailers and no
// MoE-Kind: not a work turn, so the run's design stays unsettled.
func TestEditCanvasWritesBriefAndCommits(t *testing.T) {
	root := newParkedRun(t, "alpha", "my-run", "# my run\n")
	if err := EditCanvas(root, "alpha", "my-run", designEdit("", "# my run\n\nrefined.\n")); err != nil {
		t.Fatalf("EditCanvas: %v", err)
	}
	got, err := os.ReadFile(filepath.Join(root, run.ContentPath("alpha", "my-run", "design")))
	if err != nil || string(got) != "# my run\n\nrefined.\n" {
		t.Fatalf("canvas = %q, %v", got, err)
	}
	msg := gittest.Output(t, root, "log", "-1", "--format=%B")
	want := "Edit design for alpha/my-run\n\nMoE-Run: my-run\nMoE-Project: alpha\nMoE-Workflow: sdlc\nMoE-Document: design"
	if msg != want {
		t.Fatalf("commit =\n%s\nwant\n%s", msg, want)
	}
	if sha, _, err := run.LatestWorkTurnSHA(root, "alpha", "my-run", "design"); err != nil || sha != "" {
		t.Fatalf("edit read as a work turn: %q %v", sha, err)
	}
}

// Writing the bytes the canvas already holds is a no-op.
func TestEditCanvasNothingToCommit(t *testing.T) {
	root := newParkedRun(t, "alpha", "my-run", "# stays the same\n")
	if err := EditCanvas(root, "alpha", "my-run", designEdit("", "# stays the same\n")); !errors.Is(err, run.ErrNothingToCommit) {
		t.Fatalf("want ErrNothingToCommit, got %v", err)
	}
}

// The writer refuses a run that is not in progress, a run in another
// workflow than the caller expects, a staged run with no FirstStage, and
// passes FirstStage's own refusal through — each with nothing written.
func TestEditCanvasRefusals(t *testing.T) {
	stagePast := errors.New("past design")
	for _, tc := range []struct {
		name   string
		status string
		edit   Edit
		want   error
	}{
		{"closed", run.StatusClosed, designEdit("", "# x\n"), ErrNotCapture},
		{"merged", run.StatusMerged, designEdit("", "# x\n"), ErrNotCapture},
		{"wrong workflow", run.StatusInProgress, Edit{Workflow: "intent", Body: "# x\n", FirstStage: designFirst}, ErrNotCapture},
		{"no first stage", run.StatusInProgress, Edit{Workflow: "sdlc", Body: "# x\n"}, ErrNotCapture},
		{"past first stage", run.StatusInProgress, Edit{Workflow: "sdlc", Body: "# x\n", FirstStage: func(*run.Metadata) (string, error) { return "", stagePast }}, stagePast},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := newParkedRun(t, "alpha", "my-run", "# one\n")
			setRunFields(t, root, "alpha", "my-run", "sdlc", tc.status)
			head := gittest.HeadSHA(t, root)
			if err := EditCanvas(root, "alpha", "my-run", tc.edit); !errors.Is(err, tc.want) {
				t.Fatalf("want %v, got %v", tc.want, err)
			}
			if gittest.HeadSHA(t, root) != head || canvasOf(t, root, "my-run", "design") != "# one\n" {
				t.Fatal("refused edit wrote")
			}
		})
	}
}

// A slug that does not exist is run.ErrRunNotFound, so serve answers 404.
func TestEditCanvasMissingRun(t *testing.T) {
	root := t.TempDir()
	gittest.InitAt(t, root)
	gittest.Commit(t, root, "seed")
	if err := EditCanvas(root, "ghost", "ghost", designEdit("", "# nope\n")); !errors.Is(err, run.ErrRunNotFound) {
		t.Fatalf("want ErrRunNotFound, got %v", err)
	}
}

func canvasOf(t *testing.T, root, slug, doc string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(root, run.ContentPath("alpha", slug, doc)))
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// newParkedRun stands up an initialized git repo with one parked sdlc
// run for projectID/slug, its design canvas seeded with body. Returns the
// repo root.
func newParkedRun(t *testing.T, projectID, slug, body string) string {
	t.Helper()
	return newRunBureaucracy(t, "sdlc", "design", projectID, slug, body)
}

// newCaptureBureaucracy seeds an open intent.
func newCaptureBureaucracy(t *testing.T, workflow, projectID, slug, body string) string {
	t.Helper()
	docID, ok := dash.CaptureDocID(workflow)
	if !ok {
		t.Fatalf("newCaptureBureaucracy: %q is not a capture workflow", workflow)
	}
	return newRunBureaucracy(t, workflow, docID, projectID, slug, body)
}

// newRunBureaucracy is the shared seed: one in-progress run in workflow
// with body on docID's canvas, committed.
func newRunBureaucracy(t *testing.T, workflow, docID, projectID, slug, body string) string {
	t.Helper()
	root := t.TempDir()
	gittest.InitAt(t, root)
	gittest.Commit(t, root, "seed")

	projectDir := filepath.Join(root, "projects", projectID)
	if err := os.MkdirAll(projectDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(projectDir, "project.json"),
		[]byte(`{"id":"`+projectID+`","remote":"git@example.test:p.git","default_branch":"main","submodule":"m/p"}`),
		0o644); err != nil {
		t.Fatal(err)
	}

	md := &run.Metadata{
		ID:        slug,
		Project:   projectID,
		Status:    run.StatusInProgress,
		Workflow:  workflow,
		Created:   "2026-04-01",
		Documents: map[string]*run.Document{},
	}
	if err := run.Save(root, md); err != nil {
		t.Fatal(err)
	}
	canvasDir := filepath.Join(root, run.DocDir(projectID, slug, docID))
	if err := os.MkdirAll(canvasDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(canvasDir, "content.md"), []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	gittest.Commit(t, root, "seed "+workflow+" "+projectID+"/"+slug)
	return root
}

// TestEditCaptureWritesIntentCanvas: the intent side of the same
// helper. The commit must be byte-shape-identical to what `moe intent
// edit` writes — subject `Update intent for <p>/<r>`, workflow and document
// trailers both naming intent, canvas under the intent doc dir.
func TestEditCaptureWritesIntentCanvas(t *testing.T) {
	root := newCaptureBureaucracy(t, dash.IntentWorkflow, "alpha", "ship-faster", "# ship faster\n")

	if err := EditCanvas(root, "alpha", "ship-faster", Edit{Workflow: dash.IntentWorkflow, Body: "# ship faster\n\nsharpened\n"}); err != nil {
		t.Fatalf("EditCanvas: %v", err)
	}
	got, err := os.ReadFile(filepath.Join(root, run.ContentPath("alpha", "ship-faster", dash.IntentDocID)))
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != "# ship faster\n\nsharpened\n" {
		t.Fatalf("canvas=%q", got)
	}
	msg := gittest.Output(t, root, "log", "-1", "--format=%s%n%b")
	for _, want := range []string{
		"Update intent for alpha/ship-faster",
		"MoE-Run: ship-faster",
		"MoE-Project: alpha",
		"MoE-Workflow: intent",
		"MoE-Document: intent",
	} {
		if !contains(msg, want) {
			t.Errorf("commit message missing %q\n%s", want, msg)
		}
	}
}

// TestCloseCaptureClosesIntent: close derives its subject from the
// run's own workflow, so an intent close lands the same `Close intent
// <p>/<r>` subject `moe intent close` writes.
func TestCloseCaptureClosesIntent(t *testing.T) {
	root := newCaptureBureaucracy(t, dash.IntentWorkflow, "alpha", "ship-faster", "# ship faster\n")

	if err := CloseCapture(root, "alpha", "ship-faster"); err != nil {
		t.Fatalf("CloseCapture: %v", err)
	}
	md, err := run.Load(root, "alpha", "ship-faster")
	if err != nil {
		t.Fatal(err)
	}
	if md.Status != run.StatusClosed {
		t.Fatalf("status=%q, want closed", md.Status)
	}
	msg := gittest.Output(t, root, "log", "-1", "--format=%s%n%b")
	for _, want := range []string{
		"Close intent alpha/ship-faster",
		"MoE-Workflow: intent",
	} {
		if !contains(msg, want) {
			t.Errorf("commit message missing %q\n%s", want, msg)
		}
	}
}

// TestCaptureHelpersRefuseTerminalIntent: an already-closed intent is
// past the edit/close window — a replayed POST must bounce, not
// resurrect it.
func TestCaptureHelpersRefuseTerminalIntent(t *testing.T) {
	root := newCaptureBureaucracy(t, dash.IntentWorkflow, "alpha", "ship-faster", "# ship faster\n")
	setRunFields(t, root, "alpha", "ship-faster", dash.IntentWorkflow, run.StatusClosed)

	if err := EditCanvas(root, "alpha", "ship-faster", Edit{Workflow: dash.IntentWorkflow, Body: "x\n"}); !errors.Is(err, ErrNotCapture) {
		t.Errorf("EditCanvas: want ErrNotCapture, got %v", err)
	}
	if err := CloseCapture(root, "alpha", "ship-faster"); !errors.Is(err, ErrNotCapture) {
		t.Errorf("CloseCapture: want ErrNotCapture, got %v", err)
	}
}

func contains(s, sub string) bool {
	for i := 0; i+len(sub) <= len(s); i++ {
		if s[i:i+len(sub)] == sub {
			return true
		}
	}
	return false
}

// CloseCapture is intent-only now: a staged run closes through its
// workflow's close.
func TestCloseCaptureRefusesStagedAndTerminal(t *testing.T) {
	root := newParkedRun(t, "alpha", "my-run", "# my run\n")
	if err := CloseCapture(root, "alpha", "my-run"); !errors.Is(err, ErrNotCapture) {
		t.Fatalf("staged run: want ErrNotCapture, got %v", err)
	}
	root = newCaptureBureaucracy(t, dash.IntentWorkflow, "alpha", "goal", "# goal\n")
	setRunFields(t, root, "alpha", "goal", dash.IntentWorkflow, run.StatusClosed)
	if err := CloseCapture(root, "alpha", "goal"); !errors.Is(err, ErrNotCapture) {
		t.Fatalf("closed intent: want ErrNotCapture, got %v", err)
	}
}

func setRunFields(t *testing.T, root, projectID, slug, workflow, status string) {
	t.Helper()
	md, err := run.Load(root, projectID, slug)
	if err != nil {
		t.Fatal(err)
	}
	md.Workflow = workflow
	md.Status = status
	saveCommitted(t, root, md)
}

// saveCommitted records md as HEAD's run.json: writers decide from what the
// journal has committed, not from a checkout edit.
func saveCommitted(t *testing.T, root string, md *run.Metadata) {
	t.Helper()
	if err := run.Save(root, md); err != nil {
		t.Fatal(err)
	}
	gittest.Run(t, root, "add", "--", filepath.Join(run.Dir(md.Project, md.ID), "run.json"))
	gittest.Run(t, root, "commit", "--allow-empty", "-m", "fixture: "+md.Status)
}

func seedRunMetadata(t *testing.T, root, projectID, slug, workflow, status string) {
	t.Helper()
	md := &run.Metadata{
		ID:        slug,
		Project:   projectID,
		Status:    status,
		Workflow:  workflow,
		Created:   "2026-04-01",
		Documents: map[string]*run.Document{},
	}
	if err := run.Save(root, md); err != nil {
		t.Fatal(err)
	}
}

func TestCloseCaptureReturnsRunNotFoundForMissingRuns(t *testing.T) {
	root := t.TempDir()
	gittest.InitAt(t, root)
	gittest.Commit(t, root, "seed")
	if err := CloseCapture(root, "ghost", "ghost"); !errors.Is(err, run.ErrRunNotFound) {
		t.Fatalf("CloseCapture: want ErrRunNotFound, got %v", err)
	}
}
