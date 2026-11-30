package cli

import (
	"context"
	"errors"
	"fmt"
	"os/exec"
	"slices"
	"strings"
	"time"

	"github.com/modulecollective/moe/internal/actionorigin"
	"github.com/modulecollective/moe/internal/conversation"
	"github.com/modulecollective/moe/internal/git"
	"github.com/modulecollective/moe/internal/run"
	"github.com/modulecollective/moe/internal/runcontrol"
	"github.com/modulecollective/moe/internal/runowner"
	"github.com/modulecollective/moe/internal/session"
)

func exactStageHold(root string, md *run.Metadata, stage string) (string, error) {
	if err := sdlcSessionEntry(md); err != nil {
		return err.Error(), nil
	}
	wf, err := LookupWorkflow("sdlc")
	if err != nil {
		return "", err
	}
	stages := wf.Stages()
	index := slices.Index(stages, stage)
	if index < 0 {
		return "", fmt.Errorf("unknown sdlc stage %q", stage)
	}
	var previous string
	for i, prior := range stages[:index] {
		sha, _, err := run.LatestWorkTurnSHA(root, md.Project, md.ID, prior)
		if err != nil {
			return "", err
		}
		if sha == "" {
			return "The " + prior + " stage has no authored turn.", nil
		}
		problems, err := wf.StageGateProblems(root, md, prior)
		if err != nil {
			return "", err
		}
		if len(problems) > 0 {
			return prior + " gate: " + strings.Join(problems, "; "), nil
		}
		if previous != "" {
			stale := "The " + prior + " stage must follow the latest " + stages[i-1] + " turn."
			if previous == sha {
				return stale, nil
			}
			// Compare journal ancestry so two turns in the same second
			// cannot let an earlier review cover a later build.
			_, err := git.Output(root, "merge-base", "--is-ancestor", previous, sha)
			if exit, ok := errors.AsType[*exec.ExitError](err); ok && exit.ExitCode() == 1 {
				return stale, nil
			}
			if err != nil {
				return "", err
			}
		}
		previous = sha
	}
	return "", nil
}

func singleStageOperation(stage string) sharedOperation {
	description := "Run the exact sdlc " + stage + " stage headlessly, subject to ownership and ordinary stage guards."
	if stage == "push" {
		description = "Ship this exact run only on current explicit consent. Requires ready design, build and review gates and uses the ordinary project ship route."
	}
	return sharedMutation("", description, properties{"project": textProperty, "run": textProperty}, []string{"project", "run"},
		func(q conversation.StageTarget) (string, error) { return qualifiedTarget(q.Project, q.Run) },
		func(ctx context.Context, root string, q conversation.StageTarget, a conversation.Action, origin *actionorigin.Origin, recovering bool) (conversation.ActionResult, error) {
			return prepareOnlyLaunch(ctx, root, a, origin, conversation.LaunchScopeForStage(stage), conversation.LaunchExecution{Kind: conversation.LaunchStage, Stage: stage}, recovering, func() (string, error) {
				md, err := run.Load(root, q.Project, q.Run)
				if err != nil {
					return "", err
				}
				control, err := runcontrol.Load(root, q.Project, q.Run)
				if err != nil {
					return "", err
				}
				if control.Recovery != nil {
					return control.Recovery.Reason, nil
				}
				if control.Hold != nil {
					return "Run held by " + string(control.Hold.Kind) + " " + control.Hold.Request + ".", nil
				}
				busy, err := runowner.Busy(root, q.Project, q.Run)
				if err != nil {
					return "", err
				}
				if busy {
					return "Another invocation owns the run.", nil
				}
				return exactStageHold(root, md, stage)
			})
		})
}

var pulseOperation = sharedMutation("", "Run one manual bureaucracy-wide pulse. Use survey to open due chores and survey. Dynamic also hands off the selected work through ordinary pulse gates and requires that scope in the current request.",
	properties{"mode": enumProperty("survey", "dynamic")}, []string{"mode"},
	func(conversation.PulseRequest) (string, error) { return conversation.ManualPulseTarget, nil },
	func(ctx context.Context, root string, q conversation.PulseRequest, a conversation.Action, origin *actionorigin.Origin, recovering bool) (conversation.ActionResult, error) {
		return prepareOnlyLaunch(ctx, root, a, origin, q.Mode, conversation.LaunchExecution{Kind: conversation.LaunchPulse}, recovering, nil)
	})

func prepareOnlyLaunch(ctx context.Context, root string, a conversation.Action, origin *actionorigin.Origin, scope string, execution conversation.LaunchExecution, recovering bool, check func() (string, error)) (conversation.ActionResult, error) {
	if origin == nil {
		return conversation.ActionResult{}, conversation.ErrExpired
	}
	store := &conversation.Store{Root: root}
	if l, err := store.ReadLaunch(conversation.LaunchID(origin)); err == nil {
		if l.Origin != *origin || !sameLaunchRequest(l.Action, a) {
			return conversation.ActionResult{}, conversation.ErrConflict
		}
		return l.Report(), nil
	} else if !errors.Is(err, conversation.ErrNotFound) {
		return conversation.ActionResult{}, err
	}
	if recovering {
		return interruptedJournalOperation, nil
	}
	if err := ctx.Err(); err != nil {
		return conversation.ActionResult{}, err
	}
	if check != nil {
		reason, err := check()
		if err != nil {
			return refusedOperation(err), nil
		}
		if reason != "" {
			return conversation.ActionResult{State: "held", Reference: a.Target, Detail: reason}, nil
		}
	}
	l, err := store.PrepareLaunch(a, origin, a.Target, scope, execution, time.Now().UTC())
	if errors.Is(err, conversation.ErrUnresolved) {
		return conversation.ActionResult{State: "launch status unknown", Reference: a.Target, Detail: "An earlier launch lacks a proven host exit. No new execution was requested."}, nil
	}
	if errors.Is(err, conversation.ErrLaunchTarget) {
		return refusedOperation(err), nil
	}
	if err != nil {
		return conversation.ActionResult{}, err
	}
	return l.Report(), nil
}

func closeJobOperation(workflow string) sharedOperation {
	return sharedMutation("", "Close this exact "+workflow+" run without shipment. Its ordinary owner performs harvest and cleanup.",
		properties{"project": textProperty, "run": textProperty}, []string{"project", "run"},
		func(q conversation.StageTarget) (string, error) { return qualifiedTarget(q.Project, q.Run) },
		func(ctx context.Context, root string, q conversation.StageTarget, a conversation.Action, origin *actionorigin.Origin, recovering bool) (conversation.ActionResult, error) {
			return prepareOnlyLaunch(ctx, root, a, origin, "close", conversation.LaunchExecution{Kind: conversation.LaunchClose, Workflow: workflow}, recovering, func() (string, error) {
				md, err := run.Load(root, q.Project, q.Run)
				if err != nil {
					return "", err
				}
				if md.Workflow != workflow || md.Status != run.StatusInProgress {
					return "", fmt.Errorf("close requires an in-progress %s run", workflow)
				}
				busy, err := runowner.Busy(root, q.Project, q.Run)
				if err != nil {
					return "", err
				}
				if busy {
					return "Another invocation owns the run.", nil
				}
				return "", session.RequireUnreserved(root, q.Project, q.Run)
			})
		})
}
