package runopen

import (
	"errors"
	"fmt"
	"io"
	"path/filepath"

	"github.com/modulecollective/moe/internal/actionorigin"
	"github.com/modulecollective/moe/internal/dash"
	"github.com/modulecollective/moe/internal/input"
	"github.com/modulecollective/moe/internal/repolock"
	"github.com/modulecollective/moe/internal/run"
	"github.com/modulecollective/moe/internal/trailers"
)

func bindPromotionOrigin(projectID, ideaSlug string, opts PromoteOptions, origin *actionorigin.Origin) (trailers.Block, error) {
	if opts.Workflow == "" || opts.FirstStage == "" || opts.Workflow == dash.IdeaWorkflow {
		return trailers.Block{}, errors.New("runopen: promotion requires a non-idea workflow and first stage")
	}
	return origin.Bind(struct {
		Kind, Project, Idea, Workflow, FirstStage, Workspace, Agent, SpawnedBy, Consent string
		DesignOnly                                                                      bool
	}{"promote", projectID, ideaSlug, opts.Workflow, opts.FirstStage, opts.Workspace, opts.Agent, opts.SpawnedBy, opts.Consent, opts.DesignOnly})
}

// PromoteWithOrigin retains promotion's three ordinary journal commits, each
// with a stable effect identity. Creation never dispatches a coding agent. A
// retry finds creation before re-reading the mutable source canvas/status.
func PromoteWithOrigin(root, projectID, ideaSlug string, opts PromoteOptions, stdout, stderr io.Writer, origin *actionorigin.Origin) (Promoted, error) {
	if origin == nil {
		return Promote(root, projectID, ideaSlug, opts, stdout, stderr)
	}
	bound, err := bindPromotionOrigin(projectID, ideaSlug, opts, origin)
	if err != nil {
		return Promoted{}, err
	}
	var destination *run.Metadata
	err = repolock.With(root, repolock.Options{Purpose: "idea-promote-open", Run: projectID + "/" + ideaSlug}, func() error {
		receipt, found, err := actionorigin.Find(root, bound)
		if err != nil {
			return err
		}
		if found {
			if receipt.Project != projectID {
				return actionorigin.ErrConflict
			}
			destination, err = run.Load(root, receipt.Project, receipt.Run)
			return err
		}
		src, seed, err := loadIdeaForPromote(root, projectID, ideaSlug)
		if err != nil {
			return err
		}
		bound.Workflow, bound.Idea, bound.SpawnedBy, bound.Consent = opts.Workflow, ideaSlug, opts.SpawnedBy, opts.Consent
		destination, err = run.New(root, projectID, run.Options{
			IDBase: ideaSlug, Workflow: opts.Workflow, Workspace: opts.Workspace, Agent: opts.Agent,
			SeedDocs: map[string]string{opts.FirstStage: seed}, SubjectFrom: "idea " + ideaSlug,
			SpawnedBy: opts.SpawnedBy, DesignOnly: opts.DesignOnly, Intent: src.Intent, Trailers: bound,
		})
		return err
	})
	if err != nil {
		return Promoted{}, err
	}
	result := Promoted{Run: destination}
	result.MarkErr = markPromotedWithOrigin(root, projectID, ideaSlug, destination.ID, opts.Consent, origin.Substep("mark-promoted"))
	if result.MarkErr != nil {
		return result, nil
	}
	n, err := input.CarryWithOrigin(root, projectID, ideaSlug, destination.Project, destination.ID, opts.Consent, origin.Substep("carry-input"))
	if err != nil {
		result.MarkErr = fmt.Errorf("promotion input carry: %w", err)
		return result, nil
	}
	if n > 0 {
		fmt.Fprintf(stdout, "carried %d operator input entries from idea %s/%s\n", n, projectID, ideaSlug)
	}
	return result, nil
}

func bindPromotedMark(projectID, ideaSlug, destination, consent string, origin *actionorigin.Origin) (trailers.Block, error) {
	return origin.Bind(struct{ Kind, Project, Idea, Destination, Consent string }{"mark-promoted", projectID, ideaSlug, destination, consent})
}

func markPromotedWithOrigin(root, projectID, ideaSlug, destination, consent string, origin *actionorigin.Origin) error {
	bound, err := bindPromotedMark(projectID, ideaSlug, destination, consent, origin)
	if err != nil {
		return err
	}
	return repolock.With(root, repolock.Options{Purpose: "idea-promote", Run: projectID + "/" + ideaSlug}, func() error {
		receipt, found, err := actionorigin.Find(root, bound)
		if err != nil {
			return err
		}
		if found {
			if receipt.Project != projectID || receipt.Run != ideaSlug || receipt.PromotedTo != projectID+"/"+destination {
				return actionorigin.ErrConflict
			}
			return nil
		}
		md, err := run.Load(root, projectID, ideaSlug)
		if err != nil {
			return err
		}
		if md.Workflow != dash.IdeaWorkflow || md.Status != run.StatusInProgress {
			return ErrNotCapture
		}
		rel := filepath.Join(run.Dir(projectID, ideaSlug), "run.json")
		prev, err := snapFile(root, rel)
		if err != nil {
			return err
		}
		md.Status = run.StatusPromoted
		if err := run.Save(root, md); err != nil {
			return prev.restore(root, err)
		}
		bound.Run, bound.Project, bound.Workflow, bound.Consent = ideaSlug, projectID, dash.IdeaWorkflow, consent
		bound.PromotedTo = projectID + "/" + destination
		msg := fmt.Sprintf("Promote idea %s/%s → %s/%s\n\n", projectID, ideaSlug, projectID, destination) + bound.String()
		if err := run.StageAndCommit(root, msg, rel); err != nil {
			_, found, lookupErr := actionorigin.Find(root, bound)
			if found || lookupErr != nil {
				return fmt.Errorf("runopen: promotion mark requires reconciliation; files preserved: %w", errors.Join(err, lookupErr))
			}
			return prev.restore(root, err)
		}
		return nil
	})
}

// PromotionEvidence distinguishes the three events instead of treating a
// destination's existence as proof that marking and input delivery completed.
type PromotionEvidence struct {
	Run           *run.Metadata
	Marked        bool
	CarryComplete bool
	Carried       int
}

// FindPromotionOrigin reads all committed substep receipts without completing
// any missing mutation. Missing substeps remain explicit in the result.
func FindPromotionOrigin(root, projectID, ideaSlug string, opts PromoteOptions, origin *actionorigin.Origin) (evidence PromotionEvidence, found bool, err error) {
	bound, err := bindPromotionOrigin(projectID, ideaSlug, opts, origin)
	if err != nil {
		return evidence, false, err
	}
	err = repolock.With(root, repolock.Options{Purpose: "idea-promote-reconcile", Run: projectID + "/" + ideaSlug}, func() error {
		receipt, exists, err := actionorigin.Find(root, bound)
		if err != nil || !exists {
			return err
		}
		if receipt.Project != projectID {
			return actionorigin.ErrConflict
		}
		evidence.Run, err = run.Load(root, receipt.Project, receipt.Run)
		if err != nil {
			return err
		}
		found = true
		mark, err := bindPromotedMark(projectID, ideaSlug, evidence.Run.ID, opts.Consent, origin.Substep("mark-promoted"))
		if err != nil {
			return err
		}
		marked, exists, err := actionorigin.Find(root, mark)
		if err != nil {
			return err
		}
		if exists && (marked.Project != projectID || marked.Run != ideaSlug || marked.PromotedTo != projectID+"/"+evidence.Run.ID) {
			return actionorigin.ErrConflict
		}
		evidence.Marked = exists
		return nil
	})
	if err != nil || !found || !evidence.Marked {
		return evidence, found, err
	}
	evidence.Carried, evidence.CarryComplete, err = input.FindCarryOrigin(root, projectID, ideaSlug, evidence.Run.Project, evidence.Run.ID, opts.Consent, origin.Substep("carry-input"))
	if err != nil || evidence.CarryComplete {
		return evidence, found, err
	}
	// No pending inputs makes carry a genuine no-op. A reopened source with
	// later operator work cannot be mistaken for the original empty source.
	err = repolock.With(root, repolock.Options{Purpose: "idea-promote-reconcile", Run: projectID + "/" + ideaSlug}, func() error {
		source, err := run.Load(root, projectID, ideaSlug)
		if err != nil {
			return err
		}
		file, err := input.Load(root, projectID, ideaSlug)
		if err != nil {
			return err
		}
		evidence.CarryComplete = source.Status == run.StatusPromoted && len(file.Pending()) == 0
		return nil
	})
	return evidence, found, err
}
