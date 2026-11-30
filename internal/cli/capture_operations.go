package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"path/filepath"

	"github.com/modulecollective/moe/internal/actionorigin"
	"github.com/modulecollective/moe/internal/conversation"
	"github.com/modulecollective/moe/internal/run"
	"github.com/modulecollective/moe/internal/runopen"
	"github.com/modulecollective/moe/internal/session"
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
		status, err := run.ReadIntentStatus(location.checkout, q.Project, location.runID)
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
	return sharedMutation("", "Replace this exact "+k.noun+" canvas with the operator's supplied wording. Read its revision first. Pulse-owned status is separate.",
		properties{"project": textProperty, "run": textProperty, "revision": textProperty, "body": textProperty}, []string{"project", "run", "revision", "body"},
		func(q captureEditRequest) (string, error) { return qualifiedTarget(q.Project, q.Run) },
		func(_ context.Context, root string, q captureEditRequest, a conversation.Action, origin *actionorigin.Origin, recovering bool) (conversation.ActionResult, error) {
			err := runopen.EditCaptureWithOrigin(root, q.Project, q.Run, k.workflow, q.Revision, q.Body, origin, recovering)
			return captureMutationResult(a.Target, "edited", err)
		})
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
			if err := ensureRootProject(root, q.Project); err != nil {
				return refusedOperation(err), nil
			}
			if err := requireProject(root, q.Project); err != nil {
				return refusedOperation(err), nil
			}
			if q.Body == "" {
				return refusedOperation(errors.New("intent body is empty")), nil
			}
			if taken, err := run.SlugTaken(root, q.Project, q.Slug); err != nil {
				return conversation.ActionResult{}, err
			} else if taken {
				return refusedOperation(errors.New("intent slug already used")), nil
			}
			_, err = runopen.OpenWithOrigin(root, q.Project, opts, origin)
			return captureMutationResult(a.Target, "created", err)
		})
}

func (k captureKind) captureOpenOptions(slug, body string) run.Options {
	return run.Options{ID: slug, Workflow: k.workflow, SeedDocs: map[string]string{k.docID: body}}
}

type ideaTagRequest struct {
	Project string `json:"project"`
	Run     string `json:"run"`
	Scope   string `json:"scope"`
}

func ideaTagOperation(untag bool) sharedOperation {
	props := properties{"project": textProperty, "run": textProperty}
	description := "Remove the automatic workflow tag from an exact idea."
	if !untag {
		props["scope"] = enumProperty("sdlc", "design")
		description = "License automatic work on an exact idea after an explicit request. Scope defaults to sdlc."
	}
	return sharedMutation("", description, props, []string{"project", "run"},
		func(q ideaTagRequest) (string, error) { return qualifiedTarget(q.Project, q.Run) },
		func(_ context.Context, root string, q ideaTagRequest, a conversation.Action, origin *actionorigin.Origin, recovering bool) (conversation.ActionResult, error) {
			workflow, state := defaultPromoteTag, "tagged"
			if untag {
				workflow, state = "", "untagged"
			}
			err := runopen.TagIdeaWithOrigin(root, q.Project, q.Run, workflow, q.Scope == "design", origin, recovering)
			return captureMutationResult(a.Target, state, err)
		})
}

func captureMutationResult(ref, state string, err error) (conversation.ActionResult, error) {
	var unresolved *session.UnresolvedError
	switch {
	case err == nil:
		return conversation.ActionResult{State: state, Reference: ref}, nil
	case errors.As(err, &unresolved):
		return refusedOperation(err), nil
	case errors.Is(err, actionorigin.ErrMissing):
		return interruptedJournalOperation, nil
	case errors.Is(err, run.ErrNothingToCommit):
		return conversation.ActionResult{State: "unchanged", Reference: ref}, nil
	case errors.Is(err, runopen.ErrNotCapture), errors.Is(err, runopen.ErrCaptureChanged), errors.Is(err, runopen.ErrNotTaggableIdea), errors.Is(err, run.ErrRunNotFound), errors.Is(err, run.ErrDirtyWorkingTree):
		return refusedOperation(err), nil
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

var promoteIdeaOperation = sharedMutation("idea_promote", "Promote an exact idea into a parked sdlc run and carry its inputs. Starts no stage.",
	properties{"project": textProperty, "run": textProperty}, []string{"project", "run"},
	func(q runTargetRequest) (string, error) { return qualifiedTarget(q.Project, q.Run) },
	func(_ context.Context, root string, q runTargetRequest, _ conversation.Action, origin *actionorigin.Origin, recovering bool) (conversation.ActionResult, error) {
		opts := runopen.PromoteOptions{Workflow: "sdlc", FirstStage: "design"}
		if recovering {
			evidence, found, err := runopen.FindPromotionOrigin(root, q.Project, q.Run, opts, origin)
			if err != nil {
				return conversation.ActionResult{}, err
			}
			if !found {
				return interruptedJournalOperation, nil
			}
			state := "promoted"
			if !evidence.Marked || !evidence.CarryComplete {
				state = "unknown"
			}
			return conversation.ActionResult{State: state, Reference: evidence.Run.Project + "/" + evidence.Run.ID}, nil
		}
		opened, err := runopen.PromoteWithOrigin(root, q.Project, q.Run, opts, io.Discard, io.Discard, origin)
		if _, refused := errors.AsType[*runopen.IdeaUnavailableError](err); refused {
			return refusedOperation(err), nil
		}
		if err != nil {
			return conversation.ActionResult{}, err
		}
		out := conversation.ActionResult{State: "promoted", Reference: opened.Run.Project + "/" + opened.Run.ID}
		if opened.MarkErr != nil {
			out.State, out.Detail = "unknown", opened.MarkErr.Error()
		}
		return out, nil
	})
