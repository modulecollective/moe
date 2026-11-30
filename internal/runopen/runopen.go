// Package runopen factors the "open a new run" ceremony out of the
// CLI verb so non-CLI callers (notably `moe serve`) can open runs
// in-process instead of spawning `moe sdlc new` and scraping its
// stdout to discover the slug.
//
// Two callers today:
//
//   - `moe sdlc new` (and other workflows' `new` facade) — uses Open
//     directly, and Promote when --from-idea is set. The thin verb
//     wrapper still parses flags, prints `opened run …`, and falls
//     through to promptNextStage.
//
//   - `moe serve` — calls Open / Promote from its HTTP handlers, then
//     spawns `moe sdlc design <p>/<slug>` to host the agent session.
//     Knowing the slug synchronously is what lets serve drop the
//     `:promoting` placeholder + `opened run …` regex it used before.
//
// Open, Promote, CloseCapture, Reopen, and ReopenIdea take the repolock
// around their mutations so concurrent invocations do not clobber
// each other.s git index.
package runopen

import (
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/modulecollective/moe/internal/actionorigin"
	"github.com/modulecollective/moe/internal/atomicfile"
	"github.com/modulecollective/moe/internal/clonereclaim"
	"github.com/modulecollective/moe/internal/dash"
	"github.com/modulecollective/moe/internal/git"
	"github.com/modulecollective/moe/internal/input"
	"github.com/modulecollective/moe/internal/project"
	"github.com/modulecollective/moe/internal/repolock"
	"github.com/modulecollective/moe/internal/run"
	"github.com/modulecollective/moe/internal/runowner"
	"github.com/modulecollective/moe/internal/session"
	"github.com/modulecollective/moe/internal/trailers"
)

// ErrNotCapture is returned when the slug names a run that is not an
// in-progress capture (idea or intent) — either a staged workflow, or
// a capture that has already been promoted/closed. Defence in depth:
// serve handlers gate on the same check before rendering actions, and
// this catches replayed POSTs landing on a now-terminal capture.
var ErrNotCapture = errors.New("runopen: not an in-progress capture (workflow not idea/intent, or status!=in_progress)")

// ErrNotReopenableIdea is returned by ReopenIdea when the slug is not
// an idea that can be flipped back to in_progress. The wrapped error
// text names the specific status or destination-state problem.
var ErrNotReopenableIdea = errors.New("runopen: not a reopenable idea")

// ErrNotTaggableIdea is returned by TagIdea when the slug is not an
// in-progress idea run. The wrapped error text names which of the two
// (workflow, status) failed.
var ErrNotTaggableIdea = errors.New("runopen: not a taggable idea")

// ErrNotReopenableIntent is returned by ReopenIntent when the slug is
// not a closed intent.
var ErrNotReopenableIntent = errors.New("runopen: not a reopenable intent")

// ErrMachineCloseSpent is returned by CloseCaptureWith when a machine
// close names an intent a machine already closed once. The operator's
// reopen after that close is the operator saying the machine was wrong,
// so the machine does not get a second try on the same intent; the
// operator's own close is unaffected.
var ErrMachineCloseSpent = errors.New("runopen: a machine already closed this intent once and the operator reopened it")

// NotClosableError reports a close refused because of the run's current
// state — a non-idea run that is pushed, already terminal, or of a
// different workflow — rather than an internal failure (the
// canvas-empty gate, a dirty tree, a commit error). The sdlc-side peer
// of ErrNotCapture.
//
// The close pipeline itself stays in the cli package (it leans on
// cli-resident workspace teardown and harvest helpers), but serve must
// classify its result without importing cli. So the type lives here, in
// the package cli and serve already share: cli's close core returns it
// through serve's CloseRun callback, and serve maps it to HTTP 409 while
// internal failures fall through to 500. Reason is the operator-facing
// message (carried verbatim into the HTTP body and CLI stderr).
type NotClosableError struct{ Reason string }

func (e *NotClosableError) Error() string { return e.Reason }

// PromoteOptions configures Promote. The destination run's workflow,
// workspace, and agent are caller-provided; the first-stage doc id is
// where the source idea's canvas lands as a seed.
type PromoteOptions struct {
	Workflow   string // destination workflow (e.g. "sdlc")
	FirstStage string // destination workflow's first-stage doc id (gets the seeded idea canvas)
	Workspace  string // optional workspace binding for the destination
	Agent      string // optional agent override persisted to run.json
	SpawnedBy  string // optional qualified machine spawner persisted to metadata + trailer
	// Consent is the MoE-Consent value for the destination's open
	// commit. Set by machine callers alongside SpawnedBy (the two travel
	// together — a promote the machine made); empty for the operator's
	// `moe idea promote`, which stamps no consent trailer at all.
	Consent string
	// DesignOnly persists run.Options.DesignOnly onto the destination:
	// the seed is a brief, not a design, so the run gets one headless
	// design turn and then holds until the operator advances it. Set by
	// the pulse's tagged-idea promote when the idea itself carries the
	// bit, and left false by `moe <wf> new --from-idea` — there the
	// operator's own --park/--ship/--chain rung is typed consent and
	// outranks a licence written for the machine.
	DesignOnly bool
}

// Promoted is Promote's result. Run is the destination run's
// metadata. MarkErr is non-nil when the destination opened but the
// source idea's status bump (or its commit) failed, or an origin-aware input
// carry failed; the caller should
// surface this as a warning, not a fatal — the destination is fully
// open and carries a MoE-Idea trailer pointing back, so the
// transition stays greppable.
type Promoted struct {
	Run     *run.Metadata
	MarkErr error
}

// Open opens a fresh run under repolock and races the open commit to
// origin. opts.Workflow must be set; opts.ID names the slug (collisions
// fail loud) or opts.IDBase supplies a base for date-suffixed collision
// handling. See run.New for the full opts contract.
func Open(root, projectID string, opts run.Options) (*run.Metadata, error) {
	return OpenWithOrigin(root, projectID, opts, nil)
}

// OpenWithOrigin retains ordinary open semantics and journals a conversation
// receipt in the same commit. Retrying a committed open never allocates a new
// slug or starts an agent. Callers invoke guarded execution separately.
func OpenWithOrigin(root, projectID string, opts run.Options, origin *actionorigin.Origin) (*run.Metadata, error) {
	bound, err := bindOpenOrigin(projectID, opts, origin)
	if err != nil {
		return nil, err
	}
	runRef := projectID
	if opts.ID != "" {
		runRef = projectID + "/" + opts.ID
	}
	var md *run.Metadata
	err = repolock.With(root, repolock.Options{
		Purpose: "run-new",
		Run:     runRef,
	}, func() error {
		receipt, found, err := actionorigin.Find(root, bound)
		if err != nil {
			return err
		}
		if found {
			if receipt.Project != projectID {
				return actionorigin.ErrConflict
			}
			md, err = run.Load(root, receipt.Project, receipt.Run)
			return err
		}
		if origin != nil {
			opts.Trailers.Conversation = bound.Conversation
			opts.Trailers.ConversationTurn = bound.ConversationTurn
			opts.Trailers.ConversationAction = bound.ConversationAction
			opts.Trailers.ConversationMessage = bound.ConversationMessage
			opts.Trailers.ConversationArguments = bound.ConversationArguments
		}
		m, err := run.New(root, projectID, opts)
		if err != nil {
			return err
		}
		md = m
		return nil
	})
	if err != nil {
		return nil, err
	}
	return md, nil
}

// Promote opens a destination run seeded from an idea, then marks the
// source idea promoted in a separate commit (and carries its
// undelivered operator input in a third, when it has any). One commit
// per event keeps git history honest.
//
// Fails loud if ideaSlug doesn't name an in-progress idea run in
// projectID. Once the destination opens, a markIdeaPromoted failure
// is recorded on Promoted.MarkErr rather than rolled back — the
// destination's MoE-Idea trailer still records the source, so the
// promotion stays greppable, and the operator can re-mark the idea
// by hand if needed.
func Promote(root, projectID, ideaSlug string, opts PromoteOptions, stdout, stderr io.Writer) (Promoted, error) {
	if opts.Workflow == "" {
		return Promoted{}, errors.New("runopen: PromoteOptions.Workflow is required")
	}
	if opts.FirstStage == "" {
		return Promoted{}, errors.New("runopen: PromoteOptions.FirstStage is required")
	}
	if opts.Workflow == dash.IdeaWorkflow {
		return Promoted{}, errors.New("runopen: cannot promote an idea into another idea run")
	}

	src, seed, err := loadIdeaForPromote(root, projectID, ideaSlug, opts.Workflow)
	if err != nil {
		return Promoted{}, err
	}

	runOpts := run.Options{
		Workflow:    opts.Workflow,
		Workspace:   opts.Workspace,
		Agent:       opts.Agent,
		IDBase:      ideaSlug,
		SeedDocs:    map[string]string{opts.FirstStage: seed},
		SubjectFrom: "idea " + ideaSlug,
		SpawnedBy:   opts.SpawnedBy,
		DesignOnly:  opts.DesignOnly,
		// The link follows the work across the slug change.
		Intent:   src.Intent,
		Trailers: trailers.Block{Idea: ideaSlug, SpawnedBy: opts.SpawnedBy, Consent: opts.Consent},
	}

	md, err := Open(root, projectID, runOpts)
	if err != nil {
		return Promoted{}, err
	}
	markErr := markIdeaPromoted(root, src, md.Project, md.ID, opts.Consent, stdout, stderr)
	return Promoted{Run: md, MarkErr: markErr}, nil
}

// IdeaUnavailableError identifies promotion refusals before destination creation.
type IdeaUnavailableError struct{ Reason string }

func (e *IdeaUnavailableError) Error() string { return e.Reason }

// loadIdeaForPromote returns the source idea run and its canvas body
// to seed the destination workflow's first-stage doc with. The canvas
// is the full file — H1 included — so the agent that opens the first
// stage starts on a canvas that already names what it's about.
func loadIdeaForPromote(root, projectID, slug, workflow string) (*run.Metadata, string, error) {
	if err := project.RequireRunnable(projectID, workflow); err != nil {
		return nil, "", &IdeaUnavailableError{Reason: err.Error()}
	}
	md, err := run.Load(root, projectID, slug)
	if err != nil {
		if errors.Is(err, run.ErrRunNotFound) {
			return nil, "", &IdeaUnavailableError{Reason: fmt.Sprintf("--from-idea: run %s/%s does not exist", projectID, slug)}
		}
		return nil, "", fmt.Errorf("--from-idea: %w", err)
	}
	if md.Workflow != dash.IdeaWorkflow {
		return nil, "", &IdeaUnavailableError{Reason: fmt.Sprintf("--from-idea: run %s/%s is a %s run, not an idea", projectID, slug, md.Workflow)}
	}
	if md.Status != run.StatusInProgress {
		return nil, "", &IdeaUnavailableError{Reason: fmt.Sprintf("--from-idea: idea %s/%s is already %s", projectID, slug, md.Status)}
	}
	canvasRel := run.ContentPath(projectID, slug, dash.IdeaDocID)
	b, err := atomicfile.ReadRegularAt(root, canvasRel)
	if err != nil {
		return nil, "", fmt.Errorf("--from-idea: read %s: %w", canvasRel, err)
	}
	return md, string(b), nil
}

// markIdeaPromoted bumps the source idea run's status to
// StatusPromoted and commits the transition with a MoE-Promoted-To
// trailer pointing at the destination run, then carries the idea's
// undelivered operator input onto the destination. Separate commit for
// each: short commits keep git history honest (one event per commit).
//
// The carry runs after the bump, not before: while the idea is still in
// progress both records would list the same entries, and the bump is
// what takes the originals out of every scan. It is best-effort — a
// failure leaves the entries where they already were, which is the
// behaviour that shipped before the carry existed, so warning beats
// unwinding a promotion that is otherwise complete.
//
// consent is the caller's MoE-Consent value — the same one the
// destination's open commit carries — and is empty for an operator's
// `moe idea promote`. Both halves of the promotion are one act, so a
// pulse's promote leaves two machine-marked commits rather than a
// marked open beside an unmarked status bump sitting in the same sweep
// window.
func markIdeaPromoted(root string, md *run.Metadata, destProjectID, destSlug, consent string, stdout, stderr io.Writer) error {
	if err := bumpIdeaPromoted(root, md, destProjectID, destSlug, consent); err != nil {
		return err
	}
	n, err := input.Carry(root, md.Project, md.ID, destProjectID, destSlug, consent)
	switch {
	case err != nil:
		fmt.Fprintf(stderr, "warning: promoted %s/%s but could not carry its operator input to %s/%s: %v\n",
			md.Project, md.ID, destProjectID, destSlug, err)
	case n == 1:
		fmt.Fprintf(stdout, "carried 1 operator input entry from idea %s/%s\n", md.Project, md.ID)
	case n > 1:
		fmt.Fprintf(stdout, "carried %d operator input entries from idea %s/%s\n", n, md.Project, md.ID)
	}
	return nil
}

// bumpIdeaPromoted is the status flip and its commit.
func bumpIdeaPromoted(root string, md *run.Metadata, destProjectID, destSlug, consent string) error {
	md.Status = run.StatusPromoted
	runJSONRel := filepath.Join(run.Dir(md.Project, md.ID), "run.json")
	msg := fmt.Sprintf("Promote idea %s/%s → %s/%s\n\n", md.Project, md.ID, destProjectID, destSlug) +
		trailers.Block{
			Run:        md.ID,
			Project:    md.Project,
			Workflow:   dash.IdeaWorkflow,
			PromotedTo: destProjectID + "/" + destSlug,
			Consent:    consent,
		}.String()
	return repolock.With(root, repolock.Options{
		Purpose: "idea-promote",
		Run:     md.Project + "/" + md.ID,
	}, func() error {
		if err := run.Save(root, md); err != nil {
			return err
		}
		return run.StageAndCommit(root, msg, runJSONRel)
	})
}

// TagIdea stamps workflow onto an in-progress idea's PromoteTo — the
// license a dynamic pulse sweep needs before it will promote the idea into a
// run of its own. An empty workflow clears the tag (`moe idea untag`),
// which is the per-idea pause: an untagged idea is operator-fenced,
// always, whoever filed it.
//
// designOnly narrows that licence: the promoted run gets one headless
// design turn and then holds for the operator, which is what
// Metadata.DesignOnly already means on a run. The two fields are one
// claim and are written together — "ship it" or "design it, then I
// look", never both — so an untag clears both and a plain re-tag of an
// already design-only idea clears the bit. designOnly with an empty
// workflow is a caller bug: there is no licence for it to narrow.
//
// The tag is the licence and, under dynamic consent, the schedule: the
// next dynamic sweep promotes the idea. Nothing here starts anything.
//
// The workflow name is deliberately NOT validated here — runopen has no
// workflow registry. Callers vet it against theirs first (cli's
// validatePromoteTag, serve's promote-form list). Refuses anything that
// isn't an in-progress idea with ErrNotTaggableIdea, and returns
// run.ErrNothingToCommit when the idea already carries this exact tag —
// callers treat that as success.
func TagIdea(root, projectID, slug, workflow string, designOnly bool) error {
	return TagIdeaWithOrigin(root, projectID, slug, workflow, designOnly, nil, false)
}

func TagIdeaWithOrigin(root, projectID, slug, workflow string, designOnly bool, origin *actionorigin.Origin, recoverOnly bool) error {
	bound, err := origin.Bind(struct {
		Kind, Project, Slug, Workflow string
		DesignOnly                    bool
	}{"tag-idea", projectID, slug, workflow, designOnly})
	if err != nil {
		return err
	}
	bound.Run, bound.Project, bound.Workflow = slug, projectID, dash.IdeaWorkflow
	if designOnly && workflow == "" {
		return fmt.Errorf("%w: cannot untag %s/%s design-only — design-only narrows a tag, it is not one", ErrNotTaggableIdea, projectID, slug)
	}
	subject := fmt.Sprintf("Tag idea %s/%s (%s)", projectID, slug, workflow)
	if designOnly {
		subject = fmt.Sprintf("Tag idea %s/%s (%s, design only)", projectID, slug, workflow)
	}
	purpose := "idea-tag"
	if workflow == "" {
		subject = fmt.Sprintf("Untag idea %s/%s", projectID, slug)
		purpose = "idea-untag"
	}
	msg := subject + "\n\n" + bound.String()
	runJSONRel := filepath.Join(run.Dir(projectID, slug), "run.json")
	// Read and check inside the lock: an idea promoted or closed while
	// the caller waited must refuse, not have its old status saved back.
	return repolock.With(root, repolock.Options{
		Purpose: purpose,
		Run:     projectID + "/" + slug,
	}, func() error {
		if found, err := checkCaptureOrigin(root, bound, recoverOnly); found || err != nil {
			return err
		}
		md, err := run.Load(root, projectID, slug)
		if err != nil {
			return err
		}
		if md.Workflow != dash.IdeaWorkflow {
			return fmt.Errorf("%w: run %s/%s is a %s run, not an idea", ErrNotTaggableIdea, projectID, slug, md.Workflow)
		}
		if md.Status != run.StatusInProgress {
			return fmt.Errorf("%w: idea %s/%s is %s, not in progress", ErrNotTaggableIdea, projectID, slug, md.Status)
		}
		if md.PromoteTo == workflow && md.DesignOnly == designOnly {
			return run.ErrNothingToCommit
		}
		prev, err := snapFile(root, runJSONRel)
		if err != nil {
			return err
		}
		md.PromoteTo = workflow
		md.DesignOnly = designOnly
		if origin != nil {
			return writeCaptureMetadata(root, bound, msg, runJSONRel, md)
		}
		if err := run.Save(root, md); err != nil {
			return err
		}
		// A re-tag to the same state leaves run.json byte-identical, so
		// StageAndCommit reports ErrNothingToCommit rather than minting
		// an empty journal entry.
		if err := run.StageAndCommit(root, msg, runJSONRel); err != nil {
			return prev.restore(root, err)
		}
		return nil
	})
}

// ErrNotAdvanceable is returned by MarkAdvanced when the run or the
// stage can't carry an advance marker — the run isn't in progress, or
// the stage has no work turn for the marker to out-date. The wrapped
// text names which.
var ErrNotAdvanceable = errors.New("runopen: not an advanceable stage")

// advanceMarker writes the empty stage-done commit. Only the guarded writer
// below may call it, with the repository lock held.
func advanceMarker(root string, md *run.Metadata, docID string, opts AdvanceOptions) error {
	msg := "Advance " + docID + " for " + md.Project + "/" + md.ID + "\n\n" +
		trailers.Block{
			Run: md.ID, Project: md.Project, Workflow: md.Workflow,
			Document: docID, Kind: trailers.KindAdvance, Consent: opts.Consent,
		}.String() + opts.Origin.String()
	return git.Run(root, "commit", "--only", "--allow-empty", "-m", msg)
}

// AdvanceOptions carries caller-specific, read-only eligibility validation.
// Validate runs under the lock against fresh metadata and selects the stage;
// it must neither write nor acquire a lock. Consent is absent for web callers.
//
// Owner is the calling invocation's own guard on this run (see
// internal/runowner) — the CLI prompt's `a` passes it. Nil means an
// external caller, and MarkAdvanced takes the guard itself, so a run
// another invocation is deciding about refuses with *runowner.BusyError.
type AdvanceOptions struct {
	Origin   trailers.Block
	Consent  string
	Validate func(*run.Metadata) (string, error)
	Owner    *runowner.Handle
}

// MarkAdvanced shares one lock-owning writer between the CLI and web. A
// validator may rederive the nominated stage and gate while holding the lock.
func MarkAdvanced(root, projectID, slug, docID string, options ...AdvanceOptions) (err error) {
	var opts AdvanceOptions
	if len(options) != 0 {
		opts = options[0]
	}
	// The guard before the repository lock, never the other way round.
	if opts.Owner == nil {
		h, err := runowner.Acquire(root, projectID, slug)
		if err != nil {
			return err
		}
		defer func() { err = errors.Join(err, h.Release()) }()
	} else if !opts.Owner.Owns(root, projectID, slug) {
		return fmt.Errorf("runopen: advance %s/%s: owner handle is for a different run", projectID, slug)
	}
	return repolock.With(root, repolock.Options{Purpose: "stage-advance", Run: projectID + "/" + slug}, func() error {
		md, err := run.Load(root, projectID, slug)
		if err != nil {
			return err
		}
		if md.Status != run.StatusInProgress {
			return fmt.Errorf("%w: run %s/%s is %s, not in progress", ErrNotAdvanceable, projectID, slug, md.Status)
		}
		if err := session.RequireUnreserved(root, projectID, slug); err != nil {
			return err
		}
		if opts.Validate != nil {
			docID, err = opts.Validate(md)
			if err != nil {
				return err
			}
		}
		if docID == "" {
			return fmt.Errorf("%w: no stage named", ErrNotAdvanceable)
		}
		sha, _, err := run.LatestWorkTurnSHA(root, projectID, slug, docID)
		if err != nil {
			return err
		}
		if sha == "" {
			return fmt.Errorf("%w: %s has no work turn to advance past", ErrNotAdvanceable, docID)
		}
		return advanceMarker(root, md, docID, opts)
	})
}

// CloseCapture flips an in-progress capture run (idea or intent) to
// closed and commits only its run.json with that workflow's close
// trailer block. Subject and lock purpose derive from the run's own
// workflow, so the resulting commit is byte-identical to the one the
// matching CLI verb (`moe idea close` / `moe intent close`) writes.
func CloseCapture(root, projectID, slug string) error {
	return CloseCaptureWith(root, projectID, slug, CloseOptions{})
}

// CloseOptions marks a capture close a machine made. The zero value is
// the operator's close, byte-identical to what it always wrote.
type CloseOptions struct {
	// ClosedBy names the sweep closing an intent through the pulse gate.
	// It is recorded on run.json and is what the one-try rule reads.
	ClosedBy string
	// Why is the reason, carried in the commit body.
	Why string
	// Consent is the MoE-Consent value for the close commit.
	Consent string
}

// CloseCaptureWith is CloseCapture with a machine's mark. A non-empty
// ClosedBy refuses with ErrMachineCloseSpent when the intent already
// carries one, checked under the lock against fresh metadata.
func CloseCaptureWith(root, projectID, slug string, opts CloseOptions) error {
	preflight, err := run.Load(root, projectID, slug)
	if err != nil {
		return err
	}
	return repolock.With(root, repolock.Options{Purpose: preflight.Workflow + "-close", Run: projectID + "/" + slug}, func() error {
		md, err := run.Load(root, projectID, slug)
		if err != nil {
			return err
		}
		if !dash.IsCapture(md.Workflow) || md.Status != run.StatusInProgress {
			return ErrNotCapture
		}
		if opts.ClosedBy != "" && md.ClosedBy != "" {
			return fmt.Errorf("%w (closed by %s)", ErrMachineCloseSpent, md.ClosedBy)
		}
		if err := session.RequireUnreserved(root, projectID, slug); err != nil {
			return err
		}
		dirty, err := run.WorkingTreeDirty(root)
		if err != nil {
			return err
		}
		if dirty {
			return errors.New("working tree has uncommitted changes; commit or stash first")
		}
		rel := filepath.Join(run.Dir(projectID, slug), "run.json")
		msg := fmt.Sprintf("Close %s %s/%s\n\n", md.Workflow, projectID, slug)
		if why := strings.TrimSpace(opts.Why); why != "" {
			msg += why + "\n\n"
		}
		msg += trailers.Block{Run: slug, Project: projectID, Workflow: md.Workflow, Consent: opts.Consent}.String()
		prev, err := snapFile(root, rel)
		if err != nil {
			return err
		}
		md.Status = run.StatusClosed
		if opts.ClosedBy != "" {
			md.ClosedBy = opts.ClosedBy
		}
		if err := run.Save(root, md); err != nil {
			return err
		}
		if err := run.StageAndCommit(root, msg, rel); err != nil {
			return prev.restore(root, err)
		}
		return nil
	})
}

// Reopen is the bare flip behind every reopen path: it sets a terminal
// run's status back to in_progress and commits run.json under repolock
// with a reopen trailer derived from the run's own workflow. The caller
// owns all the policy — ReopenIdea's workflow/promoted-destination
// guards, the chat verb's closed-only check — and hands a loaded md
// here only once the run is known reopenable. The held owner spans this flip
// and subsequent stage admission. Fresh metadata is reloaded under repolock;
// caller fields are updated only after a successful commit.
//
// Workflow-derived subject ("Reopen idea …", "Reopen chat …"), trailer
// block, and lock purpose keep each workflow's history greppable while
// the flip itself lives in exactly one place.
func Reopen(root string, md *run.Metadata, owner *runowner.Handle) error {
	return reopen(root, md, owner, trailers.Block{})
}

func reopen(root string, md *run.Metadata, owner *runowner.Handle, bound trailers.Block) error {
	if !owner.Owns(root, md.Project, md.ID) {
		return errors.New("reopen requires held run ownership")
	}
	if err := clonereclaim.CheckRunRecovery(owner); err != nil {
		return err
	}
	expectedStatus, expectedWorkflow := md.Status, md.Workflow
	if !run.IsTerminal(expectedStatus) {
		return errors.New("reopen requires expected terminal status")
	}
	runJSONRel := filepath.Join(run.Dir(md.Project, md.ID), "run.json")
	bound.Run, bound.Project, bound.Workflow = md.ID, md.Project, md.Workflow
	msg := fmt.Sprintf("Reopen %s %s/%s\n\n", md.Workflow, md.Project, md.ID) + bound.String()
	return repolock.With(root, repolock.Options{
		Purpose: md.Workflow + "-reopen",
		Run:     md.Project + "/" + md.ID,
	}, func() error {
		fresh, err := run.Load(root, md.Project, md.ID)
		if err != nil {
			return err
		}
		if fresh.Workflow != expectedWorkflow || fresh.Status != expectedStatus {
			return errors.New("run workflow/status changed before reopen")
		}
		if fresh.Workflow == dash.IdeaWorkflow && fresh.Status == run.StatusPromoted {
			if err := verifyPromotedDestinationClosed(root, fresh.Project, fresh.ID); err != nil {
				return err
			}
		}
		if err := session.RequireUnreserved(root, fresh.Project, fresh.ID); err != nil {
			return err
		}
		dirty, err := run.WorkingTreeDirty(root)
		if err != nil {
			return err
		}
		if dirty {
			return errors.New("working tree has uncommitted changes; commit or stash first")
		}
		previous, err := snapFile(root, runJSONRel)
		if err != nil {
			return err
		}
		fresh.Status = run.StatusInProgress
		if bound.ConversationAction != "" {
			if err := writeCaptureMetadata(root, bound, msg, runJSONRel, fresh); err != nil {
				return err
			}
			*md = *fresh
			return nil
		}
		if err := run.Save(root, fresh); err != nil {
			return previous.restore(root, err)
		}
		if err := run.StageAndCommit(root, msg, runJSONRel); err != nil {
			return previous.restore(root, err)
		}
		*md = *fresh
		return nil
	})
}

// ReopenIdea flips a closed idea back to in_progress. For promoted
// ideas, it preserves the old CLI policy: the promoted destination must
// resolve through MoE-Promoted-To and be closed, otherwise reopening
// would create two live owners of the same intent or resurrect shipped
// work. The flip itself routes through Reopen.
func ReopenIdea(root, projectID, slug string) error {
	return ReopenIdeaWithReceipt(root, projectID, slug, trailers.Block{})
}

func ReopenIdeaWithReceipt(root, projectID, slug string, bound trailers.Block) (err error) {
	owner, err := runowner.Acquire(root, projectID, slug)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, owner.Release()) }()
	md, err := run.Load(root, projectID, slug)
	if err != nil {
		return err
	}
	if md.Workflow != dash.IdeaWorkflow {
		return fmt.Errorf("%w: run %s/%s is a %s run, not an idea", ErrNotReopenableIdea, projectID, slug, md.Workflow)
	}
	switch md.Status {
	case run.StatusClosed:
		// Plain closed idea: direct reopen.
	case run.StatusPromoted:
		if err := verifyPromotedDestinationClosed(root, projectID, slug); err != nil {
			return err
		}
	default:
		return fmt.Errorf("%w: idea %s/%s is %s, not closed or promoted", ErrNotReopenableIdea, projectID, slug, md.Status)
	}
	return reopen(root, md, owner, bound)
}

// ReopenIntent flips a closed intent back to in_progress under the same
// slug, so every run linked to it stays linked. A machine close's
// closed_by mark survives the flip: it is what keeps the pulse from
// closing the intent again on the same evidence.
func ReopenIntent(root, projectID, slug string) error {
	return ReopenIntentWithReceipt(root, projectID, slug, trailers.Block{})
}

func ReopenIntentWithReceipt(root, projectID, slug string, bound trailers.Block) (err error) {
	owner, err := runowner.Acquire(root, projectID, slug)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, owner.Release()) }()
	md, err := run.Load(root, projectID, slug)
	if err != nil {
		return err
	}
	if md.Workflow != dash.IntentWorkflow {
		return fmt.Errorf("%w: run %s/%s is a %s run, not an intent", ErrNotReopenableIntent, projectID, slug, md.Workflow)
	}
	if md.Status != run.StatusClosed {
		return fmt.Errorf("%w: intent %s/%s is %s, not closed", ErrNotReopenableIntent, projectID, slug, md.Status)
	}
	return reopen(root, md, owner, bound)
}

func verifyPromotedDestinationClosed(root, projectID, slug string) error {
	idx, err := run.BuildJournalIndex(root)
	if err != nil {
		return fmt.Errorf("idea reopen: %w", err)
	}
	destValue := idx.PromotedTo[projectID+"/"+slug]
	if destValue == "" {
		return fmt.Errorf("%w: idea %s/%s is promoted but has no MoE-Promoted-To trailer on record; cannot resolve destination", ErrNotReopenableIdea, projectID, slug)
	}
	destProject, destSlug, ok := splitPromotedTo(destValue)
	if !ok {
		return fmt.Errorf("%w: idea %s/%s has malformed MoE-Promoted-To trailer %q", ErrNotReopenableIdea, projectID, slug, destValue)
	}
	dest, err := run.Load(root, destProject, destSlug)
	if err != nil {
		if errors.Is(err, run.ErrRunNotFound) {
			return fmt.Errorf("%w: idea %s/%s points at %s/%s but that run is gone; cannot verify destination status", ErrNotReopenableIdea, projectID, slug, destProject, destSlug)
		}
		return fmt.Errorf("idea reopen: %w", err)
	}
	switch dest.Status {
	case run.StatusClosed:
		return nil
	case run.StatusInProgress:
		return fmt.Errorf("%w: idea %s/%s destination %s/%s is in_progress; just keep working on it", ErrNotReopenableIdea, projectID, slug, destProject, destSlug)
	case run.StatusPushed:
		return fmt.Errorf("%w: idea %s/%s destination %s/%s is pushed; resolve via GitHub + `moe sync` before reopening", ErrNotReopenableIdea, projectID, slug, destProject, destSlug)
	case run.StatusMerged:
		return fmt.Errorf("%w: idea %s/%s already shipped via %s/%s; run `moe idea new` for a fresh capture instead", ErrNotReopenableIdea, projectID, slug, destProject, destSlug)
	case run.StatusPromoted:
		return fmt.Errorf("%w: idea %s/%s destination %s/%s is itself promoted; resolve that chain before reopening", ErrNotReopenableIdea, projectID, slug, destProject, destSlug)
	default:
		return fmt.Errorf("%w: idea %s/%s destination %s/%s has unexpected status %q", ErrNotReopenableIdea, projectID, slug, destProject, destSlug, dest.Status)
	}
}

func splitPromotedTo(v string) (projectID, slug string, ok bool) {
	projectID, slug, ok = strings.Cut(v, "/")
	if !ok || projectID == "" || slug == "" || strings.Contains(slug, "/") {
		return "", "", false
	}
	return projectID, slug, true
}

// ErrCaptureChanged refuses a checked edit whose canvas no longer reads
// what the editor opened: someone else saved in between. The caller
// keeps its draft and offers to reload or discard it.
var ErrCaptureChanged = errors.New("runopen: capture changed since it was opened")

// EditCapture overwrites a capture run's canvas (idea or intent) with
// body and commits the change under that workflow's edit trailer
// block. Body is taken verbatim — CRLF normalisation is the caller's
// responsibility.
//
// Returns run.ErrNothingToCommit when body matches the on-disk content
// (caller can treat this as success). Returns run.ErrRunNotFound when
// no such run exists. Returns ErrNotCapture when the run is not an
// in-progress capture (defence in depth — promoted ideas are owned by
// the destination's design stage and must not be rewritten through
// this path).
func EditCapture(root, projectID, slug, body string) error {
	return editCapture(root, projectID, slug, nil, "", "", body, nil, false)
}

// EditCaptureChecked is EditCapture for an editor held open a while (moe
// ui): it writes only if the canvas still reads expected, the body the
// editor started from, and no session holds the capture. Otherwise it
// returns ErrCaptureChanged, ErrNotCapture or the reservation error and
// writes nothing.
func EditCaptureChecked(root, projectID, slug, expected, body string) error {
	return editCapture(root, projectID, slug, &expected, "", "", body, nil, false)
}

// editCapture is the one writer behind both: read, validate, write and
// commit inside the repository lock, so a close, promotion or another
// save cannot land between the check and the write. A failed commit
// puts the canvas and its index entry back as they were.
func EditCaptureWithOrigin(root, projectID, slug, workflow, revision, body string, origin *actionorigin.Origin, recoverOnly bool) error {
	if revision == "" {
		return ErrCaptureChanged
	}
	return editCapture(root, projectID, slug, nil, workflow, revision, body, origin, recoverOnly)
}

func editCapture(root, projectID, slug string, expected *string, workflow, revision, body string, origin *actionorigin.Origin, recoverOnly bool) error {
	bound, err := origin.Bind(struct{ Kind, Project, Slug, Workflow, Revision, Body string }{"edit-capture", projectID, slug, workflow, revision, body})
	if err != nil {
		return err
	}
	bound.Project, bound.Run = projectID, slug
	purpose := workflow
	if purpose == "" {
		preflight, err := run.Load(root, projectID, slug)
		if err != nil {
			return err
		}
		purpose = preflight.Workflow
	}
	return repolock.With(root, repolock.Options{
		Purpose: purpose + "-edit",
		Run:     projectID + "/" + slug,
	}, func() error {
		if found, err := checkCaptureOrigin(root, bound, recoverOnly); found || err != nil {
			return err
		}
		md, err := run.Load(root, projectID, slug)
		if err != nil {
			return err
		}
		docID, ok := dash.CaptureDocID(md.Workflow)
		if !ok || md.Status != run.StatusInProgress || (workflow != "" && md.Workflow != workflow) {
			return ErrNotCapture
		}
		canvasRel := run.ContentPath(projectID, slug, docID)
		abs := filepath.Join(root, canvasRel)
		prev, err := snapFile(root, canvasRel)
		if err != nil {
			return err
		}
		if expected != nil || revision != "" {
			if err := session.RequireUnreserved(root, projectID, slug); err != nil {
				return err
			}
			if (expected != nil && string(prev.bytes) != *expected) || (revision != "" && revision != fmt.Sprintf("%x", sha256.Sum256(prev.bytes))) {
				return ErrCaptureChanged
			}
		}
		bound.Workflow, bound.Document, bound.Kind = md.Workflow, docID, trailers.KindTurn
		msg := run.WorkTurnSubject(projectID, slug, docID) + "\n\n" + bound.String()
		if origin != nil {
			if string(prev.bytes) == body {
				return run.ErrNothingToCommit
			}
			return actionorigin.Write(root, bound, map[string][]byte{canvasRel: []byte(body)}, "", msg)
		}
		before, err := git.HEAD(root)
		if err != nil {
			return err
		}
		if err := os.MkdirAll(filepath.Dir(abs), 0o755); err != nil {
			return fmt.Errorf("runopen: mkdir doc dir: %w", err)
		}
		if err := os.WriteFile(abs, []byte(body), 0o644); err != nil {
			return fmt.Errorf("runopen: write canvas: %w", err)
		}
		pathspec := ":(literal)" + canvasRel
		if err := run.Stage(root, pathspec); err != nil {
			return prev.restore(root, err)
		}
		changed, err := git.Output(root, "diff", "--cached", "--name-only", "-z", before, "--", pathspec)
		if err != nil {
			return prev.restore(root, err)
		}
		if changed == "" {
			return run.ErrNothingToCommit
		}
		staged, err := git.Output(root, "ls-files", "-z", "--format=%(objectmode) blob %(objectname)%x09%(path)", "--", pathspec)
		if err != nil {
			return prev.restore(root, err)
		}
		if commitErr := git.Run(root, "commit", "--only", "-m", msg, "--", pathspec); commitErr != nil {
			after, err := git.HEAD(root)
			if err == nil && before == after {
				return prev.restore(root, commitErr)
			}
			if err == nil {
				var landed bool
				landed, err = captureEditLanded(root, before, after, canvasRel, msg, staged)
				if landed {
					return nil
				}
			}
			return fmt.Errorf("runopen: commit outcome requires reconciliation; canvas preserved: %w", errors.Join(commitErr, err))
		}
		return nil
	})
}

// On a failed acknowledgement, establish that the scoped commit landed before
// claiming success. An unexpected ref advance must never trigger rollback.
func captureEditLanded(root, before, after, rel, msg, staged string) (bool, error) {
	commit, err := git.Output(root, "show", "-s", "--format=%P%x00%B", after)
	if err != nil {
		return false, err
	}
	parent, body, _ := strings.Cut(commit, "\x00")
	if parent != before || strings.TrimSpace(body) != strings.TrimSpace(msg) {
		return false, nil
	}
	paths, err := git.Output(root, "diff-tree", "--no-commit-id", "--name-only", "--no-renames", "-r", "-z", before, after)
	if err != nil || paths != rel+"\x00" {
		return false, err
	}
	entry, err := git.Output(root, "ls-tree", "-z", after, "--", ":(literal)"+rel)
	return err == nil && entry == staged, err
}

// fileSnap is one path as a writer found it: its bytes and its index
// entry, which may hold staged content that matches neither HEAD nor
// the working file.
type fileSnap struct {
	rel     string
	bytes   []byte
	existed bool
	index   string // `git ls-files -s` line; "" when the path is not in the index
}

func snapFile(root, rel string) (fileSnap, error) {
	s := fileSnap{rel: rel}
	b, err := atomicfile.ReadRegularAt(root, rel)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return s, fmt.Errorf("runopen: read %s: %w", rel, err)
	}
	s.bytes, s.existed = b, err == nil
	if s.index, err = git.Output(root, "ls-files", "-s", "--", rel); err != nil {
		return s, fmt.Errorf("runopen: read index entry for %s: %w", rel, err)
	}
	return s, nil
}

// restore undoes one writer's change to the path after a failed commit —
// its index entry and its bytes, as snapped — touching nothing else in
// the tree.
func (s fileSnap) restore(root string, cause error) error {
	if errors.Is(cause, run.ErrNothingToCommit) {
		return cause
	}
	var errs []error
	if f := strings.Fields(s.index); len(f) >= 2 {
		errs = append(errs, git.Run(root, "update-index", "--add", "--cacheinfo", f[0]+","+f[1]+","+s.rel))
	} else {
		errs = append(errs, git.Run(root, "update-index", "--force-remove", "--", s.rel))
	}
	abs := filepath.Join(root, s.rel)
	if s.existed {
		errs = append(errs, os.WriteFile(abs, s.bytes, 0o644))
	} else if err := os.Remove(abs); err != nil && !errors.Is(err, os.ErrNotExist) {
		errs = append(errs, err)
	}
	if err := errors.Join(errs...); err != nil {
		return fmt.Errorf("runopen: commit failed (%w); restoring %s also failed: %v", cause, s.rel, err)
	}
	return fmt.Errorf("runopen: commit failed, nothing recorded: %w", cause)
}

func bindOpenOrigin(projectID string, opts run.Options, origin *actionorigin.Origin) (trailers.Block, error) {
	return origin.Bind(struct {
		Project, ID, IDBase, Workflow, Workspace, Agent, SubjectFrom, ReopenOf, PromoteTo, SpawnedBy, Intent, Consent string
		SeedDocs                                                                                                      map[string]string
		DesignOnly                                                                                                    bool
	}{projectID, opts.ID, opts.IDBase, opts.Workflow, opts.Workspace, opts.Agent, opts.SubjectFrom, opts.ReopenOf, opts.PromoteTo, opts.SpawnedBy, opts.Intent, opts.Trailers.Consent, opts.SeedDocs, opts.DesignOnly})
}

// FindOpenOrigin recovers creation alone. It does not allocate another slug,
// validate the target as live, or dispatch any stage execution.
func FindOpenOrigin(root, projectID string, opts run.Options, origin *actionorigin.Origin) (md *run.Metadata, found bool, err error) {
	bound, err := bindOpenOrigin(projectID, opts, origin)
	if err != nil {
		return nil, false, err
	}
	err = repolock.With(root, repolock.Options{Purpose: "run-new-reconcile", Run: projectID}, func() error {
		receipt, exists, lookupErr := actionorigin.Find(root, bound)
		if lookupErr != nil || !exists {
			return lookupErr
		}
		if receipt.Project != projectID {
			return actionorigin.ErrConflict
		}
		md, lookupErr = run.Load(root, receipt.Project, receipt.Run)
		found = lookupErr == nil
		return lookupErr
	})
	return
}

func checkCaptureOrigin(root string, bound trailers.Block, recoverOnly bool) (bool, error) {
	receipt, found, err := actionorigin.Find(root, bound)
	if found && (receipt.Project != bound.Project || receipt.Run != bound.Run) {
		return false, actionorigin.ErrConflict
	}
	if err == nil && !found && recoverOnly {
		return false, actionorigin.ErrMissing
	}
	return found, err
}

func writeCaptureMetadata(root string, bound trailers.Block, msg, path string, md *run.Metadata) error {
	body, err := json.MarshalIndent(md, "", "  ")
	if err != nil {
		return err
	}
	return actionorigin.Write(root, bound, map[string][]byte{path: append(body, '\n')}, "", msg)
}
