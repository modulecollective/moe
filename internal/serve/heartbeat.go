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

	"github.com/modulecollective/moe/internal/overrides"
	"github.com/modulecollective/moe/internal/project"
	"github.com/modulecollective/moe/internal/run"
)

// The resident heartbeat: the clock that keeps the docket moving when the
// operator walks away.
//
// Everything here is a ticker, a gate check and a child spawn. It decides
// nothing — on each tick it asks the cli-side gate for its verdict, and if
// the gate offers a start it runs one `moe docket ride` as a child of the
// selected job host (a local PTY, or a Rex block — rex.go). The ride walks
// the docket again and starts its one pick: only what the operator put on
// the docket is ever started.
//
// Three properties are load-bearing:
//
//   - **Armed or nothing.** No Options.Dynamic, no ticker. An unarmed
//     serve starts no agent work at all, which makes the fallback for
//     every failure here "the status quo". (The journal pusher runs
//     unarmed too; it drains commits, it starts nothing — pusher.go.)
//   - **Idle ticks spend no agent turns.** Even with an empty docket the
//     gate refreshes the journal and can rebase local commits.
//   - **The binary on disk is what runs.** Spawning the CLI as a child
//     rather than calling in-process means a rebuilt `moe` takes effect
//     at the next tick.

// heartbeatInterval sets the fixed cadence of journal refresh and dispatch.
// Rides run one at a time, so the tick is also the gap between
// one ride finishing and the next starting — an idle slot with work
// parked. Short keeps that gap small. Variable rather than const so tests
// can shorten it.
var heartbeatInterval = 5 * time.Minute

// heartbeatBackoffCap bounds the exponential cool-off. Twenty-four skipped
// ticks is two hours of quiet at the default cadence — long enough that a
// night of exhausted plan limits or a dead network mints a handful of
// failed rides rather than a pile, short enough that the loop comes
// back on its own once the vendor does.
const heartbeatBackoffCap = 24

// heartbeatChildPrefix labels project ride jobs in the child registry
// and Rex. A restarted serve uses the same label to reconcile its jobs;
// the registry supplies single-flight, notifications and local shutdown.
const heartbeatChildPrefix = "heartbeat:"

// DocketSubject is the activity record's key for the docket ride: its row,
// its backoff ledger and its child id (heartbeatChildPrefix + DocketSubject).
// The gate's tick verdict leads with a decision under the same key.
const DocketSubject = "docket"

// HeartbeatDecision is one project's verdict for one tick: whether to
// ride it, whether a stand-down held a ride that wanted to run, and
// the gate's own words for why.
//
// The reason is the display string, not a code. Every one of them is a
// sentence the gate already had to compose to make the call, so
// returning them costs the gate nothing and buys the operator the whole
// trace — "the journal moved", "a ride already surveyed the current
// tip", "new docket rides paused". Nothing parses them
// back, and nothing branches on them.
//
// Held is what keeps that true now that /serve renders only the
// non-trivial. The gate produces two kinds of quiet: nothing to do (the
// background hum) and held — a ride blocked by something the operator
// can act on. Only the second earns a row and a line in the ring, and
// the split rides on this bit rather than on matching the reason text.
type HeartbeatDecision struct {
	Project string
	Ride    bool
	Held    bool
	Reason  string
	// PRStates is what this tick saw on the project's recorded PRs, for
	// the board row only: every project is polled, paused and quota-held
	// ones included, and nothing here acts on it.
	PRStates []PRState `json:"-"`
}

// PRState is one pushed run's PR as of a tick: the run key, the PR URL
// observed, PRCIFailed or PRCIPending (or "" for green and unknown, which
// the board renders alike as awaiting merge), and Hold, the tick's docket
// walk reason when the run is the held head: the operator must act on it.
// A run with neither a CI verdict nor a Hold publishes nothing.
type PRState struct {
	Run             string `json:"run"`
	PR              string `json:"pr"`
	CI              string `json:"ci"`
	RepairExhausted bool   `json:"repair_exhausted,omitempty"`
	Hold            string `json:"hold,omitempty"`
}

const (
	PRCIFailed  = "failed"
	PRCIPending = "pending"
)

// Heartbeat is the cli-side gate the ticker consults. Implemented by
// cli's heartbeatGate; nil on Options disables the heartbeat entirely,
// which is how every test that doesn't care about it opts out.
type Heartbeat interface {
	// Due returns the tick's verdict after session cleanup, PR merges,
	// reconciliation and red-branch filing: a decision keyed DocketSubject
	// whose Ride says whether to spawn the docket ride, and one display
	// decision per docket entry with its state. Warn-only: a failed read
	// stands the tick down rather than failing it.
	Due(log io.Writer) []HeartbeatDecision
}

// rideObserver is server.rideObserver's shape.
type rideObserver interface {
	Dispatching()
	RideEnded(subject string, clean bool)
}

// heartbeat is the ticker's own state: per project, the cool-off a run
// of failures earned and how much of it is left. Guarded because the
// tick reads it on the ticker goroutine while each ride's watcher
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

// record folds one finished ride into the ledger and returns the run of
// failures it now stands at and the cool-off it earned (0, 0 for a clean
// ride, which resets both). The activity record keeps a copy for the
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
// tick off exponentially and a clean ride resets it — deliberately
// generic, so a night of exhausted plan limits, a dead network and a
// broken `gh` all read the same. There is no vendor-error parsing and no
// budget accounting here on purpose: the first failure's run, left open
// on the dash's ACTIVE list, is the operator's tell, and the backoff is
// only what keeps a dead vendor from minting a pile of them by morning.
func (s *server) runHeartbeat(ctx context.Context) {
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
// state, spawn what's left, and record the whole verdict set — ridden and
// skipped alike — into the activity record both dashes read.
//
// The tick is recorded once, after the ticker has had its say. A ride
// verdict the ticker then held is rewritten to the hold first, so the
// ring never announces a ride that did not start.
func (s *server) heartbeatTick() {
	hostErr := s.reconcileHost()
	now := time.Now()
	decisions := s.opts.Heartbeat.Due(s.syncWriter())

	var due []HeartbeatDecision
	for _, d := range decisions {
		if d.Ride {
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
		s.logf("heartbeat: ride held — %s", reason)
		holdDue(decisions, reason, true)
		record()
		for _, d := range due {
			s.activity.recordSkip(d.Project, reason, true, 0, 0)
		}
		s.saveActivity()
		return
	}
	// Backoff is one ledger, keyed on the docket ride, because one ride
	// failing stalls every entry alike.
	if cooling, left, fails := s.heartbeat.cooling(DocketSubject); cooling {
		s.logf("heartbeat: cooling off after %d failure(s) — %d tick(s) left", fails, left)
		// The gate wanted these ridden and the backoff held them, so its
		// reason is not what happened.
		reason := fmt.Sprintf("cooling off after %d failure(s)", fails)
		holdDue(decisions, reason, false)
		record()
		s.activity.recordSkip(DocketSubject, reason, false, fails, left)
		for _, d := range due {
			s.activity.recordSkip(d.Project, reason, false, fails, left)
		}
		s.saveActivity()
		return
	}
	// An unsettled heartbeat child holds the single automatic ride slot
	// across projects, including after Rex adoption. Its ride can span
	// several ticks. The active ride's row explains the wait, so the
	// heartbeat records it as quiet.
	// Explicit conversation handoffs use a separate dispatcher and can
	// run alongside the ride.
	if s.children.rideActive() {
		// A ride serve cannot bind to its job holds the slot, and every due
		// row, the root's included, says why.
		if reason := s.children.rideHold(); reason != "" {
			s.logf("heartbeat: ride held — %s", reason)
			holdDue(decisions, reason, true)
			record()
			return
		}
		// The root project's record backs the live ride's own row, which
		// renders its reason; that row must not say it waits on itself.
		// Clearing Ride keeps the ring from announcing a second ride.
		for i := range decisions {
			if decisions[i].Project == DocketSubject {
				decisions[i].Ride = false
			}
		}
		holdDue(decisions, "waiting on the running ride", false)
		record()
		return
	}
	// The successful locked read is the admission boundary. Release before
	// host/process work; a later pause lets this ride finish.
	if err := overrides.Check(s.opts.Root); err != nil {
		holdDue(decisions, err.Error(), true)
		record()
		return
	}

	record()
	if s.rideObserver != nil {
		s.rideObserver.Dispatching()
	}
	args := []string{"docket", "ride", "--emit-run", rideRunPath(s.opts.Root, DocketSubject)}
	id := heartbeatChildPrefix + DocketSubject
	if _, err := s.children.spawn(id, s.opts.MoeBin, args, s.opts.Root, s.opts.Logger); err != nil {
		s.logf("heartbeat: spawn docket ride: %v", err)
		return
	}
	s.logf("heartbeat: riding the docket — %s", due[0].Reason)
}

// holdDue rewrites the gate's ride verdicts in place to the ticker's
// hold, so the tick records what happened rather than what was asked.
func holdDue(decisions []HeartbeatDecision, reason string, held bool) {
	for i := range decisions {
		if decisions[i].Ride {
			decisions[i].Ride, decisions[i].Held, decisions[i].Reason = false, held, reason
		}
	}
}

// completeHeartbeat records a docket ride's outcome once its child
// exits, into the backoff ledger: a real failure cools the clock, a clean
// ride, a park or nothing to start resets it, and a quota deferral leaves
// it alone (the deferred run is held by the floor until its retry time).
func (s *server) completeHeartbeat(projectID string, c *child) {
	failed := c.exitErr != nil
	deferred := quotaDeferred(c.exitErr)
	if s.rideObserver != nil {
		s.rideObserver.RideEnded(projectID, !failed)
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
	s.activity.recordRideEnd(projectID, time.Now(), !failed, fails, skip)
	if deferred {
		s.activity.recordQuotaDeferral(projectID, s.quotaDeferralReason(s.activity.rideRun(projectID)))
	}
	s.saveActivity()
}

func quotaDeferred(err error) bool {
	var exited interface{ ExitCode() int }
	return errors.As(err, &exited) && exited.ExitCode() == run.ExitQuotaDeferred
}

// quotaDeferralReason names the run a ride deferred and its retry time,
// read from the deferral the ride journalled against it.
func (s *server) quotaDeferralReason(runKey string) string {
	reason := "deferred for quota"
	if runKey == "" {
		return reason
	}
	reason = runKey + " " + reason
	if idx, err := run.BuildJournalIndex(s.opts.Root); err == nil {
		if r, ok := idx.QuotaRetries[runKey]; ok {
			reason += " until " + r.NotBefore.Local().Format("2006-01-02 15:04:05 MST")
		}
	}
	return reason
}

// rideRunPath is where the docket ride writes the run it rode, as
// <project>/<slug> — the key's way back across the process boundary, so
// /serve can name what a ride is riding. One file, owned by serve: cleared
// before every spawn, so an absent file always means "nothing ridden yet",
// never a run from some earlier ride.
//
// Under `.moe/`, which carries a `*` gitignore — rides never dirty the
// tree.
func rideRunPath(root, projectID string) string {
	return filepath.Join(root, ".moe", "ride-"+projectID)
}

// clearRideRun drops a project's emit file. Called before each spawn:
// a file left by a ride whose exit serve never saw (a restart mid-ride)
// would otherwise be read as the new ride's run.
func clearRideRun(root, projectID string) error {
	err := os.Remove(rideRunPath(root, projectID))
	if os.IsNotExist(err) {
		return nil
	}
	return err
}

// readRideRun returns the run key a live ride has already written, or ""
// when there is nothing there yet. Shape-validated because this is a file
// boundary; whether the run exists is takeRideRun's check.
func readRideRun(root, subject string) string {
	body, err := os.ReadFile(rideRunPath(root, subject))
	if err != nil {
		return ""
	}
	key := strings.TrimSpace(string(body))
	p, slug, ok := strings.Cut(key, "/")
	if !ok || !project.ValidID(p) || !slugPattern.MatchString(slug) {
		return ""
	}
	return key
}

// takeRideRun is the exit-time read: the key, then the file goes. The
// run has to still exist, because a link to a run that isn't there is
// worse than plain text.
func takeRideRun(root, subject string) string {
	key := readRideRun(root, subject)
	_ = clearRideRun(root, subject)
	if key == "" {
		return ""
	}
	p, slug, _ := strings.Cut(key, "/")
	if _, err := os.Stat(filepath.Join(root, run.Dir(p, slug), "run.json")); err != nil {
		return ""
	}
	return key
}

// heartbeatProject returns the project a child id names when the child
// is a heartbeat ride, and "" otherwise. Callers use it to get from a
// child id back to the ridden project: the exit hook to claim the run the
// ride minted, the dashboard to link an event's project row.
func heartbeatProject(childID string) string {
	p, ok := strings.CutPrefix(childID, heartbeatChildPrefix)
	if !ok || !project.ValidID(p) {
		return ""
	}
	return p
}

// logRideExit writes the ride's ending to serve's log, which is the
// only channel here that outlives the process. The exit error, the
// output tail and the minted slug are held by the child registry and the
// activity ring, both of which reset on restart — so an account of a
// ride that died before the last restart had to be dug out of dangling
// commits. The log is already durable and already rotated wherever
// serve runs under a supervisor, so the trace rides it rather than a
// new artifact.
//
// Emitted as a single logf: the header and its tail lines have to stay
// contiguous, and other goroutines are writing to the same stream.
func (s *server) logRideExit(project string, exitErr error, tail, runID string) {
	minted := "rode nothing"
	if runID != "" {
		minted = "rode " + runID
	}
	if exitErr == nil {
		// The clean line is what makes the log a ledger: "what became of
		// run X" is a grep for the slug either way it ended.
		s.logf("heartbeat: %s ride clean, %s", project, minted)
		return
	}
	if quotaDeferred(exitErr) {
		s.logf("heartbeat: %s %s", project, s.quotaDeferralReason(runID))
		return
	}
	var b strings.Builder
	fmt.Fprintf(&b, "heartbeat: %s ride failed (%v), %s", project, exitErr, minted)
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
