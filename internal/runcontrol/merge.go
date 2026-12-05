package runcontrol

import (
	"encoding/json"
	"fmt"
	"strings"
	"unicode"

	"github.com/modulecollective/moe/internal/journal"
	"github.com/modulecollective/moe/internal/refusal"
	"github.com/modulecollective/moe/internal/repolock"
	"github.com/modulecollective/moe/internal/run"
	"github.com/modulecollective/moe/internal/runowner"
)

func (k Kind) IsMergeControl() bool { return k == KindHoldMerge || k == KindReleaseMerge }

func validMergeReason(reason string) bool {
	return strings.TrimSpace(reason) != "" && !strings.ContainsFunc(reason, func(r rune) bool {
		return unicode.IsControl(r) || unicode.In(r, unicode.Zl, unicode.Zp)
	})
}

// MergeHoldPhrase describes the active automatic merge hold, if any.
func (f File) MergeHoldPhrase() string {
	r, ok := f.Find(f.MergeHoldID)
	if !ok {
		return ""
	}
	return "automatic merge held — " + r.Reason
}

// HasPushedPR is the local eligibility shared by the writer and control views.
func HasPushedPR(md *run.Metadata, idx *run.JournalIndex) bool {
	return md.Workflow == "sdlc" && md.Status == run.StatusPushed && idx != nil &&
		idx.PRURL[md.Project+"/"+md.ID] != ""
}

// SetMergeHold records the operator's decision while the caller owns the run.
// The heartbeat takes the same guard before its final check and holds it
// through the GitHub call.
func SetMergeHold(owner *runowner.Handle, req Request) (out Request, err error) {
	if owner == nil {
		return out, ErrNotOwner
	}
	root, projectID, runID := owner.Root, owner.Project, owner.Run
	if !owner.Owns(root, projectID, runID) {
		return out, ErrNotOwner
	}
	if req.ID == "" {
		req.ID = NewID()
	}
	if !validMergeReason(req.ID) {
		return out, refusal.Mark(fmt.Errorf("automatic merge control needs a single-line request id"))
	}
	req = Request{ID: req.ID, Kind: req.Kind, Reason: req.Reason, MergeHoldID: req.MergeHoldID}
	switch req.Kind {
	case KindHoldMerge:
		if req.Reason == "" {
			req.Reason = "held by operator"
		}
		if !validMergeReason(req.Reason) || req.MergeHoldID != "" {
			return out, refusal.Mark(fmt.Errorf("automatic merge hold needs a single-line reason"))
		}
		req.Reason = strings.TrimSpace(req.Reason)
	case KindReleaseMerge:
		if req.Reason != "" {
			return out, refusal.Mark(fmt.Errorf("automatic merge release takes no reason"))
		}
	default:
		return out, refusal.Mark(ErrBadKind)
	}
	key := projectID + "/" + runID
	err = repolock.With(root, repolock.Options{Purpose: "control-" + string(req.Kind), Run: key}, func() error {
		f, err := LoadCommitted(root, projectID, runID)
		if err != nil {
			return err
		}
		if prev, ok := f.Find(req.ID); ok {
			if !prev.sameIntent(req) {
				return refusal.Mark(fmt.Errorf("%w: %s is a %s", ErrConflict, req.ID, prev.Kind))
			}
			out = prev
			return nil
		}
		md, err := run.LoadCommittedTarget(root, projectID, runID)
		if err != nil {
			return err
		}
		idx, err := run.BuildJournalIndex(root)
		if err != nil {
			return err
		}
		if !HasPushedPR(md, idx) {
			return refusal.Mark(fmt.Errorf("%s needs a pushed SDLC run with a recorded PR", key))
		}
		switch req.Kind {
		case KindHoldMerge:
			if f.MergeHoldID != "" {
				out, _ = f.Find(f.MergeHoldID)
				return nil
			}
			f.MergeHoldID = req.ID
			req.Outcome = "automatic merge held — " + req.Reason
		case KindReleaseMerge:
			if f.MergeHoldID == "" {
				return nil
			}
			if req.MergeHoldID != f.MergeHoldID {
				return refusal.Mark(ErrStale)
			}
			f.MergeHoldID = ""
			req.Outcome = "released automatic merge hold " + req.MergeHoldID
		}
		req.AcceptedAt, req.State = now(), StateCompleted
		f.Requests = append(f.Requests, req)
		body, err := json.MarshalIndent(f, "", "  ")
		if err != nil {
			return err
		}
		msg := message(projectID, runID, md.Workflow, string(req.Kind)+" "+req.ID, "", "")
		if _, err := journal.Commit(root, journal.Change{Message: msg, Files: map[string][]byte{
			Path(projectID, runID): append(body, '\n'),
		}}); err != nil {
			return err
		}
		out = req
		return nil
	})
	return out, err
}
