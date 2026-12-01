package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/modulecollective/moe/internal/actionorigin"
	"github.com/modulecollective/moe/internal/conversation"
	"github.com/modulecollective/moe/internal/project"
	"github.com/modulecollective/moe/internal/refusal"
	"github.com/modulecollective/moe/internal/run"
	"github.com/modulecollective/moe/internal/runcontrol"
	"github.com/modulecollective/moe/internal/runopen"
	"github.com/modulecollective/moe/internal/runowner"
	"github.com/modulecollective/moe/internal/runsock"
	"github.com/modulecollective/moe/internal/trailers"
)

type startRunRequest struct {
	Project string `json:"project"`
	Slug    string `json:"slug"`
	Source  string `json:"source"`
	Brief   string `json:"brief,omitempty"`
	Scope   string `json:"scope"`
}

var startRunOperation = sharedMutation("start_run",
	"Create, promote or reuse an sdlc run and request guarded execution. Scope design stops after design. Scope ship requires an explicit shipment request. Read the receipt for observed admission.",
	properties{"project": textProperty, "slug": textProperty, "source": enumProperty("new", "idea", "run"), "brief": textProperty, "scope": enumProperty("design", "build", "ship")},
	[]string{"project", "slug", "source", "scope"}, func(q startRunRequest) (string, error) { return qualifiedTarget(q.Project, q.Slug) },
	conversationStartRun)

func conversationStartRun(ctx context.Context, root string, q startRunRequest, action conversation.Action, origin *actionorigin.Origin, reconcile bool) (conversation.ActionResult, error) {
	if origin == nil {
		return conversation.ActionResult{}, conversation.ErrExpired
	}
	if err := ctx.Err(); err != nil {
		return conversation.ActionResult{}, err
	}
	if q.Scope != "design" && q.Scope != "build" && q.Scope != "ship" {
		return conversation.ActionResult{}, refusal.Mark(errors.New("invalid requested run scope"))
	}
	if q.Source != "new" && q.Source != "idea" && q.Source != "run" {
		return conversation.ActionResult{}, refusal.Mark(errors.New("invalid requested run source"))
	}
	if (q.Source == "new" && strings.TrimSpace(q.Brief) == "") || (q.Source != "new" && q.Brief != "") {
		return conversation.ActionResult{}, refusal.Mark(errors.New("brief is required for new work and belongs only to new work"))
	}
	store := &conversation.Store{Root: root}
	if l, err := store.ReadLaunch(conversation.LaunchID(origin)); err == nil {
		if l.Origin != *origin || !sameLaunchRequest(l.Action, action) {
			return conversation.ActionResult{}, conversation.ErrConflict
		}
		return l.Report(), nil
	} else if !errors.Is(err, conversation.ErrNotFound) {
		return conversation.ActionResult{}, err
	}

	if !reconcile {
		if err := project.RequireRunnable(q.Project, sdlcWorkflow); err != nil {
			return conversation.ActionResult{}, err
		}
	}
	var md *run.Metadata
	var err error
	created := false
	switch q.Source {
	case "new":
		opts := run.Options{IDBase: q.Slug, Workflow: "sdlc", DesignOnly: q.Scope == "design", SeedDocs: map[string]string{"design": q.Brief}, Trailers: trailers.Block{Workflow: "sdlc"}}
		md, created, err = runopen.FindOpenOrigin(root, q.Project, opts, origin)
		if err != nil {
			return conversation.ActionResult{}, err
		}
		if !created && !reconcile {
			if _, err := project.LoadTarget(root, q.Project); err != nil {
				return conversation.ActionResult{}, err
			}
			md, err = runopen.OpenWithOrigin(root, q.Project, opts, origin)
			if err != nil {
				return conversation.ActionResult{}, err
			}
			created = true
		}
	case "idea":
		opts := runopen.PromoteOptions{Workflow: "sdlc", FirstStage: "design", DesignOnly: q.Scope == "design"}
		if reconcile {
			evidence, found, lookupErr := runopen.FindPromotionOrigin(root, q.Project, q.Slug, opts, origin)
			if lookupErr != nil {
				return conversation.ActionResult{}, lookupErr
			}
			created, md = found, evidence.Run
			if found && (!evidence.Marked || !evidence.CarryComplete) {
				return conversation.ActionResult{State: "unknown", Reference: md.Project + "/" + md.ID, Detail: "Destination created; promotion marking/input carry is incomplete. No missing mutation or launch was replayed."}, nil
			}
		} else {
			if _, err := project.LoadTarget(root, q.Project); err != nil {
				return conversation.ActionResult{}, err
			}
			promoted, promoteErr := runopen.PromoteWithOrigin(root, q.Project, q.Slug, opts, io.Discard, io.Discard, origin)
			if promoteErr != nil {
				return conversation.ActionResult{}, promoteErr
			}
			md, created = promoted.Run, true
			if promoted.MarkErr != nil {
				return conversation.ActionResult{State: "unknown", Reference: md.Project + "/" + md.ID, Detail: "Destination created; promotion incomplete: " + promoted.MarkErr.Error()}, nil
			}
		}
	case "run":
		if !reconcile {
			if _, err := project.LoadTarget(root, q.Project); err != nil {
				return conversation.ActionResult{}, err
			}
			md, err = run.LoadTarget(root, q.Project, q.Slug)
			if err != nil {
				return conversation.ActionResult{}, err
			}
		}
	}
	if reconcile {
		if created {
			return conversation.ActionResult{State: "created", Reference: md.Project + "/" + md.ID, Detail: "Creation receipt found; no launch intent was recorded. Execution was not replayed."}, nil
		}
		return conversation.ActionResult{State: "interrupted before effect", Detail: "No creation or launch receipt; no mutation or execution was replayed."}, nil
	}
	ref := md.Project + "/" + md.ID
	if md.Workflow != "sdlc" || md.Status != run.StatusInProgress {
		err := errors.New("run target must be an in-progress sdlc run")
		if created {
			return conversation.ActionResult{State: "created", Reference: ref, Detail: err.Error()}, nil
		}
		return conversation.ActionResult{}, refusal.Mark(err)
	}
	controls, err := runcontrol.Load(root, md.Project, md.ID)
	if err != nil {
		return conversation.ActionResult{}, err
	}
	if controls.Recovery != nil {
		return conversation.ActionResult{State: "held", Reference: ref, Detail: controls.Recovery.Reason}, nil
	}
	if h := controls.Hold; h != nil {
		return conversation.ActionResult{State: "held", Reference: ref, Detail: string(h.Kind) + " request " + h.Request}, nil
	}
	busy, err := runowner.Busy(root, md.Project, md.ID)
	if err != nil {
		return conversation.ActionResult{}, err
	}
	if busy {
		detail, _ := conversationBusyOwner(ctx, root, md.Project, md.ID)
		return conversation.ActionResult{State: "already running", Reference: ref, Detail: detail}, nil
	}
	reason, err := conversationStageHold(root, md, q.Scope)
	if err != nil {
		return conversation.ActionResult{}, err
	}
	if reason != "" {
		return conversation.ActionResult{State: "held", Reference: ref, Detail: reason}, nil
	}
	l, err := store.PrepareLaunch(action, origin, ref, q.Scope, conversation.LaunchExecution{Kind: conversation.LaunchRun}, time.Now().UTC())
	if errors.Is(err, conversation.ErrUnresolved) {
		return conversation.ActionResult{State: "launch status unknown", Reference: ref, Detail: "An earlier launch lacks a proven host exit; no new execution was requested."}, nil
	}
	if err != nil {
		if created && refusal.Is(err) {
			return conversation.ActionResult{State: "created", Reference: ref, Detail: err.Error()}, nil
		}
		return conversation.ActionResult{}, err
	}
	return l.Report(), nil
}

// Consult the endpoint only after the run guard reports contention.
func conversationBusyOwner(ctx context.Context, root, projectID, runID string) (detail, launchID string) {
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	owner, err := runsock.ReadStatus(ctx, runsock.RuntimeDir(), runsock.Identity{Root: root, Project: projectID, Run: runID})
	if err != nil {
		return "Another invocation owns the run; its live identity is unavailable.", ""
	}
	return fmt.Sprintf("Run is owned by generation %s (PID %d, %s).", owner.Generation, owner.OwnerPID, owner.Phase), owner.Origin.ConversationLaunch
}

// Check once before recording a launch and again under ordinary run ownership.
// Only an authored stage turn can make its gate block entry.
func conversationStageHold(root string, md *run.Metadata, scope string) (string, error) {
	workflow, err := LookupWorkflow(md.Workflow)
	if err != nil {
		return "", err
	}
	progress, err := workflow.ProgressWithIndex(root, md, nil)
	if err != nil {
		return "", err
	}
	if len(progress.GateProblems) != 0 {
		return progress.Stage + " gate: " + strings.Join(progress.GateProblems, "; "), nil
	}
	if progress.Kind != NextKindStage || progress.Stage == "" || (scope == "design" && progress.Stage != "design") || (scope == "build" && progress.Stage == "push") {
		return "No pending stage falls within the requested scope.", nil
	}
	return "", nil
}

func sameLaunchRequest(a, b conversation.Action) bool {
	left, _ := json.Marshal(a)
	right, _ := json.Marshal(b)
	return bytes.Equal(left, right)
}
