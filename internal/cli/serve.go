package cli

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"time"

	"github.com/modulecollective/moe/internal/activity"
	"github.com/modulecollective/moe/internal/chore"
	"github.com/modulecollective/moe/internal/clonereclaim"
	"github.com/modulecollective/moe/internal/conversation"
	"github.com/modulecollective/moe/internal/dash"
	"github.com/modulecollective/moe/internal/run"
	"github.com/modulecollective/moe/internal/runcontrol"
	"github.com/modulecollective/moe/internal/rundiff"
	"github.com/modulecollective/moe/internal/runopen"
	"github.com/modulecollective/moe/internal/runowner"
	"github.com/modulecollective/moe/internal/serve"
)

func init() {
	register(&command{CLIOnly: true,
		Name:    "serve",
		Summary: "run the moe server",
		Run:     runServe,
	})
}

func runServe(args []string, stdout, stderr io.Writer) int {
	if len(args) > 0 && (args[0] == "pause" || args[0] == "unpause" || args[0] == "status") {
		return runServePause(args, stdout, stderr)
	}
	if len(args) > 0 && args[0] == "resolve-rex" {
		return runServeResolveRex(args[1:], stdout, stderr)
	}

	fs := flag.NewFlagSet("serve", flag.ContinueOnError)
	fs.SetOutput(stderr)
	addr := fs.String("addr", "", "listen address override (host or host:port); default 127.0.0.1:4242")
	port := fs.Int("port", serve.DefaultPort, "listen port (ignored when --addr already includes one)")
	dynamic := fs.Bool("dynamic", false, "stand this process at the dynamic consent rung: the resident heartbeat may start settled work; off by default")
	fs.Usage = func() {
		moePrintln(stderr, "usage: moe serve [--addr <host[:port]>] [--port <n>] [--dynamic]")
		moePrintln(stderr, "")
		moePrintln(stderr, "moe serve pause|unpause|status: global pause of new docket rides.")
		moePrintln(stderr, "A ride already started may finish.")
		moePrintln(stderr, "These commands work with serve stopped; unpause grants no consent.")
		moePrintln(stderr, "moe serve resolve-rex: with serve stopped, record that a Rex handoff")
		moePrintln(stderr, "whose exit was lost has stopped (see its own usage).")
		moePrintln(stderr, "Runs the moe server: serves the web UI, pushes pending bureaucracy")
		moePrintln(stderr, "journal commits to origin, and optionally runs the heartbeat with")
		moePrintln(stderr, "--dynamic. Journal pushing runs armed or unarmed; it does not ship")
		moePrintln(stderr, "a project code branch.")
		moePrintln(stderr, "")
		moePrintln(stderr, "Binds 127.0.0.1:4242 by default; put a `tailscale serve` proxy (or")
		moePrintln(stderr, "similar) in front to expose it to peers. Pass --addr 0.0.0.0 or")
		moePrintln(stderr, "--addr <tailnet-ip> to bind wider. --port is ignored when --addr")
		moePrintln(stderr, "already includes a port. Ctrl-C to stop.")
		moePrintln(stderr, "")
		moePrintln(stderr, "Capture forms write journal commits: open a run, edit a brief or intent,")
		moePrintln(stderr, "edit the docket, manage a run or give it input. Explicit MoE requests")
		moePrintln(stderr, "can start guarded work through the shared conversation, armed or unarmed.")
		moePrintln(stderr, "Whoever can reach the listener steers the machine. Reach is the only auth,")
		moePrintln(stderr, "so whatever sits in front of the listener is the security boundary.")
		moePrintln(stderr, "")
		moePrintln(stderr, "--dynamic, or a non-empty MOE_SERVE_DYNAMIC, is the standing consent")
		moePrintln(stderr, "rung: it starts the resident automatic heartbeat. Unarmed, the")
		moePrintln(stderr, "ticker never fires and nothing on the docket starts;")
		moePrintln(stderr, "explicit MoE requests still work. Stopping serve prevents new rides.")
		moePrintln(stderr, "Rex-hosted rides can finish independently; Ctrl-C in their Rex block")
		moePrintln(stderr, "cancels them. Locally hosted rides stop with serve.")
		moePrintln(stderr, "MOE_SERVE_NOTIFY_URL optionally sets the ride-exit webhook.")
		moePrintln(stderr, "")
		moePrintln(stderr, "The heartbeat starts only what is on the docket (`moe docket`), in")
		moePrintln(stderr, "order. An empty docket starts nothing.")
	}
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if fs.NArg() != 0 {
		fs.Usage()
		return 2
	}

	root, err := findRoot(stderr)
	if err != nil {
		return 1
	}

	root, err = conversation.LiveRoot(root)
	if err != nil {
		moePrintf(stderr, "%v\n", err)
		return 1
	}
	bin, err := os.Executable()
	if err != nil {
		moePrintf(stderr, "%v\n", err)
		return 1
	}
	opts := serveOptions(root, stdout, stderr)
	opts.MoeBin = bin
	opts.Addr = *addr
	opts.Port = *port
	// Flag or a non-empty env var arms the process; the env var lets a
	// daemonized cloud-box `moe serve` opt in without threading a flag
	// through its unit/launcher. Non-empty enables, mirroring how
	// MOE_SERVE_NOTIFY_URL is read just below.
	//
	// One switch, one consumer: armed means the automatic clock may act.
	// Explicit conversation requests carry their own consent.
	opts.Dynamic = *dynamic || os.Getenv("MOE_SERVE_DYNAMIC") != ""
	opts.NotifyURL = os.Getenv("MOE_SERVE_NOTIFY_URL")

	srv, err := serve.New(opts)
	if err != nil {
		moePrintf(stderr, "%v\n", err)
		return 1
	}

	moePrintf(stdout, "moe serve: http://%s/\n", srv.Addr())

	ctx, stop := watchTermination()
	defer stop()
	if err := srv.ListenAndServe(ctx); err != nil {
		moePrintf(stderr, "%v\n", err)
		return 1
	}
	return 0
}

// serveOptions wires the cli side of the serve seam: every callback
// serve.Options carries, closed over the bureaucracy root. Listener and
// security fields (Addr, Port, Dynamic, NotifyURL) are the caller's to
// set — they come from flags and env in runServe, and from the test
// directly in tests.
func serveOptions(root string, stdout, stderr io.Writer) serve.Options {
	return serve.Options{
		ConversationCatalog: mustCommandCatalog(root),
		ConversationWorker: func(ctx context.Context, x conversation.Execution, emit func(string, any) error) (conversation.WorkerResult, error) {
			bin, err := os.Executable()
			if err != nil {
				return conversation.WorkerResult{}, err
			}
			return conversation.ProcessWorker(root, bin, "conversation-worker")(ctx, x, emit)
		},
		Root:   root,
		Logger: stderr,
		// The resident heartbeat's gate. Serve owns the clock, the
		// backoff and the child; every question that needs the journal,
		// the chain graph or the workflow registry is answered on this
		// side. It only ticks on an armed serve — see Options.Dynamic.
		Heartbeat: newHeartbeatGate(root),
		GatherDash: func() ([]dash.Row, int, int, error) {
			snap, err := gatherDashSnapshot(root, time.Now().UTC(), dashFilter{})
			if err != nil {
				return nil, 0, 0, err
			}
			return snap.Rows, snap.ProjectCount, snap.ActiveProjects, nil
		},
		ReadDocket: func() (serve.DocketView, error) { return readServeDocket(root) },
		EditDocket: func(expect string, op serve.DocketOp) error { return editServeDocket(root, expect, op) },
		BacklogLayout: func(rows []dash.Row) serve.BacklogLayout {
			return serveBacklogLayout(root, rows)
		},
		EditBacklog: func(op serve.BacklogOp) error { return editServeBacklog(root, op) },
		CanvasCheckout: func(project, runID, stage string) (string, error) {
			md, err := run.Load(root, project, runID)
			if err != nil {
				return "", err
			}
			location, err := locateCanvas(root, md.Workflow, project, runID, stage)
			if err != nil {
				return "", err
			}
			return location.checkout, nil
		},
		CanvasGate: func(stage, file, body string) serve.CanvasGate {
			g, err := parseStageGate(body, stage, file)
			if errors.Is(err, errNoStageGate) {
				return serve.CanvasGate{}
			}
			if err != nil {
				return serve.CanvasGate{Status: "malformed"}
			}
			gate := serve.CanvasGate{Status: g.Status, ReviewFiles: g.ReviewFiles}
			gate.Start, gate.End, _ = stageGateLines(body)
			return gate
		},
		RunReplies: func(project, runID string) (map[int]string, error) {
			return runPendingReplies(root, project, runID)
		},
		RunSource: func(project, runID string) (rundiff.Source, error) {
			return runSource(root, project, runID)
		},
		DiffStage: func(project, runID string) string {
			md, err := run.Load(root, project, runID)
			if err != nil {
				return ""
			}
			wf, err := lookupWorkflow(md.Workflow)
			if err != nil {
				return ""
			}
			return wf.DiffStage()
		},
		ShippedStage: func(project, runID string) string {
			md, err := run.Load(root, project, runID)
			if err != nil {
				return ""
			}
			wf, err := lookupWorkflow(md.Workflow)
			if err != nil {
				return ""
			}
			return wf.ShippedStage()
		},
		CanvasFiles: func(project, runID, stage string) []string {
			md, err := run.Load(root, project, runID)
			if err != nil {
				return nil
			}
			var names []string
			for _, f := range stageCanvasFiles(md.Workflow, stage) {
				names = append(names, f.Name)
			}
			return names
		},
		RunStages: func(project, runID string) ([]string, error) {
			md, err := run.Load(root, project, runID)
			if err != nil {
				return nil, err
			}
			return docsForRun(root, md), nil
		},
		GatherRunRow: func(project, runID string) (dash.Row, bool, error) {
			return gatherRunRow(root, project, runID, time.Now().UTC())
		},
		RunControl: func(project, runID string) (serve.RunControlView, bool, error) {
			return serveRunControl(root, project, runID)
		},
		RunStatuses: func(project string) (map[string]serve.RunRowStatus, error) {
			return serveRunStatuses(root, project)
		},
		SubmitControl: func(project, runID string, req runcontrol.Request) (string, error) {
			return serveSubmitControl(root, project, runID, req)
		},
		// Provenance crosses the seam already resolved to display strings:
		// the walk reads the journal index *and* a retired pulse spawner's
		// canvas gate, and neither belongs on serve's side.
		RunProvenance: func(project, runID string) ([]serve.ProvHop, error) {
			return runProvenance(root, project, runID)
		},
		// The runs a run filed, from the journal index's MoE-From-Run
		// edges.
		RunFollowups: func(project, runID string) ([]serve.RunFollowup, error) {
			return runFollowups(root, project, runID)
		},
		// Dispatch is by the
		// run's own workflow through the close registry — the same
		// (subject, cleanup) pair `moe <workflow> close` registered —
		// so the in-process path and the CLI verb stay one pipeline.
		// The close's stderr is serve's own log: nothing left on that
		// path prompts, and what it writes — the advisory for a canvas
		// that claimed a followup it never filed, the release's
		// notices — is a dropped thread if lost. A close from the web
		// must not be the quiet one, so the writer goes to the log, not
		// to io.Discard. Teardown hook stdout goes to serve's stdout.
		CloseRun: func(project, runID string, journalWrite func(func() error) error) (err error) {
			// A direct acquisition, never a borrow from the CLI's
			// invocation table: two requests in this one process must
			// conflict like two processes. Busy surfaces as a 409.
			h, err := runowner.Acquire(root, project, runID)
			if err != nil {
				return err
			}
			defer func() { err = errors.Join(err, h.Release()) }()
			if err := clonereclaim.CheckRunRecovery(h); err != nil {
				return err
			}
			md, err := run.Load(root, project, runID)
			if err != nil {
				return err
			}
			reg, ok := lookupCloseRegistration(md.Workflow)
			if !ok {
				return &runopen.NotClosableError{Reason: fmt.Sprintf(
					"workflow %s has no close pipeline", md.Workflow)}
			}
			return closeRunPreparedOwned(h, root, md.Workflow, reg.subject,
				func(_ string, md *run.Metadata, stdout, stderr io.Writer) error {
					if reg.cleanup == nil {
						return nil
					}
					return releaseRunWorkspace(h, md, journalWrite, stdout, stderr)
				}, nil, journalWrite, project, runID, stdout, stderr)
		},
		// The workflow registries are init-time static, so the serve UI
		// declarations cross the seam as a lookup plus a precomputed
		// tag-destination list.
		WorkflowUI: lookupServeWorkflowUI,
		OpenRun: func(project, slug, body string) (*run.Metadata, error) {
			return runopen.Open(root, project, parkedRunOptions(slug, body))
		},
		EditableCanvas: firstStageCanvas(root),
		// Reopen is a journal write that starts nothing, so it is wired
		// armed or not.
		ReopenRun: func(project, slug, revision string) (*run.Metadata, error) {
			return reopenSDLCFromWeb(root, project, slug, revision)
		},
		// The stage gates live on the workflow, so the verdict crosses
		// the seam per-run rather than riding the static WorkflowUI
		// declaration. Both the advance chip and the advance route ask,
		// so the web can't offer a mark the ladder would ignore.
		CheckStageGate: func(md *run.Metadata, stage string) (bool, error) {
			wf, err := lookupWorkflow(md.Workflow)
			if err != nil {
				return false, err
			}
			return wf.CheckStageGate(root, md, stage)
		},
		// GatherChore picks the named chore out of the per-project state
		// gather. Keeps the workflow registry on the cli side of the seam.
		ProjectActivity: func(q activity.Query) (activity.Result, error) { return projectActivity(root, q) },
		GatherChore: func(project, name string) (chore.State, bool, error) {
			states, err := gatherChoreStates(root, project)
			if err != nil {
				return chore.State{}, false, err
			}
			for _, st := range states {
				if st.Definition.Name == name {
					return st, true, nil
				}
			}
			return chore.State{}, false, nil
		},
		CreateChore: func(project, name string, s chore.Spec) error { return choreCreate(root, project, name, s) },
		UpdateChore: func(project, name, revision string, s chore.Spec) error {
			if err := checkChoreWorkflow(s.Workflow); err != nil {
				return err
			}
			return chore.UpdateRevision(root, project, name, revision, s)
		},
		// OpenChore is `moe chore open --now` with no tail: the open
		// commit, and nothing spawned.
		OpenChore: func(project, name string) (string, error) {
			res, err := openChoreInProcess(root, project, name, choreOpenForced)
			if err != nil {
				return "", err
			}
			return res.ID, nil
		},
	}
}
