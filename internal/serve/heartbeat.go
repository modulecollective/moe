package serve

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/modulecollective/moe/internal/project"
	"github.com/modulecollective/moe/internal/run"
	"github.com/modulecollective/moe/internal/servepause"
)

// The resident heartbeat: the clock that makes MoE's find → order →
// start loop survive the operator walking away.
//
// Everything here is a ticker, a gate check and a child spawn. It
// decides nothing — on each tick it asks the cli-side gate which
// projects warrant a look, and if any does runs one `moe pulse new
// --dynamic --heartbeat` as a child of the selected job host (a local
// PTY, or a Rex block — rex.go), plus the --emit-run plumbing documented
// below. --heartbeat is the clock signing its own work,
// which is what lets the per-project mode (`moe project mode`) cap the
// clock rather than the operator: the gate never sweeps a paused
// project.
// The sweep that child runs is the only automatic pulse there is, held
// to a fixed floor: only settled designs with nobody inside get
// started, every ride walks test and review, and every act it takes is
// journal-marked.
//
// Three properties are load-bearing:
//
//   - **Armed or nothing.** No Options.Dynamic, no ticker. An unarmed
//     serve starts no agent work at all, which makes the fallback for
//     every failure here "the status quo". (The journal pusher runs
//     unarmed too; it drains commits, it starts nothing — pusher.go.)
//   - **A quiet board is free.** The gate is read-only and cheap, so a
//     project with no delta and no parked settled work costs no agent
//     turn, no run and no journal noise. That is what lets the cadence
//     be baked rather than tuned.
//   - **The binary on disk is what runs.** Spawning the CLI as a child
//     rather than calling in-process means a rebuilt `moe` takes effect
//     at the next tick — the stale-binary-tail problem doesn't extend to
//     the heartbeat.

// heartbeatInterval is the tick. Baked, not configurable: the gate makes
// quiet ticks free, and a knob here would be one more thing to get
// wrong. Sweeps run one at a time, so the tick is also the gap between
// one sweep finishing and the next starting — an idle slot with work
// parked. Short keeps that gap small. Variable rather than const so tests
// can shorten it.
var heartbeatInterval = 5 * time.Minute

// heartbeatBackoffCap bounds the exponential cool-off. Twenty-four skipped
// ticks is two hours of quiet at the default cadence — long enough that a
// night of exhausted plan limits or a dead network mints a handful of
// failed sweeps rather than a pile, short enough that the loop comes
// back on its own once the vendor does.
const heartbeatBackoffCap = 24

// heartbeatChildPrefix labels project sweep jobs in the child registry
// and Rex. A restarted serve uses the same label to reconcile its jobs;
// the registry supplies single-flight, notifications and local shutdown.
const heartbeatChildPrefix = "heartbeat:"

// HeartbeatDecision is one project's verdict for one tick: whether to
// sweep it, whether a stand-down held a sweep that wanted to run, and
// the gate's own words for why.
//
// The reason is the display string, not a code. Every one of them is a
// sentence the gate already had to compose to make the call, so
// returning them costs the gate nothing and buys the operator the whole
// trace — "the journal moved", "a sweep already surveyed the current
// tip", "new automatic sweeps paused until …". Nothing parses them
// back, and nothing branches on them.
//
// Held is what keeps that true now that /serve renders only the
// non-trivial. The gate produces two kinds of quiet: nothing to do (the
// background hum) and held — a sweep blocked by something the operator
// can act on. Only the second earns a row and a line in the ring, and
// the split rides on this bit rather than on matching the reason text.
type HeartbeatDecision struct {
	Project string
	Sweep   bool
	Held    bool
	Reason  string
	// PRChecks is the exact external observation the CLI gate offers this survey.
	PRChecks string `json:"-"`
	// PRStates is what this tick saw on the project's recorded PRs, for
	// the board row only: every project is polled, paused and quota-held
	// ones included, and nothing here acts on it.
	PRStates []PRState `json:"-"`
}

// PRState is one pushed run's PR as of a tick: the run key, the PR URL
// observed, and PRCIFailed or PRCIPending. Green and unknown publish
// nothing — the board renders both as awaiting merge.
type PRState struct {
	Run string `json:"run"`
	PR  string `json:"pr"`
	CI  string `json:"ci"`
}

const (
	PRCIFailed  = "failed"
	PRCIPending = "pending"
)

// Heartbeat is the cli-side gate the ticker consults. Implemented by
// cli's heartbeatGate; nil on Options disables the heartbeat entirely,
// which is how every test that doesn't care about it opts out.
type Heartbeat interface {
	// Due returns one decision per project the gate looked at. It runs the
	// reap of dead machine sessions. Otherwise it only decides: it pins
	// nothing for a sweep the ticker may still hold (see Dispatching).
	// Warn-only: a failed read drops a project rather than the tick.
	//
	// Every project's verdict crosses the seam, not just the ones to
	// sweep. "Serve owns the clock, cli owns the judgement" is unchanged
	// — the verdicts already crossed here; now they cross with their
	// reasons attached instead of losing them to stderr.
	Due(log io.Writer) []HeartbeatDecision
	// Dispatching tells the gate that the sweep the last Due asked for is
	// about to spawn, so it pins the dispatch bases that tick offered.
	// Only the ticker knows whether a sweep verdict survives the slot,
	// the backoff and the host; a held tick never calls this, which is
	// what keeps a held project's cursors still. Called before the spawn,
	// because Swept runs on the child's watcher and consumes those bases.
	Dispatching()
	// Swept records that a project's heartbeat sweep has finished, so
	// the sweep's own journal commits don't read as a delta worth
	// sweeping again. clean reports whether the child exited zero, which
	// is the difference between "a survey looked at this board and made
	// its calls" and "a survey died partway" — the gate needs both, and
	// only the first is a reason to stop offering the same parked work.
	Swept(projectID string, clean bool)
}

// heartbeat is the ticker's own state: per project, the cool-off a run
// of failures earned and how much of it is left. Guarded because the
// tick reads it on the ticker goroutine while each sweep's watcher
// writes it on its own.
type heartbeat struct {
	mu    sync.Mutex
	fails map[string]int
	skip  map[string]int
}

func newHeartbeat() *heartbeat {
	return &heartbeat{fails: map[string]int{}, skip: map[string]int{}}
}

// cooling reports whether a project is still serving out a cool-off,
// consuming one tick of it when it is.
func (h *heartbeat) cooling(projectID string) (bool, int, int) {
	h.mu.Lock()
	defer h.mu.Unlock()
	left := h.skip[projectID]
	if left <= 0 {
		return false, 0, h.fails[projectID]
	}
	h.skip[projectID] = left - 1
	return true, left - 1, h.fails[projectID]
}

// record folds one finished sweep into the ledger and returns the run of
// failures it now stands at and the cool-off it earned (0, 0 for a clean
// sweep, which resets both). The activity record keeps a copy for the
// dash, which is why both come back rather than just the skip count.
func (h *heartbeat) record(projectID string, failed bool) (fails, skip int) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if !failed {
		delete(h.fails, projectID)
		delete(h.skip, projectID)
		return 0, 0
	}
	h.fails[projectID]++
	skip = min(1<<(h.fails[projectID]-1), heartbeatBackoffCap)
	h.skip[projectID] = skip
	return h.fails[projectID], skip
}

// runHeartbeat is the ticker loop. Started by ListenAndServe when the
// process is armed and a gate is wired; returns when ctx is cancelled.
//
// Failure cools itself off. Consecutive failed children back a project's
// tick off exponentially and a clean sweep resets it — deliberately
// generic, so a night of exhausted plan limits, a dead network and a
// broken `gh` all read the same. There is no vendor-error parsing and no
// budget accounting here on purpose: the first failure's run, left open
// on the dash's ACTIVE list, is the operator's tell, and the backoff is
// only what keeps a dead vendor from minting a pile of them by morning.
func (s *Server) runHeartbeat(ctx context.Context) {
	t := time.NewTicker(heartbeatInterval)
	defer t.Stop()
	s.logf("heartbeat: armed, every %s", heartbeatInterval)
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			s.heartbeatTick()
		}
	}
}

// heartbeatTick is one pass: ask the gate, filter by the ticker's own
// state, spawn what's left, and record the whole verdict set — swept and
// skipped alike — into the activity record both dashes read.
//
// The tick is recorded once, after the ticker has had its say. A sweep
// verdict the ticker then held is rewritten to the hold first, so the
// ring never announces a sweep that did not start.
func (s *Server) heartbeatTick() {
	hostErr := s.reconcileHost()
	now := time.Now()
	decisions := s.opts.Heartbeat.Due(s.syncWriter())

	var due []HeartbeatDecision
	for _, d := range decisions {
		if d.Sweep {
			due = append(due, d)
		}
	}
	record := func() {
		s.activity.recordTick(now, decisions)
		s.saveActivity()
	}
	if len(due) == 0 {
		record()
		return
	}
	if hostErr != nil {
		reason := hostErr.Error()
		s.logf("heartbeat: sweep held — %s", reason)
		holdDue(decisions, reason, true)
		record()
		for _, d := range due {
			s.activity.recordSkip(d.Project, reason, true, 0, 0)
		}
		s.saveActivity()
		return
	}
	// Backoff is one ledger, keyed on the root project, because one sweep
	// failing stalls every project alike.
	if cooling, left, fails := s.heartbeat.cooling(project.RootID); cooling {
		s.logf("heartbeat: cooling off after %d failure(s) — %d tick(s) left", fails, left)
		// The gate wanted these swept and the backoff held them, so its
		// reason is not what happened.
		reason := fmt.Sprintf("cooling off after %d failure(s)", fails)
		holdDue(decisions, reason, false)
		record()
		s.activity.recordSkip(project.RootID, reason, false, fails, left)
		for _, d := range due {
			s.activity.recordSkip(d.Project, reason, false, fails, left)
		}
		s.saveActivity()
		return
	}
	// An unsettled heartbeat child holds the single automatic sweep slot
	// across projects, including after Rex adoption. Its ride can span
	// several ticks. The active sweep's row explains the wait, so the
	// heartbeat records it as quiet.
	// Explicit conversation handoffs use a separate dispatcher and can
	// run alongside the sweep and its ride.
	if s.children.sweepActive() {
		// The root project's record backs the live sweep's own row, which
		// renders its reason; that row must not say it waits on itself.
		// Clearing Sweep keeps the ring from announcing a second sweep.
		for i := range decisions {
			if decisions[i].Project == project.RootID {
				decisions[i].Sweep = false
			}
		}
		holdDue(decisions, "waiting on the running sweep", false)
		record()
		return
	}
	// The successful locked read is the admission boundary. Release before
	// host/process work; a later pause lets this sweep and its ride finish.
	if err := servepause.Check(s.opts.Root, time.Now); err != nil {
		holdDue(decisions, err.Error(), true)
		record()
		return
	}

	record()
	// --heartbeat is the child saying who invoked it. The command is
	// otherwise spelled exactly like the one an operator types, and each
	// project's mode caps the clock rather than the operator.
	args := []string{"pulse", "new", "--dynamic", "--heartbeat",
		"--emit-run", sweepRunPath(s.opts.Root, project.RootID)}
	if prChecks := due[0].PRChecks; prChecks != "" {
		args = append(args, "--pr-checks", prChecks)
	}
	id := heartbeatChildPrefix + project.RootID
	s.opts.Heartbeat.Dispatching()
	if _, err := s.children.spawn(id, s.opts.MoeBin, args, s.opts.Root, s.opts.Logger); err != nil {
		s.logf("heartbeat: spawn sweep: %v", err)
		return
	}
	for _, d := range due {
		s.logf("heartbeat: sweeping %s — %s", d.Project, d.Reason)
	}
	s.logf("heartbeat: sweeping (%d project(s) due)", len(due))
}

// holdDue rewrites the gate's sweep verdicts in place to the ticker's
// hold, so the tick records what happened rather than what was asked.
func holdDue(decisions []HeartbeatDecision, reason string, held bool) {
	for i := range decisions {
		if decisions[i].Sweep {
			decisions[i].Sweep, decisions[i].Held, decisions[i].Reason = false, held, reason
		}
	}
}

// completeHeartbeat records a sweep's outcome once its child exits: the
// gate's cursors, and the backoff ledger.
//
// The tip cursor moves on failure too, not only on a clean sweep. A
// sweep that died still wrote its run-open commit, and leaving the
// cursor behind it would make the next tick read that commit as fresh
// delta and sweep straight into the same wall — the backoff would be
// pacing a loop it never gets to slow. The exit code is what separates
// that case from a sweep that actually surveyed the board; the gate
// keeps them apart, so the failure path still gets retried on the
// parked-work leg.
//
// Unless the window holds work the survey never saw: Swept declines
// both cursors when unseenWorkIn finds commits inside the sweep's own
// dispatch range, and a failed sweep whose rides landed work meets that
// on the ordinary autonomous path, not only when an operator commits
// mid-sweep. Nothing loops out of the refusal. The backoff ledger
// recorded just below is keyed off the exit code alone, so a declined
// cursor re-offers the board at cool-off pace rather than immediately;
// and the next dispatching tick records its base at the tip as it
// stands then, so the refused range is never re-walked.
//
// dispatched is false for a job adopted from a previous serve's Rex
// session. Swept is skipped then: this serve never recorded the
// dispatch, and the gate's restart path is already conservative — the
// cost is at most one extra look at the board, never a false
// acknowledgement.
func (s *Server) completeHeartbeat(projectID string, c *child, dispatched bool) {
	failed := c.exitErr != nil
	deferred := quotaDeferred(c.exitErr)
	if dispatched {
		s.opts.Heartbeat.Swept(projectID, !failed)
	}
	var fails, skip int
	if deferred {
		// Preserve failure history without charging ordinary quota pacing
		// as a failure or acknowledging the board as clean.
		s.heartbeat.mu.Lock()
		fails, skip = s.heartbeat.fails[projectID], s.heartbeat.skip[projectID]
		s.heartbeat.mu.Unlock()
	} else {
		fails, skip = s.heartbeat.record(projectID, failed)
	}
	if skip > 0 && !deferred {
		s.logf("heartbeat: %s failed (%v) — skipping %d tick(s)", projectID, c.exitErr, skip)
	}
	s.activity.recordSweepEnd(projectID, time.Now(), !failed, fails, skip)
	if deferred {
		s.activity.recordQuotaDeferral(projectID, s.quotaDeferralReason(projectID))
	}
	s.saveActivity()
}

func quotaDeferred(err error) bool {
	var exited interface{ ExitCode() int }
	return errors.As(err, &exited) && exited.ExitCode() == run.ExitQuotaDeferred
}

func (s *Server) quotaDeferralReason(projectID string) string {
	reason := "deferred for quota"
	if idx, err := run.BuildJournalIndex(s.opts.Root); err == nil {
		if next := idx.NextQuotaRetry(projectID); !next.IsZero() {
			reason += " until " + next.Local().Format("2006-01-02 15:04:05 MST")
		}
	}
	return reason
}

// sweepRunPath is where the sweep child for projectID writes its run —
// the slug's way back across the process boundary.
//
// A sweep mints its pulse run inside the child, and the only thing that
// crossed back before this was the exit code, which is why /serve could
// say "moe sweeping (3m)" and never name what it was sweeping into. The
// child writes the slug to this file (`moe pulse new --emit-run`) and
// serve reads it. One file per project, owned by serve: cleared before
// every spawn, so an absent file always means "no run minted", never "a
// run from some earlier sweep".
//
// Under `.moe/`, which carries a `*` gitignore — sweeps never dirty the
// tree.
func sweepRunPath(root, projectID string) string {
	return filepath.Join(root, ".moe", "sweep-"+projectID)
}

// clearSweepRun drops a project's emit file. Called before each spawn:
// a file left by a sweep whose exit serve never saw (a restart mid-sweep)
// would otherwise be read as the new sweep's run.
func clearSweepRun(root, projectID string) error {
	err := os.Remove(sweepRunPath(root, projectID))
	if os.IsNotExist(err) {
		return nil
	}
	return err
}

// readSweepRun returns the run slug a live sweep has already written, or
// "" when there is nothing there yet. Shape-validated because this is a
// file boundary; whether the run exists is not checked here, so a page
// load in the seconds after the slug lands but before the run's opening
// commit can show a link that 404s. takeSweepRun is where that gets
// checked.
func readSweepRun(root, projectID string) string {
	body, err := os.ReadFile(sweepRunPath(root, projectID))
	if err != nil {
		return ""
	}
	slug := strings.TrimSpace(string(body))
	if !slugPattern.MatchString(slug) {
		return ""
	}
	return slug
}

// takeSweepRun is the exit-time read: the slug, then the file goes. The
// run has to still exist, because a link to a run that isn't there is
// worse than the plain text /serve had before.
//
// Note what this does *not* catch: a Ctrl-C'd sweep. disposePulseRun
// closes the run it minted — stamping the skip note over the canvas —
// rather than deleting it, so run.json survives and the link stands.
// That is the better answer anyway: the row points at a real page that
// says the sweep was skipped. The stat covers the states where the run
// genuinely isn't on disk — a mint that failed after the emit write, a
// stale file whose run was since removed by hand.
func takeSweepRun(root, projectID string) string {
	slug := readSweepRun(root, projectID)
	_ = clearSweepRun(root, projectID)
	if slug == "" {
		return ""
	}
	if _, err := os.Stat(filepath.Join(root, run.Dir(projectID, slug), "run.json")); err != nil {
		return ""
	}
	return slug
}

// heartbeatProject returns the project a child id names when the child
// is a heartbeat sweep, and "" otherwise. Callers use it to get from a
// child id back to the swept project: the exit hook to claim the run the
// sweep minted, the dashboard to link an event's project row.
func heartbeatProject(childID string) string {
	p, ok := strings.CutPrefix(childID, heartbeatChildPrefix)
	if !ok || !project.ValidID(p) {
		return ""
	}
	return p
}

// logSweepExit writes the sweep's ending to serve's log, which is the
// only channel here that outlives the process. The exit error, the
// output tail and the minted slug are held by the child registry and the
// activity ring, both of which reset on restart — so an account of a
// sweep that died before the last restart had to be dug out of dangling
// commits. The log is already durable and already rotated wherever
// serve runs under a supervisor, so the trace rides it rather than a
// new artifact.
//
// Emitted as a single logf: the header and its tail lines have to stay
// contiguous, and other goroutines are writing to the same stream.
func (s *Server) logSweepExit(project string, exitErr error, tail, runID string) {
	minted := "no run minted"
	if runID != "" {
		minted = "run " + runID
	}
	if exitErr == nil {
		// The clean line is what makes the log a ledger: "what became of
		// run X" is a grep for the slug either way it ended.
		s.logf("heartbeat: %s swept clean, %s", project, minted)
		return
	}
	if quotaDeferred(exitErr) {
		s.logf("heartbeat: %s %s, %s", project, s.quotaDeferralReason(project), minted)
		return
	}
	var b strings.Builder
	fmt.Fprintf(&b, "heartbeat: %s sweep failed (%v), %s", project, exitErr, minted)
	if tail == "" {
		b.WriteString(" — no output")
	} else {
		b.WriteString(" — last output:")
		for line := range strings.SplitSeq(tail, "\n") {
			b.WriteString("\n  | ")
			b.WriteString(line)
		}
	}
	s.logf("%s", b.String())
}
