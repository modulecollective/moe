package cli

import (
	"context"
	"errors"

	"github.com/modulecollective/moe/internal/actionorigin"
	"github.com/modulecollective/moe/internal/chore"
	"github.com/modulecollective/moe/internal/conversation"
)

type choreTargetRequest struct {
	Project string `json:"project"`
	Chore   string `json:"chore"`
}

type choreSpecRequest struct {
	Project  string `json:"project"`
	Chore    string `json:"chore"`
	Spec     string `json:"spec"`
	Revision string `json:"revision"`
}

func choreSpecOperation(mode string) sharedOperation {
	props := properties{"project": textProperty, "chore": textProperty}
	fields := []string{"project", "chore"}
	if mode != "rm" {
		props["spec"] = textProperty
		fields = append(fields, "spec")
	}
	if mode != "new" {
		props["revision"] = textProperty
		fields = append(fields, "revision")
	}
	return sharedMutation("", mode+" an exact chore. Read chore_check for the current definition and revision. Spec uses the chore editor's key: value lines, a --- separator, then its prompt.",
		props, fields, func(q choreSpecRequest) (string, error) { return qualifiedTarget(q.Project, q.Chore) },
		func(_ context.Context, root string, q choreSpecRequest, a conversation.Action, origin *actionorigin.Origin, recovering bool) (conversation.ActionResult, error) {
			var spec chore.Spec
			var err error
			if mode != "rm" {
				spec, err = chore.ParseSpecText(q.Spec)
				if err == nil && !recovering {
					err = checkChoreWorkflow(spec.Workflow)
				}
				if err != nil {
					return refusedOperation(err), nil
				}
			}
			if mode != "new" && q.Revision == "" {
				return refusedOperation(chore.ErrChanged), nil
			}
			err = chore.ApplySpec(root, q.Project, q.Chore, mode, q.Revision, spec, origin, recovering)
			switch {
			case err == nil:
				states := map[string]string{"new": "created", "edit": "edited", "rm": "removed"}
				return conversation.ActionResult{State: states[mode], Reference: a.Target}, nil
			case errors.Is(err, actionorigin.ErrMissing):
				return interruptedJournalOperation, nil
			case errors.Is(err, chore.ErrNotFound), errors.Is(err, chore.ErrExists), errors.Is(err, chore.ErrChanged):
				return refusedOperation(err), nil
			default:
				if _, invalid := errors.AsType[*chore.InvalidError](err); invalid {
					return refusedOperation(err), nil
				}
				return conversation.ActionResult{}, err
			}
		})
}

type choreCheckResult struct {
	chore.State
	Spec     string `json:"spec"`
	Revision string `json:"revision"`
}

func readChoreCheckEvidence(ctx context.Context, root string, q choreCheckRequest) ([]choreCheckResult, error) {
	states, err := readChoreCheck(ctx, root, q)
	if err != nil {
		return nil, err
	}
	out := make([]choreCheckResult, 0, len(states))
	for _, state := range states {
		spec, err := chore.LoadSpec(root, state.Definition.Project, state.Definition.Name)
		if err != nil {
			return nil, err
		}
		out = append(out, choreCheckResult{state, spec.Text(), chore.SpecRevision(spec)})
	}
	return out, nil
}

var choreSkipOperation = sharedMutation("", "Record a skip for one chore. A chore with an open run refuses.",
	properties{"project": textProperty, "chore": textProperty}, []string{"project", "chore"},
	func(q choreTargetRequest) (string, error) { return qualifiedTarget(q.Project, q.Chore) },
	func(_ context.Context, root string, q choreTargetRequest, a conversation.Action, origin *actionorigin.Origin, recovering bool) (conversation.ActionResult, error) {
		err := skipChore(root, q.Project, q.Chore, origin, recovering)
		if errors.Is(err, actionorigin.ErrMissing) {
			return interruptedJournalOperation, nil
		}
		if errors.Is(err, chore.ErrNotFound) || errors.Is(err, chore.ErrNotOpenable) {
			return refusedOperation(err), nil
		}
		return conversation.ActionResult{State: "skipped", Reference: a.Target}, err
	})

type choreOpenRequest struct {
	Project string `json:"project"`
	Chore   string `json:"chore"`
	Now     string `json:"now"`
}

var choreOpenOperation = sharedMutation("", "Open a parked run for this exact chore. Use now=force only on an explicit request to override due state. For execution or shipment use the exact opened run and separately scoped start_run.",
	properties{"project": textProperty, "chore": textProperty, "now": enumProperty("normal", "force")}, []string{"project", "chore"},
	func(q choreOpenRequest) (string, error) { return qualifiedTarget(q.Project, q.Chore) },
	func(_ context.Context, root string, q choreOpenRequest, _ conversation.Action, origin *actionorigin.Origin, recovering bool) (conversation.ActionResult, error) {
		mode := choreOpenNormal
		if q.Now == "force" {
			mode = choreOpenForced
		}
		opened, err := openChoreWithOrigin(root, q.Project, q.Chore, mode, origin, recovering)
		switch {
		case errors.Is(err, actionorigin.ErrMissing):
			return interruptedJournalOperation, nil
		case errors.Is(err, chore.ErrNotFound), errors.Is(err, chore.ErrNotOpenable):
			return refusedOperation(err), nil
		case err != nil:
			return conversation.ActionResult{}, err
		}
		return conversation.ActionResult{State: "created", Reference: opened.Metadata.Project + "/" + opened.Metadata.ID}, nil
	})
