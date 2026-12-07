package cli

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"path/filepath"
	"strings"

	"github.com/modulecollective/moe/internal/actionorigin"
	"github.com/modulecollective/moe/internal/conversation"
	"github.com/modulecollective/moe/internal/refusal"
	"github.com/modulecollective/moe/internal/run"
	"github.com/modulecollective/moe/internal/runopen"
)

func (k captureKind) listOperation() sharedOperation {
	return sharedRead("", "List open "+k.noun+"s.", properties{"project": textProperty}, nil,
		func(_ context.Context, root string, q projectRequest) ([]string, error) {
			if q.Project != "" {
				if err := requireProject(root, q.Project); err != nil {
					return nil, err
				}
			}
			return k.scanOpen(root, q.Project)
		})
}

type canvasReadRequest struct {
	Project string `json:"project"`
	Run     string `json:"run"`
	Stage   string `json:"stage"`
}

func canvasReadOperation(workflow, defaultStage string) sharedOperation {
	props := properties{"project": textProperty, "run": textProperty, "stage": textProperty}
	required := []string{"project", "run"}
	if defaultStage == "" {
		required = append(required, "stage")
	}
	return sharedRead("", "Read a "+workflow+" canvas and its revision. Intents include the separately maintained status.",
		props, required, func(_ context.Context, root string, q canvasReadRequest) (canvasReadResult, error) {
			if _, err := qualifiedTarget(q.Project, q.Run); err != nil {
				return canvasReadResult{}, err
			}
			if q.Stage == "" {
				q.Stage = defaultStage
			}
			return readWorkflowCanvas(root, workflow, q)
		})
}

type canvasReadResult struct {
	Body     string `json:"body"`
	Revision string `json:"revision"`
	Status   string `json:"status,omitempty"`
}

func readWorkflowCanvas(root, workflow string, q canvasReadRequest) (canvasReadResult, error) {
	location, err := locateCanvas(root, workflow, q.Project, q.Run, q.Stage)
	if err != nil {
		return canvasReadResult{}, err
	}
	body, err := run.ReadCanvas(location.checkout, q.Project, location.runID, q.Stage)
	if errors.Is(err, fs.ErrNotExist) {
		return canvasReadResult{}, fmt.Errorf("no canvas yet at %s", filepath.Join(location.checkout, run.ContentPath(q.Project, location.runID, q.Stage)))
	}
	if err != nil {
		return canvasReadResult{}, err
	}
	result := canvasReadResult{Body: body, Revision: documentRevision([]byte(body))}
	if workflow == "intent" {
		status, _, err := run.ReadIntentStatus(location.checkout, q.Project, location.runID)
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			return canvasReadResult{}, err
		}
		result.Status = status
	}
	return result, nil
}

type captureEditRequest struct {
	Project  string `json:"project"`
	Run      string `json:"run"`
	Revision string `json:"revision"`
	Body     string `json:"body"`
}

func (k captureKind) editOperation() sharedOperation {
	return sharedMutation("", "Replace this exact "+k.noun+" canvas with the operator's supplied wording. Read its revision first. The intent's status.md is kept by review, separately.",
		properties{"project": textProperty, "run": textProperty, "revision": textProperty, "body": textProperty}, []string{"project", "run", "revision", "body"},
		func(q captureEditRequest) (string, error) { return qualifiedTarget(q.Project, q.Run) },
		func(_ context.Context, root string, q captureEditRequest, a conversation.Action, origin *actionorigin.Origin, recovering bool) (conversation.ActionResult, error) {
			return editCanvasOperation(root, a, runopen.Edit{Workflow: k.workflow, Revision: q.Revision, Body: q.Body, Origin: origin, RecoverOnly: recovering})
		})
}

// editCanvasOperation is the conversation's edit of a canvas through the
// one edit writer. A conversation edit always names the revision it read.
func editCanvasOperation(root string, a conversation.Action, e runopen.Edit) (conversation.ActionResult, error) {
	if e.Revision == "" {
		return conversation.ActionResult{}, refusal.Mark(runopen.ErrCaptureChanged)
	}
	project, slug, _ := strings.Cut(a.Target, "/")
	err := runopen.EditCanvas(root, project, slug, e)
	return captureMutationResult(a.Target, "edited", err)
}

type intentOpenRequest struct {
	Project string `json:"project"`
	Slug    string `json:"slug"`
	Body    string `json:"body"`
}

func (k captureKind) openOperation() sharedOperation {
	return sharedMutation("", "Create an intent with the exact slug and operator-supplied direction and completion criteria.",
		properties{"project": textProperty, "slug": textProperty, "body": textProperty}, []string{"project", "slug", "body"},
		func(q intentOpenRequest) (string, error) { return qualifiedTarget(q.Project, q.Slug) },
		func(ctx context.Context, root string, q intentOpenRequest, a conversation.Action, origin *actionorigin.Origin, recovering bool) (conversation.ActionResult, error) {
			opts := k.captureOpenOptions(q.Slug, q.Body)
			_, found, err := runopen.FindOpenOrigin(root, q.Project, opts, origin)
			if err != nil {
				return conversation.ActionResult{}, err
			}
			if found {
				return conversation.ActionResult{State: "created", Reference: a.Target}, nil
			}
			if recovering {
				return interruptedJournalOperation, nil
			}
			if err := ctx.Err(); err != nil {
				return conversation.ActionResult{}, err
			}
			if err := requireProject(root, q.Project); err != nil {
				return conversation.ActionResult{}, err
			}
			if q.Body == "" {
				return conversation.ActionResult{}, refusal.Mark(errors.New("intent body is empty"))
			}
			if taken, err := run.SlugTaken(root, q.Project, q.Slug); err != nil {
				return conversation.ActionResult{}, err
			} else if taken {
				return conversation.ActionResult{}, refusal.Mark(errors.New("intent slug already used"))
			}
			_, err = runopen.OpenWithOrigin(root, q.Project, opts, origin)
			return captureMutationResult(a.Target, "created", err)
		})
}

func (k captureKind) captureOpenOptions(slug, body string) run.Options {
	return run.Options{ID: slug, Workflow: k.workflow, SeedDocs: map[string]string{k.docID: body}}
}

func captureMutationResult(ref, state string, err error) (conversation.ActionResult, error) {
	switch {
	case err == nil:
		return conversation.ActionResult{State: state, Reference: ref}, nil
	case errors.Is(err, actionorigin.ErrMissing):
		return interruptedJournalOperation, nil
	case errors.Is(err, run.ErrNothingToCommit):
		return conversation.ActionResult{State: "unchanged", Reference: ref}, nil
	default:
		return conversation.ActionResult{}, err
	}
}

var intentRunsOperation = sharedRead("", "Read the runs linked to an exact intent, grouped by state.",
	properties{"project": textProperty, "run": textProperty}, []string{"project", "run"}, readIntentRuns)

func readIntentRuns(_ context.Context, root string, q runTargetRequest) (intentWorkGroups, error) {
	if _, err := intentKind.loadRun(root, q.Project, q.Run); err != nil {
		return intentWorkGroups{}, err
	}
	mds, err := run.Scan(root)
	if err != nil {
		return intentWorkGroups{}, err
	}
	return intentWork(mds, q.Project+"/"+q.Run), nil
}
