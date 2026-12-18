package cli

import (
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/modulecollective/moe/internal/backlog"
	"github.com/modulecollective/moe/internal/chore"
	"github.com/modulecollective/moe/internal/dash"
	"github.com/modulecollective/moe/internal/docket"
	"github.com/modulecollective/moe/internal/git"
	"github.com/modulecollective/moe/internal/input"
	"github.com/modulecollective/moe/internal/run"
	"github.com/modulecollective/moe/internal/serve"
	"github.com/modulecollective/moe/internal/session"
)

// dashSnapshot is everything a dash renderer needs in one shot:
// pre-built rows, the project count footer, and the active-project
// count derived from the rows themselves.
type dashSnapshot struct {
	Rows           []dash.Row
	ProjectCount   int
	ActiveProjects int
	// Questions are keyed by project/run, independently of rendered rows:
	// a run may appear twice, and an open question never holds execution.
	Questions    map[string]string
	InputErrors  []error
	SessionError error
	// DocketError is a docket that could not be read. The rows then rank
	// nothing: placement goes on from ownership and questions alone.
	DocketError error
	// Observations is the live and control overlay behind rows' Control
	// text, keyed by project/run.
	Observations map[string]runObservation
	// Runs is the scanned metadata, keyed by project/run.
	Runs map[string]*run.Metadata
	// Backlog is the saved layout projected onto the Backlog rows, which
	// Rows already carries in its order.
	Backlog backlogSnapshot
}

// backlogSnapshot is one read of backlog.md joined to the placed Backlog
// rows: the revision a layout write must carry back, the heading tree and
// the reading order. A layout that cannot be read or parsed reports Err
// and leaves the rows in recency order.
type backlogSnapshot struct {
	Hash string
	Err  error
	View backlog.View
}

// arrangeBacklog orders the Backlog bucket of rows by the saved layout,
// after placement: the rows dash.Place put there, each exactly once,
// unlisted ones first and newest first, then saved root bullets, then each
// group. Rows outside the Backlog keep their places.
func arrangeBacklog(rows []dash.Row, d backlog.Doc) backlogSnapshot {
	var shown []string
	first := -1
	byKey := map[string]dash.Row{}
	for i, r := range rows {
		if r.Bucket != dash.BucketBacklog {
			continue
		}
		if first < 0 {
			first = i
		}
		key := r.Project + "/" + r.Run
		shown = append(shown, key)
		byKey[key] = r
	}
	snap := backlogSnapshot{Hash: d.Hash, Err: d.Err}
	layout := d.Layout
	if d.Err != nil {
		layout = nil
	}
	snap.View = backlog.Project(layout, shown)
	if first < 0 {
		return snap
	}
	heading := map[string][2]string{}
	for _, g := range snap.View.Groups {
		for _, k := range g.Runs {
			heading[k] = [2]string{g.Name, ""}
		}
		for _, sg := range g.Subgroups {
			for _, k := range sg.Runs {
				heading[k] = [2]string{g.Name, sg.Name}
			}
		}
	}
	for i, key := range snap.View.Order() {
		r := byKey[key]
		r.Group, r.Subgroup = heading[key][0], heading[key][1]
		rows[first+i] = r
	}
	return snap
}

// dashFilter is the board's --project / --workflow pair, so the gatherer
// is reached identically from `moe run list`, chat's board context and
// `moe serve`.
type dashFilter struct {
	ProjectFilter  string
	WorkflowFilter string
}

// gatherDashSnapshot is the data-assembly pass behind every dash
// render (CLI or HTTP). It scans runs, builds the journal index,
// resolves per-run next-stage decisions through lookupWorkflow, and
// hands the result to dash.BuildRows.
//
// Lives in package cli because it depends on the workflow registry
// (`lookupWorkflow` / `nextKindDone`) and `internal/dash` deliberately
// stays free of that plumbing.
func gatherDashSnapshot(root string, now time.Time, filter dashFilter) (dashSnapshot, error) {
	mds, err := run.Scan(root)
	if err != nil {
		return dashSnapshot{}, err
	}
	idx, err := run.BuildJournalIndex(root)
	if err != nil {
		return dashSnapshot{}, err
	}

	// Open-session liveness is best-effort: a session.List failure yields
	// no row markers, but remains observable to status consumers.
	// Keyed by "<project>/<slug>" like the dash's other run maps —
	// session records carry the project, and a bare-slug key would paint
	// a live marker onto a same-slug run in another project.
	sessionDocsByRun := make(map[string][]string)
	sessionWhenByRun := make(map[string]time.Time)
	ss, sessionErr := session.List(root)
	if sessionErr == nil {
		tips := sessionBranchTips(root)
		for _, s := range ss {
			key := s.Project + "/" + s.Run
			sessionDocsByRun[key] = append(sessionDocsByRun[key], s.Doc)
			if t, ok := tips[s.Branch]; ok && t.After(sessionWhenByRun[key]) {
				sessionWhenByRun[key] = t
			}
		}
	}

	progressByRun := make(map[string]workflowProgress, len(mds))
	nextByRun := make(map[string]dash.NextDecision, len(mds))
	for _, md := range mds {
		// An intent is a capture with no next-stage decision to compute:
		// its standing row is the INTENTS section, and the extra ACTIVE row
		// an open `edit --chat` session earns it is built from the session
		// list. An idea is an old record with no stages. Skip the workflow
		// lookup and NextWithIndex entirely.
		if md.Workflow == dash.IdeaWorkflow || md.Workflow == dash.IntentWorkflow {
			continue
		}
		if md.Status != run.StatusInProgress {
			continue
		}
		wf, err := lookupWorkflow(md.Workflow)
		if err != nil {
			return dashSnapshot{}, err
		}
		progress, err := wf.ProgressWithIndex(root, md, idx)
		if err != nil {
			return dashSnapshot{}, err
		}
		dec := dash.NextDecision{
			Done:  progress.Kind == nextKindDone,
			Stage: progress.Stage,
		}
		progressByRun[md.Project+"/"+md.ID] = progress
		nextByRun[md.Project+"/"+md.ID] = dec
	}
	var choreInputs []dash.ChoreInput
	if filter.WorkflowFilter == "" {
		defs, err := chore.LoadAll(root)
		if err != nil {
			return dashSnapshot{}, err
		}
		for _, d := range defs {
			if filter.ProjectFilter != "" && d.Project != filter.ProjectFilter {
				continue
			}
			s := evaluateChoreState(root, d, mds, idx, now)
			choreInputs = append(choreInputs, dash.ChoreInput{
				Project: s.Definition.Project,
				Name:    s.Definition.Name,
				Status:  s.Status(),
				Summary: s.Definition.Summary(),
				Due:     s.Due,
			})
		}
	}

	// One os.ReadFile per in-progress or pushed run, nearly all of which miss. Over
	// the scan already in hand rather than input.Scan: the hints need only
	// "is something live", and Scan additionally dates each record with a
	// git log it would fork per hit — an ordering `moe input list` needs
	// and a row hint does not.
	//
	// A malformed record drops its row hints rather than failing the dash,
	// but status consumers must retain the uncertainty.
	//
	// The same open runs are the ones placement asks about, so the owner
	// probe (a file read) runs over this set once, and observation below
	// reads the same answers.
	awaitingAnswer := map[string]bool{}
	pendingInput := map[string]bool{}
	questions := map[string]string{}
	var inputErrors []error
	var open []*run.Metadata
	for _, md := range mds {
		if md.Status != run.StatusInProgress && md.Status != run.StatusPushed {
			continue
		}
		if filter.ProjectFilter != "" && md.Project != filter.ProjectFilter {
			continue
		}
		if filter.WorkflowFilter != "" && md.Workflow != filter.WorkflowFilter {
			continue
		}
		open = append(open, md)
		f, err := input.Load(root, md.Project, md.ID)
		if err != nil {
			inputErrors = append(inputErrors, err)
			continue
		}
		key := md.Project + "/" + md.ID
		if ping, open := f.OpenPing(); open {
			questions[key] = ping.Question
			awaitingAnswer[key] = true
		}
		if md.Status == run.StatusInProgress && len(f.Pending()) > 0 {
			pendingInput[key] = true
		}
	}

	owners := probeOwners(root, open)
	owned := make(map[string]bool, len(owners))
	for key, p := range owners {
		owned[key] = p.busy || p.err != nil
	}
	var docketRefs []string
	doc, docketErr := docket.Read(root)
	if docketErr == nil {
		for _, e := range doc.Entries {
			docketRefs = append(docketRefs, e.Key())
		}
	}
	titleByRun := backlogTitles(root, open, docketRefs, owned, awaitingAnswer)

	rows := dash.BuildRows(dash.Inputs{
		ProjectFilter:    filter.ProjectFilter,
		WorkflowFilter:   filter.WorkflowFilter,
		Runs:             mds,
		Index:            idx,
		SessionDocsByRun: sessionDocsByRun,
		SessionWhenByRun: sessionWhenByRun,
		NextByRun:        nextByRun,
		Docket:           docketRefs,
		Owned:            owned,
		Chores:           choreInputs,
		Intents:          gatherIntents(root, mds),
		AwaitingAnswer:   awaitingAnswer,
		PendingInput:     pendingInput,
		PRCIByRun:        prCIByRun(root, idx, now),
		TitleByRun:       titleByRun,
	})

	layout := arrangeBacklog(rows, backlog.Read(root))
	byKey := runsByKey(mds)
	observations := observeRows(root, rows, mds, now, progressByRun, idx, owners)
	for i := range rows {
		r := &rows[i]
		if r.Bucket != dash.BucketActiveRuns && r.Bucket != dash.BucketBacklog {
			continue
		}
		md := byKey[r.Project+"/"+r.Run]
		if md == nil {
			continue
		}
		target, deadline, err := pendingQuotaRetry(root, md, idx, now)
		if err == nil {
			r.QuotaWait = dash.QuotaWait{NotBefore: deadline, Backend: target.Backend, Stage: target.Stage}
		}
	}

	projectCount, err := dash.CountProjects(root)
	if err != nil {
		return dashSnapshot{}, err
	}

	activeProjects := map[string]struct{}{}
	for _, r := range rows {
		if r.Bucket == dash.BucketActiveRuns {
			activeProjects[r.Project] = struct{}{}
		}
	}

	return dashSnapshot{
		Rows:           rows,
		ProjectCount:   projectCount,
		ActiveProjects: len(activeProjects),
		Questions:      questions,
		InputErrors:    inputErrors,
		SessionError:   sessionErr,
		DocketError:    docketErr,
		Observations:   observations,
		Runs:           byKey,
		Backlog:        layout,
	}, nil
}

// backlogTitles reads the brief of every open run that dash.Place puts in
// the Backlog: the first `# ` heading of the canvas for its workflow's
// first stage, keyed "<project>/<slug>". Candidates are chosen with the
// same three facts BuildRows places by, so the runs read here are the
// Backlog rows and nothing else. A run whose workflow does not resolve or
// has no stages, or whose canvas is missing or has no heading, has no
// entry; nothing here fails the board.
func backlogTitles(root string, open []*run.Metadata, docketRefs []string, owned, awaitingAnswer map[string]bool) map[string]string {
	onDocket := make(map[string]bool, len(docketRefs))
	for _, ref := range docketRefs {
		onDocket[ref] = true
	}
	titles := map[string]string{}
	for _, md := range open {
		// Intents and old ideas never become open board rows (see the
		// next-stage loop in gatherDashSnapshot).
		if md.Workflow == dash.IdeaWorkflow || md.Workflow == dash.IntentWorkflow {
			continue
		}
		key := md.Project + "/" + md.ID
		rank := 0
		if onDocket[key] {
			rank = 1
		}
		if dash.Place(rank, owned[key], awaitingAnswer[key]) != dash.BucketBacklog {
			continue
		}
		wf, err := lookupWorkflow(md.Workflow)
		if err != nil {
			continue
		}
		stages := wf.Stages()
		if len(stages) == 0 {
			continue
		}
		if title := canvasHeading(filepath.Join(root, run.ContentPath(md.Project, md.ID, stages[0]))); title != "" {
			titles[key] = title
		}
	}
	return titles
}

// sessionBranchTips maps every session branch to its tip's committer
// date, in one for-each-ref rather than a rev-parse per session. The tip
// is the "Start <doc> for <p>/<r>" commit at open, bumped by each committed
// turn and by every resume reconcile — the last activity *in* the
// session, which is the honest date for a row whose whole claim is that
// the session is live.
//
// Best-effort, like the session.List call it feeds: a failed ref read
// yields a nil map and every session falls back to the journal's
// LastActivity. Degraded (a possibly stale date), not broken.
func sessionBranchTips(root string) map[string]time.Time {
	out, err := git.Output(root, "for-each-ref", "--format=%(refname:short) %(committerdate:unix)", "refs/heads/session/")
	if err != nil {
		return nil
	}
	tips := make(map[string]time.Time)
	for line := range strings.SplitSeq(strings.TrimSpace(out), "\n") {
		branch, ts, ok := strings.Cut(strings.TrimSpace(line), " ")
		if !ok {
			continue
		}
		secs, err := strconv.ParseInt(ts, 10, 64)
		if err != nil {
			continue
		}
		tips[branch] = time.Unix(secs, 0)
	}
	return tips
}

// gatherRunRow returns the dash.Row for a single run, computed the same
// way gatherDashSnapshot computes rows for the dash. ok is false when
// the run is filtered out (e.g. classified into BucketNone) or doesn't
// exist on disk.
//
// Implementation reuses gatherDashSnapshot with a ProjectFilter so the
// classify logic stays in one place. One extra single-project scan per
// detail-page hit, which is cheap on a single-operator localhost
// server.
func gatherRunRow(root string, projectID, slug string, now time.Time) (dash.Row, bool, error) {
	snap, err := gatherDashSnapshot(root, now, dashFilter{
		ProjectFilter: projectID,
	})
	if err != nil {
		return dash.Row{}, false, err
	}
	for _, r := range snap.Rows {
		if r.Run == slug && r.Bucket != dash.BucketChores {
			return r, true, nil
		}
	}
	return dash.Row{}, false, nil
}

func runsByKey(mds []*run.Metadata) map[string]*run.Metadata {
	out := make(map[string]*run.Metadata, len(mds))
	for _, md := range mds {
		out[md.Project+"/"+md.ID] = md
	}
	return out
}

// prCIByRun is the heartbeat's last PR CI verdict per run as the board
// reads it, from freshPRStates. A state published only for its Hold
// carries no verdict and adds nothing here.
func prCIByRun(root string, idx *run.JournalIndex, now time.Time) map[string]string {
	out := map[string]string{}
	for key, st := range freshPRStates(root, idx, now) {
		if st.CI == "" {
			continue
		}
		out[key] = st.CI
		if st.CI == serve.PRCIFailed && st.RepairExhausted {
			out[key] = dash.PRCIWaitingForInput
		}
	}
	return out
}

// freshPRStates is the heartbeat's last PR observation as the board reads
// it: from serve's status file, aged out by PRStates, and kept only where
// the observed PR is the run's recorded one — a run re-pushed to another
// PR must not wear the old PR's verdict. A missing or unreadable file is
// an empty map; the board never fails on it.
func freshPRStates(root string, idx *run.JournalIndex, now time.Time) map[string]serve.PRState {
	snap, ok, err := serve.ReadActivitySnapshot(root)
	if !ok || err != nil {
		return nil
	}
	out := map[string]serve.PRState{}
	for key, st := range snap.PRStates(now) {
		if st.PR != "" && idx.PRURL[key] == st.PR {
			out[key] = st
		}
	}
	return out
}
