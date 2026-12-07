package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"

	"github.com/modulecollective/moe/internal/actionorigin"
	"github.com/modulecollective/moe/internal/conversation"
	"github.com/modulecollective/moe/internal/refusal"
	"github.com/modulecollective/moe/internal/repolock"
	"github.com/modulecollective/moe/internal/run"
	"github.com/modulecollective/moe/internal/runopen"
	"github.com/modulecollective/moe/internal/runowner"
	"github.com/modulecollective/moe/internal/trailers"
	"github.com/modulecollective/moe/internal/workspace"
)

func findOperationReceipt(root string, bound trailers.Block) (receipt actionorigin.Receipt, found bool, err error) {
	err = repolock.With(root, repolock.Options{Purpose: "action-reconcile"}, func() error {
		var e error
		receipt, found, e = actionorigin.Find(root, bound)
		return e
	})
	return
}

func sharedRunChange(description, kind, state string, canPartiallyCommit bool,
	change func(string, runTargetRequest, trailers.Block) error,
) sharedOperation {
	return sharedMutation("", description, properties{"project": textProperty, "run": textProperty}, []string{"project", "run"},
		func(q runTargetRequest) (string, error) { return qualifiedTarget(q.Project, q.Run) },
		func(ctx context.Context, root string, q runTargetRequest, a conversation.Action, origin *actionorigin.Origin, recovering bool) (conversation.ActionResult, error) {
			bound, err := origin.Bind(struct {
				Kind   string
				Target runTargetRequest
			}{kind, q})
			if err != nil {
				return conversation.ActionResult{}, err
			}
			receipt, found, err := findOperationReceipt(root, bound)
			if err != nil {
				return conversation.ActionResult{}, err
			}
			if found {
				if receipt.Project != q.Project || receipt.Run != q.Run {
					return conversation.ActionResult{}, actionorigin.ErrConflict
				}
				return conversation.ActionResult{State: state, Reference: a.Target}, nil
			}
			if recovering {
				if canPartiallyCommit {
					return conversation.ActionResult{State: "unknown", Reference: a.Target, Detail: "Final receipt is absent. Inspect the journal for partial progress before requesting another operation."}, nil
				}
				return interruptedJournalOperation, nil
			}
			if err := ctx.Err(); err != nil {
				return conversation.ActionResult{}, err
			}
			if err := change(root, q, bound); err != nil {
				if _, ok := errors.AsType[*terminalCleanupError](err); ok {
					return conversation.ActionResult{State: state, Reference: a.Target, Detail: err.Error()}, nil
				}
				return conversation.ActionResult{}, err
			}
			return conversation.ActionResult{State: state, Reference: a.Target}, nil
		})
}

func closeRunOperation(workflow, subject string, cleanup closeCleanup) sharedOperation {
	return sharedRunChange("Close this exact "+workflow+" run through the ordinary workflow.", workflow+"-close", "closed", !isCaptureWorkflow(workflow),
		func(root string, q runTargetRequest, bound trailers.Block) (err error) {
			owner, err := runowner.Acquire(root, q.Project, q.Run)
			if err != nil {
				return err
			}
			defer func() {
				if releaseErr := owner.Release(); releaseErr != nil {
					if err == nil {
						err = &terminalCleanupError{Project: q.Project, Run: q.Run, Status: run.StatusClosed, Err: releaseErr, ownerRelease: true}
					} else {
						err = errors.Join(err, releaseErr)
					}
				}
			}()
			return closeRunPreparedOwned(owner, root, workflow, subject, cleanup, nil, nil, q.Project, q.Run, io.Discard, io.Discard, bound)
		})
}

func reopenCaptureOperation(workflow string) sharedOperation {
	return sharedRunChange("Reopen this exact closed "+workflow+" using the ordinary eligibility checks.", workflow+"-reopen", "reopened", false,
		func(root string, q runTargetRequest, bound trailers.Block) error {
			return runopen.ReopenIntentWithReceipt(root, q.Project, q.Run, bound)
		})
}

var reopenSDLCOperation = sharedMutation("", "Open a parked sdlc run seeded from the exact terminal run's design. Inherits its workspace and backend binding.",
	properties{"project": textProperty, "run": textProperty}, []string{"project", "run"},
	func(q runTargetRequest) (string, error) { return qualifiedTarget(q.Project, q.Run) },
	func(_ context.Context, root string, q runTargetRequest, _ conversation.Action, origin *actionorigin.Origin, recovering bool) (conversation.ActionResult, error) {
		bound, err := origin.Bind(struct {
			Kind   string
			Target runTargetRequest
		}{"sdlc-reopen", q})
		if err != nil {
			return conversation.ActionResult{}, err
		}
		var result conversation.ActionResult
		err = repolock.With(root, repolock.Options{Purpose: "sdlc-reopen", Run: q.Project + "/" + q.Run}, func() error {
			receipt, found, err := actionorigin.Find(root, bound)
			if err != nil {
				return err
			}
			if found {
				if receipt.Project != q.Project {
					return actionorigin.ErrConflict
				}
				result = conversation.ActionResult{State: "created", Reference: receipt.Project + "/" + receipt.Run}
				return nil
			}
			if recovering {
				result = interruptedJournalOperation
				return nil
			}
			prior, err := run.LoadTarget(root, q.Project, q.Run)
			if err != nil {
				return err
			}
			if prior.Workflow != "sdlc" || !run.IsTerminal(prior.Status) {
				return refusal.Mark(errors.New("reopen requires a terminal sdlc run"))
			}
			opts, err := sdlcReopenOptions(root, prior, prior.Workspace, prior.Agent)
			if err != nil {
				return err
			}
			if prior.Workspace != "" {
				if err := workspace.ValidateName(prior.Workspace); err != nil {
					return fmt.Errorf("inherited workspace: %w", err)
				}
				if err := checkWorkspaceClaim(root, q.Project, prior.Workspace, ""); err != nil {
					return err
				}
			}
			bound.ReopenOf, bound.Workflow = prior.ID, "sdlc"
			opts.Trailers = bound
			md, err := run.New(root, q.Project, opts)
			if err != nil {
				return err
			}
			result = conversation.ActionResult{State: "created", Reference: md.Project + "/" + md.ID}
			return nil
		})
		return result, err
	})

type parkedRunRequest struct {
	Project string `json:"project"`
	Slug    string `json:"slug"`
	Brief   string `json:"brief,omitempty"`
}

// openRunOperation is capture: a parked sdlc run with the exact slug
// and the brief as its design seed. It starts nothing; docket_add puts
// it in the machine's order.
var openRunOperation = sharedMutation("open_run", "Open a parked sdlc run with the exact slug and the operator's brief as its design canvas, on an explicit request. Starts no stage; docket_add puts it in the machine's order.",
	properties{"project": textProperty, "slug": textProperty, "brief": textProperty}, []string{"project", "slug", "brief"},
	func(q parkedRunRequest) (string, error) { return qualifiedTarget(q.Project, q.Slug) },
	func(ctx context.Context, root string, q parkedRunRequest, a conversation.Action, origin *actionorigin.Origin, recovering bool) (conversation.ActionResult, error) {
		if strings.TrimSpace(q.Brief) == "" {
			return conversation.ActionResult{}, refusal.Mark(errors.New("the brief is empty"))
		}
		opts := parkedRunOptions(q.Slug, q.Brief)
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
		if taken, err := run.SlugTaken(root, q.Project, q.Slug); err != nil {
			return conversation.ActionResult{}, err
		} else if taken {
			suggestion, err := run.NextFreeID(root, q.Project, q.Slug)
			if err != nil {
				return conversation.ActionResult{}, err
			}
			return conversation.ActionResult{}, refusal.Mark(fmt.Errorf("run slug already used; try %q", suggestion))
		}
		_, err = runopen.OpenWithOrigin(root, q.Project, opts, origin)
		return captureMutationResult(a.Target, "created", err)
	})

// parkedRunOptions opens an sdlc run under the exact slug with brief as
// its design seed: what every capture door writes.
func parkedRunOptions(slug, brief string) run.Options {
	return run.Options{ID: slug, Workflow: sdlcWorkflow, SeedDocs: map[string]string{"design": brief}}
}
