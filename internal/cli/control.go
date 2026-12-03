package cli

// `moe control` is the terminal door to a run's control record
// (internal/runcontrol). pause/handoff/park/finish record intent the
// run's owner honours at its next boundary; resume releases a hold for
// a later eligible sweep. None of them starts an agent: the stage verb
// `show` prints is how the operator picks the conversation up now.

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/modulecollective/moe/internal/refusal"
	"github.com/modulecollective/moe/internal/run"
	"github.com/modulecollective/moe/internal/runcontrol"
	"github.com/modulecollective/moe/internal/runowner"
	"github.com/modulecollective/moe/internal/runsock"
)

func init() {
	g := NewCommandGroup("control", "steer a run or hold its PR open")
	for _, c := range []struct {
		kind    runcontrol.Kind
		summary string
	}{
		{runcontrol.KindPause, "hold a run once its current work settles, until `moe control resume`"},
		{runcontrol.KindHandoff, "hold a run for a human to pick its conversation up"},
		{runcontrol.KindPark, "have a run's current owner yield once, holding nothing"},
		{runcontrol.KindFinish, "ship this run (!! scope) from its next boundary"},
		{runcontrol.KindHoldMerge, "hold automatic merge on a pushed PR until explicitly released"},
		{runcontrol.KindReleaseMerge, "release the exact automatic merge hold shown by control show without starting a merge"},
	} {
		kind := c.kind
		g.Register(&Command{Shared: []sharedOperation{controlOperation(kind, c.summary)},
			Name:    string(kind),
			Summary: c.summary,
			Run: func(args []string, stdout, stderr io.Writer) int {
				return runControlSubmit(kind, args, stdout, stderr)
			},
			argKind: argProjectRun,
		})
	}
	g.Register(&Command{Shared: []sharedOperation{controlOperation(runcontrol.KindResume, "Release this exact run hold at the observed control revision. Requires its own explicit request and starts nothing.")},
		Name:    "resume",
		Summary: "release a run's hold so a later docket ride may continue it; starts nothing",
		Run:     runControlResume,
		argKind: argProjectRun,
	})
	g.Register(&Command{Shared: []sharedOperation{controlShowOperation},
		Name:    "show",
		Summary: "show a run's owner, hold, requests and conversation command",
		Run:     runControlShow,
		argKind: argProjectRun,
	})
	RegisterGroup(g)
}

func runControlSubmit(kind runcontrol.Kind, args []string, stdout, stderr io.Writer) int {
	verb := "control " + string(kind)
	fs := flag.NewFlagSet(verb, flag.ContinueOnError)
	fs.SetOutput(stderr)
	id := fs.String("id", "", "request id; a retry with the same id reads back the recorded request")
	var reason, holdID string
	var extra string
	switch kind {
	case runcontrol.KindHoldMerge:
		fs.StringVar(&reason, "reason", "", "single-line reason for keeping the PR open")
		extra = " [--reason <reason>]"
	case runcontrol.KindReleaseMerge:
		fs.StringVar(&holdID, "hold-id", "", "release this specific hold request")
		extra = " [--hold-id <id>]"
	}
	fs.Usage = func() { moePrintf(stderr, "usage: moe %s [--id <id>]%s <project>/<run>\n", verb, extra) }
	root, md, code := controlArgs(fs, args, stderr, verb)
	if code != 0 {
		return code
	}
	if err := controlPolicy(md); err != nil {
		moePrintf(stderr, "%s: %v\n", verb, err)
		return 1
	}
	givenHoldID := false
	fs.Visit(func(f *flag.Flag) { givenHoldID = givenHoldID || f.Name == "hold-id" })
	if kind == runcontrol.KindReleaseMerge && !givenHoldID {
		f, err := runcontrol.Load(root, md.Project, md.ID)
		if err != nil {
			moePrintf(stderr, "%s: %v\n", verb, err)
			return 1
		}
		holdID = f.MergeHoldID
		if prev, ok := f.Find(*id); ok && prev.Kind == kind {
			holdID = prev.MergeHoldID
		}
	}
	req := runcontrol.Request{ID: *id, Kind: kind, Reason: reason, MergeHoldID: holdID}
	if req.ID == "" {
		req.ID = runcontrol.NewID()
	}
	r, note, err := deliverControl(root, md, req)
	if err != nil {
		moePrintf(stderr, "%s: %v\n", verb, err)
		return 1
	}
	rb, err := readBack(root, md, r, note)
	if err != nil {
		moePrintf(stderr, "%s: %v\n", verb, err)
		return 1
	}
	if rb.note != "" {
		moePrintf(stderr, "%s: %s\n", verb, rb.note)
	}
	r = rb.req
	key := md.Project + "/" + md.ID
	switch {
	case r.ID == "":
		moePrintf(stdout, "%s: %s\n", key, rb.desc)
	case rb.owed:
		moePrintf(stdout, "%s: existing request %s %s — %s\n", key, r.Kind, r.ID, rb.desc)
	case r.ID != req.ID:
		moePrintf(stdout, "%s: already satisfied by %s %s — %s\n", key, r.Kind, r.ID, rb.desc)
	default:
		moePrintf(stdout, "%s %s on %s: %s\n", r.Kind, r.ID, key, rb.desc)
	}
	if kind == runcontrol.KindHandoff {
		if cmd := conversationCommand(md, r.Stage, r.Agent); cmd != "" {
			moePrintf(stdout, "continue the conversation: %s\n", cmd)
		}
	}
	return 0
}

func runControlResume(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("control resume", flag.ContinueOnError)
	fs.SetOutput(stderr)
	id := fs.String("id", "", "request id; a retry with the same id reads back the recorded resume")
	fs.Usage = func() {
		moePrintln(stderr, "usage: moe control resume [--id <id>] <project>/<run>")
		moePrintln(stderr, "")
		moePrintln(stderr, "Takes the run's owner guard, then clears its hold (or retires an")
		moePrintln(stderr, "unknown-outcome recovery) so a later docket ride may continue it.")
		moePrintln(stderr, "Starts nothing. While another invocation owns the run or a session")
		moePrintln(stderr, "is unresolved, the hold stays. To continue the conversation now, run")
		moePrintln(stderr, "the stage command it prints instead — that also clears the hold.")
	}
	root, md, code := controlArgs(fs, args, stderr, "control resume")
	if code != 0 {
		return code
	}
	release, ok := ownRunForMutation(root, md.Project, md.ID, stderr)
	if !ok {
		return 1
	}
	defer release()
	r, released, err := runcontrol.Resume(root, md.Project, md.ID, heldRun(root, md.Project, md.ID),
		runcontrol.Request{ID: *id})
	if err != nil {
		moePrintf(stderr, "control resume: %v\n", err)
		return 1
	}
	key := md.Project + "/" + md.ID
	switch {
	case released:
		moePrintf(stdout, "%s: %s; a later docket ride may continue it\n", key, r.Outcome)
	case r.ID != "":
		moePrintf(stdout, "%s: resume %s already recorded — %s\n", key, r.ID, r.Outcome)
	default:
		moePrintf(stdout, "%s was not held\n", key)
	}
	if cmd := conversationCommand(md, "", ""); cmd != "" {
		moePrintf(stdout, "continue now: %s\n", cmd)
	}
	return 0
}

func runControlShow(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("control show", flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.Usage = func() { moePrintln(stderr, "usage: moe control show <project>/<run>") }
	root, md, code := controlArgs(fs, args, stderr, "control show")
	if code != 0 {
		return code
	}
	key := md.Project + "/" + md.ID
	moePrintf(stdout, "%s (%s, %s)\n", key, md.Workflow, md.Status)
	now := time.Now()
	o := ObserveRuns(root, []*run.Metadata{md}, now)[key]
	for _, line := range o.Details(now) {
		moePrintf(stdout, "  %s\n", line)
	}
	if o.ProgressErr != nil {
		return 1
	}
	if o.ControlErr != nil {
		// Never "not held": an unreadable record refuses motion.
		moePrintf(stdout, "  control: unreadable — %v\n", o.ControlErr)
		return 1
	}
	f := o.Control
	stage, agent := conversationAddress(md, o.Live)
	switch {
	case f.Hold != nil:
		r, _ := f.Find(f.Hold.Request)
		moePrintf(stdout, "  hold: %s %s — %s\n", f.Hold.Kind, f.Hold.Request, holdPhase(o, r))
		if f.Hold.Stage != "" {
			stage, agent = f.Hold.Stage, f.Hold.Agent
		}
	default:
		moePrintln(stdout, "  hold: none")
	}
	if f.Recovery != nil {
		moePrintf(stdout, "  recovery required: %s (%s)\n", f.Recovery.Reason, f.Recovery.Request)
	}
	if f.Hold != nil || f.Recovery != nil {
		moePrintf(stdout, "  release: moe control resume %s\n", key)
	}
	for _, line := range o.localLines() {
		moePrintf(stdout, "  %s\n", line)
	}
	if cmd := conversationCommand(md, stage, agent); cmd != "" {
		moePrintf(stdout, "  conversation: %s\n", cmd)
	}
	for _, r := range f.Requests {
		moePrintf(stdout, "  %s %s %s — %s\n", r.AcceptedAt.Format("2006-01-02 15:04"), r.Kind, r.ID, o.describe(r))
	}
	if o.UnrecordedErr != nil {
		return 1 // what the requests read as is incomplete
	}
	return 0
}

func controlArgs(fs *flag.FlagSet, args []string, stderr io.Writer, verb string) (string, *run.Metadata, int) {
	if err := fs.Parse(reorderFlags(fs, args)); err != nil {
		return "", nil, 2
	}
	if fs.NArg() != 1 {
		fs.Usage()
		return "", nil, 2
	}
	projectID, runID, err := splitProjectRun(fs.Arg(0))
	if err != nil {
		moePrintf(stderr, "%s: %v\n", verb, err)
		return "", nil, 2
	}
	root, err := findRoot(stderr)
	if err != nil {
		return "", nil, 1
	}
	if err := requireProject(root, projectID); err != nil {
		moePrintf(stderr, "%s: %v\n", verb, err)
		return "", nil, 1
	}
	md, err := run.Load(root, projectID, runID)
	if err != nil {
		moePrintf(stderr, "%s: %v\n", verb, err)
		return "", nil, 1
	}
	return root, md, 0
}

// describeRequest is one line of what a request is waiting for or what
// became of it.
func describeRequest(r runcontrol.Request) string {
	var s string
	switch r.State {
	case runcontrol.StateAccepted:
		s = "accepted, waiting for the owner's next boundary"
	case runcontrol.StateApplied:
		s = "applied at " + r.Boundary + ", outcome not yet recorded"
	default:
		s = string(r.State)
		if r.Boundary != "" {
			s += " at " + r.Boundary
		}
	}
	if r.Outcome != "" && r.State != runcontrol.StateApplied {
		s += " — " + r.Outcome
	}
	return s
}

// readback is a delivered request as status surfaces now describe it.
type readback struct {
	req  runcontrol.Request // as the record now carries it
	desc string             // with local evidence overlaid
	owed bool               // its outcome is known only locally
	note string             // delivery's aside
}

// readBack re-reads the request delivery returned — which may be another
// request (a finish coalesced onto the open one) or one settled since —
// with the local receipts, so a reply never calls an outcome its owner
// already knows pending. note only promises the owner's next boundary
// while nothing says the request has ended. Delivery has succeeded by
// now: a failed read — of the record, or of the local receipts that may
// say how it ended — names the id to retry with rather than implying
// nothing was recorded.
func readBack(root string, md *run.Metadata, r runcontrol.Request, note string) (readback, error) {
	if r.ID == "" {
		return readback{desc: "automatic merge has no hold"}, nil
	}
	if r.Kind.IsMergeControl() {
		return readback{req: r, desc: describeRequest(r), note: note}, nil
	}
	f, err := runcontrol.Load(root, md.Project, md.ID)
	cur, ok := f.Find(r.ID)
	if err == nil && !ok {
		err = fmt.Errorf("the record has no request %s", r.ID)
	}
	o := RunObservation{Control: f}
	if err == nil {
		if o.Unrecorded, err = runcontrol.Unrecorded(root, md.Project, md.ID); err != nil {
			err = fmt.Errorf("local receipts unreadable: %w", err)
		}
	}
	if err != nil {
		return readback{}, fmt.Errorf("%s %s was returned and delivery is not rolled back, but reading it back failed (%v); retry with the same id (%s) to read it", r.Kind, r.ID, err, r.ID)
	}
	_, owed := o.owedReceipt(cur)
	if note != "" && !cur.Settled() && !owed && !o.outcomeUnknown(cur) {
		note += " — it applies at the owner's next boundary"
	}
	return readback{req: cur, desc: o.describe(cur), owed: owed, note: note}, nil
}

// holdPhase distinguishes a hold whose owner is still settling from one
// that is ready to resume. The receipt alone does not prove ownership
// was released; `show` prints the guard alongside it. Local evidence
// that cannot be read or makes no sense supports neither claim.
func holdPhase(o RunObservation, r runcontrol.Request) string {
	if _, owed := o.owedReceipt(r); owed || r.Settled() {
		return "held, ready to resume"
	}
	if o.outcomeUnknown(r) {
		return "held, outcome unknown"
	}
	return "held, current turn settling"
}

// conversationAddress is the conversation a human picks up: the stage
// actually running or last run, and its backend — not the next pending
// stage, and not the furthest stage with a session (a review→code
// kickback leaves review's session behind code's newer turn).
//
// In order: the live owner's stage and backend once its agent has
// launched — a stage's first turn has no session in the canonical
// metadata until it settles, but it is the conversation being had; the
// live owner's stage when it already has a conversation (admission or a
// quota wait, before a new agent starts); the run's last settled turn
// (run.Metadata.LastTurn); and, for runs that settled no turn since that
// was recorded, the furthest stage in workflow order with a session.
// When the backend is not known it prefers the run's sticky agent among
// the stage's sessions, and otherwise names none, leaving the stage
// verb's normal resolution.
func conversationAddress(md *run.Metadata, live *runsock.Status) (stage, agent string) {
	if live != nil && live.Stage != "" && live.Agent != "" {
		return live.Stage, live.Agent
	}
	if live != nil && live.Stage != "" {
		if doc := md.Documents[live.Stage]; doc != nil && doc.HasSession() {
			return live.Stage, stageAgent(md, live.Stage)
		}
	}
	if t := md.LastTurn; t != nil && t.Stage != "" {
		return t.Stage, t.Agent
	}
	wf, err := LookupWorkflow(md.Workflow)
	if err != nil {
		return "", ""
	}
	stages := wf.Stages()
	slices.Reverse(stages)
	for _, s := range stages {
		if doc := md.Documents[s]; doc != nil && doc.HasSession() {
			return s, stageAgent(md, s)
		}
	}
	return "", ""
}

// stageAgent is the backend of stage's conversation when the run says
// which: its only session, or the sticky agent among several.
func stageAgent(md *run.Metadata, stage string) string {
	var agents []string
	for a, id := range md.Documents[stage].Sessions {
		if id != "" {
			agents = append(agents, a)
		}
	}
	sort.Strings(agents)
	switch {
	case len(agents) == 1:
		return agents[0]
	case slices.Contains(agents, md.Agent):
		return md.Agent
	}
	return ""
}

// conversationCommand is the stage verb that resumes a conversation
// interactively, or "" when the run has no conversation or registered
// stage command to resume it. stage == "" derives the address from the run.
func conversationCommand(md *run.Metadata, stage, agent string) string {
	if md.Status != run.StatusInProgress {
		return ""
	}
	if stage == "" {
		stage, agent = conversationAddress(md, nil)
	}
	if stage == "" {
		return ""
	}
	g, err := LookupGroup(md.Workflow)
	if err != nil || g.Lookup(stage) == nil {
		return ""
	}
	cmd := fmt.Sprintf("moe %s %s %s/%s", md.Workflow, stage, md.Project, md.ID)
	if agent != "" {
		cmd += " --agent " + agent
	}
	return cmd
}

// controlDialTimeout bounds each exchange with a live owner.
var controlDialTimeout = 3 * time.Second

// controlDeliveryError means the owner may have recorded the request and
// the caller could not confirm its outcome.
type controlDeliveryError struct{ error }

func (e *controlDeliveryError) Unwrap() error { return e.error }

// deliverControl sends to the answering owner so the write is serialized
// with its transitions. Without an endpoint, the journal writer can
// record a request for the next boundary. A park naming an owner must
// reach that generation. After a lost reply, other requests can use the
// same ID under the repository lock to read back or record the effect.
func deliverControl(root string, md *run.Metadata, req runcontrol.Request) (runcontrol.Request, string, error) {
	id := runsock.Identity{Root: root, Project: md.Project, Run: md.ID}
	dir := runsock.RuntimeDir()
	ctx, cancel := context.WithTimeout(context.Background(), controlDialTimeout)
	defer cancel()
	st, statusErr := runsock.ReadStatus(ctx, dir, id)
	if statusErr != nil && !errors.Is(statusErr, runsock.ErrNoOwner) {
		return runcontrol.Request{}, "", statusErr
	}
	var live *runsock.Status
	if statusErr == nil {
		live = &st
	}
	if req.Kind == runcontrol.KindHandoff && req.Stage == "" {
		req.Stage, req.Agent = conversationAddress(md, live)
	}
	addressed := req.Kind == runcontrol.KindPark && req.Owner != ""
	if addressed && (live == nil || live.Generation != req.Owner) {
		return runcontrol.Request{}, "", refusal.Mark(runcontrol.ErrNoOwner)
	}

	var deliveryErr error
	if live != nil {
		if req.Kind == runcontrol.KindPark && !addressed {
			// A previously recorded park keeps its original generation.
			r, err := runcontrol.Submit(root, md.Project, md.ID, req)
			if err == nil || !errors.Is(err, runcontrol.ErrNoOwner) {
				return r, "", err
			}
			req.Owner = st.Generation
		}
		generation := req.Owner
		if req.Kind.IsMergeControl() {
			generation = st.Generation
		}
		r, _, err := runsock.SendControl(ctx, dir, id, generation, req)
		if err == nil {
			return r, "", nil
		}
		if errors.Is(err, runsock.ErrNoOwner) {
			if addressed {
				return runcontrol.Request{}, "", refusal.Mark(fmt.Errorf("%w: %v", runcontrol.ErrNoOwner, err))
			}
			statusErr = err
		} else if req.Kind.IsMergeControl() && !refusal.Is(err) {
			deliveryErr = err
		} else if _, uncertain := errors.AsType[*runsock.DeliveryError](err); uncertain {
			// An unclassified reply from an older owner cannot establish
			// what the writer did. Keep the original ID for reconciliation.
			if _, legacy := errors.AsType[*runsock.RefusedError](err); addressed || legacy {
				return runcontrol.Request{}, "", &controlDeliveryError{err}
			}
			deliveryErr = err
		} else {
			return runcontrol.Request{}, "", err
		}
	}

	if req.Kind.IsMergeControl() {
		r, err := writeMergeControl(root, md, req)
		if deliveryErr != nil && err != nil {
			return runcontrol.Request{}, "", &controlDeliveryError{fmt.Errorf("owner acknowledgement unavailable (%v), readback failed (%v). Retry with %s", deliveryErr, err, mergeControlRetryFlags(req))}
		}
		return r, "", err
	}

	// Distinguish a silent owner from a departed one before submitting.
	// An unsettled receipt may still belong to an owner that already left.
	var busy bool
	if deliveryErr == nil {
		var err error
		busy, err = runowner.Busy(root, md.Project, md.ID)
		if err != nil {
			return runcontrol.Request{}, "", err
		}
	}
	r, err := runcontrol.Submit(root, md.Project, md.ID, req)
	if deliveryErr != nil {
		if err != nil {
			return runcontrol.Request{}, "", &controlDeliveryError{fmt.Errorf("owner acknowledgement lost (%v) and it could not be confirmed (%v); retry with --id %s", deliveryErr, err, req.ID)}
		}
		return r, "saved; the owner's acknowledgement was lost", nil
	}
	if err != nil {
		if req.Kind == runcontrol.KindPark && errors.Is(err, runcontrol.ErrNoOwner) {
			return runcontrol.Request{}, "", fmt.Errorf("%w; no owner of %s answered (%v)", err, id, statusErr)
		}
		return runcontrol.Request{}, "", err
	}
	if busy && !r.Settled() {
		return r, "saved; owner acknowledgement unavailable", nil
	}
	return r, "", nil
}

// writeMergeControl only uses its own guard. An execution owner can
// write through its endpoint, while a heartbeat owns a guard with no endpoint.
func writeMergeControl(root string, md *run.Metadata, req runcontrol.Request) (r runcontrol.Request, err error) {
	owner, err := runowner.Acquire(root, md.Project, md.ID)
	if runowner.IsBusy(err) {
		return r, refusal.Mark(fmt.Errorf("%s/%s is busy. Retry the merge control when its owner is available: %w", md.Project, md.ID, err))
	}
	if err != nil {
		return r, err
	}
	defer owner.ReleaseInto(&err)
	r, err = runcontrol.SetMergeHold(owner, req)
	if err != nil && !refusal.Is(err) {
		err = fmt.Errorf("%w (retry with %s to confirm the outcome)", err, mergeControlRetryFlags(req))
	}
	return r, err
}

func mergeControlRetryFlags(req runcontrol.Request) string {
	flags := "--id " + quoteControlArgument(req.ID)
	if req.Kind == runcontrol.KindReleaseMerge {
		flags += " --hold-id " + quoteControlArgument(req.MergeHoldID)
	}
	return flags
}

func quoteControlArgument(value string) string {
	return "'" + strings.ReplaceAll(value, "'", "'\\''") + "'"
}
