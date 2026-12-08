package serve

import (
	"cmp"
	"fmt"
	"html/template"
	"maps"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/modulecollective/moe/internal/dash"
	"github.com/modulecollective/moe/internal/git"
	"github.com/modulecollective/moe/internal/project"
	"github.com/modulecollective/moe/internal/sync"
)

// noteHintRE matches a machine lineage hint's connector and target
// inside an already-HTML-escaped note: "spawned → X" and "promoted → X".
// The target is a slug token ([a-z0-9][a-z0-9-]*) optionally carrying one
// "project/" segment. Those chars survive HTML escaping unchanged, so
// matching after escape is safe: note content can't forge or break the
// anchor we inject.
var noteHintRE = regexp.MustCompile(`((?:spawned|promoted) → )([a-z0-9][a-z0-9-]*(?:/[a-z0-9][a-z0-9-]*)?)`)

// noteHTML escapes note for HTML and wraps the target of each machine
// lineage hint in a link to its run page. Every producer emits qualified
// "<project>/<slug>" targets, which link as-is; a bare target (a stray
// legacy value) is tolerated and qualified with the row's own project. Every producer
// pre-checks that the target is on the board, so the /run/ link
// resolves; a since-pruned target 404s like any stale run URL. Notes
// without a hint connector pass through escaped-only.
func noteHTML(project, note string) template.HTML {
	escaped := template.HTMLEscapeString(note)
	linked := noteHintRE.ReplaceAllStringFunc(escaped, func(m string) string {
		sub := noteHintRE.FindStringSubmatch(m)
		connector, target := sub[1], sub[2]
		href := "/run/" + target
		if !strings.Contains(target, "/") {
			href = "/run/" + template.HTMLEscapeString(project) + "/" + target
		}
		return connector + "<a href=\"" + href + "\">" + target + "</a>"
	})
	return template.HTML(linked)
}

// dashRowVM is one row in the HTML dash — already string-formatted
// so the template stays a flat presentation layer with no time math
// or bucket-constant inspection.
type dashRowVM struct {
	Project string
	Run     string
	// Note is the row's text left of its status line, escaped with lineage
	// targets linkified (noteHTML): an open run row's dash.Row.Detail (a
	// Backlog row's title leads it), another run row's note after its
	// leading "workflow:state" word, an intent's title or a chore's
	// criterion whole.
	Note template.HTML
	// URL is where the row's slug links. Runs and intents go to
	// /run/; a chore registration goes to /chore/. Shared row templates
	// use this rather than building the path themselves.
	URL string
	// Parts is the row's status line, the one the run page header also
	// renders (statusParts). Every row has one, so every bucket puts its
	// dot, badges, stage and time in the same place.
	Parts statusPartsVM
	// DocketHash, set on the Board's Backlog rows when the docket read
	// cleanly, gives the row a Docket button posting add with this hash.
	DocketHash string
}

// statusPartsVM is one run's status line in the order every board row
// and the run page header print it: dot and state word, badges,
// "workflow:stage" as plain text, then one age.
type statusPartsVM struct {
	// Status is the dot, the state word and any detail the live status
	// carries beyond its stage and age ("held"). An in-progress run that
	// nothing runs says Stopped, a Backlog run Parked; other quiet rows
	// (completed runs, intents, chores) leave Label empty, where the
	// section heading already says what the row is.
	Status statusVM
	// Who runs the live turn: "operator" or "serve"; empty when none does.
	Who string
	// Blocked is the stage gate's Blocked badge.
	Blocked bool
	// Marks are Waiting for input, Unread input and Unfinished, in that
	// order: the run asked the operator; input given that no turn has read.
	Marks []string
	// Agent marks a machine-opened run; AgentTitle is its hover.
	Agent      bool
	AgentTitle string
	// Stage is "<workflow>:<stage>": the stage the live owner reports
	// running, else the run's next stage; empty when it has neither.
	Stage string
	// WhenText / WhenTitle are one age without "ago": the live phase's age
	// when the status states one, otherwise the row's own time.
	WhenText, WhenTitle string
}

// HasMeta reports whether the line prints anything in a row's meta
// column: a dot or word, who runs it, a stage or an age.
func (p statusPartsVM) HasMeta() bool {
	return p.Status != (statusVM{}) || p.Who != "" || p.Stage != "" || p.WhenText != ""
}

// liveAgeRE splits a live status's first detail part into an optional
// restated stage and its age: "design 4m ago", "build just now", "2h ago".
var liveAgeRE = regexp.MustCompile(`^(?:(\S+) )?(\d+[mhd]) ago$|^(?:(\S+) )?just now$`)

// statusParts composes a run's status line from its dash row. st is the
// run's status as the caller resolved it — the row's control overlay on
// the board, the control summary or run record on the run page; a zero
// st shows a gray dot with no word, or Stopped on a run nothing runs. The
// line is the word, who runs it (only while Running), the stage and one
// age. A phrase in st's account that restates the stage and its age
// ("build 4m ago") gives the line its age and leaves the account.
func statusParts(now time.Time, r dash.Row, st statusVM) statusPartsVM {
	if r.Stopped && st.Label == "" {
		st = statusVM{Label: wordStopped, Dot: statusDot[wordStopped], Title: st.Title}
	}
	// A Backlog run is parked, not stopped: it is open, off the docket and
	// nothing runs it.
	if r.Bucket == dash.BucketBacklog && (st.Label == "" || st.Label == wordStopped) {
		st = statusVM{Label: wordParked, Dot: statusDot[wordParked], Title: st.Title}
	}
	if st.Dot == "" {
		st.Dot = "dot-idle"
	}
	p := statusPartsVM{Blocked: r.StageBlocked}
	if st.Label == wordRunning {
		p.Who = r.Driver
	}
	p.Agent, p.AgentTitle = agentMark(r)
	if stage := cmp.Or(r.LiveStage, r.Stage); stage != "" {
		p.Stage = stage
		if r.Workflow != "" {
			p.Stage = r.Workflow + ":" + stage
		}
	}
	if r.AwaitingAnswer {
		p.Marks = append(p.Marks, "Waiting for input")
	}
	if r.PendingInput {
		p.Marks = append(p.Marks, "Unread input")
	}
	if r.Unfinished {
		p.Marks = append(p.Marks, "Unfinished")
	}
	p.WhenText, p.WhenTitle = relTime(now, r.When)
	var kept []string
	folded := false
	for _, part := range strings.Split(st.Title, " · ") {
		m := liveAgeRE.FindStringSubmatch(part)
		if part == "" || folded || m == nil {
			if part != "" {
				kept = append(kept, part)
			}
			continue
		}
		stage, age := m[1], m[2]
		if m[2] == "" {
			stage, age = m[3], "now"
		}
		if stage != "" && stage != r.Stage && stage != r.RunningDoc && stage != r.LiveStage {
			kept = append(kept, part)
			continue
		}
		folded = true
		p.WhenText, p.WhenTitle = age, "In this phase for "+age
		if age == "now" {
			p.WhenTitle = "Entered this phase just now"
		}
	}
	st.Title = strings.Join(kept, " · ")
	p.Status = st
	return p
}

// agentMark decides whether a row wears the `agent` badge and what its
// hover says.
func agentMark(r dash.Row) (bool, string) {
	if r.Agent {
		return true, "opened by the machine"
	}
	return false, ""
}

// completedVM is one COMPLETED section: the rows that fit the requested
// cap, plus what the "show more" link needs to draw itself. The home
// dash and a project hub each hold one and the fragment response *is*
// one, so all three paths render the section from the same partial.
type completedVM struct {
	Rows  []dashRowVM
	Total int // pre-cap row count; lets the header show "N of M"
	// Next is the cap the "show more" link asks for. Zero when every row
	// is already shown, which is also how the templates decide whether to
	// draw the link at all.
	Next int
	// More is the link's href: this page with completed set to Next, the
	// rest of its query kept. Empty when Next is zero. The handler that
	// owns the request fills it (setMore); the fragment carries it too, so
	// the script can re-point the link after a swap.
	More string
}

// setMore fills More from the request the section is rendered for.
func (c *completedVM) setMore(r *http.Request) {
	if c.Next != 0 {
		c.More = moreURL(r, "completed", c.Next) + "#completed"
	}
}

// newCompletedVM caps rows at the newest topCap runs and works out what
// the next click should ask for.
func newCompletedVM(rows []dashRowVM, topCap int) completedVM {
	cut := dash.CompletedCutoff(len(rows), topCap)
	vm := completedVM{Rows: rows[:cut], Total: len(rows)}
	if cut < len(rows) {
		vm.Next = topCap + dash.CompletedStep
	}
	return vm
}

// rowBuckets is the Active/Intents/Chores/Backlog/Completed split of a dash
// snapshot, shared by the home dash and the project hub. Both embed it,
// so `.Active` and friends resolve unchanged in Go and in the templates.
type rowBuckets struct {
	Active    []dashRowVM
	Intents   []dashRowVM
	Chores    []dashRowVM
	Backlog   []dashRowVM
	Completed completedVM
}

// newDashRowVM is one board row as its bucket renders it. The Docket
// section, an intent's Work list and the search page render a run's row
// the same way.
//
// An open run's row, wherever it is placed (top section or Backlog),
// composes its status line from dash.Row's fields rather than its note,
// and its note is only dash.Row.Detail: the running marker is dropped,
// since the status says so. A completed row whose note leads with
// "<workflow>:" gives that first word to the stage ("sdlc:merged") and
// keeps the rest as its note. The
// dot is the control status's; with none, a finished row reads Closed with
// a done dot (its stage says how it ended), every other row idle. Intent and chore rows have no workflow and no
// time on the board: their note stays whole, and with no status word they
// show no dot either (registrationParts).
func newDashRowVM(now time.Time, r dash.Row) dashRowVM {
	row := dashRowVM{
		Project: r.Project,
		Run:     r.Run,
		URL:     rowURL(r),
	}
	st := displayStatus(r.Control)
	if r.Bucket == dash.BucketCompletedRuns && st.Label == "" {
		st.Label, st.Dot = wordClosed, "dot-done"
	}
	row.Parts = statusParts(now, r, st)
	switch r.Bucket {
	case dash.BucketActiveRuns, dash.BucketBacklog:
		row.Note = noteHTML(r.Project, r.Detail)
	case dash.BucketChores:
		// Chore criteria are prose, not run-note link syntax.
		row.Note = template.HTML(template.HTMLEscapeString(r.Note))
		row.Parts = registrationParts(row.Parts, st)
	case dash.BucketIntents:
		row.Note = noteHTML(r.Project, r.Note)
		row.Parts = registrationParts(row.Parts, st)
	default:
		row.Parts.Stage, row.Note = noteStage(r)
	}
	return row
}

// registrationParts is an intent or chore row's status line. Such a row
// is a registration, not a run: it has no time, and with no status word
// it shows no status at all, not a bare dot.
func registrationParts(p statusPartsVM, st statusVM) statusPartsVM {
	p.WhenText, p.WhenTitle = "", ""
	if st.Label == "" {
		p.Status = statusVM{}
	}
	return p
}

// noteStage splits a completed run row's note into its leading
// "<workflow>:<state>" word and the rest, with the rest's leading "· "
// dropped. The note is linkified whole first, so a lineage hint whose
// connector sits in the first word keeps its link.
// A note that does not lead with the row's workflow has no stage.
func noteStage(r dash.Row) (string, template.HTML) {
	note := noteHTML(r.Project, r.Note)
	if r.Workflow == "" || !strings.HasPrefix(r.Note, r.Workflow+":") {
		return "", note
	}
	stage, _, _ := strings.Cut(r.Note, " ")
	rest := strings.TrimPrefix(string(note), template.HTMLEscapeString(stage))
	rest = strings.TrimPrefix(strings.TrimPrefix(rest, " "), "· ")
	return stage, template.HTML(rest)
}

// newRowBuckets converts each row to its view model and files it into a
// bucket. topCap bounds the COMPLETED section — the dash and the hub
// pass their own.
func newRowBuckets(now time.Time, rows []dash.Row, topCap int) rowBuckets {
	var out rowBuckets
	var completed []dashRowVM
	for _, r := range rows {
		row := newDashRowVM(now, r)
		switch r.Bucket {
		case dash.BucketActiveRuns:
			out.Active = append(out.Active, row)
		case dash.BucketIntents:
			out.Intents = append(out.Intents, row)
		case dash.BucketChores:
			out.Chores = append(out.Chores, row)
		case dash.BucketBacklog:
			out.Backlog = append(out.Backlog, row)
		case dash.BucketCompletedRuns:
			completed = append(completed, row)
		}
	}
	out.Completed = newCompletedVM(completed, topCap)
	return out
}

// servePanelVM is the serve record rendered for the web: one status line
// for the process, one line per project worth reporting on, and the
// recent-activity list from the ring. Server-rendered from memory on page
// load — no polling, no fragment fetch. Reload is the phone gesture, and
// page weight is a first-class constraint on this board.
//
// The whole panel is the /serve page. The boards spend only Cluster on
// it, in the serve line — status is ambient, a day's trace is not, and
// putting the trace on every dash load was the same noise the CLI's
// standalone status line was.
type servePanelVM struct {
	Pause pauseVM
	// Armed distinguishes a serve that may ride the docket from one that
	// is unarmed. An unarmed serve still renders the panel: "it's up but
	// will never ride" is exactly the confusion this is fixing.
	Armed bool
	Up    string // "3d 2h"
	// Host is where jobs run ("rex", "local pty", "rex unusable"); empty
	// on an unarmed serve, which runs none.
	Host string
	// HostError is the selected host's readiness error. It includes
	// retryable discovery, identity and adoption holds.
	HostError string
	// NextRide is how long until the next tick ("12m"), empty for an
	// unarmed serve, which never ticks.
	NextRide string
	// Failing counts the project rows whose last sweep failed.
	Failing int
	// Cluster is the serve status the board's serve line leads with — the same
	// line, byte for byte, that chat's board context carries.
	Cluster string
	// Push is the drain to origin: the item that rides the cluster, and
	// the row the panel spends when the push is being refused. Item is
	// empty when there is nothing to say; State is empty when the drain
	// has earned no row, which is every state but a live failure.
	Push servePushVM
	// GitPaused is a merge, pick, revert or rebase stopped in the
	// bureaucracy root, during which every moe commit refuses. Zero when
	// nothing is paused; otherwise the item rides the cluster before Push
	// and the panel spends a row on it.
	GitPaused gitPausedVM
	// LastTick is how long ago the heartbeat last looked ("4m ago"), empty
	// before the first one. It is the liveness a page of all-quiet tick
	// entries used to communicate, in three words.
	LastTick string
	// Projects holds only the projects worth a row. Quiet ones — the ones
	// whose verdict restates "nothing to do" — collapse into QuietCount.
	Projects   []serveProjectVM
	QuietCount int
	Events     []serveEventVM
}

// serveStateQuiet is the one state /serve spends no row on: every quiet
// project's reason restates "nothing to do", so a count is the whole of
// what they add.
const serveStateQuiet = "quiet"

// serveProjectVM is one project's line in the strip: what the heartbeat
// is doing about it and why.
type serveProjectVM struct {
	Project string
	// Href is where the row's name links: the project's hub, or the
	// board's Docket section for the docket ride's own row.
	Href string
	// State is the one-word status the line leads with — "sweeping",
	// "cooling", "failed", "held", "quiet".
	State  string
	Detail string // "(3m)", "(2 ticks left)", "" — qualifies State
	Reason string // the gate's own words
	// Run is the run the current-or-last ride rode, linked from
	// the row. Only the states a sweep earns carry one — sweeping,
	// cooling, failed — and it is empty when serve hasn't learned the
	// slug (a sweep that just started, one that died before minting).
	Run string
	// Failed marks the states worth a colour: a dead last sweep, or a
	// cool-off serving one out.
	Failed bool
}

// servePushVM is the drain to origin as the panel renders it: the
// cluster item, plus a row's worth when the push is failing.
//
// Same shape as serveProjectVM's state/detail/reason triple, and for the
// same reason — the failing row sits in the same list, on the same
// terms, and reuses its styling rather than minting a second look for a
// second kind of trouble.
type servePushVM struct {
	// Item carries pending/failing pushes; successful drains stay quiet.
	Item string
	// State is "push failing" on the row the panel earns, empty
	// otherwise. Detail qualifies it ("12m · 3 commits · retry in 4m"),
	// Reason is git's own first line.
	State  string
	Detail string
	Reason string
}

// gitPausedVM is the paused operation in the panel's words: Item is the
// cluster item ("rebase paused"), Recovery the way out.
type gitPausedVM struct {
	Item     string
	Recovery string
}

// serveEventVM is one line of the recent-activity list.
type serveEventVM struct {
	When string // dash.HumanAgo
	Kind string
	// Subject is the child the line leads with ("heartbeat:moe",
	// "alpha/fix-it"), empty for a tick. RunURL is the run page it links
	// to when there is one to point at: the run a docket ride rode, or
	// the run a run-child already names.
	Subject string
	RunURL  string
	// Text is the rest of the line: for a tick, the per-project verdicts
	// joined; for a spawn/exit, what happened to the child.
	Text   string
	Failed bool
	// Tail is the child's output snippet, shown behind a <details> on a
	// failed exit and empty everywhere else. This is what turns "sweep
	// failed, exit 1" into "sweep failed: credit limit reached".
	Tail string
}

// panel renders the activity record for the web, board-wide. Single
// operator, a ring of at most 50 events: scoping it per project would
// buy a second rendering path for a page that's one scan long.
//
// Non-trivial first, throughout. The ring keeps recording every tick —
// it is also the CLI snapshot's source and a debugging trail — but a
// board of fourteen projects produces fourteen identical quiet rows and
// a paragraph of repeated verdicts per tick, and none of it is news. The
// filtering is here, at VM-build time: quiet projects become a count,
// all-trivial ticks leave the ring, and what a wall of them was actually
// saying — the heartbeat is alive — becomes LastTick.
func (a *activity) panel(now time.Time) servePanelVM {
	a.mu.Lock()
	defer a.mu.Unlock()

	vm := servePanelVM{Armed: a.armed, Host: a.host, HostError: a.hostErr, Up: dash.HumanDuration(now.Sub(a.started))}
	if next := a.nextTick(); !next.IsZero() {
		vm.NextRide = dash.HumanDuration(max(next.Sub(now), 0))
	}
	if !a.lastTick.IsZero() {
		vm.LastTick = dash.HumanAgo(now, a.lastTick)
	}
	failing := 0
	for _, id := range slices.Sorted(maps.Keys(a.projects)) {
		p := a.projects[id]
		// A live sweep's run exists on disk seconds after the spawn, but
		// nothing tells serve about it until the child exits — and a sweep
		// that kicked a ride can be live for hours. One small read per live
		// sweep per page load buys the mid-flight link; once seen, the
		// record keeps it.
		if p.runID == "" && !p.started.IsZero() {
			p.runID = readRideRun(a.root, id)
		}
		line := serveProjectLine(now, id, p)
		if line.Failed {
			failing++
		}
		// Counted before the collapse, so the cluster's failing count is
		// exactly the rows below it — a quiet line is never Failed, but
		// tying the two to the same predicate is what keeps that true.
		if line.State == serveStateQuiet {
			vm.QuietCount++
			continue
		}
		vm.Projects = append(vm.Projects, line)
	}
	vm.Failing = failing
	vm.Cluster = dash.ServeCluster(vm.Armed, vm.Up, vm.Host, vm.NextRide,
		failing)
	// Git's current queue outranks historical push outcomes, including a
	// manual sync that recovers while serve still records a failure.
	ahead, _ := sync.Unpushed(a.root)
	// The sweep pause, then the Git pause, then origin: the order the CLI
	// banner's tail carries (bannerCluster), so the two stay one string.
	// A plain file read, no repo lock.
	vm.Pause = pauseView(a.root)
	if vm.Pause.Error != "" {
		vm.Cluster += " · docket ride pause unavailable"
	} else if vm.Pause.Active {
		vm.Cluster += " · " + vm.Pause.Summary
	}
	// Read from git at render, like the ahead count, and before it on the
	// line: the pause explains why the queue reads as it does. A probe that
	// can't answer costs the item, not the page.
	if p, _ := git.PausedOperation(a.root); p != nil {
		vm.GitPaused = gitPausedVM{Item: p.Summary(), Recovery: p.Recovery()}
		vm.Cluster += " · " + vm.GitPaused.Item
	}
	vm.Push.Item = dash.PushItem(now, true, ahead, a.pushFailSince)
	if vm.Push.Item != "" {
		vm.Cluster += " · " + vm.Push.Item
	}
	// A row only when it's wrong — the same rule the projects follow. A
	// healthy drain has already said everything it has to say in the item.
	if ahead > 0 && !a.pushFailSince.IsZero() {
		detail := dash.HumanDuration(now.Sub(a.pushFailSince)) + " · " + dash.Plural(ahead, "commit")
		if !a.pushRetryAt.IsZero() {
			detail += " · retry in " + dash.HumanDuration(max(a.pushRetryAt.Sub(now), 0))
		}
		vm.Push.State, vm.Push.Detail, vm.Push.Reason = "push failing", "("+detail+")", a.pushErr
	}
	// Newest first: the ring stores in arrival order, and the question the
	// list answers is "what just happened".
	for i := len(a.events) - 1; i >= 0; i-- {
		if line, ok := serveEventLine(now, a.events[i]); ok {
			vm.Events = append(vm.Events, line)
		}
	}
	return vm
}

// serveProjectLine turns one project's record into its line. State
// precedence is what the operator needs first: a live sweep, then a
// quota deferral, then a failure cool-off or dead last sweep, then a
// sweep the gate held, then quiet.
//
// held comes last of the earned states on purpose: it is this tick's
// verdict, and a project whose last sweep died has a bigger problem than
// why this tick stood down.
func serveProjectLine(now time.Time, id string, p *activityProject) serveProjectVM {
	line := serveProjectVM{Project: id, Href: "/projects/" + id, State: serveStateQuiet, Reason: p.decision}
	if id == DocketSubject {
		line.Href = "/#docket"
	}
	switch {
	case !p.started.IsZero():
		line.State = "riding"
		line.Detail = "(" + dash.HumanDuration(now.Sub(p.started)) + ")"
		line.Run = p.runID
	case p.deferred:
		line.State, line.Run = "deferred", p.runID
	case p.coolTicks > 0:
		line.State, line.Failed = "cooling", true
		line.Detail = "(" + dash.Plural(p.coolTicks, "tick") + " left)"
		line.Reason = fmt.Sprintf("last ride failed %s", dash.HumanAgo(now, p.rideEndedAt))
		line.Run = p.runID
	case !p.rideEndedAt.IsZero() && !p.clean:
		line.State, line.Failed = "failed", true
		line.Detail = "(" + dash.HumanAgo(now, p.rideEndedAt) + ")"
		// The payoff: the run a dead sweep left open is exactly what the
		// operator wants one click away.
		line.Run = p.runID
	case p.held:
		line.State = "held"
	}
	return line
}

// serveEventLine turns one ring entry into its line. A tick's body is
// the verdicts that are news — sweeps and holds, each with its reason —
// plus a tally of the ones that aren't; a child's is what happened to
// it. ok is false for a tick that was entirely trivial; recordTick
// already keeps those out of the ring, since a "nothing happened" line
// is what the status line's last tick says once, for all of them.
//
// A tick that folded repeats dates itself by the last of them, so the
// newest-first column stays in order and "still held" reads as current;
// the text says how many and when the first was. "first", not "since":
// a quiet gap between two folded ticks never entered the ring.
func serveEventLine(now time.Time, ev activityEvent) (serveEventVM, bool) {
	at := ev.At
	if !ev.Last.IsZero() {
		at = ev.Last
	}
	vm := serveEventVM{When: dash.HumanAgo(now, at), Kind: ev.Kind, Failed: ev.Failed}
	if ev.Kind == "tick" {
		var parts []string
		quiet := 0
		for _, d := range ev.Decisions {
			switch {
			case d.Ride:
				parts = append(parts, fmt.Sprintf("%s riding — %s", d.Project, d.Reason))
			case d.Held:
				parts = append(parts, fmt.Sprintf("%s held — %s", d.Project, d.Reason))
			default:
				quiet++
			}
		}
		if len(parts) == 0 {
			return serveEventVM{}, false
		}
		if quiet > 0 {
			parts = append(parts, fmt.Sprintf("%d quiet", quiet))
		}
		if ev.Ticks > 1 {
			parts = append(parts, fmt.Sprintf("%d ticks, first %s", ev.Ticks, dash.HumanAgo(now, ev.At)))
		}
		vm.Text = strings.Join(parts, " · ")
		return vm, true
	}
	vm.Subject, vm.Text = ev.Subject, ev.Detail
	vm.RunURL = eventRunURL(ev)
	if ev.Failed {
		vm.Tail = ev.Tail
	}
	return vm, true
}

// eventRunURL is where a child event's subject links, and "" when it
// links nowhere. Two kinds of child, two ways to reach the run: a
// heartbeat sweep carries the run it minted (read out of its emit file
// at exit), and every other child's subject already *is* a run id, which
// needs no channel at all.
func eventRunURL(ev activityEvent) string {
	if heartbeatProject(ev.Subject) != "" {
		if ev.Run == "" {
			return ""
		}
		return "/run/" + ev.Run
	}
	projectID, slug, ok := strings.Cut(ev.Subject, "/")
	if !ok || !project.ValidID(projectID) || !slugPattern.MatchString(slug) {
		return ""
	}
	return "/run/" + ev.Subject
}

// dashVM is the data the dash template renders against. Same five
// buckets as dash.BuildRows; COMPLETED arrives pre-capped so the template
// needs no slice math.
type dashVM struct {
	rowBuckets
	// Docket is the board's Docket section; nil when serve has no docket.
	Docket         *docketSectionVM
	Serve          servePanelVM
	ProjectCount   int
	ActiveProjects int
}

// rowURL is where a dash row's slug links. Only a chore row differs: it
// is a registration, not a run, and has its own /chore/ page.
func rowURL(r dash.Row) string {
	if r.Bucket == dash.BucketChores {
		return "/chore/" + r.Project + "/" + r.Run
	}
	return "/run/" + r.Project + "/" + r.Run
}

func newDashVM(now time.Time, rows []dash.Row, projectCount, activeProjects int, topCap int) dashVM {
	return dashVM{
		rowBuckets:     newRowBuckets(now, rows, topCap),
		ProjectCount:   projectCount,
		ActiveProjects: activeProjects,
	}
}
