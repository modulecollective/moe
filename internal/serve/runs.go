package serve

import (
	"crypto/sha256"
	"errors"
	"fmt"
	"html/template"
	"io/fs"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/modulecollective/moe/internal/atomicfile"
	"github.com/modulecollective/moe/internal/dash"
	"github.com/modulecollective/moe/internal/git"
	"github.com/modulecollective/moe/internal/input"
	"github.com/modulecollective/moe/internal/project"
	"github.com/modulecollective/moe/internal/refusal"
	"github.com/modulecollective/moe/internal/run"
	"github.com/modulecollective/moe/internal/runopen"
	"github.com/modulecollective/moe/internal/runowner"
	"github.com/modulecollective/moe/internal/session"
)

// slugPattern is the kebab-case shape `moe sdlc new` accepts. Mirrors
// the validation moe does itself so a bad slug fails at the form rather
// than at the open. Lowercase letters, digits, and hyphens; must start
// with a letter or digit.
var slugPattern = regexp.MustCompile(`^[a-z0-9][a-z0-9-]*$`)

// splitID parses the single `project/slug` field the New run form
// takes into its two halves, mirroring the CLI's splitProjectRun
// (internal/cli/args.go): cut on the first slash, reject either half
// empty. Kept local rather than shared because internal/cli imports
// internal/serve, so serve can't import the original back without a
// cycle — the two are meant to stay in sync by eye.
func splitID(id string) (project, slug string, err error) {
	project, slug, ok := strings.Cut(id, "/")
	if !ok || project == "" || slug == "" {
		return "", "", errors.New("expected `project/slug`")
	}
	return project, slug, nil
}

// runVM backs the per-run page (GET /run/{project}/{slug}) from
// journal and disk state.
type runVM struct {
	Project string
	Slug    string
	// RunStatus is the live status block and its control forms.
	RunStatus runStatusVM
	// Parts is the header's status line, composed by statusParts from the
	// run's dash row exactly as the board's ACTIVE row is, with the state
	// word always present. Without a row (the run classified into
	// BucketNone, or no GatherRunRow callback wired) it carries the status
	// and the workflow alone.
	Parts statusPartsVM
	// RowNote is what the dash row says beyond the parts: an ACTIVE row's
	// Detail (PR number, close hint), any other row's Note.
	RowNote template.HTML
	// Status is the run's live status in the status display's words.
	Status statusVM
	// NextStage is the run's bare next-stage name (row.Stage), or "" when
	// there's no next stage / no row. The advance mark keys off it,
	// rendering only when the next stage is markable (see
	// composeRunActions).
	NextStage   string
	CanvasLinks []canvasLink
	// Provenance is the run's origin story, root first: the actor or run
	// it descends from, then a step per hop down the spawn chain — by
	// whom, under what consent — ending at this run. Empty when no
	// callback is wired or the walk failed; the section then doesn't
	// render.
	Provenance []ProvHop
	// Slots is the run's action bar (actionbar.go): a fixed set per kind.
	Slots []slotVM
	// Actions groups Slots for a staged run's header; nil renders Slots
	// as a flat bar (an intent).
	Actions *runActionsVM
	// Inputs is the run's human-input history: every question it put to
	// the operator, the answers, and the choice buttons for the one still
	// open. Zero value renders no section, which is nearly every run.
	Inputs runInputsVM
	// Followups are the runs this run filed, each linked with its
	// current status. Empty renders no section.
	Followups []RunFollowup
	// Work is the work linked to an intent, grouped by state. Empty on
	// every other run, and on an intent nothing serves yet.
	Work []intentWorkGroupVM
	// Reaped is the heartbeat reap's tombstone, rendered. Nil for nearly
	// every run: it is set only between an unfinished turn's reap and the next
	// session start on the run clearing it.
	Reaped *reapedVM
}

// reapedVM is the warning line a tombstoned run carries above its meta:
// which stage was unfinished, when it was reaped, and how to read the evidence.
type reapedVM struct {
	Doc        string
	At         string
	Tip        string
	Ago        string
	LogCommand string
}

// RunFollowup is one run a run filed: its open commit carries
// MoE-From-Run naming the run. Title is the canvas's first heading, or
// the slug when it has none; URL and Status are empty when the filing is
// no longer on disk.
type RunFollowup struct {
	Ref    string // <project>/<slug>
	Title  string
	URL    string
	Status string
}

// reapedNotice renders md.Reaped for the run page, or nil when the run
// carries no tombstone — which is nearly always. An unparseable
// timestamp still renders: the sha is the part that has to reach the
// operator, and dropping the whole notice over a bad clock field would
// lose exactly what the note exists to preserve.
func reapedNotice(md *run.Metadata, now time.Time) *reapedVM {
	if md == nil || md.Reaped == nil {
		return nil
	}
	vm := &reapedVM{
		Doc: md.Reaped.Doc, At: md.Reaped.At, Tip: git.ShortSHA(md.Reaped.Tip),
		LogCommand: fmt.Sprintf("moe %s log %s/%s %s", md.Workflow, md.Project, md.ID, md.Reaped.Doc),
	}
	if t, err := time.Parse(time.RFC3339, md.Reaped.At); err == nil {
		vm.Ago = dash.HumanAgo(now, t)
	}
	return vm
}

// runFollowups resolves the runs the run filed. No callback wired, or
// an error, yields none: the section is enrichment and must never break
// the page.
func (s *server) runFollowups(projectID, slug string) []RunFollowup {
	if s.opts.RunFollowups == nil {
		return nil
	}
	out, err := s.opts.RunFollowups(projectID, slug)
	if err != nil {
		s.logf("run followups %s/%s: %v", projectID, slug, err)
		return nil
	}
	return out
}

// canvasLink is one stage's canvas on the per-run page: a card carrying
// the stage link, its files and gates, and the canvas's opening prose.
type canvasLink struct {
	Stage             string
	URL               string // /run/<p>/<r>/canvas/<stage>
	ModTime, ModTitle string // relTime
	// Transcripts are the per-agent transcript links for this stage (one
	// per backend thread on disk), rendered beside the canvas link.
	Transcripts []transcriptLink
	// Files are the stage's canvas files with their gates; Lede is the
	// opening prose. The canvas itself is read on its own page, the one
	// place it is read and commented on. Both are empty when the read
	// failed after the canvas was found, which degrades the card to its
	// links rather than failing the page.
	Files    []canvasFileSummary
	Lede     string
	Comments commentCounts
	// Diff is the run's diff, on the card of the stage that writes the
	// run's code; nil elsewhere.
	Diff *diffCardVM
	// Current marks the ladder-last canvas that exists: the stage the run
	// is at or just left. An early card takes it only once its stage is
	// next (markNextEarly).
	Current bool
	// early marks the card of the stage that writes the run's code, shown
	// before it has a canvas for the files earlier gates nominate
	// (earlyDiffLink). It carries no canvas links, time or transcripts.
	early bool
}

type transcriptLink struct {
	Agent string // "claude" | "codex"
	URL   string // /run/<p>/<r>/transcript/<stage>?agent=<agent>
}

// ProvHop is one line of the per-run provenance section: a single claim
// about how some run came to be, already resolved to display strings so
// serve does no journal reading of its own. The cli side builds these
// (it owns the journal index and the canvas reader) and hands them
// over through Options.RunProvenance.
//
// The rendered shape is "<Subject> <Verb> <Object>". Hops come root
// first and the page draws every one after the first with a leading
// arrow, so all but the first carry an empty Subject: it is always the
// hop above, and the arrow already says so.
type ProvHop struct {
	// Subject is who the story starts from — "operator", or the run (or
	// old idea) the chain descends from, qualified "<project>/<slug>". Set on
	// the first hop only.
	Subject    string
	SubjectURL string
	// Verb is the relationship prose, read downward: "opened", "spawned",
	// "promoted to", "reopened as", "shipped by" — plus "opened by
	// operator" for the one-line story that needs no chain.
	Verb string
	// Object is what the verb points at, qualified; "this run" (unlinked)
	// on the hop that lands on the page's own run, and empty for terminal
	// verbs that name nobody ("opened by operator").
	Object    string
	ObjectURL string
	// Agent marks the hop as the machine's doing, and Consent is the ride
	// level it acted under. Consent can be set while Agent is false only
	// if a writer regresses; readers treat Agent as the marker and
	// Consent as its detail. Empty Consent means unrecorded — the hop
	// renders no consent word rather than guessing one.
	Agent   bool
	Consent string
}

// gatherProvenance reads the run's origin story. A missing callback or a
// gather error yields nothing and logs, matching fillRunRow: provenance
// is enrichment, and a page without it is still the page.
func (s *server) gatherProvenance(projectID, slug string) []ProvHop {
	if s.opts.RunProvenance == nil {
		return nil
	}
	hops, err := s.opts.RunProvenance(projectID, slug)
	if err != nil {
		s.logf("provenance %s/%s: %v", projectID, slug, err)
		return nil
	}
	return hops
}

// loadRunOr404 loads a run's metadata for a handler whose only job on
// failure is to say so: a missing run is a 404, anything else a logged
// 500. verb prefixes both the 500 body and the log line ("close",
// "edit form", …). ok is false when the response has already been
// written, so callers just return.
//
// Deliberately not used by the post-mutation error switches
// (closeCaptureRun, handleCaptureReopen, handleCaptureEditSubmit): those
// map errors out of a mutation call and have conflict cases of their
// own, which this would have to grow knobs for.
func (s *server) loadRunOr404(w http.ResponseWriter, projectID, slug, verb string) (*run.Metadata, bool) {
	id := projectID + "/" + slug
	md, err := run.Load(s.opts.Root, projectID, slug)
	if err != nil {
		if errors.Is(err, run.ErrRunNotFound) {
			http.Error(w, "no such run: "+id, http.StatusNotFound)
			return nil, false
		}
		s.logf("%s %s: load: %v", verb, id, err)
		http.Error(w, verb+": "+err.Error(), http.StatusInternalServerError)
		return nil, false
	}
	return md, true
}

func (s *server) handleRunPage(w http.ResponseWriter, r *http.Request) {
	projectID := r.PathValue("project")
	slug := r.PathValue("slug")
	id := projectID + "/" + slug

	vm, err := s.buildRunVM(projectID, slug)
	if err != nil {
		if errors.Is(err, run.ErrRunNotFound) {
			http.Error(w, "no such run: "+id, http.StatusNotFound)
			return
		}
		s.logf("run page: %v", err)
		http.Error(w, "run page: "+err.Error(), http.StatusInternalServerError)
		return
	}
	s.renderPage(w, r, "run.html", pageMeta{Title: projectID + "/" + slug, Current: "project:" + projectID, Crumbs: projectCrumbs(projectID, crumb{Label: slug})}, vm)
}

const closeRunRoute = "POST /run/{project}/{slug}/close"

// handleClose closes a run from the per-run page. It loads the run's
// metadata and dispatches by workflow: an intent flips closed
// in-process via runopen.CloseCapture (no sandbox);
// everything else
// routes through the CloseRun callback, which dispatches the full cli
// close pipeline by the run's own workflow.
// One route, one guard set, regardless of run kind — a stale or
// replayed POST hits the same refusals.
func (s *server) handleClose(w http.ResponseWriter, r *http.Request) {
	projectID := r.PathValue("project")
	slug := r.PathValue("slug")
	id := projectID + "/" + slug

	md, ok := s.loadRunOr404(w, projectID, slug, "close")
	if !ok {
		return
	}

	if dash.IsCapture(md.Workflow) {
		s.closeCaptureRun(w, r, projectID, slug, id, md.Workflow)
		return
	}
	s.closeWorkflowRun(w, r, projectID, slug, id)
}

func (s *server) closeCaptureRun(w http.ResponseWriter, r *http.Request, projectID, slug, id, workflow string) {
	err := s.journalWrite(func() error { return runopen.CloseCapture(s.opts.Root, projectID, slug) })
	if err != nil {
		switch {
		case errors.Is(err, run.ErrRunNotFound):
			http.Error(w, "no such run: "+id, http.StatusNotFound)
		case isSessionConflict(err):
			http.Error(w, "close: "+err.Error(), http.StatusConflict)
		case errors.Is(err, runopen.ErrNotCapture):
			http.Error(w, "run "+id+" is not a closable "+workflow, http.StatusConflict)
		default:
			s.logf("close %s %s: %v", workflow, id, err)
			http.Error(w, "close "+workflow+": "+err.Error(), http.StatusInternalServerError)
		}
		return
	}
	http.Redirect(w, r, "/run/"+projectID+"/"+slug, http.StatusSeeOther)
}

// closeWorkflowRun delegates non-capture close validation to CloseRun's
// registered workflow pipeline. State refusals and other failures surface
// through the callback's error, including unresolved session reservations.
func (s *server) closeWorkflowRun(w http.ResponseWriter, r *http.Request, projectID, slug, id string) {
	if s.opts.CloseRun == nil {
		http.Error(w, "close not configured (Options.CloseRun is nil)", http.StatusInternalServerError)
		return
	}
	if err := s.opts.CloseRun(projectID, slug, s.journalWrite); err != nil {
		if _, ok := errors.AsType[*runopen.NotClosableError](err); ok || isSessionConflict(err) {
			http.Error(w, "close: "+err.Error(), http.StatusConflict)
			return
		}
		s.logf("close run %s: %v", id, err)
		http.Error(w, "close: "+err.Error(), http.StatusInternalServerError)
		return
	}
	http.Redirect(w, r, "/run/"+projectID+"/"+slug, http.StatusSeeOther)
}

// handleReopen is the run page's Reopen, dispatched by the stored
// workflow. An intent flips back in place (handleCaptureReopen). A closed
// or merged staged run whose workflow declares reopen gets a fresh parked
// successor through the ReopenRun callback, and the response redirects to
// that successor; the prior run is left as it was and nothing starts.
func (s *server) handleReopen(w http.ResponseWriter, r *http.Request) {
	projectID := r.PathValue("project")
	slug := r.PathValue("slug")
	id := projectID + "/" + slug

	md, ok := s.loadRunOr404(w, projectID, slug, "reopen")
	if !ok {
		return
	}
	if dash.IsCapture(md.Workflow) {
		s.handleCaptureReopen(w, r, projectID, slug)
		return
	}
	if !s.reopenable(md) {
		http.Error(w, "reopen: run "+id+" cannot be reopened here", http.StatusConflict)
		return
	}
	if err := r.ParseForm(); err != nil {
		http.Error(w, "bad form: "+err.Error(), http.StatusBadRequest)
		return
	}
	next, err := s.opts.ReopenRun(projectID, slug, r.PostFormValue(reopenRevisionField))
	switch {
	case err == nil:
	case errors.Is(err, run.ErrRunNotFound):
		http.Error(w, "no such run: "+id, http.StatusNotFound)
		return
	case errors.Is(err, runopen.ErrReopenStale):
		http.Error(w, "reopen: "+id+" was reopened or changed since this page loaded. Reload it to see the successor; reopen again from the fresh page if you still mean to.", http.StatusConflict)
		return
	case refusal.Is(err):
		http.Error(w, "reopen: "+err.Error(), http.StatusConflict)
		return
	default:
		s.logf("reopen %s: %v", id, err)
		http.Error(w, "reopen: "+err.Error(), http.StatusInternalServerError)
		return
	}
	http.Redirect(w, r, "/run/"+next.Project+"/"+next.ID, http.StatusSeeOther)
}

// handleCaptureReopen reopens a closed intent with its CLI verb's
// guards.
func (s *server) handleCaptureReopen(w http.ResponseWriter, r *http.Request, projectID, slug string) {
	id := projectID + "/" + slug

	if err := runopen.ReopenIntent(s.opts.Root, projectID, slug); err != nil {
		switch {
		case errors.Is(err, run.ErrRunNotFound):
			http.Error(w, "no such run: "+id, http.StatusNotFound)
		case errors.Is(err, runopen.ErrNotReopenableIntent):
			http.Error(w, "reopen intent: "+err.Error(), http.StatusConflict)
		default:
			s.logf("reopen intent %s: %v", id, err)
			http.Error(w, "reopen intent: "+err.Error(), http.StatusInternalServerError)
		}
		return
	}
	http.Redirect(w, r, "/run/"+projectID+"/"+slug, http.StatusSeeOther)
}

// handleAdvance marks the run's current stage advanced: the operator
// read the canvas and approves, so the run's next pickup starts at the
// successor stage instead of re-opening this one. Journal-only — an
// empty marker commit and a push, no agent, no child — which is why it
// carries no dynamic-mode gate. The mark is one of the shapes a kick
// already admits, and the commit moves the journal, so the next
// heartbeat tick rides it.
//
// The action bar's Advance slot on the per-run page posts here.
// Everything is re-derived server-side; the button is never trusted.
func (s *server) handleAdvance(w http.ResponseWriter, r *http.Request) {
	projectID := r.PathValue("project")
	slug := r.PathValue("slug")
	id := projectID + "/" + slug

	switch err := runopen.MarkAdvanced(s.opts.Root, projectID, slug, "", runopen.AdvanceOptions{
		Validate: func(md *run.Metadata) (string, error) { return s.markableStage(projectID, slug, md) },
	}); {
	case err == nil:
	case errors.Is(err, run.ErrRunNotFound):
		http.Error(w, "no such run: "+id, http.StatusNotFound)
		return
	case errors.Is(err, runopen.ErrNotAdvanceable), isSessionConflict(err):
		http.Error(w, "advance: "+err.Error(), http.StatusConflict)
		return
	default:
		s.logf("advance %s: %v", id, err)
		http.Error(w, "advance: "+err.Error(), http.StatusInternalServerError)
		return
	}
	http.Redirect(w, r, "/run/"+projectID+"/"+slug, http.StatusSeeOther)
}

// markableStage re-derives which stage an advance mark would land on and
// refuses when the answer isn't one the web may mark. Shared by the
// route and the action bar: whatever the page offers, the POST re-asks.
//
// The stage is the run's own next stage — the one it is parked at, which
// for a "worked, not advanced" run is the stage whose canvas the
// operator just read. It must be in the workflow's declared set, which
// is what keeps push out: sdlc excludes it, and a marker on push would
// satisfy the ladder without anything ever being pushed.
func (s *server) markableStage(projectID, slug string, md *run.Metadata) (string, error) {
	id := projectID + "/" + slug
	if s.opts.WorkflowUI == nil {
		return "", errors.New("advance not configured (Options.WorkflowUI is nil)")
	}
	ui, ok := s.opts.WorkflowUI(md.Workflow)
	if !ok {
		return "", fmt.Errorf("%w: workflow %s does not advance from serve", runopen.ErrNotAdvanceable, md.Workflow)
	}
	stage, err := s.nextStage(projectID, slug)
	if err != nil {
		return "", err
	}
	if !slices.Contains(ui.Stages, stage) {
		return "", fmt.Errorf("%w: run %s has no markable stage (next=%s)", runopen.ErrNotAdvanceable, id, strconv.Quote(stage))
	}
	if s.opts.CheckStageGate != nil {
		ok, err := s.opts.CheckStageGate(md, stage)
		if err != nil {
			return "", err
		}
		if !ok {
			return "", fmt.Errorf("%w: run %s: stage %s gate not satisfied", runopen.ErrNotAdvanceable, id, stage)
		}
	}
	return stage, nil
}

// isSessionConflict reports an occupied run: an unresolved session, or a
// live invocation holding the run guard (an open stage or an unanswered
// prompt). Both are 409s — the run is fine, someone is inside it.
func isSessionConflict(err error) bool {
	_, ok := errors.AsType[*session.UnresolvedError](err)
	return ok || runowner.IsBusy(err)
}

// nextStage re-derives a run's bare next-stage name through the
// GatherRunRow callback (the same lookup fillRunRow uses for the
// dash-row meta). Returns "" when no callback is wired or the row
// gathered as not-found / filtered — callers treat "" as "no
// advanceable stage" and refuse.
func (s *server) nextStage(projectID, slug string) (string, error) {
	if s.opts.GatherRunRow == nil {
		return "", nil
	}
	row, ok, err := s.opts.GatherRunRow(projectID, slug)
	if err != nil {
		return "", err
	}
	if !ok {
		return "", nil
	}
	return row.Stage, nil
}

// stageWorked reports whether a stage has a committed work turn — the
// half of stageProgress's advance rule a marker can't supply itself.
// A read failure reads as "no": offering a mark the route would refuse
// is worse than not offering it, and the CLI's chain prompt is still
// there.
func (s *server) stageWorked(projectID, slug, stage string) bool {
	sha, _, err := run.LatestWorkTurnSHA(s.opts.Root, projectID, slug, stage)
	if err != nil {
		s.logf("advance slot %s/%s: work turn for %s: %v", projectID, slug, stage, err)
		return false
	}
	return sha != ""
}

// stageGateOK reports whether a stage's satisfiability gate passes —
// the other half stageProgress wants, and the half a stage can fail
// while still having a work turn (a review canvas committed with its
// gate fence blocked). Same log-and-false rule as stageWorked: a read
// failure reads as "no", because offering a mark the ladder would
// ignore is worse than not offering it.
//
// Gate-less stages (build) report true, so the only canvas read
// this adds is on stages that registered one.
func (s *server) stageGateOK(projectID, slug, stage string, md *run.Metadata) bool {
	if s.opts.CheckStageGate == nil {
		return true
	}
	ok, err := s.opts.CheckStageGate(md, stage)
	if err != nil {
		s.logf("advance slot %s/%s: gate for %s: %v", projectID, slug, stage, err)
		return false
	}
	return ok
}

// buildRunVM constructs the per-run page from journal and disk state.
func (s *server) buildRunVM(projectID, slug string) (runVM, error) {
	md, err := run.Load(s.opts.Root, projectID, slug)
	if err != nil {
		return runVM{}, err
	}
	now := time.Now()
	vm := runVM{
		Project:     projectID,
		Slug:        slug,
		CanvasLinks: s.canvasLinks(md, now),
		Followups:   s.runFollowups(projectID, slug),
		Inputs:      s.gatherRunInputs(projectID, slug, md),
		Reaped:      reapedNotice(md, now),
	}
	s.attachDiff(&vm, projectID, slug)
	row, hasRow := s.fillRunRow(&vm, projectID, slug)
	markNextEarly(vm.CanvasLinks, vm.NextStage)
	vm.Provenance = s.gatherProvenance(projectID, slug)
	vm.RunStatus = s.runStatusVM(projectID, slug)
	vm.Slots = s.runSlots(projectID, slug, vm.NextStage, md, vm.RunStatus)
	if !dash.IsCapture(md.Workflow) && len(vm.Slots) > 0 {
		vm.Actions = groupRunActions(vm.Slots)
	}
	vm.Status = displayStatus(md.Status)
	if c := vm.RunStatus.Control; c != nil && c.Summary != "" {
		vm.Status = displayStatus(c.Summary)
	}
	if !hasRow {
		row = dash.Row{Workflow: md.Workflow}
	}
	if c := vm.RunStatus.Control; c != nil {
		row.Driver, row.LiveStage, row.Stopped = c.Driver, c.LiveStage, c.Stopped
		row.StageBlocked = row.StageBlocked || c.StageBlocked
	}
	vm.Parts = runParts(now, row, vm.Status, md.Workflow)
	if md.Workflow == dash.IntentWorkflow {
		vm.Work = s.intentWork(now, projectID+"/"+slug)
	}
	return vm, nil
}

// runParts is a run's status line outside the board's own rows: its dash
// row's parts, or a bare row's when the board has none, with the stage
// falling back to the workflow when the row names no stage.
func runParts(now time.Time, row dash.Row, st statusVM, workflow string) statusPartsVM {
	p := statusParts(now, row, st)
	if p.Stage == "" {
		p.Stage = workflow
	}
	return p
}

// intentWorkGroupVM is one state's slice of an intent's linked work.
type intentWorkGroupVM struct {
	Name string
	Rows []dashRowVM
}

// intentWork lists the runs whose run.json links them to the intent key,
// live first, then landed, then the rest. Each renders as its board row;
// a run the board has no row for gets the run page header's parts over a
// bare row. A scan failure logs and renders no list: the page is still
// worth showing.
func (s *server) intentWork(now time.Time, key string) []intentWorkGroupVM {
	mds, err := run.Scan(s.opts.Root)
	if err != nil {
		s.logf("intent work %s: %v", key, err)
		return nil
	}
	board := map[string]dash.Row{}
	for _, r := range s.boardSnapshot(now).rows {
		k := r.Project + "/" + r.Run
		if _, seen := board[k]; !seen && r.Bucket != dash.BucketChores {
			board[k] = r
		}
	}
	groups := []intentWorkGroupVM{{Name: "live"}, {Name: "landed"}, {Name: "other"}}
	for _, md := range mds {
		if md.Intent != key {
			continue
		}
		g := 2
		switch md.Status {
		case run.StatusInProgress, run.StatusPushed:
			g = 0
		case run.StatusMerged:
			g = 1
		}
		var vm dashRowVM
		if row, ok := board[md.Project+"/"+md.ID]; ok {
			vm = newDashRowVM(now, row)
		} else {
			bare := dash.Row{Project: md.Project, Run: md.ID, Workflow: md.Workflow}
			vm = dashRowVM{Project: md.Project, Run: md.ID, URL: rowURL(bare),
				Parts: runParts(now, bare, displayStatus(md.Status), md.Workflow)}
		}
		groups[g].Rows = append(groups[g].Rows, vm)
	}
	var out []intentWorkGroupVM
	for _, g := range groups {
		if len(g.Rows) > 0 {
			slices.SortFunc(g.Rows, func(a, b dashRowVM) int {
				return strings.Compare(a.Project+"/"+a.Run, b.Project+"/"+b.Run)
			})
			out = append(out, g)
		}
	}
	return out
}

// fillRunRow looks up the run's dash row and populates RowNote and
// NextStage from it. Errors are swallowed (logged) so a row-gather
// hiccup never breaks the per-run page; ok is false when there is no
// row, and the header then shows the run status alone.
func (s *server) fillRunRow(vm *runVM, projectID, slug string) (dash.Row, bool) {
	if s.opts.GatherRunRow == nil {
		return dash.Row{}, false
	}
	row, ok, err := s.opts.GatherRunRow(projectID, slug)
	if err != nil {
		s.logf("run row gather %s/%s: %v", projectID, slug, err)
		return dash.Row{}, false
	}
	if !ok {
		return dash.Row{}, false
	}
	vm.RowNote = noteHTML(row.Note)
	if row.Bucket == dash.BucketActiveRuns || row.Bucket == dash.BucketBacklog {
		vm.RowNote = detailHTML(row)
	}
	vm.NextStage = row.Stage
	return row, true
}

// canvasLinks enumerates the run's stage canvas files (rendered in
// workflow ladder order) with their mtimes, gates and opening prose.
// Only stages whose canvas actually exists are surfaced. The ladder-last
// one is marked Current: the stage the run is at or just finished.
//
// Resolution routes through Options.CanvasCheckout — the same callback
// the canvas route and `moe sdlc cat` use — so an in-progress run
// whose canonical-root documents/ is empty still surfaces links to
// the live session's worktree copy. Before this, canvasLinks did its
// own `ReadDir` on the canonical docs dir; for in-progress runs that
// directory is empty (the agent edits live under .moe/worktrees/…),
// so no links were emitted and the canvas was effectively invisible
// on the run page.
//
// A nil CanvasCheckout or RunStages yields no links. `moe serve` wires
// both in cli/serve.go; tests that want canvas links must too. Note
// that the session-vs-canonical decision baked into CanvasCheckout
// depends on session.List finding worktrees under <Root>/.moe — i.e.
// serve must run from the bureaucracy root, not from inside a session
// worktree, or the live-edit branch silently falls back to canonical.
//
// One card stands in for a canvas that is absent: a run opened before
// every run carried a brief has no first-stage canvas, and while that
// stage is open to an edit (briefEditURL) its card links to the empty
// canvas page, where Edit brief is. Absence only — a canvas that failed to
// read keeps the ordinary card — and never a stage past the first.
//
// The stage that writes the run's code gets an early card the same way
// (earlyDiffLink): absent, on an in-progress run whose earlier gates
// nominate files to review, while its Diff has a comparison to read.
//
// Current marks the ladder-last ordinary card; markNextEarly moves it to
// an early card once the run row says that stage is next.
func (s *server) canvasLinks(md *run.Metadata, now time.Time) []canvasLink {
	if s.opts.CanvasCheckout == nil || s.opts.RunStages == nil {
		return nil
	}
	projectID, slug := md.Project, md.ID
	ladder, err := s.opts.RunStages(projectID, slug)
	if err != nil {
		return nil
	}
	out := make([]canvasLink, 0, len(ladder))
	artifacts := run.NewArtifactReader(s.opts.Root)
	var comments map[string]commentCounts
	if f, err := input.Load(s.opts.Root, projectID, slug); err == nil {
		comments = stageComments(f)
	}
	firstAbsent := false
	diffStage := s.diffStage(projectID, slug)
	// nominated is every path the gates read so far nominate for review,
	// from the canvases the Diff's Files list reads them from.
	nominated := map[string]bool{}
	for i, stage := range ladder {
		checkout, err := s.opts.CanvasCheckout(projectID, slug, stage)
		if err != nil {
			continue
		}
		// A stage with no canvas is skipped. Any other failure is a race
		// with a session commit (or a genuinely unreadable file): log it
		// and keep the card, so the reader still gets the stage link.
		files, err := run.ReadCanvasFiles(checkout, projectID, slug, stage)
		if errors.Is(err, fs.ErrNotExist) || (err == nil && len(files) == 0) {
			firstAbsent = firstAbsent || i == 0
			if stage == diffStage {
				if link, ok := s.earlyDiffLink(md, stage, len(nominated), comments[stage]); ok {
					out = append(out, link)
				}
			}
			continue
		}
		if err != nil {
			s.logf("run page canvas %s/%s/%s: %v", projectID, slug, stage, err)
		}
		link := canvasLink{
			Stage:       stage,
			URL:         "/run/" + projectID + "/" + slug + "/canvas/" + stage,
			Transcripts: s.transcriptLinks(artifacts, projectID, slug, stage),
			Comments:    comments[stage],
		}
		var mod time.Time
		for _, f := range files {
			if f.ModTime.After(mod) {
				mod = f.ModTime
			}
			gate := ""
			if s.opts.CanvasGate != nil {
				g := s.opts.CanvasGate(stage, f.Name, string(f.Body))
				gate = g.Status
				if nominates(md.Workflow, stage, f.Name) {
					for _, n := range g.ReviewFiles {
						nominated[n.Path] = true
					}
				}
			}
			fileURL := link.URL
			if f.Name != "" {
				fileURL += "/" + url.PathEscape(f.Name)
			}
			link.Files = append(link.Files, canvasFileSummary{Name: f.Name, Gate: gate, URL: fileURL})
			if link.Lede == "" {
				link.Lede = canvasLede(string(f.Body))
			}
		}
		if stage == dash.IntentDocID {
			if _, statusMod, err := run.ReadIntentStatus(checkout, projectID, slug); err == nil && statusMod.After(mod) {
				mod = statusMod
			}
		}
		link.ModTime, link.ModTitle = relTime(now, mod)
		out = append(out, link)
	}
	if firstAbsent && s.briefEditURL(md, ladder[0]) != "" {
		out = slices.Insert(out, 0, canvasLink{
			Stage: ladder[0], URL: "/run/" + projectID + "/" + slug + "/canvas/" + ladder[0],
			Lede: "No brief yet.", Comments: comments[ladder[0]],
		})
	}
	for i := len(out) - 1; i >= 0; i-- {
		if !out[i].early {
			out[i].Current = true
			break
		}
	}
	return out
}

// earlyDiffLink is the card of the stage that writes the run's code
// before that stage has a canvas: offered on an in-progress run once
// earlier gates nominate review paths and the stage's Diff has a
// comparison — the source tree's, or the one MoE kept — to read them
// against. Both its links open that Diff. A comments-only Diff (no
// source tree) or none at all offers no card.
func (s *server) earlyDiffLink(md *run.Metadata, stage string, review int, comments commentCounts) (canvasLink, bool) {
	if review == 0 || md.Status != run.StatusInProgress {
		return canvasLink{}, false
	}
	card := s.diffCard(md.Project, md.ID, stage)
	if card == nil || card.Note != "" {
		return canvasLink{}, false
	}
	card.Review = review
	return canvasLink{Stage: stage, URL: card.URL, Diff: card, Comments: comments, early: true}, true
}

// markNextEarly moves Current to an early card when the run row names its
// stage next: until then the stage before it keeps the highlight.
func markNextEarly(links []canvasLink, next string) {
	for i := range links {
		if links[i].early && links[i].Stage == next {
			for j := range links {
				links[j].Current = j == i
			}
			return
		}
	}
}

// briefEditURL is the Edit brief link for stage on md's run: the edit
// form, when md is a staged run whose editable canvas (editableDoc) is
// stage. Empty otherwise — an intent keeps its flat Edit, and a run past
// its first stage, reserved by a session or no longer in progress offers
// no edit.
func (s *server) briefEditURL(md *run.Metadata, stage string) string {
	if md == nil || dash.IsCapture(md.Workflow) {
		return ""
	}
	doc, err := s.editableDoc(md)
	if err != nil || doc != stage {
		return ""
	}
	return "/run/" + md.Project + "/" + md.ID + "/edit"
}

// attachDiff puts each Diff tab on its stage's card: build's,
// counting code comments with that stage's, and the shipping stage's once
// the run is merged. A run with no such card yet shows no diff on its run
// page.
//
// An early card arrives with its Diff already read (earlyDiffLink); its
// code comments are counted here, once, like any other.
func (s *server) attachDiff(vm *runVM, projectID, slug string) {
	for i := range vm.CanvasLinks {
		l := &vm.CanvasLinks[i]
		card := l.Diff
		if card == nil {
			card = s.diffCard(projectID, slug, l.Stage)
		}
		if card == nil {
			continue
		}
		l.Diff = card
		l.Comments.Total += card.Comments.Total
		l.Comments.Held += card.Comments.Held
		l.Comments.Waiting += card.Comments.Waiting
	}
}

// transcriptLinks returns the per-agent transcript links for a stage —
// one per backend thread present on the canonical path. Threads mirror
// there when a turn closes, so an in-progress stage mid-first-turn has
// none yet (accurate as of the last closed turn, same posture as the
// canvas route's live view). Chat runs are where this pays most: the
// chat canvas is only session markers, the transcript is the content.
func (s *server) transcriptLinks(artifacts *run.ArtifactReader, projectID, slug, stage string) []transcriptLink {
	var links []transcriptLink
	for _, agent := range []string{"claude", "codex"} {
		exists, err := artifacts.Exists(run.ThreadPathFor(agent, projectID, slug, stage))
		if err != nil {
			s.logf("transcript lookup: %v", err)
			continue
		}
		if !exists {
			continue
		}
		links = append(links, transcriptLink{
			Agent: agent,
			URL:   "/run/" + projectID + "/" + slug + "/transcript/" + stage + "?agent=" + agent,
		})
	}
	return links
}

// listProjectIDs returns the sorted set of registered project IDs, for
// the capture form (the New run door included) and requireKnownProject.
func (s *server) listProjectIDs() ([]string, error) {
	mds, warns, err := project.List(s.opts.Root)
	if err != nil {
		return nil, err
	}
	for _, w := range warns {
		s.logf("project list: skipping %s: %v", w.ID, w.Err)
	}
	projectIDs := make([]string, 0, len(mds))
	for _, md := range mds {
		projectIDs = append(projectIDs, md.ID)
	}
	sort.Strings(projectIDs)
	return projectIDs, nil
}

// requireKnownProject rejects a project id that isn't in the registered
// set, mirroring the CLI's requireProject (internal/cli/capture.go) so the
// web forms fail the same way the CLI does. The dropdown the forms used
// to carry made an unknown project unreachable; a free-text field
// doesn't, so the check moves server-side — catching it here yields a
// clean "unknown project" banner instead of leaking a downstream
// runopen.Open error.
func (s *server) requireKnownProject(projectID string) error {
	ids, err := s.listProjectIDs()
	if err != nil {
		return err
	}
	if !slices.Contains(ids, projectID) {
		return errors.New("unknown project: " + projectID)
	}
	return nil
}

// newCaptureVM backs the shared form behind New run and new intent.
// Projects are gathered from disk at request time; there are no
// workspace / agent dropdowns because opening starts no session. Kind is
// the door ("run" or "intent"), so the page's chrome, form action and
// submit verb follow the door the operator came in through — including
// on an error re-render.
type newCaptureVM struct {
	Projects    []string
	Kind        string
	ErrorBanner string
	// ID, Body echo the operator's submitted values back on an error
	// re-render so a validation failure doesn't wipe a typed-out capture.
	// ID is the raw `project/slug` text, echoed verbatim.
	ID   string
	Body string
}

func (s *server) handleNewCaptureForm(w http.ResponseWriter, r *http.Request, kind string) {
	vm, err := s.gatherNewCaptureVM(kind)
	if err != nil {
		s.logf("new-%s form gather: %v", kind, err)
		http.Error(w, "new-"+kind+" form: "+err.Error(), http.StatusInternalServerError)
		return
	}
	// ?project=<id> is a project hub's capture link: the name field
	// opens holding "<id>/" so only the slug is left to type. An unknown
	// project prefills nothing.
	if p := r.URL.Query().Get("project"); p != "" && slices.Contains(vm.Projects, p) {
		vm.ID = p + "/"
	}
	s.renderCaptureForm(w, r, vm)
}

func (s *server) renderCaptureForm(w http.ResponseWriter, r *http.Request, vm newCaptureVM) {
	meta := pageMeta{Title: "New run", Current: "new"}
	if vm.Kind == dash.IntentWorkflow {
		meta = pageMeta{Title: "New intent", Current: "board"}
	}
	s.renderPage(w, r, "new_capture.html", meta, vm)
}

// handleNewCaptureSubmit validates the form and opens a capture run
// in-process via runopen.Open. No PTY spawn — capture runs are a
// single canvas with no live agent — so the handler redirects straight
// to the per-run page once the open commit lands.
//
// Body is taken verbatim with CRLF normalised to LF (browsers send
// \r\n in textarea bodies; canvases live on disk as LF). An empty body
// falls back to "# {slug}\n" for an intent, matching `moe intent new`;
// a run's brief must pass runopen.CheckBrief, as `moe sdlc new` requires.
func (s *server) handleNewCaptureSubmit(w http.ResponseWriter, r *http.Request, kind, docID string) {
	if err := r.ParseForm(); err != nil {
		http.Error(w, "bad form: "+err.Error(), http.StatusBadRequest)
		return
	}
	id := strings.TrimSpace(r.FormValue("id"))
	body := formText(r, "body")
	// Echo the raw typed id and body on every error path so the operator
	// never loses a multi-line capture to a validation slip.
	fail := func(msg string) { s.renderCaptureFormError(w, r, kind, id, body, msg) }

	projectID, slug, err := splitID(id)
	if err != nil {
		fail(err.Error())
		return
	}
	if !slugPattern.MatchString(slug) {
		fail("slug: must be kebab-case (lowercase, digits, hyphens; start with letter/digit)")
		return
	}
	if err := s.requireKnownProject(projectID); err != nil {
		fail(err.Error())
		return
	}

	var md *run.Metadata
	if kind == newRunKind {
		if err := runopen.CheckBrief(slug, body); err != nil {
			fail(err.Error())
			return
		}
		if s.opts.OpenRun == nil {
			http.Error(w, "new run not configured (Options.OpenRun is nil)", http.StatusInternalServerError)
			return
		}
		md, err = s.opts.OpenRun(projectID, slug, body)
	} else {
		seed := body
		if seed == "" {
			seed = "# " + slug + "\n"
		}
		md, err = runopen.Open(s.opts.Root, projectID, run.Options{
			ID:       slug,
			Workflow: kind,
			SeedDocs: map[string]string{docID: seed},
		})
	}
	if err != nil {
		fail("open: " + err.Error())
		return
	}
	http.Redirect(w, r, "/run/"+md.Project+"/"+md.ID, http.StatusSeeOther)
}

// renderCaptureFormError re-renders the form at 422 with the banner.
// The kind rides through so a failed intent submit lands back on the
// intent form, not the New run one.
func (s *server) renderCaptureFormError(w http.ResponseWriter, r *http.Request, kind, id, body, msg string) {
	vm, err := s.gatherNewCaptureVM(kind)
	if err != nil {
		http.Error(w, msg+" (and form gather failed: "+err.Error()+")", http.StatusInternalServerError)
		return
	}
	vm.ErrorBanner = msg
	vm.ID = id
	vm.Body = body
	w.WriteHeader(http.StatusUnprocessableEntity)
	s.renderCaptureForm(w, r, vm)
}

func (s *server) gatherNewCaptureVM(kind string) (newCaptureVM, error) {
	projectIDs, err := s.listProjectIDs()
	if err != nil {
		return newCaptureVM{}, err
	}
	return newCaptureVM{Projects: projectIDs, Kind: kind}, nil
}

// editCaptureVM backs the edit page (GET /run/{p}/{s}/edit) for an
// intent and for a run's first-stage canvas while that stage is next.
// Body is the current canvas content (seeded into the textarea); a
// missing file falls back to empty and the operator can save into it.
// Revision is the canvas revision the form opened, so a save over someone
// else's lands as a refusal rather than a silent overwrite. Kind is the
// run's workflow, so the page's chrome says "edit intent" on an intent.
// ErrorBanner is populated on POST validation failure.
type editCaptureVM struct {
	Project     string
	Slug        string
	Kind        string
	Body        string
	Revision    string
	ErrorBanner string
}

// editableDoc is the document the edit form writes on md, under the
// conditions the edit writer re-checks under the lock: an in-progress
// intent's canvas, or a staged run's first-stage canvas while that stage
// has not advanced and no session reserves the run.
func (s *server) editableDoc(md *run.Metadata) (string, error) {
	if md.Status != run.StatusInProgress {
		return "", runopen.ErrNotCapture
	}
	if docID, ok := dash.CaptureDocID(md.Workflow); ok {
		return docID, nil
	}
	if s.opts.EditableCanvas == nil {
		return "", runopen.ErrNotCapture
	}
	docID, err := s.opts.EditableCanvas(md)
	if err != nil {
		return "", err
	}
	if err := session.RequireUnreserved(s.opts.Root, md.Project, md.ID); err != nil {
		return "", err
	}
	return docID, nil
}

// handleCaptureEditForm renders the textarea seeded with the canvas.
// 404 when the run is missing, 409 when its canvas is not open to an
// edit — the submit below re-derives both.
func (s *server) handleCaptureEditForm(w http.ResponseWriter, r *http.Request) {
	projectID := r.PathValue("project")
	slug := r.PathValue("slug")
	id := projectID + "/" + slug

	md, ok := s.loadRunOr404(w, projectID, slug, "edit form")
	if !ok {
		return
	}
	docID, err := s.editableDoc(md)
	if err != nil {
		http.Error(w, "run "+id+" is not editable here: "+err.Error(), http.StatusConflict)
		return
	}

	body, err := atomicfile.ReadRegularAt(s.opts.Root, run.ContentPath(projectID, slug, docID))
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		s.logf("edit form: read canvas %s/%s: %v", projectID, slug, err)
		http.Error(w, "edit form: "+err.Error(), http.StatusInternalServerError)
		return
	}
	s.renderCaptureEdit(w, r, editCaptureVM{
		Project:  projectID,
		Slug:     slug,
		Kind:     md.Workflow,
		Body:     string(body),
		Revision: fmt.Sprintf("%x", sha256.Sum256(body)),
	})
}

// handleCaptureEditSubmit writes the textarea body to the canvas through
// the one edit writer the CLI uses, against the revision the form
// opened. CRLF is normalised to LF (mirrors handleNewCaptureSubmit). A
// replayed POST landing on a run that has moved on is refused by the
// writer's own checks under the lock.
func (s *server) handleCaptureEditSubmit(w http.ResponseWriter, r *http.Request) {
	projectID := r.PathValue("project")
	slug := r.PathValue("slug")
	id := projectID + "/" + slug

	if err := r.ParseForm(); err != nil {
		http.Error(w, "bad form: "+err.Error(), http.StatusBadRequest)
		return
	}
	body := formText(r, "body")
	revision := r.FormValue("revision")

	err := runopen.EditCanvas(s.opts.Root, projectID, slug, runopen.Edit{
		Revision: revision, Body: body, FirstStage: s.opts.EditableCanvas,
	})
	switch {
	case errors.Is(err, run.ErrRunNotFound):
		http.Error(w, "no such run: "+id, http.StatusNotFound)
		return
	case errors.Is(err, runopen.ErrNotCapture):
		http.Error(w,
			"run "+id+" is not editable here",
			http.StatusConflict)
		return
	case isSessionConflict(err):
		http.Error(w, "edit: "+err.Error(), http.StatusConflict)
		return
	case errors.Is(err, runopen.ErrCaptureChanged):
		// The re-render keeps the revision the form opened, so saving
		// again is refused again: the operator reloads to see the change
		// rather than overwriting it unseen.
		s.renderCaptureEditError(w, r, projectID, slug, body, revision, http.StatusConflict,
			"The canvas changed since this form opened. Copy your text, then reload the form to see the change.")
		return
	case errors.Is(err, run.ErrNothingToCommit):
		// No-op edit — body matched on-disk content. Treat as success;
		// the operator wanted to land their text and it's there.
	case err != nil:
		s.renderCaptureEditError(w, r, projectID, slug, body, revision, http.StatusUnprocessableEntity, "edit: "+err.Error())
		return
	}
	http.Redirect(w, r, "/run/"+projectID+"/"+slug, http.StatusSeeOther)
}

// renderCaptureEditError re-renders the edit page at status with the
// operator's unsaved body, the revision the form opened, and a banner. It re-loads the run only for the Kind
// label — the happy path never pays for this — and leaves Kind empty
// if the load fails, which the template falls back on.
func (s *server) renderCaptureEditError(w http.ResponseWriter, r *http.Request, projectID, slug, body, revision string, status int, msg string) {
	kind := ""
	if md, err := run.Load(s.opts.Root, projectID, slug); err == nil {
		kind = md.Workflow
	}
	w.WriteHeader(status)
	s.renderCaptureEdit(w, r, editCaptureVM{
		Project:     projectID,
		Slug:        slug,
		Kind:        kind,
		Body:        body,
		Revision:    revision,
		ErrorBanner: msg,
	})
}

func (s *server) renderCaptureEdit(w http.ResponseWriter, r *http.Request, vm editCaptureVM) {
	s.renderPage(w, r, "edit_capture.html", pageMeta{Title: "Edit " + vm.Project + "/" + vm.Slug, Current: "project:" + vm.Project, Crumbs: projectCrumbs(vm.Project,
		crumb{Label: vm.Slug, Href: "/run/" + vm.Project + "/" + vm.Slug}, crumb{Label: "Edit"},
	)}, vm)
}
