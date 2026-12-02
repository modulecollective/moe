package cli

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"strings"

	"github.com/modulecollective/moe/internal/actionorigin"
	"github.com/modulecollective/moe/internal/conversation"
	"github.com/modulecollective/moe/internal/refusal"
	"github.com/modulecollective/moe/internal/repolock"
	"github.com/modulecollective/moe/internal/run"
	"github.com/modulecollective/moe/internal/runcontrol"
	"github.com/modulecollective/moe/internal/runowner"
)

type controlRequest struct {
	Project     string `json:"project"`
	Run         string `json:"run"`
	Owner       string `json:"owner"`
	Revision    int    `json:"revision"`
	Reason      string `json:"reason,omitempty"`
	MergeHoldID string `json:"merge_hold_id,omitempty"`
}

func controlOperation(kind runcontrol.Kind, description string) sharedOperation {
	props := properties{"project": textProperty, "run": textProperty}
	required := []string{"project", "run"}
	if kind == runcontrol.KindPark {
		props["owner"] = textProperty
		required = append(required, "owner")
	}
	if kind == runcontrol.KindResume {
		props["revision"] = limitProperty(0)
		required = append(required, "revision")
	}
	if kind == runcontrol.KindHoldMerge {
		props["reason"] = textProperty
	}
	if kind == runcontrol.KindReleaseMerge {
		props["merge_hold_id"] = textProperty
		required = append(required, "merge_hold_id")
	}
	return sharedMutation("", description, props, required,
		func(q controlRequest) (string, error) { return qualifiedTarget(q.Project, q.Run) },
		func(_ context.Context, root string, q controlRequest, a conversation.Action, origin *actionorigin.Origin, recovering bool) (_ conversation.ActionResult, err error) {
			bound, err := origin.Bind(struct {
				Kind    runcontrol.Kind
				Request controlRequest
			}{kind, q})
			if err != nil {
				return conversation.ActionResult{}, err
			}
			id := fmt.Sprintf("chat-%x", sha256.Sum256([]byte(bound.ConversationAction+"/"+bound.ConversationArguments)))
			ref := a.Target + "#" + id
			if kind == runcontrol.KindReleaseMerge && q.MergeHoldID == "" {
				return conversation.ActionResult{}, refusal.Mark(runcontrol.ErrStale)
			}
			if recovering || !kind.IsMergeControl() {
				var current runcontrol.File
				if kind.IsMergeControl() {
					err = repolock.With(root, repolock.Options{Purpose: "read-merge-control", Run: a.Target}, func() error {
						var err error
						current, err = runcontrol.LoadCommitted(root, q.Project, q.Run)
						return err
					})
				} else {
					current, err = runcontrol.Load(root, q.Project, q.Run)
				}
				if err != nil {
					return conversation.ActionResult{}, err
				}
				if req, ok := current.Find(id); ok {
					return conversation.ActionResult{State: string(req.State), Reference: ref, Detail: describeRequest(req)}, nil
				}
			}
			if recovering {
				return interruptedJournalOperation, nil
			}
			md, err := run.LoadTarget(root, q.Project, q.Run)
			if err != nil {
				return conversation.ActionResult{}, err
			}
			req := runcontrol.Request{ID: id, Kind: kind, Owner: q.Owner, Revision: q.Revision, Reason: q.Reason, MergeHoldID: q.MergeHoldID}
			if kind == runcontrol.KindResume {
				if q.Revision < 1 {
					return conversation.ActionResult{}, refusal.Mark(runcontrol.ErrStale)
				}
				guard, acquireErr := runowner.Acquire(root, q.Project, q.Run)
				if acquireErr != nil {
					return conversation.ActionResult{}, acquireErr
				}
				defer guard.ReleaseInto(&err)
				recorded, _, resumeErr := runcontrol.Resume(root, q.Project, q.Run, guard, req)
				if resumeErr != nil {
					return conversation.ActionResult{}, resumeErr
				}
				if recorded.ID == "" {
					return conversation.ActionResult{State: "unchanged", Reference: a.Target, Detail: "Run has no hold to release."}, nil
				}
				return conversation.ActionResult{State: string(recorded.State), Reference: ref, Detail: describeRequest(recorded)}, nil
			}
			if err := controlPolicy(md); err != nil {
				return conversation.ActionResult{}, err
			}
			if kind == runcontrol.KindPark && q.Owner == "" {
				return conversation.ActionResult{}, refusal.Mark(runcontrol.ErrNoOwner)
			}
			recorded, note, err := deliverControl(root, md, req)
			if err != nil {
				var uncertain *controlDeliveryError
				if errors.As(err, &uncertain) {
					return conversation.ActionResult{State: "unknown", Reference: ref, Detail: err.Error()}, nil
				}
				return conversation.ActionResult{}, err
			}
			if recorded.ID == "" {
				return conversation.ActionResult{State: "unchanged", Reference: a.Target, Detail: "Automatic merge has no hold."}, nil
			}
			return conversation.ActionResult{State: string(recorded.State), Reference: a.Target + "#" + recorded.ID, Detail: strings.TrimSpace(describeRequest(recorded) + " " + note)}, nil
		})
}

var controlShowOperation = sharedRead("", "Read the run's current control revision, owner generation, and requests.",
	properties{"project": textProperty, "run": textProperty}, []string{"project", "run"}, diagnoseRun)
