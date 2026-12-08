package cli

import (
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/modulecollective/moe/internal/chore"
	"github.com/modulecollective/moe/internal/dash"
	"github.com/modulecollective/moe/internal/docket"
	"github.com/modulecollective/moe/internal/git"
	"github.com/modulecollective/moe/internal/input"
	"github.com/modulecollective/moe/internal/run"
	"github.com/modulecollective/moe/internal/serve"
	"github.com/modulecollective/moe/internal/session"
)

// DashSnapshot is everything a dash renderer needs in one shot:
// pre-built rows, the project count footer, and the active-project
// count derived from the rows themselves.
type DashSnapshot struct {
	Rows           []dash.Row
	ProjectCount   int
	ActiveProjects int
	// Histogram is the trailing-HistMaxDays daily run-activity window,
	// oldest→newest, projected from the journal index relative to now.
	// The web board selects a window that fits its width.
	Histogram []int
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
	Observations map[string]RunObservation
	// Runs is the scanned metadata, keyed by project/run.
	Runs map[string]*run.Metadata
}

// DashFilter is the board's --project / --workflow pair, so the gatherer
// is reached identically from `moe run list`, chat's board context and
// `moe serve`.
type DashFilter struct {
	ProjectFilter  string
	WorkflowFilter string
}

// GatherDashSnapshot is the data-assembly pass behind every dash
// render (CLI or HTTP). It scans runs, builds the journal index,
// resolves per-run next-stage decisions through LookupWorkflow, and
// hands the result to dash.BuildRows.
//
// Lives in package cli because it depends on the workflow registry
// (`LookupWorkflow` / `NextKindDone`) and `internal/dash` deliberately
// stays free of that plumbing.
func GatherDashSnapshot(root string, now time.Time, filter DashFilter) (DashSnapshot, error) {
	mds, err := run.Scan(root)
	if err != nil {
		return DashSnapshot{}, err
	}
	idx, err := run.BuildJournalIndex(root)
	if err != nil {
		return DashSnapshot{}, err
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

	progressByRun := make(map[string]WorkflowProgress, len(mds))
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
		wf, err := LookupWorkflow(md.Workflow)
		if err != nil {
			return DashSnapshot{}, err
		}
		progress, err := wf.ProgressWithIndex(root, md, idx)
		if err != nil {
			return DashSnapshot{}, err
		}
		dec := dash.NextDecision{
			Done:      progress.Kind == NextKindDone,
			Perpetual: wf.Perpetual(),
		}
		progressByRun[md.Project+"/"+md.ID] = progress
		if progress.Stage != "" {
			dec.Stage = progress.Stage
		} else if dec.Done && dec.Perpetual {
			stages := wf.Stages()
			if len(stages) > 0 {
				dec.Stage = stages[len(stages)-1]
			}
		}
		nextByRun[md.Project+"/"+md.ID] = dec
	}
	var choreInputs []dash.ChoreInput
	if filter.WorkflowFilter == "" {
		defs, err := chore.LoadAll(root)
		if err != nil {
			return DashSnapshot{}, err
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

	rows, err := dash.BuildRows(dash.Inputs{
		Now:              now,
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
	if err != nil {
		return DashSnapshot{}, err
	}

	observations := observeRows(root, rows, mds, now, progressByRun, idx, owners)

	projectCount, err := dash.CountProjects(root)
	if err != nil {
		return DashSnapshot{}, err
	}

	activeProjects := map[string]struct{}{}
	for _, r := range rows {
		if r.Bucket == dash.BucketActiveRuns {
			activeProjects[r.Project] = struct{}{}
		}
	}

	return DashSnapshot{
		Rows:           rows,
		ProjectCount:   projectCount,
		ActiveProjects: len(activeProjects),
		Histogram:      dailyRunCounts(idx, now, filter.ProjectFilter),
		Questions:      questions,
		InputErrors:    inputErrors,
		SessionError:   sessionErr,
		DocketError:    docketErr,
		Observations:   observations,
		Runs:           runsByKey(mds),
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
		// next-stage loop in GatherDashSnapshot).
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
		wf, err := LookupWorkflow(md.Workflow)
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

// dailyRunCounts projects the journal index's daily run-activity onto the
// trailing HistMaxDays window ending at now (UTC), oldest→newest, so
// the web board can slice the strip it charts. An
// empty projectFilter reads the global idx.DailyRunCount; otherwise it
// reads that project's slice — a project with no recent activity (nil
// inner map) reads as all-zero, which collapses to the (quiet) state.
// Days with no activity read as zero.
func dailyRunCounts(idx *run.JournalIndex, now time.Time, projectFilter string) []int {
	daily := idx.DailyRunCount
	if projectFilter != "" {
		daily = idx.DailyRunCountByProject[projectFilter]
	}
	counts := make([]int, dash.HistMaxDays)
	end := now.UTC()
	for i := range counts {
		day := end.AddDate(0, 0, -(dash.HistMaxDays - 1 - i)).Format("2006-01-02")
		counts[i] = daily[day]
	}
	return counts
}

// GatherRunRow returns the dash.Row for a single run, computed the same
// way GatherDashSnapshot computes rows for the dash. ok is false when
// the run is filtered out (e.g. classified into BucketNone) or doesn't
// exist on disk.
//
// Implementation reuses GatherDashSnapshot with a ProjectFilter so the
// classify logic stays in one place. One extra single-project scan per
// detail-page hit, which is cheap on a single-operator localhost
// server.
func GatherRunRow(root string, projectID, slug string, now time.Time) (dash.Row, bool, error) {
	snap, err := GatherDashSnapshot(root, now, DashFilter{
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

// prCIByRun is the heartbeat's last PR observation as the board reads it:
// from serve's status file, aged out by PRStates, and kept only where the
// observed PR is the run's recorded one — a run re-pushed to another PR
// must not wear the old PR's verdict. A missing or unreadable file is an
// empty map; the board never fails on it.
func prCIByRun(root string, idx *run.JournalIndex, now time.Time) map[string]string {
	snap, ok, err := serve.ReadActivitySnapshot(root)
	if !ok || err != nil {
		return nil
	}
	out := map[string]string{}
	for key, st := range snap.PRStates(now) {
		if st.PR != "" && idx.PRURL[key] == st.PR {
			out[key] = st.CI
			if st.CI == serve.PRCIFailed && st.RepairExhausted {
				out[key] = dash.PRCIWaitingForInput
			}
		}
	}
	return out
}
