package cli

// serve's doors to run controls: the run page's status block, the dash's
// compact row status, and the control form. Every one reads through
// observeRuns and writes through the same writer `moe control` uses.

import (
	"errors"
	"fmt"
	"time"

	"github.com/modulecollective/moe/internal/refusal"
	"github.com/modulecollective/moe/internal/run"
	"github.com/modulecollective/moe/internal/runcontrol"
	"github.com/modulecollective/moe/internal/runowner"
	"github.com/modulecollective/moe/internal/runsock"
	"github.com/modulecollective/moe/internal/serve"
)

// serveRunControl builds a run's status block for the web run page.
func serveRunControl(root, projectID, runID string) (serve.RunControlView, bool, error) {
	md, err := run.Load(root, projectID, runID)
	if err != nil {
		return serve.RunControlView{}, false, err
	}
	if md.Status != run.StatusInProgress && md.Status != run.StatusPushed {
		return serve.RunControlView{}, false, nil
	}
	now := time.Now()
	var idx *run.JournalIndex
	if md.Status == run.StatusPushed && md.Workflow == sdlcWorkflow {
		idx, err = run.BuildJournalIndex(root)
		if err != nil {
			return serve.RunControlView{}, false, err
		}
	}
	o := observeRuns(root, []*run.Metadata{md}, now, nil, idx, nil)[projectID+"/"+runID]
	if o.ProgressErr != nil {
		return serve.RunControlView{}, false, o.ProgressErr
	}
	v := serve.RunControlView{StageBlocked: o.StageBlocked(), Summary: o.Summary(now), Driver: o.Driver(), LiveStage: o.LiveStage(), Stopped: o.Stopped(), Lines: o.Details(now), Revision: o.Control.Revision, MergeHoldID: o.Control.MergeHoldID}
	if o.ControlErr != nil {
		v.Lines = append(v.Lines, "control record unreadable: "+o.ControlErr.Error())
		return v, true, nil
	}
	f := o.Control
	stage, agent := conversationAddress(md, o.Live)
	if f.Hold != nil {
		r, _ := f.Find(f.Hold.Request)
		v.Lines = append(v.Lines, fmt.Sprintf("hold: %s %s — %s", f.Hold.Kind, f.Hold.Request, holdPhase(o, r)))
		if f.Hold.Stage != "" {
			stage, agent = f.Hold.Stage, f.Hold.Agent
		}
	}
	if f.Recovery != nil {
		v.Lines = append(v.Lines, "recovery required: "+f.Recovery.Reason)
	}
	v.Lines = append(v.Lines, o.localLines()...)
	if controlPolicy(md) == nil {
		v.Conversation = conversationCommand(md, stage, agent)
		v.Actions = controlActions(md, o)
	}
	for _, r := range f.Requests {
		v.Requests = append(v.Requests, fmt.Sprintf("%s %s %s — %s", r.AcceptedAt.Local().Format("Jan 2 15:04"), r.Kind, r.ID, o.describe(r)))
	}
	return v, true, nil
}

// controlActions are the controls valid on a run right now. A held or
// recovering run offers resume; otherwise pause and handoff always,
// finish only where it could ship.
// They follow the record, not local evidence: a finish whose outcome is
// owed still blocks a fresh one until its receipt is recorded. With
// either read incomplete, none is offered.
func controlActions(md *run.Metadata, o runObservation) []string {
	if o.ControlErr != nil || o.UnrecordedErr != nil {
		return nil
	}
	f := o.Control
	var out []string
	if o.PushedPR {
		if f.MergeHoldID != "" {
			out = append(out, string(runcontrol.KindReleaseMerge))
		} else {
			out = append(out, string(runcontrol.KindHoldMerge))
		}
	}
	if f.Hold != nil || f.Recovery != nil {
		return append(out, string(runcontrol.KindResume))
	}
	out = append(out, string(runcontrol.KindPause), string(runcontrol.KindHandoff))
	if len(f.Open(runcontrol.KindFinish)) == 0 && (md.Status == run.StatusInProgress || o.Owned) {
		out = append(out, string(runcontrol.KindFinish))
	}
	return out
}

// serveRunStatuses is the dash's compact row status: one bounded
// observation pass over the live runs, optionally in one project.
func serveRunStatuses(root, projectID string) (map[string]serve.RunRowStatus, error) {
	mds, err := run.Scan(root)
	if err != nil {
		return nil, err
	}
	var live []*run.Metadata
	for _, md := range mds {
		if (projectID == "" || md.Project == projectID) &&
			(md.Status == run.StatusInProgress || md.Status == run.StatusPushed) {
			live = append(live, md)
		}
	}
	now := time.Now()
	idx, err := run.BuildJournalIndex(root)
	if err != nil {
		return nil, err
	}
	progress := make(map[string]workflowProgress, len(live))
	for _, md := range live {
		wf, err := lookupWorkflow(md.Workflow)
		if err != nil {
			return nil, err
		}
		p, err := wf.ProgressWithIndex(root, md, idx)
		if err != nil {
			return nil, err
		}
		progress[md.Project+"/"+md.ID] = p
	}
	out := map[string]serve.RunRowStatus{}
	for _, md := range mds {
		if projectID == "" || md.Project == projectID {
			out[md.Project+"/"+md.ID] = serve.RunRowStatus{Status: md.Status}
		}
	}
	observations := observeRuns(root, live, now, progress, idx, nil)
	for _, md := range live {
		key := md.Project + "/" + md.ID
		o := observations[key]
		_, deadline, err := pendingQuotaRetry(root, md, idx, now)
		out[key] = serve.RunRowStatus{
			Status:          o.Status,
			Summary:         o.Summary(now),
			StageBlocked:    o.StageBlocked(),
			Driver:          o.Driver(),
			ControlRevision: o.Control.Revision,
			QuotaWaiting:    err == nil && !deadline.IsZero(),
		}
	}
	return out, nil
}

// serveSubmitControl records a control from the web. Resume takes the run
// guard directly — serve is a long-lived process whose writers never
// borrow — and releases the hold for a later eligible ride; it starts
// nothing. A revision from a stale page cannot clear a newer hold.
func serveSubmitControl(root, projectID, runID string, req runcontrol.Request) (string, error) {
	md, err := run.Load(root, projectID, runID)
	if err != nil {
		return "", err
	}
	if err := controlPolicy(md); err != nil {
		return "", fmt.Errorf("%w: %v", serve.ErrControlRefused, err)
	}
	if req.Kind == runcontrol.KindResume {
		h, err := runowner.Acquire(root, projectID, runID)
		if err != nil {
			return "", fmt.Errorf("%w: %v", serve.ErrControlRefused, err)
		}
		defer h.Release()
		r, released, err := runcontrol.Resume(root, projectID, runID, h, req)
		if err != nil {
			return "", refusedOr(err)
		}
		if !released && r.ID == "" {
			return "not held", nil
		}
		return r.Outcome, nil
	}
	if req.Kind == runcontrol.KindReleaseMerge && req.MergeHoldID == "" {
		return "", refusedOr(refusal.Mark(runcontrol.ErrStale))
	}
	// Every form posts the shown hold revision, but only a resume is bound
	// to it. A recorded request carries none, so passing it on would make a
	// resubmitted form conflict with its own first submission.
	req.Revision = 0
	r, note, err := deliverControl(root, md, req)
	if err != nil {
		return "", refusedOr(err)
	}
	rb, err := readBack(root, md, r, note)
	if err != nil {
		return "", err
	}
	if rb.note != "" {
		return rb.note, nil
	}
	return rb.desc, nil
}

// refusedOr marks the record's own refusals as such; anything else is a
// failure to report.
func refusedOr(err error) error {
	if refusal.Is(err) {
		return fmt.Errorf("%w: %v", serve.ErrControlRefused, err)
	}
	for _, target := range []error{runcontrol.ErrBadKind, runcontrol.ErrConflict, runcontrol.ErrHeld,
		runcontrol.ErrRecovery, runcontrol.ErrNoOwner, runcontrol.ErrNotLive, runcontrol.ErrStale} {
		if errors.Is(err, target) {
			return fmt.Errorf("%w: %v", serve.ErrControlRefused, err)
		}
	}
	if _, refused := errors.AsType[*runsock.RefusedError](err); refused {
		return fmt.Errorf("%w: %v", serve.ErrControlRefused, err)
	}
	return err
}
