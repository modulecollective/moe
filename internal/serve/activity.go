package serve

import (
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/modulecollective/moe/internal/atomicfile"
	"github.com/modulecollective/moe/internal/repolock"
)

// The activity record: what an armed serve is about to do, what it just
// did, and why.
//
// Every signal the operator wants from a resident serve is produced
// today and then thrown away. Gate reasons go to stderr, child PTY
// output goes on the floor, and no last-tick or next-tick instant exists
// anywhere — the ticker just fires. That is right for cost and wrong for
// feedback: "is a ride coming, is one running now, what happened last
// tick" is unanswerable without watching the terminal serve was started
// from.
//
// This is the one model both surfaces read. The web dash renders it from
// memory on page load; the CLI (chat's board context) reads the JSON
// snapshot serve keeps at <root>/.moe/serve.json (see writeSnapshot).
//
// Runtime state, not history. It resets on restart, exactly like the
// gate's own cursors — a fresh serve has honestly never looked, and
// Started is what says so. Nothing here writes to the journal: the
// durable record of a ride is the run it rode.

// activityRing is how many events the record keeps: fifty pieces of news
// — spawns, exits, ticks that swept or held. A quiet tick never enters,
// and a tick repeating the newest entry's news folds into it (see
// recordTick), so the reach back is set by how much happened, not by the
// tick cadence, and still renders on a phone in one page.
const activityRing = 50

// tailRenderLines caps how much of a child's output tail reaches the
// page. The tail is a post-mortem snippet — the vendor error and the
// frame around it — not a console, so the last forty non-blank lines is
// the whole ambition.
const tailRenderLines = 40

// activityEvent is one line of the ring: newest-last in storage,
// rendered newest-first.
type activityEvent struct {
	At   time.Time
	Kind string // "tick" | "spawn" | "exit"
	// Subject is the child id a spawn/exit happened to ("heartbeat:moe",
	// "alpha/fix-it"). Empty for a tick, which is board-wide.
	Subject string
	Detail  string
	Failed  bool
	// Run is the run a docket ride rode, read out of the
	// child's emit file at exit. Empty for every other child — a run
	// child's subject already names its run — and empty for a sweep that
	// died before minting one.
	Run string
	// Tail is the child's last output bytes (a PTY read or a Rex screen
	// capture), ANSI-stripped. Exit events only, and web-only: it never
	// reaches the state file.
	Tail string
	// Decisions is the whole per-project verdict set for a tick — the
	// gate trace. Tick events only.
	Decisions []HeartbeatDecision
	// Ticks counts the ticks folded into a tick event: 1 at push, one
	// more for each later tick whose news repeated this one's. Last is
	// the newest of them, zero while Ticks is 1. At stays the first.
	Ticks int
	Last  time.Time
}

// activityProject is the ticker's per-project record.
type activityProject struct {
	decision string
	ride     bool
	// held is the last tick's HeartbeatDecision.Held: a stand-down worth
	// a row on /serve rather than a tally mark. Runtime-only, like the
	// rest of this struct — it never reaches the state file, because the
	// CLI's readers see only sweeping/cooling/failed.
	held bool
	// runID is the run the current-or-last ride rode, learned
	// from the child's emit file — lazily while the sweep is live, and at
	// its exit. Empty until one is known, and cleared at each sweep start:
	// the previous sweep's run is not this one's.
	runID       string
	started     time.Time // current sweep's start; zero when none is running
	rideEndedAt time.Time
	clean       bool
	deferred    bool
	fails       int
	coolTicks   int
}

// activity is the mutex-guarded record itself, owned by Server.
type activity struct {
	mu sync.Mutex

	// root is the bureaucracy the record belongs to. Held because a live
	// sweep's run is on disk, not in the record: panel() reads the emit
	// file for a project whose sweep is still running (see rideRunPath).
	root  string
	pid   int
	addr  string
	armed bool
	// host is where this serve runs its jobs ("rex", "local pty", "rex
	// unusable"), empty until an armed serve picks one at startup.
	// hostErr is why an unusable Rex can't be driven.
	host    string
	hostErr string
	started time.Time
	// interval is the tick cadence, captured once at construction rather
	// than read on each snapshot. Snapshots run on the child-reader and
	// sweep-watcher goroutines, and heartbeatInterval is a var only so
	// tests can shorten it — reading it from there would be a write those
	// goroutines race. The cadence is baked in production, so holding a
	// copy costs nothing.
	interval time.Duration

	lastTick time.Time
	// prs is the last tick's PR states across every project, replaced
	// wholesale each tick so a run that left the pushed set drops out.
	prs []PRState

	// The pusher's outcome, so both dashes can answer "is the journal on
	// origin yet" without reading git themselves. Runtime state like the
	// rest of the record: a fresh serve has honestly not pushed anything.
	//
	// lastPush/lastPushN date the last push that landed and count what it
	// carried. The three failure fields describe the *current* run of
	// failures — pushFailSince is the run's start, matching the log's
	// one-line-per-run rule — and are zero while the drain is healthy.
	lastPush      time.Time
	lastPushN     int
	pushFailSince time.Time
	pushErr       string
	pushRetryAt   time.Time

	projects map[string]*activityProject
	events   []activityEvent
}

func newActivity(root string, pid int, addr string, armed bool, now time.Time) *activity {
	return &activity{
		root:     root,
		pid:      pid,
		addr:     addr,
		armed:    armed,
		started:  now,
		interval: heartbeatInterval,
		projects: map[string]*activityProject{},
	}
}

// project returns the record for projectID, minting it on first sight.
// Callers hold a.mu.
func (a *activity) project(projectID string) *activityProject {
	p := a.projects[projectID]
	if p == nil {
		p = &activityProject{}
		a.projects[projectID] = p
	}
	return p
}

func (a *activity) push(ev activityEvent) {
	a.events = append(a.events, ev)
	if len(a.events) > activityRing {
		a.events = a.events[len(a.events)-activityRing:]
	}
}

// recordTick folds one heartbeat pass into the record: the tick instant
// (which is also what dates the next one) and every project's verdict.
// Only a tick that swept or held something is news for the ring. A quiet
// one is already said by lastTick, and at a five-minute cadence letting
// it in would push a failed sweep's exit and tail out of the ring within
// hours.
//
// A hold repeats the same way — "new automatic sweeps paused until …"
// every tick for a day — so a tick whose news equals the
// newest entry's folds into that entry instead of pushing its own. Only
// the newest event, and only if it is a tick: folding past a spawn or
// exit would leave one row straddling that sweep on the timeline.
func (a *activity) recordTick(at time.Time, decisions []HeartbeatDecision) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.lastTick = at
	a.prs = nil
	// The decisions are the tick's whole verdict set, so a project it no
	// longer names has no verdict: its last one (a hold on a PR that has
	// since merged) would otherwise stay on /serve until a restart. Its
	// ride record stays; a record with nothing left goes. A tick with no
	// decisions at all stood down without a verdict, and changes nothing.
	named := map[string]bool{}
	for _, d := range decisions {
		named[d.Project] = true
	}
	for id, p := range a.projects {
		if len(decisions) == 0 || named[id] {
			continue
		}
		p.decision, p.ride, p.held = "", false, false
		if *p == (activityProject{}) {
			delete(a.projects, id)
		}
	}
	for _, d := range decisions {
		p := a.project(d.Project)
		p.decision = d.Reason
		p.ride, p.held = d.Ride, d.Held
		a.prs = append(a.prs, d.PRStates...)
	}
	slices.SortFunc(a.prs, func(x, y PRState) int { return strings.Compare(x.Run, y.Run) })
	if !slices.ContainsFunc(decisions, isNews) {
		return
	}
	if n := len(a.events); n > 0 {
		if last := &a.events[n-1]; last.Kind == "tick" && sameNews(last.Decisions, decisions) {
			last.Ticks++
			last.Last = at
			// The quiet tally is this tick's, not the first one's.
			last.Decisions = slices.Clone(decisions)
			return
		}
	}
	a.push(activityEvent{At: at, Kind: "tick", Decisions: slices.Clone(decisions), Ticks: 1})
}

// isNews is the verdict a tick line spells out rather than tallies.
func isNews(d HeartbeatDecision) bool { return d.Ride || d.Held }

// sameNews reports whether two ticks say the same thing on the ring:
// the same news verdicts, in order. Quiet verdicts are only a tally, and
// PRChecks and PRStates never render on the ring, so none is compared.
func sameNews(a, b []HeartbeatDecision) bool {
	news := func(ds []HeartbeatDecision) []HeartbeatDecision {
		var out []HeartbeatDecision
		for _, d := range ds {
			if isNews(d) {
				out = append(out, d)
			}
		}
		return out
	}
	return slices.EqualFunc(news(a), news(b), func(x, y HeartbeatDecision) bool {
		return x.Project == y.Project && x.Ride == y.Ride && x.Held == y.Held && x.Reason == y.Reason
	})
}

// recordSkip overrides a project's verdict with the ticker's own and
// carries the cool-off's counters, which the gate knows nothing about.
// The cool-off calls it for the root project too, whether or not the gate
// offered it.
//
// held marks a hold that deserves its own row rather than collapsing
// into the quiet tally. The cool-off passes false: it earns its row
// through coolTicks, and setting held too would double-claim it.
func (a *activity) recordSkip(projectID, reason string, held bool, fails, coolTicks int) {
	a.mu.Lock()
	defer a.mu.Unlock()
	p := a.project(projectID)
	p.decision = reason
	p.ride, p.held = false, held
	p.fails, p.coolTicks = fails, coolTicks
}

// recordRideStart stamps the row before observation starts. New dispatches
// clear the old run and emit file before launch; recovery preserves them.
func (a *activity) recordRideStart(projectID string, at time.Time) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.project(projectID).started = at
}

// recordRideRun folds in the run a sweep minted, once serve has read it
// out of the child's emit file.
func (a *activity) recordRideRun(projectID, runID string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.project(projectID).runID = runID
}

// rideRun returns the run key the subject's current-or-last ride named.
func (a *activity) rideRun(subject string) string {
	a.mu.Lock()
	defer a.mu.Unlock()
	if p, ok := a.projects[subject]; ok {
		return p.runID
	}
	return ""
}

func (a *activity) recordRideEnd(projectID string, at time.Time, clean bool, fails, coolTicks int) {
	a.mu.Lock()
	defer a.mu.Unlock()
	p := a.project(projectID)
	p.started = time.Time{}
	p.rideEndedAt, p.clean = at, clean
	p.deferred = false
	p.fails, p.coolTicks = fails, coolTicks
}

func (a *activity) recordQuotaDeferral(projectID, reason string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	p := a.project(projectID)
	p.deferred = true
	p.decision, p.ride = reason, false
}

// setHost records where jobs run, and why not when the host is
// unusable. Called once, before the first tick.
func (a *activity) setHost(host, hostErr string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.host, a.hostErr = host, hostErr
}

// recordChildSpawn and recordChildExit are the registry's two hooks, so
// every child the registry spawns, whichever host parents it, lands in
// the ring on the same terms. Today that's one spawn site — the
// heartbeat sweep — but hanging the hooks off the registry rather than
// the caller keeps it one call per child whoever spawns it. The child
// id is the subject: "heartbeat:<project>".
func (a *activity) recordChildSpawn(id string, at time.Time, detail string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.push(activityEvent{At: at, Kind: "spawn", Subject: id, Detail: detail})
}

func (a *activity) recordChildExit(id string, at time.Time, exitErr error, tail, runID string) {
	detail := "exited cleanly"
	if exitErr != nil {
		detail = "exited: " + exitErr.Error()
	}
	deferred := heartbeatProject(id) != "" && quotaDeferred(exitErr)
	if deferred {
		detail = "deferred for quota"
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	a.push(activityEvent{
		At: at, Kind: "exit", Subject: id,
		Detail: detail, Failed: exitErr != nil && !deferred, Tail: tail, Run: runID,
	})
}

// recordPush folds in a push that landed: when, and how many commits it
// carried. A landed push is also the end of any failure run, so the
// three failure fields go with it — the dashes read "failing" off
// pushFailSince alone, and a stale one would outlive the outage.
func (a *activity) recordPush(at time.Time, n int) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.lastPush, a.lastPushN = at, n
	a.pushFailSince, a.pushErr, a.pushRetryAt = time.Time{}, "", time.Time{}
}

// recordPushFail folds in an attempt origin refused. pushFailSince is
// set only on the first failure of a run — it dates how long this has
// been going wrong, which is the number worth reading, and the same
// transition the log spends its one line on. The error and the retry
// instant are overwritten every attempt, because those are about now.
//
// lastPush is deliberately left alone: "it last landed at 10:00" stays
// true through an outage that started at 10:05, and the two facts
// together are the whole story.
func (a *activity) recordPushFail(at time.Time, err error, retryAt time.Time) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.pushFailSince.IsZero() {
		a.pushFailSince = at
	}
	a.pushErr, a.pushRetryAt = firstLine(err.Error()), retryAt
}

// firstLine trims an error down to what fits on a dash row. git's push
// failures are a paragraph — the hint block, the ref table — and the
// first line is the one that names what happened.
func firstLine(s string) string {
	s = strings.TrimSpace(s)
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		s = strings.TrimSpace(s[:i])
	}
	return s
}

// nextTick is when the ticker fires next: the last tick plus the baked
// interval, or — before the first one — the process start plus it. The
// cadence is fixed, so neither is a guess. Zero for an unarmed serve,
// which never ticks at all. Callers hold a.mu.
func (a *activity) nextTick() time.Time {
	if !a.armed {
		return time.Time{}
	}
	if a.lastTick.IsZero() {
		return a.started.Add(a.interval)
	}
	return a.lastTick.Add(a.interval)
}

// ActivitySnapshot is the JSON serve keeps at <root>/.moe/serve.json:
// the activity record minus the per-child output tails.
//
// The file is the CLI's whole transport. A CLI reader would need a
// record like this to *discover* a running serve before it could probe
// one over HTTP, so the record might as well carry the payload: one
// writer, one reader, no HTTP client in the CLI, no new API surface, and
// it still reads when serve is wedged enough to accept no connections.
// It can lag reality by a beat, which at one event every few minutes is
// nothing. The web panel does not read it — serve renders from memory —
// but the board gatherer does, for PR states (see PRStates), so every
// board surface, the web dash included, reads them from one place.
type ActivitySnapshot struct {
	Pid int `json:"pid"`
	// PidNS is the pid namespace Pid is a number in, as Linux's
	// "pid:[<inode>]" handle; empty where it can't be read. A reader in
	// a different namespace — an agent harness's Bash sandbox, which
	// gets its own — cannot see this pid at all, so its liveness probe
	// would report a healthy serve as crashed. This is what lets that
	// reader tell "gone" from "not visible from here".
	PidNS string `json:"pid_ns,omitempty"`
	Addr  string `json:"addr"`
	Armed bool   `json:"armed"`
	// Host names where jobs run, which is also which lifetime they have:
	// a Rex job outlives serve, a local one stops with it.
	Host string `json:"host,omitempty"`
	// HostError carries the host's own readiness error, including retryable holds.
	HostError string    `json:"host_error,omitempty"`
	Started   time.Time `json:"started"`
	// LastTick is zero until the first tick — a serve that just started
	// has honestly not looked yet.
	LastTick time.Time         `json:"last_tick,omitzero"`
	NextTick time.Time         `json:"next_tick,omitzero"`
	Projects []ActivityProject `json:"projects,omitempty"`
	// The pusher's outcome — see the activity record's own fields. Zero
	// on a serve that has neither pushed nor failed, and absent from a
	// file written before they existed, which reads back the same way.
	LastPush         time.Time `json:"last_push,omitzero"`
	LastPushCommits  int       `json:"last_push_commits,omitempty"`
	PushFailingSince time.Time `json:"push_failing_since,omitzero"`
	PushError        string    `json:"push_error,omitempty"`
	PushRetryAt      time.Time `json:"push_retry_at,omitzero"`
	// PRs is the last tick's failed or pending PR checks per pushed run,
	// sorted by run, as of LastTick. Read through PRStates, which ages
	// it out.
	PRs []PRState `json:"prs,omitempty"`
	// WrittenAt is when serve last rewrote the file, and it is what makes
	// a dead serve legible: a pid that no longer exists plus this stamp's
	// age is "crashed, and roughly when".
	WrittenAt time.Time `json:"written_at"`
}

// PRStates is the last tick's PR states keyed by run, or nil when they
// cannot be trusted as current: no tick yet, or now is more than one
// missed tick past the last (now after NextTick plus one interval). That
// one rule covers a stopped serve (no file), a crashed one (a file left
// behind ages out within two intervals), an unarmed one (never ticks) and
// a reader that cannot see serve's pid, with no liveness probe.
func (s ActivitySnapshot) PRStates(now time.Time) map[string]PRState {
	if s.LastTick.IsZero() || s.NextTick.IsZero() || now.After(s.NextTick.Add(s.NextTick.Sub(s.LastTick))) {
		return nil
	}
	out := make(map[string]PRState, len(s.PRs))
	for _, p := range s.PRs {
		out[p.Run] = p
	}
	return out
}

// ActivityProject is one project's heartbeat state as of the last write.
type ActivityProject struct {
	Project string `json:"project"`
	// Decision is the verdict text from the last tick — the gate's own
	// reason string, or the ticker's when the cool-off overrode it.
	Decision string `json:"decision,omitempty"`
	// Ride reports that the last tick decided to sweep this project.
	Ride bool `json:"sweep,omitempty"`
	// RideStarted dates a sweep that is running right now; zero when
	// none is.
	RideStarted  time.Time `json:"sweep_started,omitzero"`
	RideEndedAt  time.Time `json:"swept_at,omitzero"`
	RideClean    bool      `json:"sweep_clean,omitempty"`
	RideDeferred bool      `json:"sweep_deferred,omitempty"`
	Fails        int       `json:"fails,omitempty"`
	CoolTicks    int       `json:"cool_ticks,omitempty"`
}

// Riding reports whether a sweep child is live for this project.
func (p ActivityProject) Riding() bool { return !p.RideStarted.IsZero() }

// Cooling reports a failure cool-off unless the latest sweep deferred.
func (p ActivityProject) Cooling() bool { return p.CoolTicks > 0 && !p.RideDeferred }

// Failed reports that the last finished sweep died. Only meaningful once
// a sweep has finished at all.
func (p ActivityProject) Failed() bool {
	return !p.RideEndedAt.IsZero() && !p.RideClean && !p.RideDeferred
}

// snapshot renders the record as the on-disk shape. Projects come out in
// id order so a diff of two writes reads as a change of state rather
// than a reshuffle of map iteration.
func (a *activity) snapshot(now time.Time) ActivitySnapshot {
	a.mu.Lock()
	defer a.mu.Unlock()
	snap := ActivitySnapshot{
		Pid: a.pid,
		// Read per write rather than cached on the record: a live
		// process never changes namespace, so this is a readlink for
		// free correctness, and it keeps the field next to the pid it
		// qualifies.
		PidNS:     repolock.PidNamespace(),
		Addr:      a.addr,
		Armed:     a.armed,
		Host:      a.host,
		HostError: a.hostErr,
		Started:   a.started,
		LastTick:  a.lastTick,
		NextTick:  a.nextTick(),
		WrittenAt: now,

		LastPush:         a.lastPush,
		LastPushCommits:  a.lastPushN,
		PushFailingSince: a.pushFailSince,
		PushError:        a.pushErr,
		PushRetryAt:      a.pushRetryAt,
		PRs:              slices.Clone(a.prs),
	}
	for _, id := range slices.Sorted(maps.Keys(a.projects)) {
		p := a.projects[id]
		snap.Projects = append(snap.Projects, ActivityProject{
			Project:      id,
			Decision:     p.decision,
			Ride:         p.ride,
			RideStarted:  p.started,
			RideEndedAt:  p.rideEndedAt,
			RideClean:    p.clean,
			RideDeferred: p.deferred,
			Fails:        p.fails,
			CoolTicks:    p.coolTicks,
		})
	}
	return snap
}

// ActivityPath is where serve keeps its state file. Under `.moe/`, which
// carries a `*` gitignore, so a running serve never dirties the tree.
func ActivityPath(root string) string {
	return filepath.Join(root, ".moe", "serve.json")
}

// ReadActivitySnapshot reads the state file. ok is false when no serve
// has written one — the ordinary case for an operator who doesn't run
// serve, and the case that keeps chat's board context quiet about
// serve. A file that exists but won't parse is an error: a truncated write
// is worth a word rather than a silently missing panel.
func ReadActivitySnapshot(root string) (snap ActivitySnapshot, ok bool, err error) {
	body, err := os.ReadFile(ActivityPath(root))
	if os.IsNotExist(err) {
		return ActivitySnapshot{}, false, nil
	}
	if err != nil {
		return ActivitySnapshot{}, false, err
	}
	if err := json.Unmarshal(body, &snap); err != nil {
		return ActivitySnapshot{}, false, fmt.Errorf("serve: parse %s: %w", ActivityPath(root), err)
	}
	return snap, true, nil
}

// writeSnapshot writes the state file atomically — tmp then rename — so
// a reader mid-repaint never sees a half-written record. Called on
// listen, on every tick, spawn and exit, and on every push that lands or
// fails. Ticks and children are one event every few minutes; a sweep's
// pushes burst to a handful a minute, each already behind a 1-5s network
// push, so the write is still free.
func writeSnapshot(root string, snap ActivitySnapshot) error {
	if _, err := repolock.EnsureDir(root); err != nil {
		return err
	}
	body, err := json.MarshalIndent(snap, "", "  ")
	if err != nil {
		return err
	}
	return atomicfile.Write(ActivityPath(root), append(body, '\n'), 0o600)
}

// removeSnapshot drops the state file. Called on clean shutdown, which
// is what makes its *presence* mean something: a file left behind names
// a pid, and a pid that no longer exists is a serve that crashed.
func removeSnapshot(root string) error {
	err := os.Remove(ActivityPath(root))
	if os.IsNotExist(err) {
		return nil
	}
	return err
}

// ansiRE matches what a PTY tail is full of and a web page has no use
// for: CSI sequences, OSC strings, the bare two-byte escapes an agent's
// renderer emits between frames, and the control bytes either side of
// them. Tab and newline survive — they carry the shape of the error
// message, which is the only thing the tail is for.
var ansiRE = regexp.MustCompile(`\x1b\[[0-9;?]*[ -/]*[@-~]` +
	`|\x1b\][^\x07\x1b]*(?:\x07|\x1b\\)` +
	`|\x1b[@-Z\\-_]` +
	`|[\x00-\x08\x0b-\x1f\x7f]`)

// cleanTail turns raw PTY bytes into the snippet the panel shows: escape
// sequences gone, blank lines dropped (an agent's full-screen repaint is
// mostly padding), and only the last tailRenderLines kept. The newest
// lines are the ones that say what it died of.
func cleanTail(raw string) string {
	stripped := ansiRE.ReplaceAllString(raw, "")
	var lines []string
	for line := range strings.SplitSeq(stripped, "\n") {
		if line = strings.TrimRight(line, " \t"); line != "" {
			lines = append(lines, line)
		}
	}
	if len(lines) > tailRenderLines {
		lines = lines[len(lines)-tailRenderLines:]
	}
	return strings.Join(lines, "\n")
}
