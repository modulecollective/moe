package cli

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"

	"github.com/modulecollective/moe/internal/actionorigin"
	"github.com/modulecollective/moe/internal/atomicfile"
	"github.com/modulecollective/moe/internal/conversation"
	"github.com/modulecollective/moe/internal/refusal"
	"github.com/modulecollective/moe/internal/run"
	"github.com/modulecollective/moe/internal/runopen"
)

// `moe sdlc edit` rewrites a run's brief, its design canvas, while the run
// is in progress, design is still next and no session holds the run. A
// blocked design turn leaves design next, so the brief is editable again
// once that session closes. It writes through runopen.EditCanvas, the one
// writer the web edit form and the conversation also use. Past design, the
// canvas is steered with notes.

var sdlcEditOperation = runOperation(runRef, sharedMutation("", "Replace the exact sdlc run's design canvas with the operator's supplied wording. Read its revision first. Allowed while the run is in progress, design is still next and no session holds the run; a blocked design turn leaves design next, so the brief is editable once that session closes. Refused once design has advanced.",
	properties{"revision": textProperty, "body": textProperty}, []string{"revision", "body"},
	func(q captureEditRequest) (string, error) { return qualifiedTarget(q.Project, q.Run) },
	func(_ context.Context, root string, q captureEditRequest, a conversation.Action, origin *actionorigin.Origin, recovering bool) (conversation.ActionResult, error) {
		return editCanvasOperation(root, a, runopen.Edit{Workflow: sdlcWorkflow, Revision: q.Revision, Body: q.Body, Origin: origin, RecoverOnly: recovering, FirstStage: firstStageCanvas(root)})
	}))

// firstStageCanvas resolves the canvas an operator may edit on an sdlc
// run: its first stage, while that stage has not advanced. Any other run
// is refused with runopen.ErrNotCapture.
func firstStageCanvas(root string) func(*run.Metadata) (string, error) {
	return func(md *run.Metadata) (string, error) {
		key := md.Project + "/" + md.ID
		if md.Workflow != sdlcWorkflow {
			return "", refusal.Mark(fmt.Errorf("%w: %s is a %s run", runopen.ErrNotCapture, key, md.Workflow))
		}
		wf, err := lookupWorkflow(md.Workflow)
		if err != nil {
			return "", err
		}
		first := wf.Stages()[0]
		next, kind, err := wf.Next(root, md)
		if err != nil {
			return "", err
		}
		if kind != nextKindStage || next != first {
			return "", refusal.Mark(fmt.Errorf("%w: %s is past %s; steer it with a note", runopen.ErrNotCapture, key, first))
		}
		return first, nil
	}
}

func runSDLCEdit(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("sdlc edit", flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.Usage = func() {
		moePrintln(stderr, "usage: moe sdlc edit <project>/<slug>")
		moePrintln(stderr, "")
		moePrintln(stderr, "Edits the run's design canvas in $EDITOR while the run is in progress,")
		moePrintln(stderr, "design is still next and no session holds the run. A blocked design turn")
		moePrintln(stderr, "leaves design next, so the brief is editable again once that session")
		moePrintln(stderr, "closes. `moe sdlc design` opens an agent session on it instead.")
	}
	if err := fs.Parse(reorderFlags(fs, args)); err != nil {
		return 2
	}
	if fs.NArg() != 1 {
		fs.Usage()
		return 2
	}
	projectID, slug, err := splitProjectRun(fs.Arg(0))
	if err != nil {
		moePrintf(stderr, "sdlc edit: %v\n", err)
		return 2
	}
	root, err := findRoot(stderr)
	if err != nil {
		return 1
	}
	if err := requireProject(root, projectID); err != nil {
		moePrintf(stderr, "%v\n", err)
		return 1
	}
	if err := requireCleanTree(root); err != nil {
		moePrintf(stderr, "%v\n", err)
		return 1
	}
	if os.Getenv("VISUAL") == "" && os.Getenv("EDITOR") == "" {
		moePrintln(stderr, "sdlc edit: set $EDITOR or $VISUAL")
		return 1
	}
	md, err := run.Load(root, projectID, slug)
	if err != nil {
		moePrintf(stderr, "sdlc edit: %v\n", err)
		return 1
	}
	docID, err := firstStageCanvas(root)(md)
	if err != nil {
		moePrintf(stderr, "sdlc edit: %v\n", err)
		return 1
	}
	previous, err := atomicfile.ReadRegularAt(root, run.ContentPath(projectID, slug, docID))
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		moePrintf(stderr, "sdlc edit: read canvas: %v\n", err)
		return 1
	}
	body, temp, code := captureEditorBody("moe-sdlc-edit-", string(previous), stderr)
	if code != 0 {
		if temp != "" {
			moePrintf(stderr, "sdlc edit: your edited canvas is preserved at %s\n", temp)
		}
		return code
	}
	err = runopen.EditCanvas(root, projectID, slug, runopen.Edit{
		Workflow: sdlcWorkflow, Revision: documentRevision(previous), Body: body, FirstStage: firstStageCanvas(root),
	})
	if err == nil || errors.Is(err, run.ErrNothingToCommit) {
		os.RemoveAll(filepath.Dir(temp))
	}
	switch {
	case errors.Is(err, run.ErrNothingToCommit):
		moePrintf(stdout, "%s/%s %s unchanged\n", projectID, slug, docID)
	case err != nil:
		moePrintf(stderr, "sdlc edit: %v\n", err)
		moePrintf(stderr, "sdlc edit: your edited canvas is preserved at %s\n", temp)
		return 1
	default:
		moePrintf(stdout, "edited %s/%s %s\n", projectID, slug, docID)
	}
	return 0
}
