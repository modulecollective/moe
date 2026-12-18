// Package runopen factors the "open a new run" ceremony out of the
// CLI verb so non-CLI callers (notably `moe serve`) can open runs
// in-process instead of spawning `moe sdlc new` and scraping its
// stdout to discover the slug.
//
// Two callers today:
//
//   - `moe sdlc new` (and other workflows' `new` facade) — uses Open
//     directly. The thin verb wrapper still parses flags, prints
//     `opened run …`, and falls through to promptNextStage.
//
//   - `moe serve` — calls Open from its HTTP handlers. Knowing the slug
//     synchronously is what lets serve land on the new run's page.
//
// Open, Edit, CloseCapture and Reopen take the repolock around their
// mutations so concurrent invocations do not clobber each other's git
// index.
package runopen

import (
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"path/filepath"
	"strings"

	"github.com/modulecollective/moe/internal/actionorigin"
	"github.com/modulecollective/moe/internal/backlog"
	"github.com/modulecollective/moe/internal/clonereclaim"
	"github.com/modulecollective/moe/internal/dash"
	"github.com/modulecollective/moe/internal/docket"
	"github.com/modulecollective/moe/internal/git"
	"github.com/modulecollective/moe/internal/journal"
	"github.com/modulecollective/moe/internal/refusal"
	"github.com/modulecollective/moe/internal/repolock"
	"github.com/modulecollective/moe/internal/run"
	"github.com/modulecollective/moe/internal/runowner"
	"github.com/modulecollective/moe/internal/session"
	"github.com/modulecollective/moe/internal/trailers"
)

// ErrNotCapture is returned when the slug names a run whose canvas is
// not open to an operator edit or close: not an in-progress intent, or an
// sdlc run past its first stage. Defence in depth: serve handlers gate on
// the same check before rendering actions, and this catches replayed
// POSTs landing on a run that has moved on.
var ErrNotCapture = errors.New("runopen: not an editable canvas (an in-progress intent, or an in-progress run before its first stage advances)")

// ErrNotReopenableIntent is returned by ReopenIntent when the slug is
// not a closed intent.
var ErrNotReopenableIntent = errors.New("runopen: not a reopenable intent")

// ErrReopenStale refuses a reopen form whose run gained or lost a direct
// reopen successor since the form rendered: a replayed submit, or one a
// concurrent reopen overtook. A fresh page can reopen again.
var ErrReopenStale = errors.New("runopen: the run's reopen history changed since this form opened")

// ErrEmptyBrief refuses an operator-created sdlc run whose brief says
// nothing: blank, or the `# <slug>` stub left as it was.
var ErrEmptyBrief = errors.New("brief: say what the run is for")

// CheckBrief is the brief rule both operator doors share, the New run
// form and `moe sdlc new`: after trimming, the body must be neither empty
// nor the unchanged `# <slug>` stub. The body itself is never rewritten.
func CheckBrief(slug, body string) error {
	if b := strings.TrimSpace(body); b == "" || b == "# "+slug {
		return refusal.Mark(ErrEmptyBrief)
	}
	return nil
}

// NotClosableError reports a close refused because of the run's current
// state — a staged run that is pushed, already terminal, or of a
// different workflow — rather than an internal failure (the
// canvas-empty gate, a dirty tree, a commit error). The sdlc-side peer
// of ErrNotCapture.
//
// The close pipeline itself stays in the cli package (it leans on
// cli-resident workspace teardown helpers), but serve must
// classify its result without importing cli. So the type lives here, in
// the package cli and serve already share: cli's close core returns it
// through serve's CloseRun callback, and serve maps it to HTTP 409 while
// internal failures fall through to 500. Reason is the operator-facing
// message (carried verbatim into the HTTP body and CLI stderr).
type NotClosableError struct{ Reason string }

func (e *NotClosableError) Error() string { return e.Reason }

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

// settleDocket returns the list edits for a capture leaving play, for its
// status flip commit to carry: md's docket entry and saved Backlog
// position are dropped. A capture on neither returns nil and leaves tr
// alone. The caller holds the repository lock.
func settleDocket(root string, tr *trailers.Block, md *run.Metadata) (map[string][]byte, error) {
	key := md.Project + "/" + md.ID
	body, docketed, err := docket.Settle(root, tr, key)
	if err != nil {
		return nil, err
	}
	files := map[string][]byte{}
	if docketed {
		files[docket.FileName] = body
	}
	if layout, ok := backlog.Settle(root, key); ok {
		files[backlog.FileName] = layout
	}
	if len(files) == 0 {
		return nil, nil
	}
	return files, nil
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
		h, acquireErr := runowner.Acquire(root, projectID, slug)
		if acquireErr != nil {
			return acquireErr
		}
		defer h.ReleaseInto(&err)
	} else if !opts.Owner.Owns(root, projectID, slug) {
		return fmt.Errorf("runopen: advance %s/%s: owner handle is for a different run", projectID, slug)
	}
	return repolock.With(root, repolock.Options{Purpose: "stage-advance", Run: projectID + "/" + slug}, func() error {
		md, err := run.LoadTarget(root, projectID, slug)
		if err != nil {
			return err
		}
		if md.Status != run.StatusInProgress {
			return refusal.Mark(fmt.Errorf("%w: run %s/%s is %s, not in progress", ErrNotAdvanceable, projectID, slug, md.Status))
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
			return refusal.Mark(fmt.Errorf("%w: no stage named", ErrNotAdvanceable))
		}
		sha, _, err := run.LatestWorkTurnSHA(root, projectID, slug, docID)
		if err != nil {
			return err
		}
		if sha == "" {
			return refusal.Mark(fmt.Errorf("%w: %s has no work turn to advance past", ErrNotAdvanceable, docID))
		}
		return advanceMarker(root, md, docID, opts)
	})
}

// CloseCapture flips an in-progress intent to closed and commits only
// its run.json with the intent close trailer block. Subject and lock
// purpose derive from the run's own workflow, so the resulting commit is
// byte-identical to the one `moe intent close` writes.
func CloseCapture(root, projectID, slug string) error {
	preflight, err := run.LoadTarget(root, projectID, slug)
	if err != nil {
		return err
	}
	return repolock.With(root, repolock.Options{Purpose: preflight.Workflow + "-close", Run: projectID + "/" + slug}, func() error {
		md, err := run.LoadCommittedTarget(root, projectID, slug)
		if err != nil {
			return err
		}
		if !dash.IsCapture(md.Workflow) || md.Status != run.StatusInProgress {
			return refusal.Mark(ErrNotCapture)
		}
		if err := session.RequireUnreserved(root, projectID, slug); err != nil {
			return err
		}
		dirty, err := run.WorkingTreeDirty(root)
		if err != nil {
			return err
		}
		if dirty {
			return refusal.Mark(run.ErrDirtyWorkingTree)
		}
		rel := filepath.Join(run.Dir(projectID, slug), "run.json")
		msg := fmt.Sprintf("Close %s %s/%s\n\n", md.Workflow, projectID, slug)
		tr := trailers.Block{Run: slug, Project: projectID, Workflow: md.Workflow}
		extra, err := settleDocket(root, &tr, md)
		if err != nil {
			return err
		}
		msg += tr.String()
		md.Status = run.StatusClosed
		return saveCaptureMetadata(root, msg, rel, md, extra)
	})
}

// reopen is the bare flip behind every reopen path: it sets a terminal
// run's status back to in_progress and commits run.json under repolock
// with a reopen trailer derived from the run's own workflow. The caller
// owns all the policy — ReopenIntent's workflow and closed-only
// checks — and hands a loaded md
// here only once the run is known reopenable. The held owner spans this flip
// and subsequent stage admission. Fresh metadata is reloaded under repolock;
// caller fields are updated only after a successful commit.
//
// Workflow-derived subject ("Reopen intent …"), trailer
// block, and lock purpose keep each workflow's history greppable while
// the flip itself lives in exactly one place.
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
		fresh, err := run.LoadCommittedTarget(root, md.Project, md.ID)
		if err != nil {
			return err
		}
		if fresh.Workflow != expectedWorkflow || fresh.Status != expectedStatus {
			return refusal.Mark(errors.New("run workflow/status changed before reopen"))
		}
		if err := session.RequireUnreserved(root, fresh.Project, fresh.ID); err != nil {
			return err
		}
		dirty, err := run.WorkingTreeDirty(root)
		if err != nil {
			return err
		}
		if dirty {
			return refusal.Mark(run.ErrDirtyWorkingTree)
		}
		fresh.Status = run.StatusInProgress
		if err := saveCaptureMetadata(root, msg, runJSONRel, fresh); err != nil {
			return err
		}
		*md = *fresh
		return nil
	})
}

// ReopenIntent flips a closed intent back to in_progress under the same
// slug, so every run linked to it stays linked.
func ReopenIntent(root, projectID, slug string) error {
	return ReopenIntentWithReceipt(root, projectID, slug, trailers.Block{})
}

func ReopenIntentWithReceipt(root, projectID, slug string, bound trailers.Block) (err error) {
	owner, err := runowner.Acquire(root, projectID, slug)
	if err != nil {
		return err
	}
	defer owner.ReleaseInto(&err)
	md, err := run.LoadTarget(root, projectID, slug)
	if err != nil {
		return err
	}
	if md.Workflow != dash.IntentWorkflow {
		return refusal.Mark(fmt.Errorf("%w: run %s/%s is a %s run, not an intent", ErrNotReopenableIntent, projectID, slug, md.Workflow))
	}
	if md.Status != run.StatusClosed {
		return refusal.Mark(fmt.Errorf("%w: intent %s/%s is %s, not closed", ErrNotReopenableIntent, projectID, slug, md.Status))
	}
	return reopen(root, md, owner, bound)
}

// ErrCaptureChanged refuses a checked edit whose canvas no longer reads
// what the editor opened: someone else saved in between. The caller
// keeps its draft and offers to reload or discard it.
var ErrCaptureChanged = errors.New("runopen: capture changed since it was opened")

// Edit is one operator edit of a run's canvas: an intent's, or an sdlc
// run's first-stage canvas while that stage is still next.
type Edit struct {
	// Workflow, when set, is the workflow the caller expects the run to
	// be in; a run in another workflow is refused.
	Workflow string
	// Revision is the canvas revision the editor opened (documentRevision
	// of its bytes). A canvas that no longer reads so is refused with
	// ErrCaptureChanged. Empty skips the check.
	Revision string
	Body     string
	Origin   *actionorigin.Origin
	// RecoverOnly finds an earlier attempt's receipt and writes nothing.
	RecoverOnly bool
	// FirstStage names a staged run's first stage while that stage has
	// not advanced, and refuses otherwise. The caller resolves it from its
	// workflow registry; it runs under the repository lock against
	// committed metadata. Nil refuses every staged run.
	FirstStage func(*run.Metadata) (string, error)
}

// EditCanvas overwrites the canvas with e.Body and commits it. The body
// is taken verbatim — CRLF normalisation is the caller's.
//
// Inside the repository lock it reloads committed metadata and refuses
// unless the run is in progress, it is an intent or e.FirstStage accepts
// it, and no session reserves it. An intent's edit commits as a turn on
// its one document, as it always has. A staged run's commits with run,
// project, workflow and document trailers and no MoE-Kind: it is not a
// work turn, so the floor never reads it as a design turn that closed,
// and it is an operator touch, so it releases a gate park the way a note
// does.
//
// Returns run.ErrNothingToCommit when the body matches the canvas,
// run.ErrRunNotFound when there is no such run, and ErrNotCapture when
// the run's canvas is not open to an edit. A failed commit puts the
// canvas and its index entry back as they were.
func EditCanvas(root, projectID, slug string, e Edit) error {
	bound, err := e.Origin.Bind(struct{ Kind, Project, Slug, Workflow, Revision, Body string }{"edit-capture", projectID, slug, e.Workflow, e.Revision, e.Body})
	if err != nil {
		return err
	}
	bound.Project, bound.Run = projectID, slug
	purpose := e.Workflow
	if purpose == "" {
		preflight, err := run.LoadTarget(root, projectID, slug)
		if err != nil {
			return err
		}
		purpose = preflight.Workflow
	}
	return repolock.With(root, repolock.Options{
		Purpose: purpose + "-edit",
		Run:     projectID + "/" + slug,
	}, func() error {
		if found, err := checkCaptureOrigin(root, bound, e.RecoverOnly); found || err != nil {
			return err
		}
		md, err := run.LoadCommittedTarget(root, projectID, slug)
		if err != nil {
			return err
		}
		if md.Status != run.StatusInProgress || (e.Workflow != "" && md.Workflow != e.Workflow) {
			return refusal.Mark(ErrNotCapture)
		}
		docID, turn := dash.CaptureDocID(md.Workflow)
		if !turn {
			if e.FirstStage == nil {
				return refusal.Mark(ErrNotCapture)
			}
			if docID, err = e.FirstStage(md); err != nil {
				return err
			}
		}
		if !turn || e.Revision != "" {
			if err := session.RequireUnreserved(root, projectID, slug); err != nil {
				return err
			}
		}
		canvasRel := run.ContentPath(projectID, slug, docID)
		prev, _, err := journal.Read(root, canvasRel)
		if err != nil {
			return err
		}
		if e.Revision != "" && e.Revision != fmt.Sprintf("%x", sha256.Sum256(prev)) {
			return refusal.Mark(ErrCaptureChanged)
		}
		if string(prev) == e.Body {
			return run.ErrNothingToCommit
		}
		bound.Workflow, bound.Document = md.Workflow, docID
		subject := "Edit " + docID + " for " + projectID + "/" + slug
		if turn {
			bound.Kind = trailers.KindTurn
			subject = run.WorkTurnSubject(projectID, slug, docID)
		}
		_, err = journal.Commit(root, journal.Change{Message: subject + "\n\n" + bound.String(), Files: map[string][]byte{canvasRel: []byte(e.Body)}})
		return err
	})
}

func bindOpenOrigin(projectID string, opts run.Options, origin *actionorigin.Origin) (trailers.Block, error) {
	return origin.Bind(struct {
		Project, ID, IDBase, Workflow, Workspace, Agent, SubjectFrom, ReopenOf, Intent, Consent string
		SeedDocs                                                                                map[string]string
	}{projectID, opts.ID, opts.IDBase, opts.Workflow, opts.Workspace, opts.Agent, opts.SubjectFrom, opts.ReopenOf, opts.Intent, opts.Trailers.Consent, opts.SeedDocs})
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

// saveCaptureMetadata commits run.json through the journal. The caller
// holds the lock and decided from run.LoadCommitted.
func saveCaptureMetadata(root, msg, path string, md *run.Metadata, extra ...map[string][]byte) error {
	body, err := json.MarshalIndent(md, "", "  ")
	if err != nil {
		return err
	}
	files := map[string][]byte{path: append(body, '\n')}
	for _, more := range extra {
		maps.Copy(files, more)
	}
	res, err := journal.Commit(root, journal.Change{Message: msg, Files: files})
	if err == nil && !res.Changed {
		return run.ErrNothingToCommit
	}
	return err
}
