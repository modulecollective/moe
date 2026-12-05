// Package run creates and loads run state on the bureaucracy repo.
//
// A run is a unit of work against a registered project. New() writes
// projects/<project>/runs/<id>/run.json and commits it on main. The
// bureaucracy is branchless on purpose — it's an engineering journal, not a
// code repo. Per-run scoping comes from commit trailers (MoE-Run,
// MoE-Document, MoE-Session) attached by stage sessions and friends.
//
// Document conversations are layered on by the stage sessions (e.g.
// `moe sdlc design`) — run.New only opens the folder.
package run

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/modulecollective/moe/internal/conversation/checkpoint"
	"github.com/modulecollective/moe/internal/git"
	"github.com/modulecollective/moe/internal/journal"
	projectpkg "github.com/modulecollective/moe/internal/project"
	"github.com/modulecollective/moe/internal/refusal"
	"github.com/modulecollective/moe/internal/trailers"
)

// ErrRunNotFound is returned (wrapped) by Load when the run's run.json
// is missing. Callers use errors.Is to render a clean "run not found"
// message instead of leaking the per-turn worktree path through the
// raw filesystem error a typo would otherwise produce.
var ErrRunNotFound = errors.New("run not found")

// Document is the machine-readable slice of a single document's state.
// Documents themselves are just files on disk (content.md); this struct
// carries the latest conversation identity for each agent backend.
type Document struct {
	// Session is legacy input, retained unchanged for evidence-based adoption.
	Session  string            `json:"session,omitempty"`
	Sessions map[string]string `json:"sessions,omitempty"`
}

// Run status values written to Metadata.Status. A run opens in
// StatusInProgress; `moe sdlc push` lands it in StatusMerged (the
// default FF-merge path) or StatusPushed (`--pr`, waiting on the human
// to merge or close on GitHub). `moe sync` then reconciles pushed runs
// into StatusMerged or StatusClosed. StatusPromoted is the terminal for
// an idea run handed off to another run — peer to StatusClosed but
// distinguishable without reading trailers, so dash can tell "moved on"
// from "dropped". Kept as a small closed set so readers can bucket
// without string-typo risk.
const (
	StatusInProgress = "in_progress"
	StatusPushed     = "pushed"
	StatusMerged     = "merged"
	StatusClosed     = "closed"
	StatusPromoted   = "promoted"
)

// StatusAllowsPush reports which run statuses permit active shipment or PR record recovery.
func StatusAllowsPush(status string) bool {
	return status == StatusInProgress || status == StatusPushed
}

// Metadata is the on-disk shape of projects/<project>/runs/<id>/run.json.
type Metadata struct {
	ID       string `json:"id"`
	Project  string `json:"project"`
	Status   string `json:"status"`
	Workflow string `json:"workflow"`
	Created  string `json:"created"`
	// Workspace, when non-empty, names the persistent named workspace
	// this run is attached to (under .moe/named/<project>/<name>/).
	// Empty means the run uses a per-run sandbox (.moe/clones/...).
	// Set via `--workspace <project>/<name>` on new, reopen or a stage verb;
	// every later verb (stage session, push, close, sync, shell)
	// routes off it. omitempty keeps run.json bodies of pre-workspace
	// runs unchanged so diffs and tests stay clean.
	Workspace string `json:"workspace,omitempty"`
	// Agent names the backend (claude / codex) that should drive
	// every stage turn on this run. Empty falls through to the model
	// stylesheet, then "claude". Persisted at run-open via
	// `--agent <name>` on `sdlc new` so cross-machine `sdlc resume`
	// picks up the same backend without having to re-pass the flag.
	// Per-stage overrides (`--agent codex` on a single stage) read
	// past this value but do not write back — the run-level default
	// is sticky.
	Agent string `json:"agent,omitempty"`
	// ReopenOf, when non-empty, names the prior run slug this run was
	// reopened from. Mirrors the MoE-Reopen-Of trailer on the open
	// commit, but lives in run.json so the stage prompt assembler can
	// surface prior-run lineage without walking git per stage turn.
	// Set at open time by `moe sdlc reopen` (via Options.ReopenOf);
	// empty on every other path. omitempty keeps pre-existing run.json
	// bodies unchanged.
	ReopenOf string `json:"reopen_of,omitempty"`
	// PromoteTo is a retired idea tag, the machine's old licence to
	// promote an idea. Read so old records load; nothing writes or acts
	// on it — the docket is the one licence.
	PromoteTo string `json:"promote_to,omitempty"`
	// SpawnedBy, when non-empty, names the run that machine-opened this
	// run. The general
	// run-lineage edge, not a workflow-specific field — mirrors the
	// MoE-Spawned-By trailer on the open commit, same shape as ReopenOf.
	// Value is qualified "<project>/<slug>" so the edge can name a foreign
	// spawner for cross-project coordination. Empty on operator-opened and
	// standalone runs, which is what makes
	// them render un-nested on the dash.
	SpawnedBy string `json:"spawned_by,omitempty"`
	// DesignOnly is a retired bound of one headless design turn. Read so
	// old records load; nothing writes or acts on it — a docket entry's
	// to:design is the bound now.
	DesignOnly bool `json:"design_only,omitempty"`
	// Intent, when non-empty, names the open intent this run serves, as
	// "<project>/<slug>". One per run. Review writes it through its
	// gate's `serves` key and a later review may change it; idea
	// promotion and an sdlc reopen successor carry it forward, a
	// harvested followup does not. It is state rather than a trailer
	// because the link is review's to correct, and every reader (the
	// kickoff, the dashes, `moe intent runs`) already has run.json.
	Intent string `json:"intent,omitempty"`
	// ClosedBy, set only on an intent, names the retired pulse sweep that
	// closed it. Nothing writes it now; readers mark the close as a
	// machine's.
	// Reopen leaves it in place for exactly that reason.
	ClosedBy string `json:"closed_by,omitempty"`
	// Reaped, when non-nil, records that the run's last machine turn
	// was unfinished and the heartbeat abandoned its session branch.
	// Written by the reap's abandon ending and cleared by the next
	// session start on the run. One writer, one
	// eraser; earlier tombstones survive in the journal's history.
	//
	// Without it a reaped run is byte-identical on disk to one the loop
	// never reached. The note points to session evidence without
	// inferring why the turn stopped.
	Reaped *ReapNote `json:"reaped,omitempty"`
	// LastTurn is the stage and backend of the last agent turn that
	// settled on this run, written with that turn's commit. It is the
	// conversation a human handoff resumes: after a review→code
	// kickback the last conversation is code's, even though review sits
	// later in workflow order.
	LastTurn  *Turn                `json:"last_turn,omitempty"`
	Documents map[string]*Document `json:"documents"`
}

// Turn names one agent conversation on a run: its stage and backend.
type Turn struct {
	Stage string `json:"stage"`
	Agent string `json:"agent"`
}

// ReapNote is the tombstone Metadata.Reaped carries. Scalars only: the
// turn's prose is not copied here. A reaped branch's commits become
// dangling objects, so `git show <tip>` can read session evidence until
// gc prunes it. Not every tip contains a transcript; archived diagnostics
// are retained separately.
type ReapNote struct {
	// Doc is the stage whose turn was unfinished ("design", "code", …).
	Doc string `json:"doc"`
	// At is when the reap ran, RFC3339, not when the agent exited.
	At string `json:"at"`
	// Tip is the full sha the session branch pointed at when it was
	// abandoned.
	Tip string `json:"tip"`
}

// Options carries user-supplied fields for New. Workflow is required;
// the rest are optional.
type Options struct {
	// ID is the user-typed slug for the run. Must match idPattern. The
	// caller has already validated it (canonical-slug check at the verb
	// boundary); New refuses non-matching values defensively and refuses
	// collisions loudly with a free-suggestion in the error message.
	ID string
	// IDBase, when non-empty and ID is empty, supplies the slug base
	// for derived-slug paths (`--from-idea`, `sdlc reopen`). On collision
	// the suffix is the current date (YYYY-MM-DD), falling back to
	// -YYYY-MM-DD-N if two derivations land on the same day. Derived
	// slugs disambiguate silently because the operator didn't pick them;
	// user-typed slugs fail loud (see ID above).
	IDBase string
	// Workflow names the workflow this run belongs to. Required —
	// fragment lookup in buildSystemPrompt keys on this, so there is no
	// safe default. Callers that want to validate against a registry
	// should do so before invoking New.
	Workflow string
	// Now is injected for deterministic tests. Defaults to time.Now.
	Now func() time.Time

	// SeedDocs, when non-empty, writes an initial content.md for each
	// listed document alongside the run's creation. Keys are document
	// ids (e.g. "design"); values are the file bodies. The files land
	// under DocDir(project, id, docID) and ride along on the open
	// commit, so a promoted-from-idea run starts with its first-stage
	// canvas already populated. Seeded files intentionally do NOT
	// carry a MoE-Document trailer — the stage is not yet satisfied,
	// its agent still owes a work turn.
	SeedDocs map[string]string

	// OpenFiles supplies extra journal paths and their trailers for this open.
	// It runs under the caller's lock after New allocates the run identity.
	// It must leave the checkout untouched.
	OpenFiles func(*Metadata, *trailers.Block) (map[string][]byte, error)

	// SubjectFrom, when non-empty, appends ` from <SubjectFrom>` to the
	// open commit's subject so a promoted idea commits as
	// `Open run p/r from idea slug` rather than the default `Open run p/r`.
	SubjectFrom string

	// Trailers carries optional MoE-* trailers to attach to the open
	// commit alongside the always-emitted MoE-Run / MoE-Project. The
	// caller leaves the Run/Project fields zero — New fills them in
	// canonical order. Today only MoE-Idea (--from-idea) and
	// MoE-From-Run (followups harvest) are populated by callers.
	Trailers trailers.Block

	// Workspace, when non-empty, attaches this run to a named
	// per-project workspace instead of giving it a fresh per-run
	// sandbox. Persisted to Metadata.Workspace so every later verb
	// routes off the same flag. The shared `runNew` validates the
	// name (lower-kebab, see workspace.ValidateName) and refuses to
	// open a second run against an already-claimed name; the
	// workspace itself is materialised lazily on first stage attach
	// (sdlc design under the sdlc workflow) or shell drop-in.
	Workspace string

	// Agent, when non-empty, names the agent backend that should
	// drive stage turns on this run. Persisted to Metadata.Agent.
	// Stage callers thread this through stageSessionOpts.Agent so
	// resolveAgentName picks it up over the model stylesheet and the
	// "claude" hard default. Empty leaves
	// Metadata.Agent unset; the same
	// precedence then runs unchanged.
	Agent string

	// ReopenOf, when non-empty, names the prior run slug this run was
	// reopened from. Persisted to Metadata.ReopenOf so the stage
	// prompt assembler can name prior-run artifacts without walking
	// git per stage turn. Set by `moe sdlc reopen` alongside the
	// Trailers.ReopenOf trailer; the trailer remains the canonical
	// signal for dash / journal index, the metadata field is the
	// cheap read path. Empty on every other path.
	ReopenOf string

	// SpawnedBy, when non-empty, names the qualified "<project>/<slug>" of
	// the run that machine-opened this run. Persisted to Metadata.SpawnedBy.
	// The caller also sets Trailers.SpawnedBy so the MoE-Spawned-By trailer
	// rides the open commit (the canonical signal the journal index reads),
	// exactly as `moe sdlc reopen` pairs Options.ReopenOf with
	// Trailers.ReopenOf. Empty on operator-opened and standalone runs.
	SpawnedBy string

	// Intent persists Metadata.Intent: the "<project>/<slug>" of the
	// intent the new run serves. Set where a run continues one that was
	// linked (idea promotion, an sdlc reopen successor); empty elsewhere.
	Intent string

	// AllowDirty bypasses the working-tree-clean precondition (staged
	// changes and tracked modifications, never untracked files). The
	// harvester uses this for modified scratch files. New stages and
	// commits only its own additions, preserving unrelated index entries.
	AllowDirty bool
}

var idPattern = regexp.MustCompile(`^[a-z0-9][a-z0-9-]*$`)

// ValidID reports whether a project or run ID is a single supported path component.
func ValidID(id string) bool { return idPattern.MatchString(id) }

// Slugify turns a free-form title into an id-shaped slug: lowercase,
// non-alphanumerics collapsed to single dashes, trimmed. Returns "" if
// nothing usable remains (e.g. an emoji-only title).
func Slugify(title string) string {
	var b strings.Builder
	b.Grow(len(title))
	prevDash := true // leading dashes get trimmed
	for _, r := range strings.ToLower(title) {
		switch {
		case r >= 'a' && r <= 'z', r >= '0' && r <= '9':
			b.WriteRune(r)
			prevDash = false
		default:
			if !prevDash {
				b.WriteByte('-')
				prevDash = true
			}
		}
	}
	return strings.TrimRight(b.String(), "-")
}

// Dir returns the path (relative to the bureaucracy root) where a
// run's state lives.
func Dir(projectID, id string) string {
	return filepath.Join("projects", projectID, "runs", id)
}

// New opens a fresh run: writes projects/<project>/runs/<id>/run.json
// and commits it on main.
//
// The id comes from opts.ID (user-typed slug — collisions fail loud
// with a free-suggestion in the error) or opts.IDBase (derived slug
// from --from-idea / sdlc reopen — collisions silently get a
// -YYYY-MM-DD date suffix, falling back to -YYYY-MM-DD-N if two
// derivations land on the same day). One of the two must be set.
//
// Refuses if the project is not registered, the explicit id collides, or
// the working tree is dirty without AllowDirty. Staging and the open
// commit are scoped to the new metadata and seed files.
//
// The caller must hold the repository lock through New. Once New owns
// a fresh directory with an empty index namespace, returned failures
// remove its files and index entries. Cleanup failures report both causes;
// successful cleanup reports "nothing recorded". Conversation-origin failures
// preserve files when a committed receipt exists or its lookup is uncertain.
// Unrelated paths are preserved.
func New(root, projectID string, opts Options) (md *Metadata, err error) {
	if !projectpkg.ValidID(projectID) {
		return nil, fmt.Errorf("run: project id %q must match %s", projectID, idPattern)
	}
	if opts.Workflow == "" {
		return nil, fmt.Errorf("run: workflow is required")
	}

	projectJSON := filepath.Join(root, "projects", projectID, "project.json")
	if _, err := os.Stat(projectJSON); err != nil {
		return nil, fmt.Errorf("run: project %s not registered (%s missing)", projectID, filepath.Join("projects", projectID, "project.json"))
	}

	now := opts.Now
	if now == nil {
		now = time.Now
	}

	var id string
	var dateSuffix bool
	switch {
	case opts.ID != "":
		id = opts.ID
		if !ValidID(id) {
			return nil, fmt.Errorf("run: id %q must match %s", id, idPattern)
		}
	case opts.IDBase != "":
		if !ValidID(opts.IDBase) {
			return nil, fmt.Errorf("run: id base %q must match %s", opts.IDBase, idPattern)
		}
		id = opts.IDBase
		dateSuffix = true
	default:
		return nil, fmt.Errorf("run: one of Options.ID or Options.IDBase is required")
	}

	taken, err := SlugTaken(root, projectID, id)
	if err != nil {
		return nil, err
	}
	if taken {
		if !dateSuffix {
			suggestion, serr := NextFreeID(root, projectID, id)
			if serr != nil {
				return nil, serr
			}
			return nil, refusal.Mark(fmt.Errorf("%w: slug %q in project %s (existing run or prior history); try %q or pick a different name", ErrSlugTaken, id, projectID, suggestion))
		}
		id, err = nextFreeDatedID(root, projectID, opts.IDBase, now())
		if err != nil {
			return nil, err
		}
	}
	runDirRel := Dir(projectID, id)

	if !opts.AllowDirty {
		dirty, err := WorkingTreeDirty(root)
		if err != nil {
			return nil, err
		}
		if dirty {
			return nil, refusal.Mark(fmt.Errorf("run: %w", ErrDirtyWorkingTree))
		}
	}

	md = &Metadata{
		ID:        id,
		Project:   projectID,
		Status:    StatusInProgress,
		Workflow:  opts.Workflow,
		Agent:     opts.Agent,
		Created:   now().Local().Format("2006-01-02"),
		Workspace: opts.Workspace,
		ReopenOf:  opts.ReopenOf,
		SpawnedBy: opts.SpawnedBy,
		Intent:    opts.Intent,
		Documents: map[string]*Document{},
	}

	runJSONRel := filepath.Join(runDirRel, "run.json")
	for docID := range opts.SeedDocs {
		if !ValidID(docID) {
			return nil, fmt.Errorf("run: seed document id %q must match %s", docID, idPattern)
		}
	}

	// A missing directory can still have staged entries, even unmerged
	// ones. Only an empty namespace is free to open a run in.
	entries, err := git.Output(root, "ls-files", "--stage", "--", runDirRel)
	if err != nil {
		return nil, fmt.Errorf("run: read index for %s: %w", runDirRel, err)
	}
	if entries != "" {
		return nil, fmt.Errorf("run: index already contains entries for %s", runDirRel)
	}

	if _, err := os.Lstat(filepath.Join(root, runDirRel)); err == nil {
		return nil, fmt.Errorf("run: directory %s already exists", runDirRel)
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}

	body, err := json.MarshalIndent(md, "", "  ")
	if err != nil {
		return nil, err
	}
	files := map[string][]byte{runJSONRel: append(body, '\n')}
	for docID, body := range opts.SeedDocs {
		files[ContentPath(projectID, id, docID)] = []byte(body)
	}
	tr := opts.Trailers
	if opts.OpenFiles != nil {
		extra, err := opts.OpenFiles(md, &tr)
		if err != nil {
			return nil, err
		}
		for path, body := range extra {
			if path == runDirRel || strings.HasPrefix(path, runDirRel+"/") {
				return nil, fmt.Errorf("run: extra open path %q overlaps the new run directory", path)
			}
			files[path] = body
		}
	}
	tr.Run, tr.Project, tr.Kind = id, projectID, trailers.KindOpen
	subject := fmt.Sprintf("Open run %s/%s", projectID, id)
	if opts.SubjectFrom != "" {
		subject += " from " + opts.SubjectFrom
	}
	if _, err := journal.Commit(root, journal.Change{Message: subject + "\n\n" + tr.String(), Files: files}); err != nil {
		return nil, fmt.Errorf("run: open %s/%s: %w", projectID, id, err)
	}
	return md, nil
}

// Save persists md to projects/<project>/runs/<id>/run.json, creating
// the directory if needed. The caller is responsible for staging and
// committing afterward.
func Save(root string, md *Metadata) error {
	if err := journal.Guard(root); err != nil {
		return err
	}
	path := filepath.Join(root, Dir(md.Project, md.ID), "run.json")
	return writeJSON(path, md)
}

// DocDir returns the path (relative to the bureaucracy root) where a
// document's files live: documents/<doc>/ under the run dir.
func DocDir(projectID, id, docID string) string {
	return filepath.Join(Dir(projectID, id), "documents", docID)
}

// ContentPath returns the canonical content file for a document, relative
// to the bureaucracy root. This is the file agents edit.
func ContentPath(projectID, id, docID string) string {
	return filepath.Join(DocDir(projectID, id, docID), "content.md")
}

// ThreadPathFor returns the per-agent conversation transcript path
// (`thread-<agent>.jsonl`) relative to the bureaucracy root. Every
// stage turn mirrors its agent's per-session JSONL here. A document
// touched by two agents accumulates two files in its directory
// (`thread-claude.jsonl`, `thread-codex.jsonl`) — the operator's
// `cat thread-*.jsonl` reads the agent-tagged forensic history.
func ThreadPathFor(agent, projectID, id, docID string) string {
	return filepath.Join(DocDir(projectID, id, docID), "thread-"+agent+".jsonl")
}

// PromptPathFor returns the per-agent assembled-prompt snapshot path
// (`prompt-<agent>.md`) relative to the bureaucracy root. Stage
// sessions overwrite this file each turn with the full
// `--append-system-prompt` payload (stage fragment, operational
// core, project guidance, banners, …) so the operator can see what
// the agent actually received. The per-turn diff lands in git history
// via commitTurn's docDir staging.
func PromptPathFor(agent, projectID, id, docID string) string {
	return filepath.Join(DocDir(projectID, id, docID), "prompt-"+agent+".md")
}

// FollowupsPath returns the path (relative to the bureaucracy root) of
// a run's follow-ups scratch file: a markdown checklist sibling of
// run.json that grows during stages and is harvested into ideas at
// close. The file is optional — a run without follow-ups never has one
// on disk.
func FollowupsPath(projectID, id string) string {
	return filepath.Join(Dir(projectID, id), "followups.md")
}

// StatusPath returns the path (relative to the bureaucracy root) of an
// intent's status.md: review's companion to the operator's canvas,
// sibling of run.json. Review is its one writer; the canvas stays
// the operator's. Optional — an intent no review has reported on
// has none.
func StatusPath(projectID, id string) string {
	return filepath.Join(Dir(projectID, id), "status.md")
}

// FeedbackDir returns the path (relative to the bureaucracy root) of a
// run's feedback/ directory: sibling of run.json that holds free-form
// notes workflow agents leave for downstream recipients (twin,
// …). The directory is optional — a run that
// never produces feedback never has one on disk.
func FeedbackDir(projectID, id string) string {
	return filepath.Join(Dir(projectID, id), "feedback")
}

// FeedbackPath returns the path (relative to the bureaucracy root) of a
// per-recipient feedback file under a run's feedback/ directory. v1
// callers pass "twin" so the close-time harvest picks the notes up;
// the recipient axis is the wedge that lets a future "moe" recipient
// slot in without restructuring.
func FeedbackPath(projectID, id, recipient string) string {
	return filepath.Join(FeedbackDir(projectID, id), recipient+".md")
}

// uuidV4Pattern matches the canonical 8-4-4-4-12 hex form Claude Code
// requires for --session-id.
var uuidV4Pattern = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)

// NewSessionID returns a fresh random UUIDv4 for use as a Claude Code
// --session-id. Claude Code rejects non-UUID session ids, so we mint
// one per document/backend and store it in run.json. Exported so run-less
// sessions (e.g. wiki lint) can mint their own without duplicating
// the generator.
func NewSessionID() (string, error) {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", fmt.Errorf("run: generate session id: %w", err)
	}
	b[6] = (b[6] & 0x0f) | 0x40 // version 4
	b[8] = (b[8] & 0x3f) | 0x80 // RFC 4122 variant
	return fmt.Sprintf("%s-%s-%s-%s-%s",
		hex.EncodeToString(b[0:4]),
		hex.EncodeToString(b[4:6]),
		hex.EncodeToString(b[6:8]),
		hex.EncodeToString(b[8:10]),
		hex.EncodeToString(b[10:16]),
	), nil
}

// ValidSessionID reports whether id has the UUID form accepted by the backends.
func ValidSessionID(id string) bool { return uuidV4Pattern.MatchString(id) }

// SetSession updates only the selected backend's conversation.
func (d *Document) SetSession(backend, id string) {
	if d.Sessions == nil {
		d.Sessions = make(map[string]string)
	}
	d.Sessions[backend] = id
}

// HasSession recognizes started documents in both current and legacy metadata.
func (d *Document) HasSession() bool {
	if d.Session != "" {
		return true
	}
	for _, id := range d.Sessions {
		if id != "" {
			return true
		}
	}
	return false
}

// EnsureDocument adds a pending entry for docID to md if one doesn't
// already exist, and makes sure the document's directory exists on disk.
// Backend session selection is separate from document creation.
//
// Returns the entry and whether md was mutated; the caller decides
// whether to persist (Save + commit).
func EnsureDocument(root string, md *Metadata, docID string) (*Document, bool, error) {
	if !ValidID(docID) {
		return nil, false, fmt.Errorf("run: document id %q must match %s", docID, idPattern)
	}
	if md.Documents == nil {
		md.Documents = map[string]*Document{}
	}
	doc, existed := md.Documents[docID]
	mutated := false
	if !existed {
		doc = &Document{}
		md.Documents[docID] = doc
		mutated = true
	}
	if err := os.MkdirAll(filepath.Join(root, DocDir(md.Project, md.ID, docID)), 0o755); err != nil {
		return nil, false, fmt.Errorf("run: mkdir document dir: %w", err)
	}
	return doc, mutated, nil
}

// StageAndCommit stages pathspecs and commits with msg. Returns ErrNothingToCommit
// if there's nothing staged after the add — common for a stage turn where
// the operator exited Claude without having it write anything.
func StageAndCommit(root, msg string, pathspecs ...string) error {
	if err := Stage(root, pathspecs...); err != nil {
		return err
	}
	if !HasStagedChanges(root) {
		return ErrNothingToCommit
	}
	return git.Run(root, "commit", "-m", msg)
}

// Stage runs `git add -- pathspecs...` under root. A split primitive so
// callers that need to introspect staging state before committing (e.g.,
// run a pre-commit hook only when the doc actually changed) can do so
// without reimplementing the exec.
func Stage(root string, pathspecs ...string) error {
	if err := checkpoint.Guard(root); err != nil {
		return err
	}
	if err := journal.Guard(root); err != nil {
		return err
	}
	if len(pathspecs) == 0 {
		return nil
	}
	addArgs := append([]string{"add", "--"}, pathspecs...)
	return git.Run(root, addArgs...)
}

// HasStagedChanges reports whether the index has anything staged
// relative to HEAD.
func HasStagedChanges(root string) bool {
	// `diff --cached --quiet` exits 0 if nothing is staged, 1 if there
	// are staged changes — Probe returns true on exit 0, so a Probe of
	// true means "no staged changes" and we negate it.
	return !git.Probe(root, "diff", "--cached", "--quiet")
}

// ErrNothingToCommit is returned by StageAndCommit when git has no staged
// changes — signals "turn produced no document edits" to the caller.
var ErrNothingToCommit = errors.New("run: nothing to commit")

// ErrSlugTaken is returned by New when an explicit Options.ID collides
// with an existing run dir or a slug that already appears in main's
// commit history. Wrapped (not the bare error) so callers can detect
// the condition with errors.Is and retry under a different slug — the
// followups harvester uses this for auto-disambiguation across a batch.
var ErrSlugTaken = errors.New("run: slug already used")

// LatestWorkTurnSHA returns the SHA and committer time of the most recent
// work-turn commit (MoE-Kind: turn) for the run's document. Slugs are
// unique per project across all workflows (the runs/<slug> directory
// namespace is flat), so (project, run, document) is enough to key a
// run's history; the workflow trailer is written but not filtered on.
// The kind keeps session-start, merge, and push commits from slipping
// past. Returns ("", time.Time{}, nil) when there has been no work turn
// yet — the caller treats that as "first turn, nothing to diff against."
func LatestWorkTurnSHA(root, projectID, runID, docID string) (sha string, when time.Time, err error) {
	return latestKindSHA(root, projectID, runID, docID, trailers.KindTurn)
}

// WorkTurnDocs returns the document of every work-turn commit for the
// run, newest first. Same scoping as LatestWorkTurnSHA (project, run and
// kind trailers) without the document, so one log walk answers every
// document — the review loop counts review turns and asks whether review
// or build landed last. A turn carrying no MoE-Document, or more than
// one, is not a turn this reader can attribute.
func WorkTurnDocs(root, projectID, runID string) ([]string, error) {
	out, err := git.Output(root,
		"log",
		"--all-match",
		"--grep", trailers.GrepPattern("MoE-Kind", trailers.KindTurn),
		"--grep", trailers.GrepPattern("MoE-Project", projectID),
		"--grep", trailers.GrepPattern("MoE-Run", runID),
		"--format=%(trailers:key=MoE-Document,valueonly,separator=%x01)",
	)
	if err != nil {
		return nil, fmt.Errorf("run: git log: %w", err)
	}
	var docs []string
	for line := range strings.SplitSeq(out, "\n") {
		doc := strings.TrimSpace(line)
		if doc == "" || strings.Contains(doc, "\x01") {
			continue
		}
		docs = append(docs, doc)
	}
	return docs, nil
}

// LatestAdvanceSHA returns the SHA and committer time of the most recent
// advance marker commit (MoE-Kind: advance) for the run — the
// click-forward marker the chain prompt writes when the operator declines
// the next stage but records the current one as done (commitAdvance).
// Same scoping as LatestWorkTurnSHA. Returns ("", time.Time{}, nil) when
// no advance marker exists yet — the stage was never click-advanced.
func LatestAdvanceSHA(root, projectID, runID, docID string) (sha string, when time.Time, err error) {
	return latestKindSHA(root, projectID, runID, docID, trailers.KindAdvance)
}

// latestKindSHA is the newest commit of the given MoE-Kind whose
// trailers name the run's project, run and document. ("", time.Time{},
// nil) when there is none. Every filter is a git-side grep so -1 stops
// the walk at the newest match rather than reading the whole journal.
func latestKindSHA(root, projectID, runID, docID, kind string) (sha string, when time.Time, err error) {
	out, err := git.Output(root,
		"log", "-1",
		"--all-match",
		"--grep", trailers.GrepPattern("MoE-Kind", kind),
		"--grep", trailers.GrepPattern("MoE-Project", projectID),
		"--grep", trailers.GrepPattern("MoE-Run", runID),
		"--grep", trailers.GrepPattern("MoE-Document", docID),
		"--format=%H %ct",
	)
	if err != nil {
		return "", time.Time{}, fmt.Errorf("run: git log: %w", err)
	}
	line := strings.TrimSpace(out)
	if line == "" {
		return "", time.Time{}, nil
	}
	parts := strings.SplitN(line, " ", 2)
	if len(parts) != 2 {
		return "", time.Time{}, fmt.Errorf("run: unexpected git log output %q", line)
	}
	epoch, err := strconv.ParseInt(parts[1], 10, 64)
	if err != nil {
		return "", time.Time{}, fmt.Errorf("run: parse %%ct %q: %w", parts[1], err)
	}
	return parts[0], time.Unix(epoch, 0).UTC(), nil
}

// Load reads projects/<project>/runs/<id>/run.json.
func Load(root, projectID, id string) (*Metadata, error) {
	path := filepath.Join(root, Dir(projectID, id), "run.json")
	b, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, fmt.Errorf("%s/%s: %w", projectID, id, ErrRunNotFound)
		}
		return nil, fmt.Errorf("run: read %s: %w", path, err)
	}
	return parseMetadata(path, b)
}

// LoadCommitted is Load through the journal: run.json as HEAD records it,
// or a *journal.Refusal when the checkout disagrees. A writer that decides
// from run.json and commits it reads it here, under the repository lock.
func LoadCommitted(root, projectID, id string) (*Metadata, error) {
	rel := filepath.Join(Dir(projectID, id), "run.json")
	b, exists, err := journal.Read(root, rel)
	if err != nil {
		return nil, err
	}
	if !exists {
		return nil, fmt.Errorf("%s/%s: %w", projectID, id, ErrRunNotFound)
	}
	return parseMetadata(filepath.Join(root, rel), b)
}

// LoadTarget loads the requested run for a mutation. An absent target
// declines the request. Receipt readback uses Load to preserve a missing
// record as a failure to verify an earlier effect.
func LoadTarget(root, projectID, id string) (*Metadata, error) {
	return mutationTarget(Load(root, projectID, id))
}

// LoadCommittedTarget is LoadTarget for writers that decide from the journal.
func LoadCommittedTarget(root, projectID, id string) (*Metadata, error) {
	return mutationTarget(LoadCommitted(root, projectID, id))
}

func mutationTarget(md *Metadata, err error) (*Metadata, error) {
	if errors.Is(err, ErrRunNotFound) {
		return nil, refusal.Mark(err)
	}
	return md, err
}

func parseMetadata(path string, b []byte) (*Metadata, error) {
	md := &Metadata{}
	if err := json.Unmarshal(b, md); err != nil {
		return nil, fmt.Errorf("run: parse %s: %w", path, err)
	}
	if md.Workflow == "" {
		return nil, fmt.Errorf("run: %s: workflow is required", path)
	}
	return md, nil
}

// Scan walks projects/*/runs/*/run.json under root and returns every
// run's metadata, in unspecified order. The caller does the sorting
// and bucketing (the board, moe history). A missing or empty projects/
// directory returns no runs and no error — a freshly-initialized
// bureaucracy is a valid state, not an error.
//
// Memoized per root on each file's stat — see scanMemo. Every call
// returns fresh copies, so callers may mutate what they get back.
func Scan(root string) ([]*Metadata, error) {
	projectsDir := filepath.Join(root, "projects")
	projects, err := os.ReadDir(projectsDir)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, nil
		}
		return nil, fmt.Errorf("run: scan: %w", err)
	}
	scanMemo.Lock()
	defer scanMemo.Unlock()
	prev := scanMemo.entries[root]
	next := make(map[string]scanMemoEntry, len(prev))
	// Taken before any stat, so a file this pass reads can't look older
	// relative to it than it really is.
	racyAfter := time.Now().Add(-scanRacyWindow)
	var out []*Metadata
	for _, p := range projects {
		runsDir := filepath.Join(projectsDir, p.Name(), "runs")
		runs, err := os.ReadDir(runsDir)
		if err != nil {
			if notDir(err) {
				continue
			}
			return nil, fmt.Errorf("run: scan: %w", err)
		}
		for _, r := range runs {
			path := filepath.Join(runsDir, r.Name(), "run.json")
			fi, err := os.Stat(path)
			if err != nil {
				if notDir(err) {
					continue
				}
				return nil, fmt.Errorf("run: stat %s: %w", path, err)
			}
			e, ok := prev[path]
			if !ok || e.racy || !e.modTime.Equal(fi.ModTime()) || e.size != fi.Size() {
				md, err := parseRunFile(path)
				if err != nil {
					return nil, err
				}
				e = scanMemoEntry{
					modTime: fi.ModTime(), size: fi.Size(), md: md,
					racy: fi.ModTime().After(racyAfter),
				}
			}
			next[path] = e
			out = append(out, e.md.clone())
		}
	}
	if scanMemo.entries == nil {
		scanMemo.entries = make(map[string]map[string]scanMemoEntry, 1)
	}
	scanMemo.entries[root] = next
	return out, nil
}

// ScanPrefix reads runs whose project/run directory names match prefix.
// Before a slash, prefix selects project names; after it, the project must
// match exactly and the remainder selects run names. Only enumerated names
// enter paths, so traversal and glob-looking text remain literal prefixes.
//
// Unlike Scan, this one-shot reader prunes before opening metadata and has
// no stat memo or copying cost. Each call returns freshly parsed metadata.
func ScanPrefix(root, prefix string) ([]*Metadata, error) {
	projectPrefix, runPrefix, qualified := strings.Cut(prefix, "/")
	if strings.Contains(runPrefix, "/") {
		return nil, nil
	}
	projectsDir := filepath.Join(root, "projects")
	projects, err := os.ReadDir(projectsDir)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, nil
		}
		return nil, fmt.Errorf("run: scan: %w", err)
	}
	var out []*Metadata
	for _, p := range projects {
		if qualified {
			if p.Name() != projectPrefix {
				continue
			}
		} else if !strings.HasPrefix(p.Name(), projectPrefix) {
			continue
		}
		runsDir := filepath.Join(projectsDir, p.Name(), "runs")
		runs, err := os.ReadDir(runsDir)
		if err != nil {
			if notDir(err) {
				continue
			}
			return nil, fmt.Errorf("run: scan: %w", err)
		}
		for _, r := range runs {
			if !strings.HasPrefix(r.Name(), runPrefix) {
				continue
			}
			md, err := parseRunFile(filepath.Join(runsDir, r.Name(), "run.json"))
			if err != nil {
				if notDir(err) {
					continue
				}
				return nil, err
			}
			out = append(out, md)
		}
	}
	return out, nil
}

// notDir reports whether a ReadDir or Stat error means "nothing here"
// — the path is missing, or a component that should be a directory is
// a file. The glob Scan used to run skipped both silently.
func notDir(err error) bool {
	return errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ENOTDIR)
}

// scanMemo caches every run.json Scan has parsed, per bureaucracy root,
// keyed by path and validated by mtime and size. `moe serve` scans
// every few seconds and nearly every run is terminal and
// untouched for weeks, so re-reading and re-parsing all of them was
// ~40ms per pass of re-deriving an answer already in hand; a stat per
// run is the cheapest check that still sees an uncommitted write, a
// reopen or a checkout.
//
// The stat alone can't tell two writes apart inside one clock tick:
// mtime holds nanoseconds, but the kernel stamps it from a clock that
// advances once per timer tick (4ms on this box's ext4 and tmpfs), and
// Save rewrites in place, so a same-length rewrite in the same tick
// keeps mtime, size and inode. Hence git's racy-timestamp rule: an
// entry read within scanRacyWindow of its mtime is re-read on every
// pass until a pass sees it aged out; after that, any write lands far
// enough past the recorded mtime to change it. The cost is re-reading
// files written in the last second.
//
// Not keyed on HEAD like journalMemo: run.json is a working-tree file
// Save writes before its commit, so HEAD would be blind until then.
//
// Each pass replaces the root's map with the paths it saw, so a deleted
// run drops out. A failed pass leaves the previous map in place and
// caches nothing from the error. The memo's Metadata is never handed
// out — Scan returns clones — because callers mutate what they get
// (CI repair sets Status) and a shared pointer would leak that
// edit into every later scan.
var scanMemo struct {
	sync.Mutex
	entries map[string]map[string]scanMemoEntry
}

type scanMemoEntry struct {
	modTime time.Time
	size    int64
	md      *Metadata
	racy    bool // read too soon after modTime for the stat to vouch for it
}

// scanRacyWindow is how long after its mtime a run.json must have been
// read before the memo trusts its stat. Anything well past one clock
// tick works; a second is git's margin.
const scanRacyWindow = time.Second

// readRunFile is the read seam shared by both scans. A var so
// tests can count reads; nothing on disk tells a memo hit from a
// re-read.
var readRunFile = os.ReadFile

// parseRunFile reads and validates one run.json for the scans.
func parseRunFile(path string) (*Metadata, error) {
	b, err := readRunFile(path)
	if err != nil {
		return nil, fmt.Errorf("run: read %s: %w", path, err)
	}
	md := &Metadata{}
	if err := json.Unmarshal(b, md); err != nil {
		return nil, fmt.Errorf("run: parse %s: %w", path, err)
	}
	if md.Workflow == "" {
		return nil, fmt.Errorf("run: %s: workflow is required", path)
	}
	return md, nil
}

// clone returns a deep copy of m: every pointer and map field is
// copied, so mutating the result never reaches m. A field added to
// Metadata, Document, Turn or ReapNote that holds a pointer, map or
// slice needs a line here; TestMetadataCloneSharesNothing fails until
// it has one.
func (m *Metadata) clone() *Metadata {
	c := *m
	if m.Reaped != nil {
		r := *m.Reaped
		c.Reaped = &r
	}
	if m.LastTurn != nil {
		t := *m.LastTurn
		c.LastTurn = &t
	}
	if m.Documents != nil {
		c.Documents = make(map[string]*Document, len(m.Documents))
		for k, d := range m.Documents {
			if d == nil {
				c.Documents[k] = nil
				continue
			}
			dc := *d
			if d.Sessions != nil {
				dc.Sessions = make(map[string]string, len(d.Sessions))
				for sk, sv := range d.Sessions {
					dc.Sessions[sk] = sv
				}
			}
			c.Documents[k] = &dc
		}
	}
	return &c
}

// JournalIndex is the precomputed in-memory view of MoE-trailer
// signals dash reads from the bureaucracy journal. One batched
// `git log` builds it (BuildJournalIndex); downstream callers do map
// lookups instead of forking git per run, dropping dash's hot-path
// invocation count from ~99 to ~3.
//
// LastActivity / PromotedTo / PRURL are keyed by "<project>/<slug>"
// (slugs are only per-project unique, so a bare-slug key would collapse
// two same-named runs in different projects) and follow the same "first
// commit encountered wins" rule LastActivity uses — `--topo-order` from
// HEAD, not strictly newest committer date. Missing keys read as the
// zero value (zero time, "") so callers don't need to branch on
// presence. WorkTurnTime is keyed by (project, run, doc) — every
// consumer (Workflow.NextWithIndex, stage-satisfaction walks) already
// knows the project, and the seam has to be cross-project safe because
// slugs are per-project unique, not per-bureaucracy.
type JournalIndex struct {
	// LastActivity maps "<project>/<slug>" → committer time of the
	// latest reachable commit carrying MoE-Run: <slug> for that
	// project. Same contract as the LastActivity func for any single run.
	LastActivity map[string]time.Time
	// LastOperatorActivity is the latest commit the machine did not
	// write that names the run: a run-scoped commit carrying neither
	// MoE-Consent nor MoE-Spawned-By, and not marked as moe's own
	// bookkeeping or diagnostic by MoE-Kind. Same key, same
	// first-commit-wins rule, and a missing key reads as the zero time —
	// "nobody has touched this run by hand".
	LastOperatorActivity map[string]time.Time
	// PromotedTo maps "<project>/<slug>" → MoE-Promoted-To trailer
	// value (`<project>/<runID>`) recorded on the most recent commit
	// scoped to the run. Replaces a per-row trailerValue fork.
	PromotedTo map[string]string
	// IdeaByRun records the source idea slug from a destination open.
	IdeaByRun map[string]string
	// PRURL maps "<project>/<slug>" → MoE-PR trailer value recorded on
	// the most recent commit scoped to the run. Replaces a per-row
	// trailerValue fork.
	PRURL map[string]string
	// PRHead maps "<project>/<slug>" → the newest MoE-PR-Head: the
	// commit MoE's gated push last shipped to the run's PR.
	PRHead map[string]string
	// CIRepairAttempts retains every claimed attempt, including workers that died.
	CIRepairAttempts map[string][]CIRepairAttempt
	// QuotaRetries holds outstanding clock obligations by run.
	QuotaRetries map[string]QuotaRetry
	// WorkTurnTime maps (project, run, doc) → committer time of the
	// most recent work-turn commit (MoE-Kind: turn) scoped to that run.
	// Same contract as LatestWorkTurnSHA's `when` return — zero
	// time means "no work turn on record yet."
	WorkTurnTime map[WorkTurnKey]time.Time
	// OperatorSinceTurn maps the same key → whether an operator-authored
	// commit on the run (see LastOperatorActivity) sits above that latest
	// work-turn commit in the journal. Journal order, not committer time:
	// a note landing in the same second as the turn, or stamped earlier
	// by a clock that stepped back, still counts when it was committed
	// after the turn, and one committed below the turn never does. The
	// turn commit itself is never counted, so an operator-run turn does
	// not read as a touch after itself, and neither does the harvest,
	// input delivery or launch receipt moe lands right after it. A
	// missing key reads false.
	OperatorSinceTurn map[WorkTurnKey]bool
	// AdvanceTime maps (project, run, doc) → committer time of the
	// most recent advance marker (MoE-Kind: advance) scoped to that run.
	// Same key and contract as WorkTurnTime, populated in the same
	// scan and read by stageSatisfied's advance check, so dash's
	// index path agrees with the per-call LatestAdvanceSHA fork.
	AdvanceTime map[WorkTurnKey]time.Time
	// ReopenedFrom maps "<project>/<new-slug>" → prior run slug (bare),
	// populated from the MoE-Reopen-Of trailer carried on a reopened
	// run's open commit. The key is qualified like PromotedTo; the value
	// stays a bare slug because reopens are same-project by construction
	// and every consumer walk carries the project to re-qualify it.
	// Parallel in shape to PromotedTo, but read in the opposite
	// direction: PromotedTo is keyed by the source run (whose commit
	// carries the trailer at status-bump time); ReopenedFrom is keyed by
	// the destination run (whose open commit carries the trailer). Dash
	// uses the value set to recognise prior runs that have *not* been
	// reopened yet — those are the candidates the closed bucket marks.
	ReopenedFrom map[string]string
	// SpawnedBy maps "<project>/<slug>" of a machine-opened run → the
	// qualified "<project>/<slug>" of the run that spawned it, populated from
	// the MoE-Spawned-By trailer on the spawned run's open commit. Same shape
	// and same keying direction as ReopenedFrom (keyed by the destination run
	// whose open commit carries the trailer); the value is always qualified —
	// new writers qualify at the source, and the index builder normalizes
	// legacy bare values with the spawned run's own project — so the edge can
	// name a foreign spawner for cross-project coordination. Dash reads it
	// forward (child → parent) to nest a spawned run under its spawner and
	// keep it off the completed-history cap.
	SpawnedBy map[string]string
	// SpawnConsent maps "<project>/<slug>" of a machine-opened run → the
	// MoE-Consent value on its open commit ("none" | "static" |
	// "dynamic"): the ride level the operator had licensed when the
	// machine minted it. Keyed like SpawnedBy and populated from the same
	// commits — a key here always has a SpawnedBy entry too.
	//
	// Absence is *unknown*, not "operator": every commit written before
	// the trailer landed carries no consent. Readers must render absence
	// as nothing rather than as a claim.
	SpawnConsent map[string]string
	// FromRun maps "<project>/<slug>" of a harvested idea → the
	// qualified "<project>/<slug>" of the run out of whose scratch file
	// it was captured, from the MoE-From-Run trailer on the idea's open
	// commit. Written by the followups and twin-feedback harvests; keyed
	// by the destination like ReopenedFrom and SpawnedBy, first (newest)
	// commit wins, and only an open commit ever carries the trailer.
	FromRun map[string]string
	// OpenConsent maps "<project>/<slug>" → the MoE-Consent value on the
	// commit that opened the run — the one carrying MoE-Kind: open.
	// Wider than SpawnConsent, which only keeps consent sitting beside a
	// MoE-Spawned-By: a harvested idea and a heartbeat chore run each open with consent and no spawner, and this
	// is the map that remembers it. The two overlap on spawned runs and
	// agree there.
	//
	// Same absence-is-unknown rule as SpawnConsent: no key means the open
	// commit carried no trailer, which reads as an operator open on any
	// commit written since the trailer landed, and as unknown on older
	// ones.
	OpenConsent map[string]string
	// PromoteConsent maps "<project>/<slug>" of a *source idea* → the
	// MoE-Consent value on the commit that promoted it. Keyed and paired
	// exactly as SpawnConsent pairs with SpawnedBy, so a key here always
	// has a PromotedTo entry too. Present only when a machine walk drove
	// the promotion; an operator `moe idea promote` stamps nothing.
	PromoteConsent map[string]string
	// PushConsent maps "<project>/<slug>" → the MoE-Consent value on the
	// run's push record — the consent level the ladder shipped under.
	// Present only when a machine walk (a bang cascade, a docket ride)
	// drove the push; an operator `moe push` stamps nothing. Same
	// absence-is-unknown rule as SpawnConsent.
	PushConsent map[string]string
	// ChoreOpens and ChoreAdoptions key by "<project>/<slug>". An open
	// creates the run. Adoption adds an existing run to the docket.
	ChoreOpens     map[string]ChoreEvent
	ChoreAdoptions map[string]ChoreEvent
	// DocketEvents records the newest membership trailer for each qualified
	// entry. Absence is unknown. Live membership comes from the docket.
	DocketEvents map[string]string
	// ChoreTouched maps "<project>/<chore>" to the most recent
	// reachable commit time carrying MoE-Chore-Touched for that chore.
	ChoreTouched map[string]time.Time
	// ChoreSkipped maps "<project>/<chore>" to the most recent
	// reachable commit time carrying MoE-Chore-Skipped for that chore,
	// written by `moe chore skip`. Evaluate folds it into the value the
	// due reasons compare against, as if a run had completed then.
	ChoreSkipped map[string]time.Time
	// DailyRunCount maps a UTC date ("2006-01-02") to the number of
	// distinct runs that had at least one MoE-Run commit that day — the
	// "runs active per day" tempo the dash histogram charts. A run is
	// counted by its full (project, slug) identity, not bare slug: slugs
	// are only per-project unique, so two projects can carry the same
	// slug and a bare-slug key would collapse them into one tally. Built
	// by counting distinct (project, slug) pairs per day during the same
	// walk (a run that commits five times in a day counts once); only days
	// with activity are present, so a missing key reads as zero.
	DailyRunCount map[string]int
	// DailyRunCountByProject maps a project id to that project's own
	// DailyRunCount (UTC date → distinct run slugs active that day). The
	// per-project slice the dash filters to under `--project`.
	// Commits with no MoE-Project trailer bucket under "" — nobody reads
	// that key by name (the empty filter takes the global DailyRunCount
	// path), but it keeps the global total whole. Summing every project's
	// per-day count reproduces DailyRunCount.
	DailyRunCountByProject map[string]map[string]int
}

// WorkTurnKey scopes a work-turn lookup to (project, run, doc). The
// project leg is load-bearing: runs/<slug> is project-scoped, so two
// projects can carry the same slug (TestWorkflowNextIgnoresOtherProject
// SameSlug pins this), and a slug-only key would cross-satisfy them.
type WorkTurnKey struct {
	Project string
	Run     string
	Doc     string
}

// ChoreEvent pins a chore association to the commit that recorded it.
type ChoreEvent struct {
	Key, Revision string
}

// ChoreOpenForRun identifies the chore that supplied the run's seed,
// including a seed copied from a promoted idea.
func (idx *JournalIndex) ChoreOpenForRun(key string) ChoreEvent {
	if event := idx.ChoreOpens[key]; event.Key != "" {
		return event
	}
	return idx.ChoreOpens[idx.promotionSource(key)]
}

// ChoreAdoptionForRun follows an adopted idea to its SDLC destination.
func (idx *JournalIndex) ChoreAdoptionForRun(key string) ChoreEvent {
	if event := idx.ChoreAdoptions[key]; event.Key != "" {
		return event
	}
	return idx.ChoreAdoptions[idx.promotionSource(key)]
}

func (idx *JournalIndex) promotionSource(key string) string {
	if idea := idx.IdeaByRun[key]; idea != "" {
		projectID, _, _ := strings.Cut(key, "/")
		source := projectID + "/" + idea
		if dest := idx.PromotedTo[source]; dest == "" || dest == key {
			return source
		}
	}
	return ""
}

// BuildJournalIndex walks `git log` once and indexes every MoE-Run
// trailer, plus the MoE-Promoted-To and MoE-PR trailers carried on
// the same run-scoped commits. One fork+exec replaces the per-run
// trailerValue + LastActivity + LastActivityMap calls dash used to
// make on the hot path.
//
// HEAD-only walk: a run only reaches the dash via run.json on disk,
// and run.json lands on main as part of the opening commit, so any
// MoE-Run-tagged commit dash cares about is reachable from HEAD.
// Mirrors the scope LastActivityMap walked.
// An unborn current branch is valid empty history, even if other refs
// carry commits. Its empty index is not memoized; the first commit is
// visible on the next call.
//
// Memoized per root on HEAD — see journalMemo. **The returned index is
// shared between callers and must be treated as read-only.** Nothing
// outside this file writes to its maps today; a caller that starts
// would corrupt every other holder of the same HEAD.
func BuildJournalIndex(root string) (*JournalIndex, error) {
	head, err := git.HEAD(root)
	if err != nil {
		unborn, err := git.UnbornHEAD(root)
		if err != nil {
			return nil, err
		}
		if unborn {
			return newJournalWalk().finish(), nil
		}
		// No readable HEAD to key on. Preserve the uncached walk's
		// errors for states other than a confirmed unborn branch.
		return buildJournalIndex(root, "HEAD")
	}
	journalMemo.Lock()
	defer journalMemo.Unlock()
	if e, ok := journalMemo.entries[root]; ok && e.head == head {
		return e.idx, nil
	}
	idx, err := buildJournalIndex(root, head)
	if err != nil {
		return nil, err
	}
	if journalMemo.entries == nil {
		journalMemo.entries = make(map[string]journalMemoEntry, 1)
	}
	journalMemo.entries[root] = journalMemoEntry{head: head, idx: idx}
	return idx, nil
}

// journalMemo caches the last-built index per bureaucracy root. The
// index is a pure function of the commit graph reachable from HEAD, so
// while HEAD holds still every rebuild produces a byte-identical
// result: `moe serve` rebuilds it on every hit between commits, and a
// single run page builds it two or three times (row gather, provenance,
// chain head). The ~2ms `git rev-parse HEAD` revalidation replaces a
// ~155ms `git log` walk; a new commit misses and rebuilds in full, so
// there is no staleness window.
//
// Keyed by root with HEAD *inside* the value, not by the (root, HEAD)
// pair: a new commit replaces the entry, so the superseded index is
// collected and a process holds exactly one live index per root. Pair
// keying would strand a dead index per commit. No eviction beyond that
// — a real process works one root.
//
// The lock is held across the rebuild, so two concurrent misses cost
// one walk rather than two; the loser waits out the build instead of
// duplicating it. At single-operator scale that trade is free.
var journalMemo struct {
	sync.Mutex
	entries map[string]journalMemoEntry
}

type journalMemoEntry struct {
	head string
	idx  *JournalIndex
}

// buildJournalIndex is the uncached walk BuildJournalIndex memoizes.
func buildJournalIndex(root, head string) (*JournalIndex, error) {
	// --grep patterns are OR'd by default.
	out, err := git.Output(root,
		"log",
		"--grep", "^MoE-Run: ",
		"--grep", "^MoE-Chore",
		"--grep", "^MoE-Quota-Retry:",
		"--grep", "^"+trailers.DocketAdded+": ",
		"--grep", "^"+trailers.DocketRemoved+": ",
		// Topo order keeps every commit above its ancestors even across
		// merges, so "folded earlier" means "not an ancestor" for the
		// first-wins maps and OperatorSinceTurn.
		"--topo-order",
		"--format=%H%x00%ct%x00%(trailers:only,unfold)%x1e", head,
	)
	if err != nil {
		return nil, fmt.Errorf("run: git log: %w", err)
	}
	w := newJournalWalk()
	for record := range strings.SplitSeq(out, "\x1e") {
		c, ok, err := parseJournalCommit(record)
		if err != nil {
			return nil, err
		}
		if !ok {
			continue
		}
		w.fold(&c)
	}
	return w.finish(), nil
}

// journalCommit is one journal commit's trailers, parsed once and read
// by every fold step. No step writes to it.
type journalCommit struct {
	when time.Time

	// First-wins string trailers: the first line carrying the key sets
	// the field, later duplicates are ignored.
	slug, project, doc, kind                           string
	promotedTo, idea, prURL, prHead, reopenOf, fromRun string
	merged, closed                                     string
	spawnedBy, consent, chore, choreSkipped            string

	revision      string
	choreTouched  []string
	docketAdded   []string
	docketRemoved []string
	ciRepair      *CIRepairAttempt
	ciRepairPark  *CIRepairPark
	quotaRetry    *QuotaRetry
}

// runKey is the qualified key the run-scoped maps use. Slugs are only
// per-project unique, so these maps key by "<project>/<slug>" — the
// same qualified key dash looks runs up by. A commit missing its
// MoE-Project trailer (a since-fixed late-May writer bug left a
// handful) keys under "/<slug>" and is invisible to consumers, which
// always query with a real project; worst case is a slightly stale age
// on those runs. No bare-slug fallback — that would reintroduce the
// cross-project ambiguity.
func (c *journalCommit) runKey() string {
	return c.project + "/" + c.slug
}

// operatorAuthored reports whether a person, not a machine walk, made
// the commit: what decides it is whether a consent or spawn trailer was
// on the commit at all, not what it pointed at. A commit moe lands as
// the consequence of a turn rather than as anyone's decision (MoE-Kind
// bookkeeping or diagnostic) is not a touch either, whoever typed the
// verb that produced it. Every other unstamped commit counts, including
// kinds no writer declares yet: an act left off the list costs one
// turn, where the other direction would stall a saved instruction.
func (c *journalCommit) operatorAuthored() bool {
	return c.consent == "" && c.spawnedBy == "" &&
		c.kind != trailers.KindBookkeeping && c.kind != trailers.KindDiagnostic
}

// parseJournalCommit parses one `git log` record with revision, time and trailers. ok is
// false for a record the walk skips (empty, no NUL, unparseable epoch);
// a malformed quota-retry or CI-repair trailer fails the whole build.
func parseJournalCommit(record string) (c journalCommit, ok bool, err error) {
	record = strings.TrimLeft(record, "\n")
	if record == "" {
		return c, false, nil
	}
	rev, rest, _ := strings.Cut(record, "\x00")
	stamp, body, ok := strings.Cut(rest, "\x00")
	if !ok {
		return c, false, nil
	}
	epoch, err := strconv.ParseInt(stamp, 10, 64)
	if err != nil {
		return c, false, nil
	}
	c.revision = rev
	c.when = time.Unix(epoch, 0).UTC()
	for line := range strings.SplitSeq(body, "\n") {
		// No trailer key contains a colon, so the text before a line's
		// first colon is exactly its key.
		key, v, ok := strings.Cut(strings.TrimSpace(line), ":")
		if !ok {
			continue
		}
		switch key {
		case "MoE-Quota-Retry":
			var r QuotaRetry
			if err := json.Unmarshal([]byte(strings.TrimSpace(v)), &r); err != nil || r.Project == "" ||
				(r.Token == "" && len(r.Resolves) == 0) || (r.Token != "" && (r.NotBefore.IsZero() || len(r.Targets) == 0 || !strings.HasPrefix(r.Token, r.Project+"/"))) {
				return c, false, fmt.Errorf("run: malformed MoE-Quota-Retry trailer: %s", v)
			}
			for token, fingerprint := range r.Resolves {
				if !strings.HasPrefix(token, r.Project+"/") || token == r.Token || fingerprint == "" {
					return c, false, fmt.Errorf("run: invalid quota retry resolution: %s", token)
				}
			}
			c.quotaRetry = &r
		case "MoE-CI-Repair":
			var a CIRepairAttempt
			if err := json.Unmarshal([]byte(strings.TrimSpace(v)), &a); err != nil || a.PR == "" || a.Head == "" {
				return c, false, fmt.Errorf("run: malformed MoE-CI-Repair trailer: %s", v)
			}
			// A rebase rewrites the committer time, so the claim carries its own.
			// Older claims fall back to the commit.
			if a.ClaimedAt.IsZero() {
				a.ClaimedAt = c.when
			}
			a.Revision, a.ClaimedAt = c.revision, a.ClaimedAt.UTC()
			c.ciRepair = &a
		case "MoE-CI-Repair-Park":
			var park CIRepairPark
			if err := json.Unmarshal([]byte(strings.TrimSpace(v)), &park); err != nil || park.Claim == "" {
				return c, false, fmt.Errorf("run: malformed MoE-CI-Repair-Park trailer: %s", v)
			}
			c.ciRepairPark = &park
		case "MoE-Run":
			setFirst(&c.slug, v)
		case "MoE-Project":
			setFirst(&c.project, v)
		case "MoE-Document":
			setFirst(&c.doc, v)
		case "MoE-Kind":
			setFirst(&c.kind, v)
		case "MoE-Merged":
			setFirst(&c.merged, v)
		case "MoE-Closed":
			setFirst(&c.closed, v)
		case "MoE-Promoted-To":
			setFirst(&c.promotedTo, v)
		case "MoE-Idea":
			setFirst(&c.idea, v)
		case "MoE-From-Run":
			setFirst(&c.fromRun, v)
		case "MoE-PR":
			setFirst(&c.prURL, v)
		case "MoE-PR-Head":
			setFirst(&c.prHead, v)
		case "MoE-Reopen-Of":
			setFirst(&c.reopenOf, v)
		case "MoE-Spawned-By":
			setFirst(&c.spawnedBy, v)
		case "MoE-Consent":
			setFirst(&c.consent, v)
		case "MoE-Chore-Skipped":
			setFirst(&c.choreSkipped, v)
		case "MoE-Chore":
			setFirst(&c.chore, v)
		case trailers.DocketAdded, trailers.DocketRemoved:
			ref := strings.TrimSpace(v)
			projectID, slug, ok := strings.Cut(ref, "/")
			if ok && projectpkg.ValidID(projectID) && ValidID(slug) {
				if key == trailers.DocketAdded {
					c.docketAdded = append(c.docketAdded, ref)
				} else {
					c.docketRemoved = append(c.docketRemoved, ref)
				}
			}
		case "MoE-Chore-Touched":
			if touched := strings.TrimSpace(v); touched != "" {
				c.choreTouched = append(c.choreTouched, touched)
			}
		}
	}
	return c, true, nil
}

// setFirst sets *dst to the trimmed v unless an earlier line already set it.
func setFirst(dst *string, v string) {
	if *dst == "" {
		*dst = strings.TrimSpace(v)
	}
}

// journalWalk folds parsed commits, newest first, into a JournalIndex.
// Every map is first-wins, so the HEAD-first order of `git log` is
// what makes the newest commit's fact the one that sticks.
type journalWalk struct {
	idx *JournalIndex
	// dailyProjSlugs accumulates, per project, the distinct slug set
	// active on each UTC day (project → day → set<slug>). Nesting by
	// project encodes the qualified (project, slug) identity a run is
	// counted by — within one project a bare slug is unique. Kept as
	// sets during the walk (so repeat commits from one run on one day
	// collapse to a single tally) and folded to the two DailyRunCount
	// maps by finish — storing the counts, not the sets, keeps the index
	// small.
	dailyProjSlugs map[string]map[string]map[string]struct{}
	quotaSeen      map[string]bool
	quotaResolved  map[string]map[string]bool
	// A historical open could carry MoE-Chore before MoE-Kind existed.
	// Only the first scoped record can supply that legacy open.
	legacyChoreOpens map[string]ChoreEvent
	ciRepairParks    map[string]map[string]string
}

func newJournalWalk() *journalWalk {
	return &journalWalk{
		idx: &JournalIndex{
			LastActivity:         make(map[string]time.Time),
			LastOperatorActivity: make(map[string]time.Time),
			PromotedTo:           make(map[string]string),
			IdeaByRun:            make(map[string]string),
			PRURL:                make(map[string]string),
			PRHead:               make(map[string]string),
			CIRepairAttempts:     make(map[string][]CIRepairAttempt),
			QuotaRetries:         make(map[string]QuotaRetry),
			WorkTurnTime:         make(map[WorkTurnKey]time.Time),
			OperatorSinceTurn:    make(map[WorkTurnKey]bool),
			AdvanceTime:          make(map[WorkTurnKey]time.Time),
			ReopenedFrom:         make(map[string]string),
			SpawnedBy:            make(map[string]string),
			SpawnConsent:         make(map[string]string),
			FromRun:              make(map[string]string),
			OpenConsent:          make(map[string]string),
			PromoteConsent:       make(map[string]string),
			PushConsent:          make(map[string]string),
			ChoreOpens:           make(map[string]ChoreEvent),
			ChoreAdoptions:       make(map[string]ChoreEvent),
			DocketEvents:         make(map[string]string),
			ChoreTouched:         make(map[string]time.Time),
			ChoreSkipped:         make(map[string]time.Time),
		},
		dailyProjSlugs:   make(map[string]map[string]map[string]struct{}),
		quotaSeen:        make(map[string]bool),
		quotaResolved:    make(map[string]map[string]bool),
		legacyChoreOpens: make(map[string]ChoreEvent),
		ciRepairParks:    make(map[string]map[string]string),
	}
}

// fold applies one commit. Chain, chore and quota commits carry no
// MoE-Run trailer, so their steps run before the slug gate; everything
// after it is run-scoped.
func (w *journalWalk) fold(c *journalCommit) {
	w.foldChores(c)
	w.foldQuota(c)
	for _, key := range c.docketRemoved {
		if _, known := w.idx.DocketEvents[key]; !known {
			w.idx.DocketEvents[key] = trailers.DocketRemoved
		}
	}
	for _, key := range c.docketAdded {
		if _, known := w.idx.DocketEvents[key]; !known {
			w.idx.DocketEvents[key] = trailers.DocketAdded
		}
	}
	if c.slug == "" {
		return
	}
	w.foldDaily(c)
	// foldTurns reads LastOperatorActivity before foldActivity adds this
	// commit, so a turn never counts itself as a touch above it.
	w.foldTurns(c)
	w.foldActivity(c)
	w.foldProvenance(c)
}

func (w *journalWalk) foldChores(c *journalCommit) {
	for _, touched := range c.choreTouched {
		if _, ok := w.idx.ChoreTouched[touched]; !ok {
			w.idx.ChoreTouched[touched] = c.when
		}
	}
	if c.choreSkipped != "" {
		if _, ok := w.idx.ChoreSkipped[c.choreSkipped]; !ok {
			w.idx.ChoreSkipped[c.choreSkipped] = c.when
		}
	}
}

func (w *journalWalk) foldQuota(c *journalCommit) {
	r := c.quotaRetry
	if r == nil {
		return
	}
	// History is newest first. A resolution consumes only the
	// observed version; an aggregate updated concurrently survives.
	// Keep all later resolutions so a stale completion cannot hide
	// a valid resolution of the newest update.
	// Pin the newest event even when resolved, preventing resurrection.
	for token, fingerprint := range r.Resolves {
		if w.quotaResolved[token] == nil {
			w.quotaResolved[token] = make(map[string]bool)
		}
		w.quotaResolved[token][fingerprint] = true
	}
	if token := r.Token; token != "" && !w.quotaSeen[token] {
		if !w.quotaResolved[token][r.Fingerprint()] {
			w.idx.QuotaRetries[token] = *r
		}
		w.quotaSeen[token] = true
	}
}

// foldDaily tallies the slug under its commit's project and UTC day for
// the activity histogram. Unlike LastActivity (first-commit-wins),
// every commit contributes — the set membership dedups within a day. A
// commit with no MoE-Project trailer buckets under "".
func (w *journalWalk) foldDaily(c *journalCommit) {
	day := c.when.Format("2006-01-02")
	byDay := w.dailyProjSlugs[c.project]
	if byDay == nil {
		byDay = make(map[string]map[string]struct{})
		w.dailyProjSlugs[c.project] = byDay
	}
	set := byDay[day]
	if set == nil {
		set = make(map[string]struct{})
		byDay[day] = set
	}
	set[c.slug] = struct{}{}
}

func (w *journalWalk) foldActivity(c *journalCommit) {
	runKey := c.runKey()
	if _, ok := w.idx.LastActivity[runKey]; !ok {
		w.idx.LastActivity[runKey] = c.when
	}
	if c.operatorAuthored() {
		if _, ok := w.idx.LastOperatorActivity[runKey]; !ok {
			w.idx.LastOperatorActivity[runKey] = c.when
		}
	}
}

// foldProvenance records the run's edges to other runs, ideas and PRs,
// and the consent levels pinned to them.
func (w *journalWalk) foldProvenance(c *journalCommit) {
	idx := w.idx
	runKey := c.runKey()
	if park := c.ciRepairPark; park != nil {
		if w.ciRepairParks[runKey] == nil {
			w.ciRepairParks[runKey] = make(map[string]string)
		}
		// The newest receipt for a claim is its outcome.
		if _, seen := w.ciRepairParks[runKey][park.Claim]; !seen {
			w.ciRepairParks[runKey][park.Claim] = park.Reason
		}
	}
	if c.ciRepair != nil {
		id := c.ciRepair.ID
		if id == "" {
			id = c.revision // Legacy parks referenced the claim commit.
		}
		c.ciRepair.Park, c.ciRepair.Settled = w.ciRepairParks[runKey][id]
		delete(w.ciRepairParks[runKey], id)
		idx.CIRepairAttempts[runKey] = append(idx.CIRepairAttempts[runKey], *c.ciRepair)
	}
	if c.promotedTo != "" {
		if _, ok := idx.PromotedTo[runKey]; !ok {
			idx.PromotedTo[runKey] = c.promotedTo
			// Paired with the promotion the way SpawnConsent pairs with
			// the spawn: the level belongs to the commit that recorded
			// the edge, so a later commit re-stating it can't swap the
			// level underneath.
			if c.consent != "" {
				idx.PromoteConsent[runKey] = c.consent
			}
		}
	}
	if c.idea != "" && c.kind == trailers.KindOpen {
		if _, ok := idx.IdeaByRun[runKey]; !ok {
			idx.IdeaByRun[runKey] = c.idea
		}
	}
	if c.fromRun != "" {
		if _, ok := idx.FromRun[runKey]; !ok {
			idx.FromRun[runKey] = c.fromRun
		}
	}
	// The open commit is the one that says who caused the run to
	// exist, so the consent that counts here is the one it carries
	// and no other. Pinned by kind for the same reason the push arm
	// below pins its own: every commit a machine walk lands is
	// consent-stamped, so without the pin the first such commit after
	// an operator's open would stand in for an opening nobody
	// stamped.
	if c.consent != "" && c.kind == trailers.KindOpen {
		if _, ok := idx.OpenConsent[runKey]; !ok {
			idx.OpenConsent[runKey] = c.consent
		}
	}
	if c.prURL != "" {
		if _, ok := idx.PRURL[runKey]; !ok {
			idx.PRURL[runKey] = c.prURL
		}
	}
	if c.prHead != "" {
		if _, ok := idx.PRHead[runKey]; !ok {
			idx.PRHead[runKey] = c.prHead
		}
	}
	if c.reopenOf != "" {
		// Key qualified like the rest; the value stays a bare slug —
		// reopens are same-project by construction, and every consumer
		// walk carries the project to re-qualify it.
		if _, ok := idx.ReopenedFrom[runKey]; !ok {
			idx.ReopenedFrom[runKey] = c.reopenOf
		}
	}
	if spawnedBy := c.spawnedBy; spawnedBy != "" {
		// Keyed by the spawned run like ReopenedFrom; the value is always
		// qualified "<project>/<slug>". New writers qualify at the source;
		// a legacy bare value gets qualified here with the spawned run's
		// own project — every historical spawn was same-project, so this
		// interpretation is exact, not a guess. First (newest) commit wins.
		if !strings.Contains(spawnedBy, "/") {
			spawnedBy = c.project + "/" + spawnedBy
		}
		if _, ok := idx.SpawnedBy[runKey]; !ok {
			idx.SpawnedBy[runKey] = spawnedBy
			// Paired with the edge, not indexed independently: the
			// consent decorates the spawn the winning commit recorded,
			// so a later commit re-stating the spawn can't swap the
			// level under it. Absent trailer leaves the key unset.
			if c.consent != "" {
				idx.SpawnConsent[runKey] = c.consent
			}
		}
	}
	// Push records are the run's own commits (MoE-Run + Document:
	// push), so they key by runKey like the rest. Only machine-driven
	// pushes carry consent, so a hit is the ship-under-a-ride fact.
	//
	// The record pin is what keeps that fact about the *ship*: a push
	// stage's own session-start and work-turn commits carry Document:
	// push too, and every commit a machine walk lands is
	// consent-stamped, so a ride whose push stage opened and then died
	// would otherwise mint a "shipped under a machine walk" provenance
	// hop for a run that never shipped. Only the terminal records carry
	// what a ship leaves behind — the PR (push), the merge (push, sync)
	// or the close (sync) — so those trailers are the pin.
	if c.consent != "" && c.doc == "push" && (c.prURL != "" || c.merged != "" || c.closed != "") {
		if _, ok := idx.PushConsent[runKey]; !ok {
			idx.PushConsent[runKey] = c.consent
		}
	}
	// The walk is newest first. Any older run record disqualifies a
	// kindless chore association from opening provenance.
	delete(w.legacyChoreOpens, runKey)
	if c.chore != "" && c.project != "" {
		event := ChoreEvent{Key: c.chore, Revision: c.revision}
		switch c.kind {
		case trailers.KindChoreAdopt:
			if _, ok := idx.ChoreAdoptions[runKey]; !ok {
				idx.ChoreAdoptions[runKey] = event
			}
		case trailers.KindOpen:
			if _, ok := idx.ChoreOpens[runKey]; !ok {
				idx.ChoreOpens[runKey] = event
			}
		case "":
			w.legacyChoreOpens[runKey] = event
		}
	}
}

func (w *journalWalk) foldTurns(c *journalCommit) {
	if c.project == "" || c.doc == "" {
		return
	}
	k := WorkTurnKey{Project: c.project, Run: c.slug, Doc: c.doc}
	// Work-turn keying is project-scoped, and the kind pin keeps
	// session-start / merge / push commits out — same filter
	// LatestWorkTurnSHA uses.
	if c.kind == trailers.KindTurn {
		if _, ok := w.idx.WorkTurnTime[k]; !ok {
			w.idx.WorkTurnTime[k] = c.when
			// Every commit folded so far is newer in the journal than
			// this turn; any operator one among them sits above it.
			_, touched := w.idx.LastOperatorActivity[c.runKey()]
			w.idx.OperatorSinceTurn[k] = touched
		}
	}
	// Advance markers share the work-turn keying; their own kind
	// keeps them in their own map, mirroring LatestAdvanceSHA's grep.
	if c.kind == trailers.KindAdvance {
		if _, ok := w.idx.AdvanceTime[k]; !ok {
			w.idx.AdvanceTime[k] = c.when
		}
	}
}

// finish collapses the per-(project,day) slug sets to distinct-run
// counts: the per-project map keeps each project's own window, and the
// global map sums them — so two projects sharing a slug on one day
// count as two distinct runs globally, one in each project.
func (w *journalWalk) finish() *JournalIndex {
	idx := w.idx
	for key, event := range w.legacyChoreOpens {
		if _, typed := idx.ChoreOpens[key]; !typed {
			idx.ChoreOpens[key] = event
		}
	}
	idx.DailyRunCount = make(map[string]int)
	idx.DailyRunCountByProject = make(map[string]map[string]int, len(w.dailyProjSlugs))
	for proj, byDay := range w.dailyProjSlugs {
		perProject := make(map[string]int, len(byDay))
		for day, set := range byDay {
			perProject[day] = len(set)
			idx.DailyRunCount[day] += len(set)
		}
		idx.DailyRunCountByProject[proj] = perProject
	}
	return idx
}

// LastFileActivity returns the committer time of the most recent commit
// that touched relPath (relative to root), or the zero time if the
// path has no git history. Scoped by path rather than by MoE-Run
// trailer, but otherwise mirrors LastActivity.
func LastFileActivity(root, relPath string) (time.Time, error) {
	out, err := git.Output(root,
		"log", "-1",
		"--format=%ct",
		"--", relPath,
	)
	if err != nil {
		return time.Time{}, fmt.Errorf("run: git log: %w", err)
	}
	line := strings.TrimSpace(out)
	if line == "" {
		return time.Time{}, nil
	}
	epoch, err := strconv.ParseInt(line, 10, 64)
	if err != nil {
		return time.Time{}, fmt.Errorf("run: parse %%ct %q: %w", line, err)
	}
	return time.Unix(epoch, 0).UTC(), nil
}

// nextFreeDatedID resolves an IDBase collision to base-YYYY-MM-DD. If
// that's already taken (two promotes of the same idea-slug in one day),
// it walks base-YYYY-MM-DD-2, base-YYYY-MM-DD-3, … Dates use the
// operator's local zone so the slug flips around the calendar the
// operator reads. Tests that pin a fixed instant near UTC midnight must
// construct it in time.Local (or the desired zone), not time.UTC, or
// the assertion will drift in CI runners whose zone flips the date.
func nextFreeDatedID(root, projectID, base string, now time.Time) (string, error) {
	dated := base + "-" + now.Local().Format("2006-01-02")
	taken, err := SlugTaken(root, projectID, dated)
	if err != nil {
		return "", err
	}
	if !taken {
		return dated, nil
	}
	for n := 2; ; n++ {
		candidate := fmt.Sprintf("%s-%d", dated, n)
		taken, err := SlugTaken(root, projectID, candidate)
		if err != nil {
			return "", err
		}
		if !taken {
			return candidate, nil
		}
	}
}

// NextFreeID walks base, base-2, base-3, … until it finds a slug that
// isn't taken — see SlugTaken for what "taken" means. The base itself
// is never returned; the caller has already checked it. A trailing -N
// is stripped before counting so a collision on fix-timeout-2 continues
// to -3 rather than producing fix-timeout-2-2.
//
// Exported alongside SlugTaken so pre-flighting verbs can suggest the
// same disambiguated slug New itself would suggest on collision.
func NextFreeID(root, projectID, base string) (string, error) {
	base = strings.TrimRight(base, "-")
	if i := strings.LastIndex(base, "-"); i >= 0 {
		tail := base[i+1:]
		if _, err := strconv.Atoi(tail); err == nil {
			base = base[:i]
		}
	}
	for n := 2; ; n++ {
		candidate := fmt.Sprintf("%s-%d", base, n)
		taken, err := SlugTaken(root, projectID, candidate)
		if err != nil {
			return "", err
		}
		if !taken {
			return candidate, nil
		}
	}
}

// SlugTaken reports whether (projectID, slug) is usable for a new run.
// "Taken" means either the run dir already exists on disk OR main
// carries a commit with `MoE-Project: <p>` and `MoE-Run: <slug>`
// trailers. The history check is load-bearing: runs/<slug> is a flat
// namespace, so reusing a deleted run's slug reintroduces its old work
// turns into a fresh run's stage-satisfaction check.
//
// Exported so verbs that pop an editor before run.New (idea new's
// $EDITOR session is a multi-minute window) can pre-flight the slug
// and refuse before any operator effort goes into the tempfile.
func SlugTaken(root, projectID, slug string) (bool, error) {
	if _, err := os.Stat(filepath.Join(root, Dir(projectID, slug))); err == nil {
		return true, nil
	} else if !errors.Is(err, os.ErrNotExist) {
		return false, fmt.Errorf("run: stat %s: %w", Dir(projectID, slug), err)
	}
	out, err := git.Output(root,
		"log", "-1",
		"--all-match",
		"--grep", trailers.GrepPattern("MoE-Project", projectID),
		"--grep", trailers.GrepPattern("MoE-Run", slug),
		"--format=%H",
	)
	if err != nil {
		return false, fmt.Errorf("run: git log: %w", err)
	}
	return strings.TrimSpace(out) != "", nil
}

// ErrDirtyWorkingTree signals that local journal changes prevent a write.
var ErrDirtyWorkingTree = errors.New("working tree has uncommitted changes; commit or stash first")

// WorkingTreeDirty is the precondition New checks before it commits;
// other commit-on-create entry points (e.g. `moe idea add`) use it to
// refuse to ride a stray edit on their commit.
//
// Untracked files never count as dirty: every commit these guards front
// stages its own paths, so a file outside the index can't ride along.
// Counting them made the guard unreachable inside an agent sandbox,
// which always carries untracked `.claude/` and `.mcp.json` mounts.
func WorkingTreeDirty(root string) (bool, error) {
	entries, err := git.Status(root)
	if err != nil {
		return false, fmt.Errorf("run: git status: %w", err)
	}
	for _, e := range entries {
		if !e.Untracked() {
			return true, nil
		}
	}
	return false, nil
}

func writeJSON(path string, v any) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	b, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	b = append(b, '\n')
	return os.WriteFile(path, b, 0o644)
}

// CIRepairAttempt is the durable journal claim made before a PR repair starts.
type CIRepairAttempt struct {
	ID       string `json:"id,omitempty"` // Stable across journal rebases.
	PR       string `json:"pr"`
	Head     string `json:"head"`
	InputIDs []int  `json:"input_ids,omitempty"`
	// Note marks a claim made with no actionable failure: it spends its
	// note IDs alone.
	Note    bool `json:"note,omitempty"`
	Bounded bool `json:"bounded,omitempty"` // Uses the PR-scoped retry policy.
	// ClaimedAt is the claim's UTC time. Claims without one use their
	// commit time.
	ClaimedAt time.Time `json:"claimed_at,omitzero"`
	Revision  string    `json:"-"`
	// Settled reports a receipt for this claim. Park is its reason, empty
	// when the repair stopped without parking.
	Settled bool   `json:"-"`
	Park    string `json:"-"`
}

// CIRepairPark settles an exact claim. A reason parks it for operator
// recovery. An empty reason releases it to the ordinary holds and backoff.
type CIRepairPark struct {
	Claim  string `json:"claim"` // Claim ID, or commit revision in older receipts.
	Reason string `json:"reason,omitempty"`
}
