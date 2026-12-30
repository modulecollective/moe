// Package serve provides moe's HTTP front-end: a small server the
// operator can reach from a phone over the Tailnet to glance at the
// dash, read canvases and transcripts, and hand the machine consent.
//
// Ordinary capture/control forms write journal commits. Explicit MoE messages
// instead enter a serial, serve-owned conversation whose named actions may hand
// coding work to the existing guarded run host. Options.Dynamic governs only
// automatic heartbeat rides; explicit requests work armed or unarmed.
//
// The selected host owns coding-job resources: a local PTY or a retained Rex
// block. Conversation inference runs separately in a bounded child. Reach is
// the security boundary for both journal steering and explicit conversation.
//
// Auth is network reach. The listener binds to 127.0.0.1 by default,
// so nothing off-box can reach it directly. Exposing it to the tailnet
// is the job of whatever sits in front — on the cloud-box that's a
// `tailscale serve` proxy at tailnet:443 → 127.0.0.1:4242, which is
// the thing that enforces "tailnet peers only." There is no token, no
// login form. Override with --addr to bind elsewhere (for example,
// --addr <tailnet-ip> on a kernel-mode tailscale host).
//
// Because reach is the only gate, motion is opt-in. Options.Dynamic
// (the --dynamic flag or a non-empty MOE_SERVE_DYNAMIC) arms the
// process, and it licenses exactly one thing: the resident heartbeat, a
// ticker that rides the next docket entry when the walk picks one. Running the armed process *is* the consent act —
// the legible replacement for installing a crontab. Stopping it
// retracts. Unarmed, every route still works; what the web wrote simply
// waits for a ride or interactive stage instead of the next tick. Explicit
// conversation requests are independent of this automatic-work consent.
//
// Under that switch the heartbeat starts only what the docket names, in
// order. Arming stays above it: an unarmed serve starts nothing, whatever
// the docket says.
// Journal pushing (pusher.go) does not start agents.
package serve

import (
	"context"
	"embed"
	"errors"
	"fmt"
	"html/template"
	"io"
	"io/fs"
	"net"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	projectactivity "github.com/modulecollective/moe/internal/activity"
	"github.com/modulecollective/moe/internal/chore"
	"github.com/modulecollective/moe/internal/conversation"
	"github.com/modulecollective/moe/internal/dash"
	"github.com/modulecollective/moe/internal/run"
	"github.com/modulecollective/moe/internal/runcontrol"
	"github.com/modulecollective/moe/internal/rundiff"
)

// DefaultPort is the listener port when --port isn't set.
const DefaultPort = 4242

// Options configures a server.
type Options struct {
	// ConversationWorker hosts one bounded child process per explicit message.
	// Admission is independent of Dynamic and the automatic-ride pause.
	ConversationWorker  conversation.Worker
	ConversationCatalog conversation.Catalog

	// Addr overrides the listener address. Accepts "host" or
	// "host:port". Empty means 127.0.0.1 with Port.
	Addr string

	// Port is the listener port. Ignored when Addr already includes
	// one. Defaults to DefaultPort.
	Port int

	// Root is the bureaucracy root (the directory containing
	// projects/, sessions.json, etc.). Required.
	Root string

	// MoeBin is the path to the `moe` executable invoked to spawn
	// runs. Defaults to "moe" (PATH lookup).
	MoeBin string

	// Logger receives one line per rendered page, one line per request
	// slower than a second, and lifecycle events. nil discards.
	Logger io.Writer

	// GatherDash returns the dash data every route renders from: the
	// rows of every run, which a project hub filters to its project.
	// The ?completed=N page size is a render-time concern (it sets the
	// COMPLETED cap in newDashVM), not a gather input. The cli/serve.go
	// entry point wires this to cli.gatherDashSnapshot so serve itself
	// doesn't depend on the workflow registry.
	//
	// Required by the dash route; absent means GET / returns 500.
	GatherDash func() (rows []dash.Row, projectCount, activeProjects int, err error)

	// ReadDocket is the board's Docket section: the docket file walked
	// over the board, each entry with its state. Required by the dash
	// route; absent means GET / returns 500. EditDocket applies one web
	// post, refusing with docket.ErrStale when expect is no longer the
	// file's hash; nil hides the run page's Docket action. The cli wires
	// both.
	ReadDocket func() (DocketView, error)
	EditDocket func(expect string, op DocketOp) error

	// BacklogLayout joins the saved Backlog layout to a gather's rows; it
	// is called once per board gather, so the cached snapshot carries the
	// rows and their layout together. nil lays the Backlog out newest
	// first with no layout controls. EditBacklog applies one web post
	// (BacklogOp), refusing a stale revision with backlog.ErrStale or, for
	// a docket write, docket.ErrStale; nil hides the controls.
	BacklogLayout func(rows []dash.Row) BacklogLayout
	EditBacklog   func(op BacklogOp) error

	// CanvasCheckout returns the checkout root serve should read
	// (project, run, stage) from: the live session's worktree, else the
	// bureaucracy root. The cli wrapper closes over the bureaucracy root
	// and looks up the run's workflow internally so serve stays
	// workflow-registry-free. Required by the canvas route; absent means
	// GET .../canvas/... returns 500. Any error it returns maps to 404 —
	// resolution picks a tree, it does not stat the canvas. Serve reads
	// the canvas beneath the checkout with links and special files
	// refused; a missing canvas renders the 200 empty state.
	CanvasCheckout func(project, run, stage string) (checkout string, err error)

	// RunReplies returns the agent's open replies to the run's comments
	// as its live session's worktree holds them, whatever the session's
	// stage, else as the bureaucracy root does, keyed by entry id, so a
	// rail shows a reply before the turn commits it. Nil shows only
	// committed replies.
	RunReplies func(project, run string) (map[int]string, error)

	// RunSource returns where a run's diff is read: its source tree (the
	// per-run clone or its named workspace; empty when there is none on
	// this box), its branch and the project's default branch. The Diff
	// page reads through it and so does a code comment's write. Nil
	// leaves the Diff page off.
	RunSource func(project, run string) (rundiff.Source, error)
	// DiffStage names the stage whose canvas page carries the run's Diff
	// tab (sdlc's build), empty for a workflow with none. The Diff page is
	// served beneath that stage's canvas route. Nil means none.
	DiffStage func(project, run string) string
	// ShippedStage names the stage whose canvas page carries a merged
	// run's Diff tab of what shipped (sdlc's push), empty for a workflow
	// with none. Nil means none.
	ShippedStage func(project, run string) string
	// CanvasGate reads a canvas file's gate status ("ready", "blocked",
	// "close", or "" when it has none) for the run page's cards. The
	// parser is the stages' own.
	CanvasGate func(stage, file, body string) CanvasGate

	// CanvasFiles returns a directory-form stage's declared canvas file
	// names (e.g. code.md, test.md) for an on-disk run, or nil for a
	// file-form stage. The canvas route and the run page use it to show
	// a labelled missing state for a declared file not yet written. Nil
	// means every stage reads as file-form plus whatever content/ holds.
	CanvasFiles func(project, run, stage string) []string

	// RunStages returns the workflow ladder order for an on-disk run.
	// canvasLinks walks this ladder and asks CanvasCheckout for each
	// stage in order — so this drives both ordering *and* which
	// stages get a link at all. Absent means no canvas links on the
	// per-run page.
	RunStages func(project, run string) (stages []string, err error)

	// GatherRunRow returns the dash.Row for one run — the same shape
	// the dash renders. The per-run page uses it to surface the
	// dash-row note (workflow:stage, workspace marker, open-session
	// marker, "· close?" hint, etc.) and the When timestamp that
	// matches what the operator just saw on the dash. ok=false means
	// the row was filtered out (or no such run); the per-run page
	// builds its status line from a bare row in that case.
	//
	// Absent means the per-run page renders the bare-row status line on
	// every hit — no row data is fatal, just less informative.
	GatherRunRow func(project, run string) (row dash.Row, ok bool, err error)

	// RunControl builds a run's live status block and the controls valid
	// on it now; ok is false for a terminal run. Unsupported workflows
	// carry status without control actions. RunStatuses is the dash's compact row status for
	// one observation pass, keyed by project/run. SubmitControl records a
	// control or releases a hold — it never starts an agent — and wraps
	// refusals in ErrControlRefused.
	RunControl    func(project, run string) (view RunControlView, ok bool, err error)
	RunStatuses   func(project string) (map[string]RunRowStatus, error)
	SubmitControl func(project, run string, req runcontrol.Request) (string, error)

	// RunProvenance returns the per-run page's provenance section: how
	// the run was opened and, walking up the MoE-From-Run chain, how each
	// run that filed it came to be. It lives on the cli side because the
	// walk reads the journal index *and* the chore definitions.
	//
	// Absent or erroring leaves the section off the page; provenance is
	// enrichment, not the reason the page exists.
	RunProvenance func(project, run string) (hops []ProvHop, err error)

	// RunFollowups returns the runs a run filed, read from the
	// MoE-From-Run trailer on their open commits. cli owns the journal
	// index walk and the canvas title read, so it crosses the seam as a
	// callback. Absent — or erroring — leaves the section off the page.
	RunFollowups func(project, run string) ([]RunFollowup, error)

	// Dynamic arms only the automatic heartbeat ticker. Explicit conversation
	// requests retain their own consent independently of this clock switch.
	// The CLI sets it from --dynamic or a non-empty MOE_SERVE_DYNAMIC.
	Dynamic bool

	// Heartbeat is the cli-side gate the resident ticker consults each
	// tick: which projects warrant a ride, plus the reap of dead machine
	// sessions that runs ahead of it. Every question it answers needs the
	// journal, the chain graph or the workflow registry, so it crosses
	// the seam as a callback like everything else serve can't know.
	//
	// Absent — or a serve that isn't armed (see Dynamic) — means no
	// ticker at all: the process serves HTTP and nothing looks at the
	// board on its own.
	Heartbeat Heartbeat

	// NotifyURL is the webhook URL we POST a small JSON payload to
	// when a serve-parented run exits. Empty disables notifications.
	// The cli wrapper populates this from $MOE_SERVE_NOTIFY_URL.
	NotifyURL string

	// OpenRun opens a parked sdlc run with body as its design seed and
	// starts nothing: the New run form's door. cli/serve.go wires it to
	// the same opener `moe sdlc new --park` and the conversation's
	// open_run use. Absent means the New run form returns 500.
	OpenRun func(project, slug, body string) (*run.Metadata, error)

	// EditableCanvas names the canvas an operator may edit on a staged
	// run — its first stage, while that stage has not advanced — and
	// refuses otherwise. The run page offers the edit form on it, and the
	// edit writer re-asks under the repository lock. cli/serve.go wires it
	// to the workflow registry. Absent means only intents are editable.
	EditableCanvas func(md *run.Metadata) (string, error)

	// ReopenRun opens a fresh parked run from a closed or merged staged
	// run: the run page's Reopen. cli/serve.go wires it to the locked
	// creation step `moe sdlc reopen` and the conversation's reopen share,
	// which re-loads the committed run, re-checks it against ReopensFrom
	// and compares revision with the run's reopen revision
	// (run.ReopenRevision) under the repository lock. It starts nothing.
	// A stale revision is runopen.ErrReopenStale; other refusals are
	// refusal-marked. Absent means the page offers no Reopen and the route
	// refuses one.
	ReopenRun func(project, slug, revision string) (*run.Metadata, error)

	// CloseRun closes an in-progress staged run in-process:
	// the full cli close pipeline — workspace release, status flip,
	// trailered commit. cli/serve.go wires this to the cli close core so the
	// serve package stays free of the workflow registry and the
	// cli-resident teardown helpers. The callback uses journalWrite for
	// the durable close and releases it before cleaning up the workspace.
	//
	// Returns *runopen.NotClosableError when the run's state forbids a
	// close (pushed, already terminal, wrong workflow); the close route
	// maps that to 409 and anything else to 500. Absent means the close
	// route returns 500 for staged runs (intent closes don't need it).
	CloseRun func(project, run string, journalWrite func(func() error) error) error

	// ProjectActivity reads one published page of the project journal.
	ProjectActivity func(projectactivity.Query) (projectactivity.Result, error)

	// GatherChore returns the computed state of one chore for the chore
	// detail page. ok=false means no chore by that project/name. The cli
	// wrapper closes this over gatherChoreStates so serve stays free of
	// the workflow registry. Absent means the chore page returns 500.
	GatherChore func(project, name string) (state chore.State, ok bool, err error)

	// CreateChore and UpdateChore write a chore definition through the
	// cli's registry-checking wrapper around the chore writer (serve
	// can't look a workflow up). Refusals come back as
	// *chore.InvalidError or chore.errExists / chore.ErrNotFound. Delete
	// needs no registry and calls chore.Remove directly.
	CreateChore func(project, name string, s chore.Spec) error
	UpdateChore func(project, name, revision string, s chore.Spec) error

	// OpenChore opens the chore's run now — due-ness and cooldown
	// waived, an already-open run still refused — and returns its id.
	// It writes the open commit and spawns nothing. Errors wrap
	// chore.ErrNotFound (404) or chore.ErrNotOpenable (409).
	OpenChore func(project, name string) (runID string, err error)

	// WorkflowUI returns the serve declaration a workflow made at
	// registration time — which stages the web may mark advanced, and
	// whether a close pipeline exists. ok=false means the workflow
	// declared nothing:
	// its runs render read-only (canvas links, no action-bar slots) and
	// the advance route refuses. cli/serve.go wires this to the
	// cli-side registry so serve carries no per-workflow UI policy of
	// its own. Absent means the advance route returns 500; intent slots
	// (bespoke, not stage-derived) still render.
	WorkflowUI func(workflow string) (ui WorkflowUI, ok bool)

	// CheckStageGate reports whether stage's satisfiability gate passes
	// for this run — the other half of stageProgress's advance rule
	// that a marker can't supply itself. Stages with no registered gate
	// report true. cli/serve.go wires this to the workflow registry so
	// serve carries no gate policy of its own; the Advance slot and the
	// advance route both consult it, so the page can't offer a mark the
	// ladder would ignore. Absent skips the check.
	CheckStageGate func(md *run.Metadata, stage string) (bool, error)
}

// WorkflowUI is one workflow's declared web affordances, composed
// cli-side from the workflow registries (see Options.WorkflowUI).
type WorkflowUI struct {
	// Stages are the stage verbs this workflow's runs step through, in
	// ladder order, minus any the workflow excludes from the web. A run's
	// next stage must be in this set for the advance mark to render or
	// land — which is what keeps sdlc's push out: a marker on push would
	// satisfy the ladder without anything ever being pushed.
	Stages []string
	// Close reports that the workflow registered the shared close
	// pipeline.
	Close bool
	// Control reports that the workflow's runs take run controls (pause,
	// hand off, finish, merge hold), so its action bar carries them.
	Control bool
	// Reopen reports that a closed or merged run of the workflow can be
	// reopened as a fresh parked run, so its action bar ends on Reopen.
	Reopen bool
}

// server owns the HTTP listener and the registry of background jobs.
type server struct {
	// rideObserver, when set, is told of each docket ride the ticker
	// dispatches and each completion it records. Production leaves it nil;
	// the tests set it to prove a completion is recorded exactly once,
	// across Rex adoption and recovery.
	rideObserver           rideObserver
	journalMu              sync.Mutex
	conversationMu         sync.RWMutex
	conversation           *conversation.Coordinator
	conversationEndpoint   *conversation.Endpoint
	conversationJobsCancel context.CancelFunc
	conversationJobsDone   chan struct{}

	opts      Options
	addr      string
	tmpl      *template.Template
	router    *http.ServeMux
	children  *children
	heartbeat *heartbeat
	// activity is the runtime record both dashes read: process facts, the
	// heartbeat's last verdicts, and a bounded ring of what it has been
	// doing. See activity.go.
	activity *activity
	// stateMu serialises the state file. Held across snapshot-and-write in
	// saveActivity, and taken by dropActivity to set stopped. See
	// saveActivity for why both.
	stateMu sync.Mutex
	stopped bool
	// now is the clock Handler times requests with; a seam for tests.
	now func() time.Time
	// hub carries the live channel's change signals (hub.go); navCache
	// holds the board snapshot the shell's nav renders (shell.go).
	hub      *hub
	navCache navCache
	// diffs caches each run's parsed diff for the Diff page.
	diffs diffCache
}

//go:embed templates/*.html static/*
var assets embed.FS

// New parses templates, resolves the listener address, and registers
// routes. It does not start listening; call ListenAndServe.
func New(opts Options) (*server, error) {
	if opts.Root == "" {
		return nil, errors.New("serve: Root is required")
	}
	if opts.MoeBin == "" {
		opts.MoeBin = "moe"
	}
	if opts.Port == 0 {
		opts.Port = DefaultPort
	}

	addr := resolveAddr(opts.Addr, opts.Port)

	tmpl, err := template.New("").Funcs(template.FuncMap{"tip": tip, "dict": dict, "list": func(v ...string) []string { return v }, "destq": destQuery, "status": displayStatus, "sentence": sentence, "linkattrs": linkAttrs, "card": runCard, "rankcard": rankCard}).ParseFS(assets, "templates/*.html")
	if err != nil {
		return nil, fmt.Errorf("serve: parse templates: %w", err)
	}

	s := &server{
		opts:      opts,
		addr:      addr,
		tmpl:      tmpl,
		router:    http.NewServeMux(),
		children:  newChildren(),
		heartbeat: newHeartbeat(),
		activity:  newActivity(opts.Root, os.Getpid(), addr, opts.Dynamic, time.Now()),
		now:       time.Now,
		hub:       newHub(),
	}
	s.hub.sample = s.boardSample
	s.hub.onBoard = s.refreshSnapshot
	if gate, ok := opts.Heartbeat.(interface {
		SetJournalWriteGate(func(func() error) error)
	}); ok {
		gate.SetJournalWriteGate(s.journalWrite)
	}
	if opts.NotifyURL != "" {
		s.children.notify = makeNotifier(opts.NotifyURL, opts.Logger)
	}
	// Prepare only a new dispatch: a recovered Rex launch may already have
	// written its emit file while its command reply was unavailable.
	s.children.beforeLaunch = func(id string) {
		project := heartbeatProject(id)
		if project == "" {
			return
		}
		if err := clearRideRun(s.opts.Root, project); err != nil {
			s.logf("heartbeat: clear ride run file for %s: %v", project, err)
		}
		s.activity.recordRideRun(project, "")
	}
	s.children.beforeExit = s.conversationHostExit
	s.children.onUncertain = s.conversationHostUncertain
	s.children.onStart = func(c *child) {
		s.conversationHostReceipt(c)
		if project := heartbeatProject(c.id); project != "" {
			s.activity.recordRideStart(project, c.started)
			s.saveActivity()
		}
	}
	s.children.onComplete = func(c *child) {
		if project := heartbeatProject(c.id); project != "" && s.opts.Heartbeat != nil {
			s.completeHeartbeat(project, c)
		}
	}
	s.children.onSpawn = func(id string, at time.Time, detail string) {
		s.activity.recordChildSpawn(id, at, detail)
		s.saveActivity()
	}
	s.children.onExit = func(id string, at time.Time, exitErr error, tail string) {
		// A heartbeat ride names the run it minted in its emit file. This
		// is where both are known at once, so it is where the exit event and
		// the project row learn it — and where the file goes. Recorded even
		// when empty: panel() may have lazily cached the slug mid-ride
		// without checking the run was ever committed, and this read is the
		// check — a ride whose run never landed takes its link back off
		// the row here.
		runID := ""
		project := heartbeatProject(id)
		if project != "" {
			runID = takeRideRun(s.opts.Root, project)
			s.activity.recordRideRun(project, runID)
		}
		clean := cleanTail(tail)
		s.activity.recordChildExit(id, at, exitErr, clean, runID)
		s.saveActivity()
		if project != "" {
			s.logRideExit(project, exitErr, clean, runID)
		}
	}
	s.registerRoutes()
	return s, nil
}

// Addr returns the resolved "ip:port" the server binds to.
func (s *server) Addr() string { return s.addr }

// journalWrite serializes same-process canonical mutations before domain writers
// enter repolock. It covers the heartbeat's journal pull. Model waits and
// GitHub polling stay outside the gate.
func (s *server) journalWrite(fn func() error) error {
	s.journalMu.Lock()
	defer s.journalMu.Unlock()
	return fn()
}

// Handler returns the wired-up http.Handler. Exposed so tests can
// drive routes through httptest without binding a real listener.
func (s *server) Handler() http.Handler {
	routed := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Conversation methods use this gate around each short journal write.
		// Other HTTP mutations take it for their existing domain writer. Never
		// hold it across inference or double-acquire it on a conversation route.
		if r.Method == http.MethodPost && !strings.HasPrefix(r.URL.Path, "/chat/api/") {
			_, pattern := s.router.Handler(r)
			if pattern != closeRunRoute {
				s.journalMu.Lock()
				defer s.journalMu.Unlock()
			}
		}
		s.router.ServeHTTP(w, r)
	})
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// The timer starts before the journalMu wait: a POST queued behind
		// another writer is slow from the browser's side too. No defer — a
		// panicking handler is logged by net/http, and its status would be
		// a guess.
		start := s.now()
		rec := &statusRecorder{ResponseWriter: w}
		routed.ServeHTTP(rec, r)
		// A write's redirect must not render the board from before it.
		if r.Method == http.MethodPost {
			s.staleSnapshot()
		}
		// A held event stream is long by design.
		if elapsed := s.now().Sub(start); elapsed > slowRequest && r.URL.Path != "/events" {
			s.logf("slow: %s %s %d %s", r.Method, r.URL.Path, rec.status(), elapsed.Round(time.Millisecond))
		}
	})
}

// slowRequest is how long a request may take before Handler logs it.
const slowRequest = time.Second

// statusRecorder remembers the status a handler sent, for the slow-request
// line.
type statusRecorder struct {
	http.ResponseWriter
	code int
}

func (r *statusRecorder) WriteHeader(code int) {
	if r.code == 0 {
		r.code = code
	}
	r.ResponseWriter.WriteHeader(code)
}

func (r *statusRecorder) Write(b []byte) (int, error) {
	if r.code == 0 {
		r.code = http.StatusOK
	}
	return r.ResponseWriter.Write(b)
}

// Unwrap lets http.ResponseController reach the real writer.
func (r *statusRecorder) Unwrap() http.ResponseWriter { return r.ResponseWriter }

// status is what net/http sent: a handler that never wrote got a 200.
func (r *statusRecorder) status() int {
	if r.code == 0 {
		return http.StatusOK
	}
	return r.code
}

// ListenAndServe binds, serves, and blocks until ctx is cancelled. On
// shutdown it drains in-flight requests for up to 5 seconds, then invokes
// the selected host's stop policy.
func (s *server) ListenAndServe(ctx context.Context) error {
	ln, err := net.Listen("tcp", s.addr)
	if err != nil {
		return fmt.Errorf("serve: listen %s: %w", s.addr, err)
	}
	return s.serve(ctx, ln)
}

// serve owns cleanup after a listener has been acquired, on either return path.
func (s *server) serve(ctx context.Context, ln net.Listener) error {
	defer ln.Close()
	if err := s.prepareConversation(); err != nil {
		return err
	}
	defer s.stopConversation()
	srv := &http.Server{
		Handler:           s.Handler(),
		ReadHeaderTimeout: 5 * time.Second,
	}
	s.logf("listening on http://%s/", s.addr)
	// Printed armed or not: unarmed only means the steering waits for the
	// next ride or interactive stage instead of for the next tick.
	if s.opts.ConversationWorker != nil {
		s.logf("security: explicit MoE requests can start guarded work; whoever can reach http://%s/ steers the machine — reach is the only auth", s.addr)
	} else {
		s.logf("security: no request here executes code, but whoever can reach http://%s/ steers the agents that do — reach is the only auth", s.addr)
	}
	// The state file goes down as soon as the listener is up, so `moe
	// ui` can see an armed serve before its first tick — "up, nothing
	// ridden yet" is a different answer from "no serve at all", and both
	// are worth telling apart.
	if s.opts.ConversationWorker != nil || (s.opts.Dynamic && s.opts.Heartbeat != nil) {
		s.selectHost()
	}
	s.saveActivity()
	if err := s.startPreparedConversation(ctx); err != nil {
		cleanup, cancel := context.WithTimeout(context.Background(), shutdownSoftGrace+shutdownHangupGrace+2*time.Second)
		defer cancel()
		s.children.shutdown(cleanup, s.opts.Logger)
		return err
	}
	if s.opts.Dynamic {
		s.logf("DYNAMIC: armed — the heartbeat may start settled work on its own clock, acting on what the web writes")
	}
	// The heartbeat lives inside the listener's lifetime, not beside it:
	// running the armed process *is* the standing consent, so the clock
	// starts when the process starts serving and stops when ctx cancels.
	// Its children ride the same registry, so shutdown winds down the
	// local ones with everything else; Rex-hosted ones finish on their
	// own (rex.go).
	// It runs off a derived context so both return paths below can stop
	// it and join it. The srv.Serve-error path is why the context is
	// derived rather than the caller's: there the caller's ctx is not
	// done, so nothing else would ever tell the ticker to stop.
	hbCtx, hbCancel := context.WithCancel(ctx)
	defer hbCancel()
	var heartbeatDone sync.WaitGroup
	if s.opts.Dynamic && s.opts.Heartbeat != nil {
		// Before the ticker: adoption has to hold each project a previous
		// serve left running in Rex before the first tick can launch it
		// again.
		heartbeatDone.Go(func() { s.runHeartbeat(hbCtx) })
	}
	// The pusher shares the heartbeat's context but not its arming gate:
	// draining commits the operator already made is not starting work.
	// See pusher.go. Not joined on the way out — a push in flight is
	// stateless, and the next start re-reads the ahead count.
	go s.runPusher(hbCtx)

	errCh := make(chan error, 1)
	go func() {
		err := srv.Serve(ln)
		if err != nil && !errors.Is(err, http.ErrServerClosed) {
			errCh <- err
			return
		}
		errCh <- nil
	}()

	var serveErr error
	serveDone := false
	select {
	case <-ctx.Done():
	case serveErr = <-errCh:
		serveDone = true
	}
	s.children.mu.Lock()
	s.children.stopping = true
	s.children.mu.Unlock()
	// Rex jobs belong to Rex; cancel only this server's RPC observers before
	// joining dispatchers that may currently be awaiting those same RPCs.
	if h, ok := s.children.host.(*rexHost); ok {
		h.cancel()
	}
	hbCancel()
	heartbeatDone.Wait()
	s.conversationMu.RLock()
	jobsCancel, jobsDone := s.conversationJobsCancel, s.conversationJobsDone
	s.conversationMu.RUnlock()
	if jobsCancel != nil {
		jobsCancel()
		<-jobsDone
	}
	// Held event streams return now, so graceful shutdown does not wait
	// them out.
	s.hub.close()
	httpCtx, httpCancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer httpCancel()
	if err := srv.Shutdown(httpCtx); err != nil {
		s.logf("shutdown: %v", err)
	}
	if !serveDone {
		serveErr = <-errCh
	}
	childCtx, childCancel := context.WithTimeout(context.Background(), shutdownSoftGrace+shutdownHangupGrace+2*time.Second)
	defer childCancel()
	s.children.shutdown(childCtx, s.opts.Logger)
	if err := s.dropActivity(); err != nil {
		s.logf("serve: remove state file: %v", err)
	}
	return serveErr
}

func (s *server) registerRoutes() {
	s.router.HandleFunc("/", s.handleDash)
	s.router.HandleFunc("/chat", s.handleConversation)
	// The live channel: change signals only (hub.go).
	s.router.HandleFunc("GET /events", s.handleEvents)
	s.router.HandleFunc("GET /search", s.handleSearch)
	s.router.Handle("/chat/api/", http.NewCrossOriginProtection().Handler(http.HandlerFunc(s.handleConversationAPI)))
	// Both capture doors run through one form: a New run opens a parked
	// sdlc run with the brief as its design seed, a new intent parks
	// direction on a project.
	s.router.HandleFunc("/run/new", s.handleNewCapture(newRunKind))
	s.router.HandleFunc("/intent/new", s.handleNewCapture(dash.IntentWorkflow))
	// Per-run page. Uses Go 1.22+ pattern wildcards so the project
	// and slug fall out of the URL without manual splitting.
	s.router.HandleFunc("GET /run/{project}/{slug}", s.handleRunPage)
	s.router.HandleFunc("GET /run/{project}/{slug}/canvas/{stage}", s.handleCanvas)
	s.router.HandleFunc("GET /run/{project}/{slug}/canvas/{stage}/{file}", s.handleCanvas)
	s.router.HandleFunc("GET /run/{project}/{slug}/canvas/{stage}/diff", s.handleDiff)
	s.router.HandleFunc("GET /run/{project}/{slug}/canvas/{stage}/diff/blob/{id}", s.handleDiffBlob)
	s.router.HandleFunc("GET /run/{project}/{slug}/canvas/{stage}/image/{name}", s.handleCanvasImage)
	comments := http.NewCrossOriginProtection()
	s.router.Handle("POST /run/{project}/{slug}/comments", comments.Handler(http.HandlerFunc(s.handleCommentAdd)))
	s.router.Handle("POST /run/{project}/{slug}/comments/send", comments.Handler(http.HandlerFunc(s.handleCommentSend)))
	s.router.Handle("POST /run/{project}/{slug}/comments/{id}/edit", comments.Handler(http.HandlerFunc(s.handleCommentEdit)))
	s.router.Handle("POST /run/{project}/{slug}/comments/{id}/withdraw", comments.Handler(http.HandlerFunc(s.handleCommentWithdraw)))
	// Read-only agent-transcript viewer for a stage. Same unarmed-serve
	// bucket as the canvas route; ?agent / ?before / ?fragment are the
	// backend pick, the paging cursor, and the load-earlier fetch form.
	s.router.HandleFunc("GET /run/{project}/{slug}/transcript/{stage}", s.handleTranscript)
	s.router.HandleFunc("GET /run/{project}/{slug}/edit", s.handleCaptureEditForm)
	s.router.HandleFunc("POST /run/{project}/{slug}/edit", s.handleCaptureEditSubmit)
	s.router.HandleFunc(closeRunRoute, s.handleClose)
	s.router.HandleFunc("POST /run/{project}/{slug}/reopen", s.handleReopen)
	// The advance mark: the operator read the stage's canvas and approves,
	// so the run's next pickup starts at the successor. A journal commit,
	// not a spawn — the heartbeat is what rides it.
	s.router.HandleFunc("POST /run/{project}/{slug}/advance", s.handleAdvance)
	// The operator input channel: one write POST per run, journal-only —
	// the write lands a commit and starts nothing, same as the advance
	// mark.
	s.router.HandleFunc("POST /run/{project}/{slug}/input", s.handleInput)
	s.router.HandleFunc("POST /run/{project}/{slug}/control", s.handleRunControl)
	s.router.HandleFunc("GET /run-status", s.handleRunStatuses)
	s.router.HandleFunc("POST /agent", s.handleAgent)
	s.router.Handle("POST /docket", http.NewCrossOriginProtection().Handler(http.HandlerFunc(s.handleDocket)))
	s.router.Handle("POST /backlog", http.NewCrossOriginProtection().Handler(http.HandlerFunc(s.handleBacklog)))
	s.router.HandleFunc("POST /serve/pause", s.handlePause)
	s.router.HandleFunc("POST /serve/unpause", s.handlePause)
	// Chore pages. A chore isn't a run, so it has its own /chore
	// namespace. The page edits and deletes the definition and can open
	// its run now; none of it starts an agent. Create hangs off the
	// project so /chore/{project}/new can't shadow a chore named "new".
	s.router.HandleFunc("GET /chore/{project}/{name}", s.handleChorePage)
	s.router.HandleFunc("GET /chore/{project}/{name}/edit", s.handleChoreEditForm)
	s.router.HandleFunc("POST /chore/{project}/{name}/edit", s.handleChoreEditSubmit)
	s.router.HandleFunc("POST /chore/{project}/{name}/delete", s.handleChoreDelete)
	s.router.HandleFunc("POST /chore/{project}/{name}/open", s.handleChoreOpen)
	s.router.HandleFunc("GET /projects/{project}/chores/new", s.handleChoreNewForm)
	s.router.HandleFunc("POST /projects/{project}/chores/new", s.handleChoreNewSubmit)

	// The heartbeat's own page: what it decided, what it spawned, what
	// died. The board's serve status links here for the trace.
	s.router.HandleFunc("GET /serve", s.handleServePage)

	// Read-only browsing of the bureaucracy's durable content: lore,
	// projects, per-project knowledge and digital-twin docs. All render
	// from os.ReadFile + the internal/md renderer.
	s.router.HandleFunc("GET /lore", s.handleLoreIndex)
	s.router.HandleFunc("GET /lore/{name}", s.handleLoreEntry)
	s.router.HandleFunc("GET /lore/image/{name}", s.handleLoreImage)
	// The spend report, same one `moe usage` prints. ?project and ?since
	// mirror its two flags; the project hub links here scoped.
	s.router.HandleFunc("GET /usage", s.handleUsage)
	s.router.HandleFunc("GET /projects", s.handleProjectsIndex)
	s.router.HandleFunc("GET /projects/{project}", s.handleProjectHub)
	s.router.HandleFunc("GET /projects/{project}/activity", s.handleProjectActivity)
	s.router.HandleFunc("GET /projects/{project}/activity/{slug}/{revision}/image/{name}", s.handleActivityImage)
	// The heartbeat's per-project brake: it writes config and starts
	// nothing, like every other route here.
	s.router.HandleFunc("POST /projects/{project}/ship", s.handleProjectShip)
	s.router.HandleFunc("GET /projects/{project}/knowledge", s.handleKnowledge)
	s.router.HandleFunc("GET /projects/{project}/knowledge/{topic}", s.handleKnowledgeTopic)
	s.router.HandleFunc("GET /projects/{project}/twin", s.handleTwinIndex)
	s.router.HandleFunc("GET /projects/{project}/twin/{doc}", s.handleTwinDoc)
	s.router.HandleFunc("GET /projects/{project}/knowledge/image/{name}", s.handleKnowledgeImage)
	s.router.HandleFunc("GET /projects/{project}/knowledge/topics/image/{name}", s.handleTopicImage)
	s.router.HandleFunc("GET /projects/{project}/twin/image/{name}", s.handleTwinImage)

	// Static assets are embedded under static/; strip the URL prefix
	// so /static/style.css maps to embedded static/style.css.
	staticFS, err := fs.Sub(assets, "static")
	if err != nil {
		// Embedded path is a constant of the build; a Sub failure
		// here would mean the //go:embed directive went wrong.
		panic("serve: sub static FS: " + err.Error())
	}
	s.router.Handle("/static/", http.StripPrefix("/static/", staticHandler(http.FileServer(http.FS(staticFS)))))
}

// staticHandler serves the embedded assets. A file under third_party/
// carries its version in its name, so a new version is a new URL and the
// browser may keep each one for good; the board's own scripts and styles
// change under the same name and keep revalidating.
func staticHandler(files http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "third_party/") {
			w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
		}
		files.ServeHTTP(w, r)
	})
}

// newRunKind is the New run door's kind on the shared capture form.
const newRunKind = "run"

// handleNewCapture builds the handler for one capture door — /run/new
// or /intent/new — dispatching GET (form render) vs POST (open the
// run) on the single path. Neither starts an agent.
func (s *server) handleNewCapture(kind string) http.HandlerFunc {
	docID, ok := dash.CaptureDocID(kind)
	if !ok && kind != newRunKind {
		// Both call sites pass a known kind; a miss here means the route
		// table was wired to something else entirely, which is a
		// build-time mistake, not a request-time one.
		panic("serve: new-capture route for unknown kind " + kind)
	}
	return func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodGet:
			s.handleNewCaptureForm(w, r, kind)
		case http.MethodPost:
			s.handleNewCaptureSubmit(w, r, kind, docID)
		default:
			w.Header().Set("Allow", "GET, POST")
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		}
	}
}

// completedCap reads the ?completed=N page size a "show more" click
// asks for. Absent, unparseable or below one falls back to the default
// cap — a mangled URL should still render a page rather than an error.
// There is no upper clamp: a cap past the row count just shows every
// row.
func completedCap(r *http.Request) int {
	q := r.URL.Query().Get("completed")
	if q == "" {
		return dash.CompletedCap
	}
	n, err := strconv.Atoi(q)
	if err != nil || n < 1 {
		return dash.CompletedCap
	}
	return n
}

// handleDash renders the home page. Pulls dash data through the
// Options.GatherDash callback so this package stays workflow-
// registry-free. ?completed=N sets how many top-level completed runs
// to show; ?completed=N&fragment=1 returns just those rows, for the
// show-more JS to swap in place.
func (s *server) handleDash(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != "/" {
		http.NotFound(w, r)
		return
	}
	if s.opts.GatherDash == nil || s.opts.ReadDocket == nil {
		http.Error(w, "dash not configured (Options.GatherDash or ReadDocket is nil)", http.StatusInternalServerError)
		return
	}
	now := time.Now().UTC()
	snap := s.boardSnapshot(now)
	if snap.err != nil {
		http.Error(w, "dash error: "+snap.err.Error(), http.StatusInternalServerError)
		return
	}
	// An unreadable docket still takes the top runs, so they list among
	// the undocketed rows: the Board has no Active section to fall back on.
	var section *docketSectionVM
	if v, err := s.opts.ReadDocket(); err != nil {
		section = &docketSectionVM{Error: "docket: " + err.Error()}
	} else {
		section = newDocketSectionVM(v, r.URL.Query().Get("docket"))
	}
	rows := section.takeDocketed(now, snap.rows)
	vm := newDashVM(now, rows, snap.projectCount, snap.activeProjects, completedCap(r))
	vm.Docket = section
	if hash := section.Hash; s.opts.EditDocket != nil && hash != "" {
		for i := range vm.Backlog {
			vm.Backlog[i].DocketHash = hash
		}
		for i := range section.Others {
			section.Others[i].DocketHash = hash
		}
	}
	vm.BacklogSection = s.backlogSection(now, snap, vm.Backlog, section.Hash, r.URL.Query())
	vm.Completed.setMore(r)
	if r.URL.Query().Get("fragment") != "" {
		// A show-more fetch wants COMPLETED rows and nothing else.
		s.render(w, r, "completed_chunk.html", vm.Completed)
		return
	}
	s.renderPage(w, r, "dash.html", pageMeta{Title: "Board", Current: "board"}, vm)
}

// handleServePage renders the heartbeat's trace: the process status, a
// line per project it has a verdict for, and the whole activity ring
// with each failed child's output tail behind a details. Board-wide —
// single operator, at most 50 events, so one page and one scan beat a
// per-project filter.
func (s *server) handleServePage(w http.ResponseWriter, r *http.Request) {
	panel := s.activity.panel(time.Now().UTC())
	s.renderPage(w, r, "serve.html", pageMeta{Title: "Serve", Current: "serve"}, serveVM{
		Panel:  panel,
		Status: serveStatus(panel),
		Agent:  agentSetting(defaultAgentView(s.opts.Root)),
		Rides:  rideSwitch(panel.Pause),
	})
}

// serveVM is the serve page: the machine's settings, then the trace.
type serveVM struct {
	Panel  servePanelVM
	Status statusVM
	Agent  segmentedVM
	Rides  switchVM
}

// serveStatus is the serve page's status line: armed or not, then the
// next ride and uptime, then whatever is wrong.
func serveStatus(p servePanelVM) statusVM {
	st := statusVM{Label: "Unarmed", Dot: "dot-idle"}
	if p.Armed {
		st.Label, st.Dot = "Armed", "dot-live"
	}
	var detail []string
	if p.NextRide != "" {
		detail = append(detail, "Next ride "+p.NextRide)
	}
	detail = append(detail, "Up "+p.Up)
	if p.Host != "" {
		detail = append(detail, sentence(p.Host))
	}
	if p.LastTick != "" {
		detail = append(detail, "Last tick "+p.LastTick)
	}
	ex := serveExceptions(p)
	switch {
	case p.Pause.Error != "":
		ex = append([]string{"docket ride pause unavailable"}, ex...)
	case p.Pause.Active:
		ex = append([]string{p.Pause.Summary}, ex...)
	}
	if len(ex) > 0 {
		st.Dot = "dot-warn"
		detail = append(detail, sentence(strings.Join(ex, " · ")))
	}
	st.Detail = strings.Join(detail, " · ")
	return st
}

// serveExceptions are what is wrong with serve: failing rides, a
// stopped git operation, the push queue and its failure.
func serveExceptions(p servePanelVM) []string {
	var out []string
	if p.Failing > 0 {
		out = append(out, strconv.Itoa(p.Failing)+" failing")
	}
	if p.GitPaused.Item != "" {
		out = append(out, p.GitPaused.Item)
	}
	if p.Push.Item != "" {
		out = append(out, p.Push.Item)
	}
	return out
}

// render runs a named template with data and surfaces template
// errors via the logger. Template errors return 500 only when the
// header hasn't been written yet; once bytes are on the wire a
// partial render is the lesser evil.
func (s *server) render(w http.ResponseWriter, r *http.Request, name string, data any) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	if err := s.tmpl.ExecuteTemplate(w, name, data); err != nil {
		s.logf("template %s: %v", name, err)
	}
	s.logf("%s %s", r.Method, r.URL.Path)
}

// saveActivity rewrites the state file from the current record.
// Warn-only: the file is a convenience for the CLI's readers, and a serve that
// can't write it should still serve.
//
// The lock is what makes the file honest. Callers arrive from three
// goroutines at once — the ticker, each ride watcher, and the registry
// hooks — and a child that ends a ride wakes two of them on the same
// instant. writeSnapshot is atomic per write, but atomicity says nothing
// about *order*: unserialised, a caller can snapshot, be descheduled
// while a second caller records and writes something newer, and then
// rename its stale copy over the top. Nothing rewrites the file until
// the next event, which is minutes away, so the dash spends that whole
// window showing a ride that already finished. Holding stateMu across
// snapshot-and-write makes rename order match record order: every
// mutation is followed by a write whose snapshot is taken after it.
//
// Once stopped is set the save is a no-op — see dropActivity.
func (s *server) saveActivity() {
	s.stateMu.Lock()
	defer s.stateMu.Unlock()
	if s.stopped {
		return
	}
	if err := writeSnapshot(s.opts.Root, s.activity.snapshot(time.Now())); err != nil {
		s.logf("serve: write state file: %v", err)
	}
}

// dropActivity closes the state file for good: no further save writes it,
// and the file goes away.
//
// The flag is the point. children.shutdown returns as soon as every
// child's done channel closes, but each reader goroutine runs its exit
// hook *after* closing it, and the ride watchers aren't waited on at
// all — so on the ordinary Ctrl-C with a live child, a straggling save
// lands after the remove and re-creates the file. Serve then exits
// leaving a record that names a dead pid, and every later reader of the
// file reports a crash that never happened, permanently, until the next serve
// start. Setting stopped under the same mutex saveActivity takes lets a
// save already in flight finish before the remove and turns every later
// one into a no-op.
func (s *server) dropActivity() error {
	s.stateMu.Lock()
	defer s.stateMu.Unlock()
	s.stopped = true
	return removeSnapshot(s.opts.Root)
}

func (s *server) logf(format string, a ...any) {
	if s.opts.Logger == nil {
		return
	}
	fmt.Fprintf(s.opts.Logger, format+"\n", a...)
}

// syncWriter is the io.Writer handed to callers that write to it
// unconditionally — the heartbeat gate's Due and usage.Gather's parse
// warnings. Same sink as logf; never nil for that reason.
func (s *server) syncWriter() io.Writer {
	if s.opts.Logger == nil {
		return io.Discard
	}
	return s.opts.Logger
}

// resolveAddr returns "ip:port". When override is empty the listener
// binds to loopback; the proxy in front is what enforces reach. When
// override includes a port, that port wins.
func resolveAddr(override string, port int) string {
	if override == "" {
		return net.JoinHostPort("127.0.0.1", strconv.Itoa(port))
	}
	if _, _, err := net.SplitHostPort(override); err == nil {
		return override
	}
	return net.JoinHostPort(override, strconv.Itoa(port))
}

func (s *server) reconcileHost() error {
	s.children.spawnMu.Lock()
	err := s.children.host.reconcile()
	s.children.spawnMu.Unlock()
	s.activity.mu.Lock()
	s.activity.hostErr = ""
	if err != nil {
		s.activity.hostErr = err.Error()
	}
	s.activity.mu.Unlock()
	if err != nil {
		s.logf("host: %v — dispatch waits for a heartbeat adoption retry", err)
	}
	s.saveActivity()
	return err
}
