package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"slices"

	"github.com/modulecollective/moe/internal/actionorigin"
	"github.com/modulecollective/moe/internal/conversation"
	"github.com/modulecollective/moe/internal/run"
	"github.com/modulecollective/moe/internal/runopen"
	"github.com/modulecollective/moe/internal/runowner"
	"github.com/modulecollective/moe/internal/session"
)

func registerRunAdvance(g *CommandGroup) {
	g.Register(&Command{Name: "advance", Summary: "mark an exact ready stage advanced without launching its successor",
		Shared: []sharedOperation{sharedMutation("", "Advance this exact ready and authored stage. Starts nothing.",
			properties{"project": textProperty, "run": textProperty, "stage": textProperty}, []string{"project", "run", "stage"},
			func(q canvasReadRequest) (string, error) { return qualifiedTarget(q.Project, q.Run) },
			func(_ context.Context, root string, q canvasReadRequest, _ conversation.Action, origin *actionorigin.Origin, recovering bool) (conversation.ActionResult, error) {
				return advanceRunOperation(root, q, origin, recovering)
			})},
		Run: runAdvance})
}

func advanceRunOperation(root string, q canvasReadRequest, origin *actionorigin.Origin, recovering bool) (conversation.ActionResult, error) {
	bound, err := origin.Bind(struct {
		Kind   string
		Target canvasReadRequest
	}{"advance", q})
	if err != nil {
		return conversation.ActionResult{}, err
	}
	ref := q.Project + "/" + q.Run
	if origin != nil {
		receipt, found, err := findOperationReceipt(root, bound)
		if err != nil {
			return conversation.ActionResult{}, err
		}
		if found {
			if receipt.Project != q.Project || receipt.Run != q.Run {
				return conversation.ActionResult{}, actionorigin.ErrConflict
			}
			return conversation.ActionResult{State: "advanced", Reference: ref}, nil
		}
		if recovering {
			return interruptedJournalOperation, nil
		}
	}
	err = runopen.MarkAdvanced(root, q.Project, q.Run, q.Stage, runopen.AdvanceOptions{Origin: bound, Validate: func(md *run.Metadata) (string, error) {
		ui, ok := lookupServeWorkflowUI(md.Workflow)
		if !ok || !slices.Contains(ui.Stages, q.Stage) {
			return "", fmt.Errorf("%w: %s has no markable stage %s", runopen.ErrNotAdvanceable, md.Workflow, q.Stage)
		}
		wf, err := LookupWorkflow(md.Workflow)
		if err != nil {
			return "", err
		}
		stage, _, err := wf.Next(root, md)
		if err != nil {
			return "", err
		}
		if stage != q.Stage {
			return "", fmt.Errorf("%w: current stage is %q", runopen.ErrNotAdvanceable, stage)
		}
		ready, err := wf.CheckStageGate(root, md, q.Stage)
		if err != nil {
			return "", err
		}
		if !ready {
			return "", fmt.Errorf("%w: %s gate has not passed", runopen.ErrNotAdvanceable, q.Stage)
		}
		return stage, nil
	}})
	if _, busy := errors.AsType[*session.UnresolvedError](err); busy || runowner.IsBusy(err) || errors.Is(err, runopen.ErrNotAdvanceable) || errors.Is(err, run.ErrRunNotFound) {
		return refusedOperation(err), nil
	}
	return conversation.ActionResult{State: "advanced", Reference: ref}, err
}

func runAdvance(args []string, stdout, stderr io.Writer) int {
	if len(args) != 2 {
		moePrintln(stderr, "usage: moe run advance <project>/<run> <stage>")
		return 2
	}
	p, r, err := splitProjectRun(args[0])
	if err != nil {
		moePrintf(stderr, "%v\n", err)
		return 2
	}
	root, err := findRoot(stderr)
	if err != nil {
		return 1
	}
	result, err := advanceRunOperation(root, canvasReadRequest{p, r, args[1]}, nil, false)
	if err != nil {
		moePrintf(stderr, "run advance: %v\n", err)
		return 1
	}
	if result.State == "refused" {
		moePrintf(stderr, "run advance: %s\n", result.Detail)
		return 1
	}
	moePrintf(stdout, "advanced %s for %s\n", args[1], result.Reference)
	return 0
}
