package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/modulecollective/moe/internal/docket"
	"github.com/modulecollective/moe/internal/git"
	"github.com/modulecollective/moe/internal/project"
	"github.com/modulecollective/moe/internal/repolock"
	"github.com/modulecollective/moe/internal/run"
	"github.com/modulecollective/moe/internal/serve"
	"github.com/modulecollective/moe/internal/session"
	moesync "github.com/modulecollective/moe/internal/sync"
	"github.com/modulecollective/moe/internal/trailers"
)

// The CLI half of serve's resident heartbeat: the gate that decides
// whether a tick starts the docket ride, plus the cleanup and PR
// bookkeeping the tick performs in serve.
//
// Serve owns the clock, the backoff and the child; every question that
// needs the journal, the docket or the workflow registry is answered here
// and crosses as one callback, which is also what makes the gate testable
// without a listener.
//
// Nothing here starts work the operator has not put on the docket. The
// tick merges only docketed PRs, files a red-branch fix only in a project
// with a docket entry or a run merged in the last day, and offers a start
// only when the walk picks an entry or a mechanical chore is due — whose
// run the ride appends.

// heartbeatGate implements serve.Heartbeat against a bureaucracy root.
// Its state is the merge pacing and this tick's PR observation; every
// other answer is re-derived from the journal each tick, so a serve
// restart loses nothing the walk needs.
type heartbeatGate struct {
	root string
	// beforeReapLock lets tests pause between candidate selection and locking.
	beforeReapLock func()
	journalGate    func(func() error) error

	mu sync.Mutex
	// tickPRs is this tick's observation per project, replaced wholesale by
	// pollPRs.
	tickPRs map[string][]ownedPRChecks
	// greenSeen and mergeTried pace the merge on green (mergeGreen): the
	// head each run's PR was green at last tick, and the last refused
	// attempt per run. In-memory — a restart costs one extra green tick,
	// or one early retry.
	greenSeen  map[string]string
	mergeTried map[string]mergeAttempt
}

type mergeAttempt struct {
	head   string
	at     time.Time
	reason string
}

func newHeartbeatGate(root string) *heartbeatGate {
	return &heartbeatGate{
		root:       root,
		tickPRs:    map[string][]ownedPRChecks{},
		greenSeen:  map[string]string{},
		mergeTried: map[string]mergeAttempt{},
	}
}

// SetJournalWriteGate is bound once by serve before the clock starts. Only
// locked mutation spans use it; provider reads and cleanup hooks remain outside.
func (g *heartbeatGate) SetJournalWriteGate(gate func(func() error) error) { g.journalGate = gate }

func (g *heartbeatGate) withRepo(opts repolock.Options, fn func() error) error {
	write := func() error { return repolock.With(g.root, opts, fn) }
	if g.journalGate != nil {
		return g.journalGate(write)
	}
	return write()
}

// gated runs a write that takes its own repository lock through the
// journal write gate.
func (g *heartbeatGate) gated(fn func() error) error {
	if g.journalGate != nil {
		return g.journalGate(fn)
	}
	return fn()
}

// docketWrite is the heartbeat's harness write to the docket: the walk
// dropping entries that left, a red-branch fix placed or removed. It
// carries `dynamic` consent, as every commit of an armed serve's tick does.
func (g *heartbeatGate) docketWrite(subject string, edit func([]docket.Entry) []docket.Entry) error {
	return g.withRepo(repolock.Options{Purpose: "docket"}, func() error {
		_, err := docket.UpdateLocked(g.root, docket.Change{
			Edit:     func(cur []docket.Entry) ([]docket.Entry, error) { return edit(cur), nil },
			Subject:  subject,
			Trailers: trailers.Block{Consent: rideDynamic.String()},
		})
		return err
	})
}

// Due refreshes the journal before reaping or garbage-collecting dead
// machine sessions. It then polls every project's recorded PRs, reconciles
// the finished ones and merges green docketed PRs. It reads default-branch
// CI for projects with an entry or a run merged in the last day, drops
// entries that left, and walks the docket. The first decision, keyed
// serve.DocketSubject, offers the ride when the walk picks an entry (a CI
// repair first) or a mechanical chore is due; serve holds it while rides
// are paused or a ride is in flight. One display decision per project with
// an entry or a PR on record follows.
//
// Warn-only throughout: a read that fails stands the tick down rather
// than failing it. The next one is a few minutes away and re-derives
// everything.
func (g *heartbeatGate) Due(log io.Writer) []serve.HeartbeatDecision {
	if err := g.withRepo(repolock.Options{Purpose: "docket-refresh"}, func() error {
		// Serve joins its ticker on shutdown, so the owner can finish this
		// bounded refresh and any abort before handing off repolock.
		return moesync.RefreshForDiscovery(context.Background(), g.root)
	}); err != nil {
		g.mu.Lock()
		clear(g.tickPRs)
		clear(g.greenSeen)
		g.mu.Unlock()
		fmt.Fprintf(log, "heartbeat: bureaucracy sync: %v\n", err)
		return []serve.HeartbeatDecision{{Project: serve.DocketSubject, Held: true, Reason: "bureaucracy sync failed"}}
	}
	// An unmigrated docket.txt would read as an empty docket: stand the
	// whole tick down before any bookkeeping acts on that.
	if _, err := docket.Read(g.root); errors.Is(err, docket.ErrLegacy) {
		fmt.Fprintf(log, "heartbeat: %v\n", err)
		return []serve.HeartbeatDecision{{Project: serve.DocketSubject, Held: true, Reason: err.Error()}}
	}
	g.reap(log)
	g.gc(log)

	projects, _, err := project.List(g.root)
	if err != nil {
		fmt.Fprintf(log, "heartbeat: list projects: %v\n", err)
		return nil
	}
	sc, ok := newBoardScan(g.root)
	if !ok {
		fmt.Fprintf(log, "heartbeat: could not read the journal — standing down this tick\n")
		return nil
	}
	now := time.Now()
	g.pollPRs(sc, projects, log)
	g.reconcileFinishedPRs(log, sc)
	g.mergeGreen(sc, now, log)
	g.watchDefaultBranches(sc, projects, now, log)

	// Reconcile, merge and the red-branch writes moved the journal: walk
	// the board as it stands now.
	if sc, ok = newBoardScan(g.root); !ok {
		fmt.Fprintf(log, "heartbeat: could not re-read the journal — standing down this tick\n")
		return nil
	}
	doc, err := docket.Read(g.root)
	if err != nil {
		return []serve.HeartbeatDecision{{Project: serve.DocketSubject, Held: true, Reason: err.Error()}}
	}
	w := walkDocket(sc, doc.Entries, g.docketTickPRs(sc))
	if err := dropLeftEntries(g.docketWrite, w, log); err != nil {
		fmt.Fprintf(log, "heartbeat: drop docket entries that left: %v\n", err)
	}
	d := serve.HeartbeatDecision{Project: serve.DocketSubject, Reason: w.Summary()}
	switch {
	case w.Picked() != nil:
		d.Ride = true
	case dueMechanicalChore(sc, now) != "":
		d.Ride, d.Reason = true, "a mechanical chore is due: "+dueMechanicalChore(sc, now)
	}
	return append([]serve.HeartbeatDecision{d}, g.projectDecisions(projects, w)...)
}

// projectDecisions is the per-project account of the walk, for /serve: a
// project with docket entries is held while its first entry is (a waiting
// one is not), with every entry's state in the reason; its PR states ride
// along for the board.
func (g *heartbeatGate) projectDecisions(projects []*project.Metadata, w docketWalk) []serve.HeartbeatDecision {
	exhausted := map[string]bool{}
	holds := map[string]string{}
	for _, it := range w.Items {
		if it.RepairExhausted {
			exhausted[it.Entry.Key()] = true
		}
		if it.Repair && it.State == docketHeld {
			holds[it.Entry.Key()] = it.Reason
		}
	}
	var out []serve.HeartbeatDecision
	for _, p := range projects {
		d := serve.HeartbeatDecision{Project: p.ID, PRStates: g.prStates(p.ID, exhausted, holds)}
		var parts []string
		first := true
		for _, it := range w.Items {
			if it.Entry.Project != p.ID || it.State == docketLeaving {
				continue
			}
			if first {
				d.Held = it.State == docketHeld
				first = false
			}
			part := it.Entry.Slug + " " + it.State
			if it.Reason != "" {
				part += " — " + it.Reason
			}
			parts = append(parts, part)
		}
		d.Reason = strings.Join(parts, "; ")
		if d.Reason == "" && len(d.PRStates) == 0 {
			continue
		}
		out = append(out, d)
	}
	return out
}

// dueMechanicalChore names the first mechanical chore that is due, or "".
func dueMechanicalChore(sc *boardScan, now time.Time) string {
	for _, st := range sc.choreStates(now) {
		if st.Due {
			return st.Definition.Key()
		}
	}
	return ""
}

// reconcileFinishedPRs flips pushed runs whose PRs this tick saw merged or
// closed, in every project. Sync rereads GitHub for the latest state and
// landing details. In process, not in a ride: it spends no agent turn.
func (g *heartbeatGate) reconcileFinishedPRs(log io.Writer, sc *boardScan) {
	via := reconcileVia{gate: g.journalGate, consent: rideDynamic.String()}
	for _, p := range g.allTickPRs() {
		if p.Error != "" || (p.State != "MERGED" && p.State != "CLOSED") {
			continue
		}
		if md := sc.byKey[p.Run]; md != nil && md.Status == run.StatusPushed {
			if err := reconcileOnePushedRun(g.root, md, via, log, log); err != nil {
				fmt.Fprintf(log, "heartbeat: reconcile %s: %v\n", p.Run, err)
			}
		}
	}
}

// pollPRs replaces tickPRs with this tick's observation of every
// project's recorded pushed PRs. One bounded `gh pr view` per recorded PR.
func (g *heartbeatGate) pollPRs(sc *boardScan, projects []*project.Metadata, log io.Writer) {
	tick := make(map[string][]ownedPRChecks, len(projects))
	for _, p := range projects {
		if prs := gatherOwnedPRChecks(sc, p.ID, log); len(prs) > 0 {
			tick[p.ID] = prs
		}
	}
	g.mu.Lock()
	g.tickPRs = tick
	g.mu.Unlock()
}

// allTickPRs is this tick's observation across projects, in project order.
func (g *heartbeatGate) allTickPRs() []ownedPRChecks {
	g.mu.Lock()
	defer g.mu.Unlock()
	var out []ownedPRChecks
	for _, id := range slices.Sorted(maps.Keys(g.tickPRs)) {
		out = append(out, g.tickPRs[id]...)
	}
	return out
}

// docketTickPRs is this tick's evidence for the docket's pushed entries.
func (g *heartbeatGate) docketTickPRs(sc *boardScan) []ownedPRChecks {
	var out []ownedPRChecks
	for _, p := range g.allTickPRs() {
		if sc.docketed[p.Run] {
			out = append(out, p)
		}
	}
	return out
}

// prStates is the board's view of one project's observation this tick:
// only the runs whose checks failed or are pending, or that the walk held
// at the docket's head (holds, by run key, with the walk's reason) — the
// Board walks without PR evidence, so this is how it learns the head needs
// the operator.
func (g *heartbeatGate) prStates(projectID string, exhausted map[string]bool, holds map[string]string) []serve.PRState {
	g.mu.Lock()
	defer g.mu.Unlock()
	var out []serve.PRState
	for _, p := range g.tickPRs[projectID] {
		ci, hold := p.ciVerdict(), holds[p.Run]
		if ci != "" || hold != "" {
			out = append(out, serve.PRState{Run: p.Run, PR: p.PR, CI: ci, RepairExhausted: ci == serve.PRCIFailed && exhausted[p.Run], Hold: hold})
		}
	}
	return out
}

func hasRecordedPushedPR(sc *boardScan, projectID string) bool {
	for _, md := range sc.mds {
		if md.Project == projectID && md.Status == run.StatusPushed && sc.idx.PRURL[md.Project+"/"+md.ID] != "" {
			return true
		}
	}
	return false
}

// reap clears orphaned machine sessions — a session branch whose
// claimant is provably dead — so the run behind it stops being held by
// the occupancy guard. This is the whole answer to "moe itself died
// mid-turn": the guard correctly holds a run with a live session branch,
// and without this nothing ever clears the branch of a process that is
// never coming back.
//
// The rule is the operator's: a robot session that died may be cleared;
// a human-started one may not. session.Reapable is where that lives —
// machine-marked *and* provably dead, with every ambiguous shape (no
// claim, another host, a live pid, a fresh heartbeat) reading as
// untouchable. Those sessions stay exactly as they are and surface on
// the dash's ACTIVE row; recovery is `moe session resolve` / `abandon`,
// one glance and one verb.
//
// *How* it clears depends on whether the turn committed a canvas
// change, and session.Close is the arbiter — the same rebase +
// ff-merge `moe session resolve` runs, not a second opinion:
//
//   - **Close succeeds** → the turn committed real work and it lands on
//     main. A dead process is not a reason to destroy a finished
//     artifact. The run stays open at its stage; landing is recovery,
//     and the next walk sees the landed state.
//   - **CanvasUnchangedError** → the turn has no committed canvas
//     change. This does not establish why it stopped. Record a tombstone
//     on the run, abandon, and the run re-parks for the docket walk to
//     retry — scoped to the shape it was right for and not silent about it.
//   - **Any other Close error** → a branch that won't land cleanly may
//     hold real work in a broken state, and destroying it to unblock a
//     tick is the wrong trade. Leave it, log it, let the operator's
//     recovery verbs have it.
//
// Under the repolock because both endings rewrite worktree state, and
// warn-only because a reap that fails is a session that stays put.
func (g *heartbeatGate) reap(log io.Writer) {
	sessions, err := session.List(g.root)
	if err != nil {
		fmt.Fprintf(log, "heartbeat: list sessions: %v\n", err)
		return
	}
	now := time.Now()
	for _, s := range sessions {
		if !session.Reapable(s, now) {
			continue
		}
		if g.beforeReapLock != nil {
			g.beforeReapLock()
		}
		landed := false
		completed := false
		tip := ""
		err := g.withRepo(repolock.Options{
			Purpose: "heartbeat-reap",
			Run:     s.Project + "/" + s.Run,
		}, func() error {
			// Admission may have resumed or replaced this candidate since
			// selection. Only the current registered worktree and claim
			// can authorize destruction while we hold the same lock.
			current, err := session.List(g.root)
			if err != nil {
				return err
			}
			var matched *session.Session
			for _, candidate := range current {
				if candidate.Branch == s.Branch && candidate.WorktreePath == s.WorktreePath {
					matched = candidate
					break
				}
			}
			now := time.Now()
			if matched == nil || !session.Reapable(matched, now) {
				return nil
			}
			s = matched
			closeErr := session.Close(s)
			printSessionRecovery(s, log)
			var unchanged *session.CanvasUnchangedError
			switch {
			case closeErr == nil:
				landed = true
				completed = true
				return nil
			case errors.As(closeErr, &unchanged):
				// Ordering rule: the note lands before the evidence is
				// destroyed. A tombstone that fails leaves the branch
				// exactly where it was — the outer log says so and the
				// next tick retries — because the alternative is
				// destroying the only copy of the turn on the way to
				// recording that it existed.
				var err error
				if tip, err = tombstoneReap(g.root, s, now); err != nil {
					return err
				}
				if err := session.Abandon(s); err != nil {
					return err
				}
				completed = true
				return nil
			default:
				return closeErr
			}
		})
		if err != nil {
			fmt.Fprintf(log, "heartbeat: reap %s: %v\n", s.Branch, err)
			fmt.Fprintf(log, "heartbeat: left %[1]s in place — inspect with `moe session list --evidence`, then use `moe session resolve %[1]s --revision SHA` to finish the close or `moe session abandon %[1]s --revision SHA` to discard\n", s.Branch)
			continue
		}
		if !completed {
			continue
		}
		if landed {
			fmt.Fprintf(log, "heartbeat: landed dead machine session %s — %s/%s keeps its committed %s turn\n",
				s.Branch, s.Project, s.Run, s.Doc)
			continue
		}
		fmt.Fprintf(log, "heartbeat: reaped unfinished machine session %s — %s/%s re-parks at %s, evidence at %s\n",
			s.Branch, s.Project, s.Run, s.Doc, git.ShortSHA(tip))
	}
}

// tombstoneReap records an unfinished machine turn on its run and returns the
// session branch tip it recorded, so the reap's log line can name the
// evidence too. Caller holds the repolock.
//
// Without the note, an abandoned turn reads like one the loop never
// reached. Reaping knows the canvas was unchanged, not why the agent
// stopped; the stage log can show the recorded outcome when available.
//
// It writes scalars only — see run.ReapNote. Tip is the reach: the
// abandoned commits dangle rather than vanish, so session evidence stays
// readable until gc prunes them. Archived diagnostics survive separately.
//
// The commit is machine-marked, so it does not read as an operator
// release of a parked run. `dynamic` is the honest level: this gate only
// ticks on an armed serve (serve.Options.Dynamic).
//
// No MoE-Document trailer: the doc is in the subject and in the note,
// and stamping one would offer this commit to every reader that treats
// MoE-Document as "a turn landed for this stage" — which is exactly what
// did not happen.
func tombstoneReap(root string, s *session.Session, now time.Time) (string, error) {
	tip, err := git.RevParse(root, s.Branch)
	if err != nil {
		return "", fmt.Errorf("reap tombstone: read %s tip: %w", s.Branch, err)
	}
	md, err := run.Load(root, s.Project, s.Run)
	if err != nil {
		return "", fmt.Errorf("reap tombstone: %w", err)
	}
	md.Reaped = &run.ReapNote{Doc: s.Doc, At: now.UTC().Format(time.RFC3339), Tip: tip}
	if err := run.Save(root, md); err != nil {
		return "", fmt.Errorf("reap tombstone: %w", err)
	}
	runJSON := filepath.Join(run.Dir(s.Project, s.Run), "run.json")
	msg := fmt.Sprintf("Reap unfinished %s turn for %s/%s — abandoned %s\n\n"+
		"Read the recorded outcome, when available: `moe %s log %s/%s %s`.\n"+
		"Reaping alone does not establish the cause.\n"+
		"The abandoned tip may contain session evidence readable until Git GC prunes it;\n"+
		"archived diagnostics are retained separately.\n\n",
		s.Doc, s.Project, s.Run, git.ShortSHA(tip), md.Workflow, s.Project, s.Run, s.Doc) +
		trailers.Block{
			Run:      s.Run,
			Project:  s.Project,
			Workflow: md.Workflow,
			Consent:  rideDynamic.String(),
		}.String()
	// ErrNothingToCommit means an earlier tick already landed this exact
	// note and died before abandoning; the retry proceeds to the abandon
	// it owes. Rare in practice — At has second precision, so a retry a
	// tick later stamps a fresh commit instead, and the latest reap wins.
	// Any other failure restores run.json — the caller keeps the
	// branch, so leaving the edit loose in the canonical tree would only
	// give the next session's rebase something to trip on. From HEAD, not
	// the index: Stage already ran, so a bare checkout would restore the
	// staged copy of the very edit being rolled back.
	switch err := run.StageAndCommit(root, msg, runJSON); {
	case err == nil, errors.Is(err, run.ErrNothingToCommit):
		return tip, nil
	default:
		if out, rErr := git.Combined(root, "checkout", "HEAD", "--", runJSON); rErr != nil {
			return "", fmt.Errorf("reap tombstone: %w (and restoring %s failed: %v: %s)",
				err, runJSON, rErr, strings.TrimSpace(out))
		}
		return "", fmt.Errorf("reap tombstone: %w", err)
	}
}

// gc clears session branches whose *run* is over — merged, closed or
// promoted, or a run whose run.json or project directory is gone. It is
// `moe session gc`'s rule set on the tick's cadence instead of the
// operator's memory.
//
// Unlike claim-based reap, this recovers claimless ending residue. A
// present claim must match the branch and prove its owner dead; unreadable
// or uncertain claims hold even on terminal runs (session.GCClaimHeld).
// Scan first and lock only with candidates, then recollect under the lock.
//
// Warn-only like everything else in the tick. A reap that fails is a
// branch that stays and a run that stays held; the next tick retries by
// construction, and the pile is visible in the serve log.
func (g *heartbeatGate) gc(log io.Writer) {
	candidates, err := collectSessionOrphans(g.root, time.Now())
	if err != nil {
		fmt.Fprintf(log, "heartbeat: session gc scan: %v\n", err)
		return
	}
	if candidates.empty() {
		return
	}
	lockOptions := repolock.Options{Purpose: "session-gc"}
	reaped, reapErrs, err := sessionGCPassWithLock(g.root, log, func(fn func() error) error {
		return g.withRepo(lockOptions, fn)
	})
	if err != nil {
		fmt.Fprintf(log, "heartbeat: session gc: %v\n", err)
		return
	}
	for _, e := range reapErrs {
		fmt.Fprintf(log, "heartbeat: session gc: %s\n", e)
	}
	for _, r := range reaped {
		fmt.Fprintf(log, "heartbeat: session gc removed %s\n", r.label)
	}
}

// heartbeatGate satisfies the serve seam.
var _ serve.Heartbeat = (*heartbeatGate)(nil)
